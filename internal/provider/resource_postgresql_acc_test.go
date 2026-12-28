package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// postgresqlAPI mirrors apps/clouds /v1/postgresql: operations live on the
// database, the password is never returned and int64 values arrive quoted.
type postgresqlAPI struct {
	mu         sync.Mutex
	seq        int
	databases  map[string]*client.Postgres
	passwords  []string
	failCreate bool
	hidden     bool
}

func newPostgreSQLServer(t *testing.T) (*httptest.Server, *postgresqlAPI) {
	t.Helper()
	postgresqlPollInterval = 5 * time.Millisecond
	api := &postgresqlAPI{databases: map[string]*client.Postgres{}}
	reply := func(w http.ResponseWriter, value any) { _ = json.NewEncoder(w).Encode(value) }
	fail := func(w http.ResponseWriter, status int, code, message string) {
		w.WriteHeader(status)
		reply(w, map[string]string{"code": code, "message": message})
	}
	begin := func(item *client.Postgres, kind, status string) client.PostgresMutation {
		api.seq++
		operation := client.PostgresOperation{ID: fmt.Sprintf("op-%d", api.seq), Kind: kind, State: "queued"}
		item.Operations = append([]client.PostgresOperation{operation}, item.Operations...)
		item.Status = status
		return client.PostgresMutation{Resource: *item, OperationID: operation.ID}
	}
	advance := func(item *client.Postgres) {
		operation := &item.Operations[0]
		switch {
		case operation.State == "queued":
			operation.State = "running"
		case operation.State != "running":
		case operation.Kind == "delete":
			delete(api.databases, item.ID)
		case operation.Kind == "create" && api.failCreate:
			operation.State, operation.ErrorCode, operation.ErrorMessage = "failed", "POOL_REFUSED", "the pool needs three ready workers"
			item.Status = "failed"
		default:
			operation.State, item.Status = "succeeded", "available"
			item.Connection = &client.PostgresConnection{Host: "pgw-1.svc.4lock.internal", Port: 5432, Database: "postgres", User: "postgres"}
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		defer api.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if !requireSigV4(w, r) || (r.Method != http.MethodGet && !requireIdempotency(w, r)) {
			return
		}
		var body struct {
			AccountID     string            `json:"account_id"`
			Name          string            `json:"name"`
			EngineVersion string            `json:"engine_version"`
			Profile       string            `json:"profile"`
			StorageBytes  client.Version    `json:"storage_bytes"`
			NodePoolID    string            `json:"node_pool_id"`
			Parameters    map[string]string `json:"parameters"`
			ParametersSet bool              `json:"parameters_set"`
			Password      string            `json:"password"`
		}
		account := r.URL.Query().Get("account_id")
		if r.Method == http.MethodPost || r.Method == http.MethodPut {
			_ = json.NewDecoder(r.Body).Decode(&body)
			account = body.AccountID
		}
		if api.hidden {
			fail(w, http.StatusNotFound, "NOT_FOUND", "account not found")
			return
		}
		if account != "acc_net" {
			fail(w, http.StatusForbidden, "PERMISSION_DENIED", "Account access denied")
			return
		}
		if r.URL.Path == "/v1/postgresql" {
			if r.Method == http.MethodGet {
				items := []client.Postgres{}
				for _, item := range api.databases {
					items = append(items, *item)
				}
				reply(w, map[string]any{"items": items})
				return
			}
			if len(body.Password) < 12 || body.NodePoolID == "" || body.StorageBytes%client.Version(10*gibibyte) != 0 {
				fail(w, http.StatusBadRequest, "INVALID_ARGUMENT", "password, node_pool_id or storage_bytes")
				return
			}
			api.seq++
			item := &client.Postgres{ID: fmt.Sprintf("db-%d", api.seq), AccountID: "7", Name: body.Name, EngineVersion: body.EngineVersion,
				Profile: body.Profile, StorageBytes: body.StorageBytes, NodePoolID: body.NodePoolID, MemberCount: 3,
				Parameters: body.Parameters, CreatedAt: "2026-12-28T10:00:00.000Z"}
			api.databases[item.ID] = item
			api.passwords = append(api.passwords, body.Password)
			reply(w, begin(item, "create", "provisioning"))
			return
		}
		parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/v1/postgresql/"), "/", 2)
		item, ok := api.databases[parts[0]]
		if !ok {
			fail(w, http.StatusNotFound, "NOT_FOUND", "database not found")
			return
		}
		action := r.Method
		if len(parts) == 2 {
			action += " " + parts[1]
		}
		switch action {
		case "GET":
			advance(item)
			if _, ok := api.databases[item.ID]; !ok {
				fail(w, http.StatusNotFound, "NOT_FOUND", "database not found")
				return
			}
			reply(w, item)
		case "PUT configuration":
			if !body.ParametersSet || fmt.Sprint(body.Parameters) == fmt.Sprint(item.Parameters) {
				reply(w, client.PostgresMutation{Resource: *item})
				return
			}
			item.Parameters = body.Parameters
			reply(w, begin(item, "modify", "modifying"))
		case "POST credentials/rotate":
			api.passwords = append(api.passwords, body.Password)
			reply(w, begin(item, "rotate", "modifying"))
		case "DELETE":
			reply(w, begin(item, "delete", "deleting"))
		default:
			fail(w, http.StatusNotFound, "NOT_FOUND", action)
		}
	}))
	t.Cleanup(server.Close)
	return server, api
}

func (api *postgresqlAPI) checkEmpty(_ *terraform.State) error {
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.databases) != 0 {
		return fmt.Errorf("%d databases remain", len(api.databases))
	}
	return nil
}

func (api *postgresqlAPI) lastPassword(want string, count int) resource.TestCheckFunc {
	return func(*terraform.State) error {
		api.mu.Lock()
		defer api.mu.Unlock()
		if len(api.passwords) != count || api.passwords[count-1] != want {
			return fmt.Errorf("the platform received %d passwords, the last one is not the expected one", len(api.passwords))
		}
		return nil
	}
}

func postgresqlConfig(url, name string, storage int, password, extra string) string {
	return fmt.Sprintf(`
%s

resource "vappcloud_postgresql" "main" {
  account_id   = "acc_net"
  name         = %q
  profile      = "vapp.g.small"
  storage_gib  = %d
  node_pool_id = "3f0c2a52-1111-4222-8333-444455556666"
  password_wo  = %q
  %s
}
`, acceptanceProviderBlock(url), name, storage, password, extra)
}

func TestAccPostgreSQL(t *testing.T) {
	server, api := newPostgreSQLServer(t)
	const (
		name   = "vappcloud_postgresql.main"
		first  = "first-password-1"
		second = "second-password-2"
		open   = "\n  deletion_protection = false"
	)
	action := func(want plancheck.ResourceActionType) resource.ConfigPlanChecks {
		return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(name, want)}}
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             api.checkEmpty,
		Steps: []resource.TestStep{
			{Config: postgresqlConfig(server.URL, "orders", 25, first, ""), ExpectError: regexp.MustCompile(`multiple of 10`)},
			{Config: postgresqlConfig(server.URL, "orders", 20, "short", ""), ExpectError: regexp.MustCompile(`password_wo`)},
			{
				Config: postgresqlConfig(server.URL, "orders", 20, first, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "status", "available"),
					resource.TestCheckResourceAttr(name, "member_count", "3"),
					resource.TestCheckResourceAttr(name, "engine_version", "17"),
					resource.TestCheckResourceAttr(name, "storage_gib", "20"),
					resource.TestCheckResourceAttr(name, "host", "pgw-1.svc.4lock.internal"),
					resource.TestCheckResourceAttr(name, "port", "5432"),
					resource.TestCheckResourceAttr(name, "username", "postgres"),
					resource.TestCheckNoResourceAttr(name, "password_wo"),
					api.lastPassword(first, 1),
				),
			},
			{Config: postgresqlConfig(server.URL, "orders", 20, first, ""), PlanOnly: true},
			// A new password without a new version is not sent.
			{Config: postgresqlConfig(server.URL, "orders", 20, second, ""), PlanOnly: true},
			{
				Config:           postgresqlConfig(server.URL, "orders", 20, first, `parameters = { max_connections = "200" }`),
				ConfigPlanChecks: action(plancheck.ResourceActionUpdate),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "parameters.max_connections", "200"), api.lastPassword(first, 1)),
			},
			{
				ResourceName: name, ImportState: true, ImportStateVerify: true,
				ImportStateIdFunc:       accountScopedImportID(name),
				ImportStateVerifyIgnore: []string{"timeouts"},
			},
			{
				// Parameters removed and a new password, in one apply.
				Config: postgresqlConfig(server.URL, "orders", 20, second, "password_wo_version = 1"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(name, "parameters.max_connections"), api.lastPassword(second, 2)),
			},
			{Config: postgresqlConfig(server.URL, "orders", 20, second, "password_wo_version = 1"), PlanOnly: true},
			{Config: postgresqlConfig(server.URL, "orders", 30, second, "password_wo_version = 1"),
				ExpectError: regexp.MustCompile(`Deletion protection is on`)},
			{Config: postgresqlConfig(server.URL, "orders", 20, second, "password_wo_version = 1"), Destroy: true,
				ExpectError: regexp.MustCompile(`Deletion protection is on`)},
			{Config: postgresqlConfig(server.URL, "orders", 20, second, "password_wo_version = 1"+open)},
			{
				Config:           postgresqlConfig(server.URL, "orders", 30, second, "password_wo_version = 1"+open),
				ConfigPlanChecks: action(plancheck.ResourceActionDestroyBeforeCreate),
				Check:            resource.TestCheckResourceAttr(name, "storage_gib", "30"),
			},
			{
				// Deleted outside Terraform: created again.
				PreConfig: func() {
					api.mu.Lock()
					defer api.mu.Unlock()
					api.databases = map[string]*client.Postgres{}
				},
				Config: postgresqlConfig(server.URL, "orders", 30, second, "password_wo_version = 1"+open),
				Check:  resource.TestCheckResourceAttr(name, "status", "available"),
			},
			{
				// Credentials that lost access get 404 for everything: the database must stay in the state.
				PreConfig:   func() { api.mu.Lock(); defer api.mu.Unlock(); api.hidden = true },
				Config:      postgresqlConfig(server.URL, "orders", 30, second, "password_wo_version = 1"+open),
				ExpectError: regexp.MustCompile(`Unable to read`),
			},
			{
				PreConfig: func() { api.mu.Lock(); defer api.mu.Unlock(); api.hidden = false },
				Config:    postgresqlConfig(server.URL, "orders", 30, second, "password_wo_version = 1"+open), PlanOnly: true,
			},
		},
	})
}

// A create that failed holds no data: it is reported and can be removed although protection is on.
func TestAccPostgreSQLFailedCreate(t *testing.T) {
	server, api := newPostgreSQLServer(t)
	api.failCreate = true
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             api.checkEmpty,
		Steps: []resource.TestStep{{
			Config:      postgresqlConfig(server.URL, "orders", 20, "first-password-1", ""),
			ExpectError: regexp.MustCompile(`(?s)POOL_REFUSED.*three ready\s+workers`),
		}},
	})
}
