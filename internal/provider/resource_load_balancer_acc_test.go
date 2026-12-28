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

// loadBalancerAPI mirrors apps/clouds /v1/load-balancers: a create is only a
// draft, an apply needs the token of the last preview, one operation at a time.
type loadBalancerAPI struct {
	mu         sync.Mutex
	seq        int
	items      map[string]*client.LoadBalancer
	reads      int
	applies    int
	busy       int
	ackNeeded  bool
	failApply  bool
	forbidden  bool
	lastConfig client.LoadBalancerConfig
}

func newLoadBalancerServer(t *testing.T) (*httptest.Server, *loadBalancerAPI) {
	t.Helper()
	loadBalancerPollInterval = 5 * time.Millisecond
	api := &loadBalancerAPI{items: map[string]*client.LoadBalancer{}}
	reply := func(w http.ResponseWriter, value any) { _ = json.NewEncoder(w).Encode(value) }
	fail := func(w http.ResponseWriter, status int, code, message string) {
		w.WriteHeader(status)
		reply(w, map[string]string{"code": code, "message": message})
	}
	begin := func(item *client.LoadBalancer, kind string) client.LoadBalancerMutation {
		api.seq++
		api.reads = 0
		operation := client.LoadBalancerOperation{ID: fmt.Sprintf("op-%d", api.seq), Kind: kind, State: "queued"}
		item.Operations = append([]client.LoadBalancerOperation{operation}, item.Operations...)
		return client.LoadBalancerMutation{Resource: *item, OperationID: operation.ID}
	}
	advance := func(item *client.LoadBalancer) {
		if len(item.Operations) == 0 || item.Operations[0].State != "queued" {
			return
		}
		if api.reads++; api.reads < 3 {
			return
		}
		operation := &item.Operations[0]
		switch {
		case operation.Kind == "delete":
			delete(api.items, item.ID)
		case api.failApply:
			api.failApply = false
			operation.State, operation.ErrorCode, operation.ErrorMessage = "failed", "ENVOY_CONFIG_REJECTED", "bad route"
		default:
			operation.State, item.Status = "succeeded", "active"
			item.ActiveConfig = item.DraftConfig
			item.ActiveRevision = item.DesiredRevision
			item.Gateways = []client.LoadBalancerGateway{{ServiceVIP: "10.96.0.9"}}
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
			AccountID     string                       `json:"account_id"`
			Name          string                       `json:"name"`
			Placement     client.LoadBalancerPlacement `json:"placement"`
			Config        client.LoadBalancerConfig    `json:"config"`
			Token         string                       `json:"capacity_preview_token"`
			Ack           bool                         `json:"acknowledge_capacity_impact"`
			Active        client.Version               `json:"expected_active_revision"`
			ExpectedDraft client.Version               `json:"expected_draft_revision"`
		}
		if r.Method == http.MethodPost || r.Method == http.MethodPut {
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				fail(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
				return
			}
		}
		account := r.URL.Query().Get("account_id")
		if body.AccountID != "" {
			account = body.AccountID
		}
		if account != "acc_net" || api.forbidden {
			fail(w, http.StatusNotFound, "NOT_FOUND", "account not found")
			return
		}
		if r.URL.Path == "/v1/load-balancers" {
			if r.Method == http.MethodGet {
				reply(w, map[string]any{"items": []any{}})
				return
			}
			api.seq++
			config := body.Config
			api.lastConfig = config
			item := &client.LoadBalancer{ID: fmt.Sprintf("lb-%d", api.seq), Name: body.Name, Status: "draft", Placement: body.Placement,
				DraftConfig: &config, DraftRevision: 1, DesiredRevision: 1, CreatedAt: "2026-12-26T10:00:00.000Z"}
			api.items[item.ID] = item
			reply(w, client.LoadBalancerMutation{Resource: *item, OperationID: "op-create"})
			return
		}
		id, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/load-balancers/"), "/")
		item, ok := api.items[id]
		if !ok {
			fail(w, http.StatusNotFound, "NOT_FOUND", "load balancer not found")
			return
		}
		token := fmt.Sprintf("token-%d-%d", item.DraftRevision, api.applies)
		if r.Method != http.MethodGet && api.busy > 0 {
			api.busy--
			fail(w, http.StatusConflict, "ABORTED", "a load balancer operation is already in progress")
			return
		}
		switch r.Method + " " + action {
		case "GET ":
			advance(item)
			if _, ok := api.items[id]; !ok {
				fail(w, http.StatusNotFound, "NOT_FOUND", "load balancer not found")
				return
			}
			reply(w, item)
		case "GET apply-preview":
			reply(w, client.LoadBalancerPreview{PreviewToken: token, CanApply: true, AcknowledgementRequired: api.ackNeeded,
				Warnings: []string{"default: Optional applications may be displaced by the Required gateway"}})
		case "PUT draft":
			if body.Active != item.ActiveRevision || body.ExpectedDraft != item.DraftRevision {
				fail(w, http.StatusConflict, "ABORTED", "active revision changed")
				return
			}
			config := body.Config
			api.lastConfig = config
			item.DraftConfig = &config
			item.DraftRevision++
			item.DesiredRevision = item.ActiveRevision + 1
			reply(w, item)
		case "POST apply":
			if body.Token != token || (api.ackNeeded && !body.Ack) || body.Active != item.ActiveRevision {
				fail(w, http.StatusConflict, "FAILED_PRECONDITION", "acknowledge the Optional application and target impact before Apply")
				return
			}
			api.applies++
			reply(w, begin(item, "apply"))
		case "DELETE ":
			reply(w, begin(item, "delete"))
		default:
			fail(w, http.StatusNotFound, "NOT_FOUND", r.Method+" "+r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	return server, api
}

func (api *loadBalancerAPI) set(change func()) func() {
	return func() {
		api.mu.Lock()
		defer api.mu.Unlock()
		change()
	}
}

func (api *loadBalancerAPI) checkEmpty(_ *terraform.State) error {
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.items) != 0 {
		return fmt.Errorf("%d load balancers remain", len(api.items))
	}
	return nil
}

func loadBalancerConfig(url, rules, extra string) string {
	return acceptanceProviderBlock(url) + fmt.Sprintf(`
resource "vappcloud_load_balancer" "web" {
  account_id = "acc_net"
  name       = "web"
  domain     = "web.4lock.internal"
  devices    = { ids = ["dev_one"] }
  listeners = {
    http = {
      port  = 8080
      rules = [%s]
    }
  }
  target_groups = {
    web = { application_numeric_id = 41, port = 80 }
    api = {
      application_numeric_id = 42
      port                   = 8000
      health_check           = { path = "/healthz" }
      traffic_split          = { local = { weight = 100, priority = 1 } }
    }
  }
  %s
}
`, rules, extra)
}

func TestAccLoadBalancer(t *testing.T) {
	server, api := newLoadBalancerServer(t)
	const name = "vappcloud_load_balancer.web"
	simple, routed := `{ target_group = "web" }`, `{ target_group = "api", path_prefix = "/api", timeout_seconds = 60 }, { target_group = "web", websocket = true }`
	action := func(want plancheck.ResourceActionType) resource.ConfigPlanChecks {
		return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(name, want)}}
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             api.checkEmpty,
		Steps: []resource.TestStep{
			{
				Config: loadBalancerConfig(server.URL, simple, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "status", "active"),
					resource.TestCheckResourceAttr(name, "gateway_addresses.0", "10.96.0.9"),
					resource.TestCheckResourceAttr(name, "listeners.http.rules.0.path_prefix", "/"),
					resource.TestCheckNoResourceAttr(name, "target_groups.web.health_check.path"),
					resource.TestCheckResourceAttr(name, "target_groups.api.health_check.interval_seconds", "10"),
				),
			},
			{Config: loadBalancerConfig(server.URL, simple, ""), PlanOnly: true},
			{
				// The platform's own apply is running: wait, then change.
				PreConfig:        api.set(func() { api.busy = 2 }),
				Config:           loadBalancerConfig(server.URL, routed, ""),
				ConfigPlanChecks: action(plancheck.ResourceActionUpdate),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "listeners.http.rules.0.target_group", "api"),
					func(_ *terraform.State) error {
						if api.lastConfig.Rules[0].Priority != 1 || api.lastConfig.Rules[1].Priority != 2 {
							return fmt.Errorf("rules lost their order: %+v", api.lastConfig.Rules)
						}
						return nil
					}),
			},
			{
				ResourceName: name, ImportState: true, ImportStateVerify: true,
				ImportStateIdFunc: accountScopedImportID(name), ImportStateVerifyIgnore: []string{"timeouts"},
			},
			{
				PreConfig:   api.set(func() { api.failApply = true }),
				Config:      loadBalancerConfig(server.URL, simple, ""),
				ExpectError: regexp.MustCompile(`(?s)previous settings keep\s+serving.*ENVOY_CONFIG_REJECTED`),
			},
			{
				// The failed change is planned again.
				PreConfig:   api.set(func() { api.ackNeeded = true }),
				Config:      loadBalancerConfig(server.URL, simple, ""),
				ExpectError: regexp.MustCompile(`allow_app_disruption`),
			},
			{Config: loadBalancerConfig(server.URL, simple, "allow_app_disruption = true"), ConfigPlanChecks: action(plancheck.ResourceActionUpdate)},
			{
				PreConfig:   api.set(func() { api.forbidden = true }),
				Config:      loadBalancerConfig(server.URL, simple, "allow_app_disruption = true"),
				ExpectError: regexp.MustCompile(`Unable to read the load balancer`),
			},
			{
				PreConfig:        api.set(func() { api.forbidden = false; clear(api.items) }),
				Config:           loadBalancerConfig(server.URL, simple, "allow_app_disruption = true"),
				ConfigPlanChecks: action(plancheck.ResourceActionCreate),
			},
		},
	})
}

func TestAccLoadBalancerValidation(t *testing.T) {
	good := loadBalancerConfig("http://127.0.0.1:1", `{ target_group = "web" }`, "")
	for name, tc := range map[string]struct{ old, new, err string }{
		"unknown group":   {`target_group = "web"`, `target_group = "shop"`, `Unknown target group`},
		"split total":     {`weight = 100`, `weight = 90`, `Weights must total 100`},
		"private domain":  {`web.4lock.internal`, `web.example.com`, `Private host name required`},
		"two placements":  {`devices    = {`, "node_pool = { id = \"p\" }\n  devices    = {", `Invalid Attribute Combination`},
		"public port":     {`devices    = { ids = ["dev_one"] }`, "node_pool = { id = \"p\" }\n  cloudflare_zone_id = \"z\"", `Port 443 required`},
		"public zone":     {`devices    = { ids = ["dev_one"] }`, `node_pool = { id = "p" }`, `Required for a public load balancer`},
		"websocket limit": {`{ target_group = "web" }`, `{ target_group = "web", websocket = true, timeout_seconds = 5 }`, `Not allowed with websocket`},
	} {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: providerFactories(), Steps: []resource.TestStep{{
				Config: strings.Replace(good, tc.old, tc.new, 1), PlanOnly: true, ExpectError: regexp.MustCompile(tc.err)}}})
		})
	}
}
