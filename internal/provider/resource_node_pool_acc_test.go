package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// nodePoolAPI mirrors apps/vmm /v2/node-pools: full-replacement updates with a
// string resource_version, idempotency_key in the body (query on DELETE), a
// background version bump while the template qualifies, and async deletion.
type nodePoolAPI struct {
	mu        sync.Mutex
	pools     map[string]client.NodePool
	deleting  map[string]int
	keys      map[string]bool
	qualified map[string]bool
	// blockedDeletes refuses that many deletes, as the API does while an app's
	// install intent still references the pool.
	blockedDeletes int
}

func newNodePoolServer(t *testing.T) (*httptest.Server, *nodePoolAPI) {
	t.Helper()
	api := &nodePoolAPI{pools: map[string]client.NodePool{}, deleting: map[string]int{}, keys: map[string]bool{}, qualified: map[string]bool{}}
	fail := func(w http.ResponseWriter, status int, code, message string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "message": message})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		defer api.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if !requireSigV4(w, r) {
			return
		}
		var body struct {
			AccountID       string                             `json:"account_id"`
			Name            string                             `json:"name"`
			IdempotencyKey  string                             `json:"idempotency_key"`
			ResourceVersion string                             `json:"resource_version"`
			Template        *client.NodePoolTemplate           `json:"template"`
			Zones           []int64                            `json:"zones"`
			Requirements    []client.NodePoolDeviceRequirement `json:"requirements"`
			Limits          map[string]float64                 `json:"limits"`
			Disruption      map[string]int64                   `json:"disruption"`
			Labels          map[string]string                  `json:"labels"`
		}
		if r.Method == http.MethodPost || r.Method == http.MethodPatch {
			_ = json.NewDecoder(r.Body).Decode(&body)
		} else {
			body.AccountID = r.URL.Query().Get("account_id")
			body.ResourceVersion = r.URL.Query().Get("resource_version")
			body.IdempotencyKey = r.URL.Query().Get("idempotency_key")
		}
		if body.AccountID != "acc_net" {
			fail(w, http.StatusNotFound, "NOT_FOUND", "account not found")
			return
		}
		if r.Method != http.MethodGet {
			if body.IdempotencyKey == "" || api.keys[body.IdempotencyKey] {
				fail(w, http.StatusBadRequest, "INVALID_ARGUMENT", "a fresh idempotency_key is required")
				return
			}
			api.keys[body.IdempotencyKey] = true
		}
		apply := func(pool *client.NodePool) bool {
			if body.Name == "" || body.Template == nil || body.Template.Image.Name == "" {
				fail(w, http.StatusBadRequest, "INVALID_ARGUMENT", "name and template are required")
				return false
			}
			if body.Template.Capacity == "digitalocean" && len(body.Requirements) > 0 {
				fail(w, http.StatusBadRequest, "INVALID_ARGUMENT", "requirements are not allowed for digitalocean")
				return false
			}
			pool.Name, pool.Template, pool.Labels, pool.Requirements = body.Name, *body.Template, body.Labels, body.Requirements
			if pool.Template.Arch == "" {
				pool.Template.Arch = "x86_64"
			}
			pool.Zones = nil
			for _, zone := range body.Zones {
				pool.Zones = append(pool.Zones, client.Version(zone))
			}
			pool.Limits = client.NodePoolLimits{}
			minimum, maximum := int64(0), int64(1)
			if v, ok := body.Limits["min"]; ok {
				minimum = int64(v)
			}
			if v, ok := body.Limits["max"]; ok {
				maximum = int64(v)
			}
			pool.Limits.Min, pool.Limits.Max = &minimum, &maximum
			consolidate, budget := int64(900), int64(1)
			if v, ok := body.Disruption["consolidate_after"]; ok {
				consolidate = v
			}
			if v, ok := body.Disruption["budget"]; ok {
				budget = v
			}
			pool.Disruption = client.NodePoolDisruption{ConsolidateAfter: &consolidate, Budget: &budget}
			pool.ResourceVersion++
			return true
		}
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		switch {
		case r.URL.Path == "/v2/node-pools" && r.Method == http.MethodPost:
			pool := client.NodePool{ID: "np-1", AccountID: "7", CreatedAt: "2026-12-23T00:00:00Z",
				LimitReason: "Waiting for a qualified machine template."}
			if !apply(&pool) {
				return
			}
			api.pools[pool.ID] = pool
			_ = json.NewEncoder(w).Encode(pool)
		case len(parts) == 3 && parts[1] == "node-pools":
			id, action, _ := strings.Cut(parts[2], ":")
			pool, ok := api.pools[id]
			if !ok {
				fail(w, http.StatusNotFound, "NOT_FOUND", "node pool not found")
				return
			}
			if r.Method == http.MethodGet {
				if n, deleting := api.deleting[id]; deleting {
					if n == 0 {
						delete(api.pools, id)
						fail(w, http.StatusNotFound, "NOT_FOUND", "node pool not found")
						return
					}
					api.deleting[id] = n - 1
				}
				// Background qualification advances the version once.
				if !api.qualified[id] {
					api.qualified[id] = true
					pool.ResourceVersion++
					pool.LimitReason = ""
					api.pools[id] = pool
				}
				_ = json.NewEncoder(w).Encode(pool)
				return
			}
			if body.ResourceVersion != strconv.FormatInt(pool.ResourceVersion.Int64(), 10) {
				fail(w, http.StatusConflict, "ABORTED", "NodePool changed; reload before updating")
				return
			}
			switch {
			case r.Method == http.MethodPatch:
				if !apply(&pool) {
					return
				}
			case r.Method == http.MethodPost && (action == "cordon" || action == "uncordon"):
				pool.Cordoned = action == "cordon"
				pool.ResourceVersion++
			case r.Method == http.MethodDelete && api.blockedDeletes > 0:
				api.blockedDeletes--
				fail(w, http.StatusBadRequest, "FAILED_PRECONDITION", "node pool still has committed application intents")
				return
			case r.Method == http.MethodDelete:
				pool.Deleting = true
				api.deleting[id] = 1 // one GET still shows the retiring member
			default:
				fail(w, http.StatusNotFound, "NOT_FOUND", r.Method+" "+r.URL.Path)
				return
			}
			api.pools[id] = pool
			_ = json.NewEncoder(w).Encode(pool)
		default:
			fail(w, http.StatusNotFound, "NOT_FOUND", r.Method+" "+r.URL.Path)
		}
	}))
	return server, api
}

func TestAccNodePool(t *testing.T) {
	server, api := newNodePoolServer(t)
	defer server.Close()
	api.blockedDeletes = 4
	config := func(maxMembers int, cordoned bool) string {
		return fmt.Sprintf(`
%s

resource "vappcloud_node_pool" "general" {
  account_id = "acc_net"
  name       = "general"

  template = {
    capacity = "digitalocean"
    size     = "s-2vcpu-4gb-intel"
    image    = { name = "vapp-default" }
  }

  max_members = %d
  labels      = { tier = "web" }
  cordoned    = %t
}
`, acceptanceProviderBlock(server.URL), maxMembers, cordoned)
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy: func(_ *terraform.State) error {
			api.mu.Lock()
			defer api.mu.Unlock()
			if len(api.pools) != 0 {
				return fmt.Errorf("%d node pools remain", len(api.pools))
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: config(1, false),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("vappcloud_node_pool.general", "id", "np-1"),
					resource.TestCheckResourceAttr("vappcloud_node_pool.general", "account_id", "acc_net"),
					resource.TestCheckResourceAttr("vappcloud_node_pool.general", "template.arch", "x86_64"),
					resource.TestCheckResourceAttr("vappcloud_node_pool.general", "min_members", "0"),
					resource.TestCheckResourceAttr("vappcloud_node_pool.general", "consolidate_after_seconds", "900"),
					resource.TestCheckResourceAttr("vappcloud_node_pool.general", "disruption_budget", "1"),
				),
			},
			// The refresh sees the background version bump; it must not plan a diff.
			{Config: config(1, false), PlanOnly: true},
			{
				Config: config(2, true),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("vappcloud_node_pool.general", plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("vappcloud_node_pool.general", "max_members", "2"),
					resource.TestCheckResourceAttr("vappcloud_node_pool.general", "cordoned", "true"),
					resource.TestCheckResourceAttr("vappcloud_node_pool.general", "labels.tier", "web"),
				),
			},
			{
				ResourceName:            "vappcloud_node_pool.general",
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateIdFunc:       accountScopedImportID("vappcloud_node_pool.general"),
				ImportStateVerifyIgnore: []string{"timeouts"},
			},
		},
	})
}

func TestAccNodePoolValidation(t *testing.T) {
	cases := map[string]struct{ body, err string }{
		"requirements on digitalocean": {`
  template = {
    capacity = "digitalocean"
    size     = "s-2vcpu-4gb-intel"
    image    = { name = "vapp-default" }
  }
  requirement = [{ label = "rack", values = ["a"] }]`, `Requirements not supported`},
		"reserved label": {`
  template = {
    capacity = "digitalocean"
    size     = "s-2vcpu-4gb-intel"
    image    = { name = "vapp-default" }
  }
  labels = { "vapp.io/zone" = "x" }`, `Reserved label key`},
		"custom size without shape": {`
  template = {
    capacity = "self_hosted"
    size     = "custom"
    image    = { name = "vapp-default" }
  }`, `custom_shape mismatch`},
		"min above max": {`
  template = {
    capacity = "self_hosted"
    size     = "vmm.g.medium"
    image    = { name = "vapp-default" }
  }
  min_members = 3
  max_members = 1`, `Invalid member limits`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: providerFactories(),
				Steps: []resource.TestStep{{
					Config: acceptanceProviderBlock("http://127.0.0.1:1") + `
resource "vappcloud_node_pool" "x" {
  account_id = "acc_net"
  name       = "x"
` + tc.body + `
}`,
					PlanOnly:    true,
					ExpectError: regexp.MustCompile(tc.err),
				}},
			})
		})
	}
}
