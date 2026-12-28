package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// rendezvousAPI mirrors /networking/rendezvous: one service per account, no
// operation to poll, and a revision that every change must name.
type rendezvousAPI struct {
	mu       sync.Mutex
	seq      int
	reads    int
	failNext bool
	// hiccup reports an error once that the platform then gets over by itself.
	hiccup bool
	// moveOnce changes the revision between the read and the next delete, as a replica report does.
	moveOnce bool
	cluster  *client.RendezvousCluster
}

func newRendezvousServer(t *testing.T) (*httptest.Server, *rendezvousAPI) {
	t.Helper()
	rendezvousPollInterval = 5 * time.Millisecond
	api := &rendezvousAPI{}
	reply := func(w http.ResponseWriter, value any) { _ = json.NewEncoder(w).Encode(value) }
	fail := func(w http.ResponseWriter, status int, code, message string) {
		w.WriteHeader(status)
		reply(w, map[string]string{"code": code, "message": message})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		defer api.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if !requireSigV4(w, r) || (r.Method != http.MethodGet && !requireIdempotency(w, r)) {
			return
		}
		if r.URL.Path == "/v1/accounts/acc_net" {
			reply(w, client.Account{ID: "acc_net", Name: "net", NumericID: 7})
			return
		}
		var body struct {
			AccountID    int64          `json:"account_id"`
			ConnectionID string         `json:"provider_connection_id"`
			NodePoolID   string         `json:"node_pool_id"`
			Count        int64          `json:"desired_replica_count"`
			Revision     client.Version `json:"expected_revision"`
		}
		if r.Method == http.MethodPost {
			_ = json.NewDecoder(r.Body).Decode(&body)
		} else {
			body.AccountID, _ = strconv.ParseInt(r.URL.Query().Get("account_id"), 10, 64)
			revision, _ := strconv.ParseInt(r.URL.Query().Get("expected_revision"), 10, 64)
			body.Revision = client.Version(revision)
		}
		if body.AccountID != 7 {
			fail(w, http.StatusForbidden, "PERMISSION_DENIED", "Account access denied")
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == rendezvousPath {
			if api.cluster != nil {
				fail(w, http.StatusConflict, "ABORTED", "the Account already has a Rendezvous cluster")
				return
			}
			api.seq++
			api.reads = 0
			api.cluster = &client.RendezvousCluster{ID: fmt.Sprintf("rdzc-%d", api.seq), ProviderConnectionID: body.ConnectionID,
				NodePoolID: body.NodePoolID, DesiredReplicaCount: body.Count, Status: "RENDEZVOUS_STATE_PROVISIONING",
				MeshCIDR: "10.64.0.0/10", Revision: 1, CreatedAt: "2026-12-28T12:00:00.000Z"}
			reply(w, api.cluster)
			return
		}
		if api.cluster == nil {
			fail(w, http.StatusNotFound, "NOT_FOUND", "Rendezvous cluster was not found")
			return
		}
		if r.Method == http.MethodGet {
			api.reads++
			if api.hiccup && api.cluster.Status == "RENDEZVOUS_STATE_PROVISIONING" {
				api.hiccup = false
				api.reads = 0
				moment := *api.cluster
				moment.Status, moment.LastErrorCode, moment.LastErrorMessage = "RENDEZVOUS_STATE_UNAVAILABLE", "PROVIDER_RECONCILE_FAILED", "no address yet"
				reply(w, moment)
				return
			}
			if api.reads == 3 {
				switch {
				case api.cluster.Status == "RENDEZVOUS_STATE_DELETING":
					api.cluster = nil
					fail(w, http.StatusNotFound, "NOT_FOUND", "Rendezvous cluster was not found")
					return
				case api.failNext:
					api.failNext = false
					api.cluster.Status, api.cluster.LastErrorCode = "RENDEZVOUS_STATE_UNAVAILABLE", "PROVISIONING_FAILED"
					api.cluster.LastErrorMessage = "the provider refused the machine"
				default:
					api.cluster.Status, api.cluster.ReadyReplicaCount = "RENDEZVOUS_STATE_READY", api.cluster.DesiredReplicaCount
				}
			}
			reply(w, api.cluster)
			return
		}
		if api.moveOnce {
			api.moveOnce = false
			api.cluster.Revision++
		}
		if body.Revision != api.cluster.Revision {
			fail(w, http.StatusConflict, "ABORTED", "Rendezvous revision conflict")
			return
		}
		api.cluster.Revision++
		api.reads = 0
		if r.Method == http.MethodDelete {
			api.cluster.Status = "RENDEZVOUS_STATE_DELETING"
		} else {
			api.cluster.Status, api.cluster.DesiredReplicaCount = "RENDEZVOUS_STATE_RESIZING", body.Count
		}
		reply(w, api.cluster)
	}))
	t.Cleanup(server.Close)
	return server, api
}

func (api *rendezvousAPI) set(change func()) func() {
	return func() {
		api.mu.Lock()
		defer api.mu.Unlock()
		change()
	}
}

func (api *rendezvousAPI) checkEmpty(*terraform.State) error {
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.cluster != nil {
		return fmt.Errorf("%s remains", api.cluster.ID)
	}
	return nil
}

func rendezvousConfig(url, extra string) string {
	return fmt.Sprintf(`
%s

resource "vappcloud_rendezvous" "main" {
  account_id = "acc_net"
  %s
}
`, acceptanceProviderBlock(url), extra)
}

func TestAccRendezvous(t *testing.T) {
	server, api := newRendezvousServer(t)
	const (
		name  = "vappcloud_rendezvous.main"
		cloud = `cloud_connection_id = "cc_1"`
		pool  = `node_pool_id = "3f0c2a52-1111-4222-8333-444455556666"`
	)
	action := func(want plancheck.ResourceActionType) resource.ConfigPlanChecks {
		return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(name, want)}}
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             api.checkEmpty,
		Steps: []resource.TestStep{
			{Config: rendezvousConfig(server.URL, ""), ExpectError: regexp.MustCompile(`(?i)exactly one|Invalid Attribute Combination`)},
			{Config: rendezvousConfig(server.URL, cloud+"\n  "+pool), ExpectError: regexp.MustCompile(`Invalid Attribute Combination`)},
			{Config: rendezvousConfig(server.URL, cloud+"\n  replicas = 2"), ExpectError: regexp.MustCompile(`odd number`)},
			{
				PreConfig: api.set(func() { api.hiccup = true }),
				Config:    rendezvousConfig(server.URL, cloud),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "status", "ready"),
					resource.TestCheckResourceAttr(name, "replicas", "1"),
					resource.TestCheckResourceAttr(name, "mesh_cidr", "10.64.0.0/10"),
					resource.TestCheckNoResourceAttr(name, "node_pool_id"),
				),
			},
			{Config: rendezvousConfig(server.URL, cloud), PlanOnly: true},
			{
				Config:           rendezvousConfig(server.URL, cloud+"\n  replicas = 3"),
				ConfigPlanChecks: action(plancheck.ResourceActionUpdate),
				Check:            resource.TestCheckResourceAttr(name, "replicas", "3"),
			},
			{
				ResourceName: name, ImportState: true, ImportStateVerify: true,
				ImportStateIdFunc:       accountScopedImportID(name),
				ImportStateVerifyIgnore: []string{"timeouts"},
			},
			{
				PreConfig:        api.set(func() { api.moveOnce = true }),
				Config:           rendezvousConfig(server.URL, pool),
				ConfigPlanChecks: action(plancheck.ResourceActionDestroyBeforeCreate),
				Check:            resource.TestCheckNoResourceAttr(name, "cloud_connection_id"),
			},
			{
				PreConfig: api.set(func() { api.cluster = nil }),
				Config:    rendezvousConfig(server.URL, pool),
				Check:     resource.TestCheckResourceAttr(name, "status", "ready"),
			},
		},
	})
}

func TestAccRendezvousFailedCreateIsKept(t *testing.T) {
	server, api := newRendezvousServer(t)
	api.failNext = true
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             api.checkEmpty,
		Steps: []resource.TestStep{{
			Config:      rendezvousConfig(server.URL, `cloud_connection_id = "cc_1"`),
			ExpectError: regexp.MustCompile(`(?s)PROVISIONING_FAILED.*provider refused`),
		}},
	})
}
