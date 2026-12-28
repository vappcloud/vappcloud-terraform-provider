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

// monitoringAPI mirrors /v1/telemetry/accounts/{id}: one storage per account
// that changes its state on its own, settings and rules that outlive it, and a
// VMM that the platform watches because the storage runs there.
type monitoringAPI struct {
	mu    sync.Mutex
	seq   int
	reads int
	puts  int
	fail  bool
	// joining is how many looks at the pool pass until its server is ready; -1 for a pool that never has room.
	joining  int
	attempts int
	storage  *client.MonitoringStorage
	settings client.MonitoringSettings
	vmms     []client.MonitoringVMM
	rules    []client.MonitoringAlertRule
}

func newMonitoringServer(t *testing.T) (*httptest.Server, *monitoringAPI) {
	t.Helper()
	monitoringPollInterval = 5 * time.Millisecond
	api := &monitoringAPI{settings: client.MonitoringSettings{MetricsRetentionDays: 90, LogsRetentionDays: 30}}
	reply := func(w http.ResponseWriter, value any) { _ = json.NewEncoder(w).Encode(value) }
	refuse := func(w http.ResponseWriter, status int, code, message string) {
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
		if r.URL.Path == "/v2/node-pools/pool-new" {
			ready := api.joining <= 1
			if api.joining > 0 {
				api.joining--
			}
			reply(w, map[string]any{"id": "pool-new", "limits": map[string]any{"min": 1}, "members": []any{map[string]any{"id": "m",
				"conditions": []any{map[string]any{"type": "LAUNCHED", "status": true}, map[string]any{"type": "READY", "status": ready}}}}})
			return
		}
		route, ok := strings.CutPrefix(r.URL.Path, "/v1/telemetry/accounts/7/")
		if !ok {
			refuse(w, http.StatusForbidden, "PERMISSION_DENIED", "Account access denied")
			return
		}
		absent := client.MonitoringStorage{State: "absent"}
		switch {
		case route == "storage-settings" && r.Method == http.MethodPut:
			_ = json.NewDecoder(r.Body).Decode(&api.settings)
			reply(w, api.settings)
		case route == "storage-settings":
			reply(w, api.settings)
		case route == "alert-rules" && r.Method == http.MethodPut:
			var body client.MonitoringAlertRules
			_ = json.NewDecoder(r.Body).Decode(&body)
			api.puts++
			for i := range body.Rules {
				if body.Rules[i].ID == "" {
					api.seq++
					body.Rules[i].ID = fmt.Sprintf("rule-%d", api.seq)
				}
			}
			api.rules = body.Rules
			reply(w, body)
		case route == "alert-rules":
			reply(w, client.MonitoringAlertRules{Rules: api.rules})
		case route == "vmms":
			api.reads++
			if api.reads%3 == 0 {
				kept := api.vmms[:0]
				for _, vmm := range api.vmms {
					if vmm.State == "enabling" {
						vmm.State = "enabled"
					}
					if vmm.State != "disabling" {
						kept = append(kept, vmm)
					}
				}
				api.vmms = kept
			}
			reply(w, client.MonitoringVMMList{Items: api.vmms})
		case strings.HasPrefix(route, "vmms/"):
			id := strings.TrimPrefix(route, "vmms/")
			for i := range api.vmms {
				if api.vmms[i].VMMID == id {
					if r.Method == http.MethodDelete {
						if api.vmms[i].Required {
							refuse(w, http.StatusBadRequest, "FAILED_PRECONDITION", "This VMM hosts Telemetry Storage")
							return
						}
						api.vmms[i].State = "disabling"
					}
					reply(w, api.vmms[i])
					return
				}
			}
			if r.Method == http.MethodDelete {
				refuse(w, http.StatusNotFound, "NOT_FOUND", "Telemetry is not enabled on this VMM")
				return
			}
			if api.storage == nil {
				refuse(w, http.StatusBadRequest, "FAILED_PRECONDITION", "Enable Telemetry Storage for this account first")
				return
			}
			api.vmms = append(api.vmms, client.MonitoringVMM{VMMID: id, State: "enabling"})
			reply(w, api.vmms[len(api.vmms)-1])
		case route == "destination" && r.Method == http.MethodPost:
			var body struct {
				NodePoolID string `json:"node_pool_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.NodePoolID == "" {
				body.NodePoolID = "pool-auto"
			}
			api.attempts++
			if body.NodePoolID == "pool-new" && api.joining != 0 {
				refuse(w, http.StatusConflict, "ABORTED", "The selected node pool cannot host Telemetry Storage.")
				return
			}
			api.seq++
			api.reads = 0
			api.storage = &client.MonitoringStorage{ID: fmt.Sprintf("td-%d", api.seq), State: "installing", NodePoolID: body.NodePoolID, NodePoolName: "servers"}
			api.vmms = []client.MonitoringVMM{{VMMID: "vmm-host", State: "enabling", Required: true}}
			reply(w, api.storage)
		case api.storage == nil:
			reply(w, absent)
		case r.Method == http.MethodDelete:
			if r.URL.Query().Get("destination_id") != api.storage.ID {
				refuse(w, http.StatusBadRequest, "FAILED_PRECONDITION", "a new one was installed")
				return
			}
			api.reads, api.storage.State = 0, "removing"
			reply(w, api.storage)
		default:
			api.reads++
			if api.reads >= 3 {
				switch {
				case api.storage.State == "removing":
					api.storage, api.vmms = nil, nil
					reply(w, absent)
					return
				case api.fail:
					api.storage.State, api.storage.Reason = "failed", "no image for this server"
				case api.storage.State == "installing":
					api.storage.State = "ready"
				}
			}
			reply(w, api.storage)
		}
	}))
	t.Cleanup(server.Close)
	return server, api
}

func (api *monitoringAPI) set(change func()) func() {
	return func() {
		api.mu.Lock()
		defer api.mu.Unlock()
		change()
	}
}

func (api *monitoringAPI) checkEmpty(*terraform.State) error {
	api.mu.Lock()
	defer api.mu.Unlock()
	if api.storage != nil || len(api.rules) > 0 {
		return fmt.Errorf("storage %v or %d rules remain", api.storage, len(api.rules))
	}
	return nil
}

func monitoringConfig(url, storage, rest string) string {
	return fmt.Sprintf(`
%s

resource "vappcloud_monitoring" "main" {
  account_id = "acc_net"
  %s
}
%s
`, acceptanceProviderBlock(url), storage, rest)
}

func TestAccMonitoring(t *testing.T) {
	server, api := newMonitoringServer(t)
	const (
		name = "vappcloud_monitoring.main"
		vmm  = "vappcloud_monitoring_vmm.app"
		open = "deletion_protection = false"
		vmms = `
resource "vappcloud_monitoring_vmm" "app" {
  account_id = vappcloud_monitoring.main.account_id
  vmm_id     = "vmm-app"
}
resource "vappcloud_monitoring_vmm" "host" {
  account_id = vappcloud_monitoring.main.account_id
  vmm_id     = "vmm-host"
}`
	)
	action := func(address string, want plancheck.ResourceActionType) resource.ConfigPlanChecks {
		return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(address, want)}}
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             api.checkEmpty,
		Steps: []resource.TestStep{
			{Config: monitoringConfig(server.URL, "metrics_retention_days = 366", ""), ExpectError: regexp.MustCompile(`between 1 and 365`)},
			{
				Config: monitoringConfig(server.URL, "logs_retention_days = 14", vmms),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "status", "ready"),
					resource.TestCheckResourceAttr(name, "node_pool_id", "pool-auto"),
					resource.TestCheckResourceAttr(name, "metrics_retention_days", "90"),
					resource.TestCheckResourceAttr(name, "logs_retention_days", "14"),
					resource.TestCheckResourceAttr(name, "logs_disk_limit_gib", "0"),
					resource.TestCheckResourceAttr(vmm, "status", "enabled"),
					resource.TestCheckResourceAttr(vmm, "required", "false"),
					resource.TestCheckResourceAttr("vappcloud_monitoring_vmm.host", "required", "true"),
				),
			},
			{Config: monitoringConfig(server.URL, "logs_retention_days = 14", vmms), PlanOnly: true},
			{ResourceName: name, ImportState: true, ImportStateVerify: true, ImportStateIdFunc: accountScopedImportID(name),
				ImportStateVerifyIgnore: []string{"timeouts"}},
			{ResourceName: vmm, ImportState: true, ImportStateVerify: true, ImportStateIdFunc: accountScopedImportID(vmm),
				ImportStateVerifyIgnore: []string{"timeouts"}},
			// A changed setting is applied in place; one that is not named any more keeps its value.
			{
				Config:           monitoringConfig(server.URL, "metrics_retention_days = 30\n  logs_disk_limit_gib = 10", vmms),
				ConfigPlanChecks: action(name, plancheck.ResourceActionUpdate),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "metrics_retention_days", "30"),
					resource.TestCheckResourceAttr(name, "logs_retention_days", "14"),
				),
			},
			// Monitoring that was switched off elsewhere is switched on again.
			{
				PreConfig: api.set(func() { api.vmms = api.vmms[:1] }),
				Config:    monitoringConfig(server.URL, "metrics_retention_days = 30\n  logs_disk_limit_gib = 10", vmms),
				Check:     resource.TestCheckResourceAttr(vmm, "status", "enabled"),
			},
			{Config: monitoringConfig(server.URL, `node_pool_id = "pool-2"`, vmms), ExpectError: regexp.MustCompile(`Deletion protection is on`)},
			// Removing the resource of the VMM that hosts the storage must not fail.
			{Config: monitoringConfig(server.URL, open, ""), Check: resource.TestCheckResourceAttr(name, "deletion_protection", "false")},
			{
				Config:           monitoringConfig(server.URL, open+"\n"+`  node_pool_id = "pool-2"`, ""),
				ConfigPlanChecks: action(name, plancheck.ResourceActionDestroyBeforeCreate),
				Check:            resource.TestCheckResourceAttr(name, "node_pool_id", "pool-2"),
			},
			{
				PreConfig: api.set(func() { api.storage = nil }),
				Config:    monitoringConfig(server.URL, open, ""),
				Check:     resource.TestCheckResourceAttr(name, "node_pool_id", "pool-auto"),
			},
		},
	})
}

func TestAccMonitoringCreateProblems(t *testing.T) {
	server, api := newMonitoringServer(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             api.checkEmpty,
		Steps: []resource.TestStep{
			{
				PreConfig:   api.set(func() { api.storage = &client.MonitoringStorage{ID: "td-console", State: "ready"} }),
				Config:      monitoringConfig(server.URL, "", ""),
				ExpectError: regexp.MustCompile(`(?s)already has monitoring.*acc_net/td-console`),
			},
			{
				PreConfig:   api.set(func() { api.storage, api.fail = nil, true }),
				Config:      monitoringConfig(server.URL, "", ""),
				ExpectError: regexp.MustCompile(`no image for this server`),
			},
			// The failed storage is in the state and is replaced, although protection is on by default.
			{
				PreConfig: api.set(func() { api.fail = false }),
				Config:    monitoringConfig(server.URL, "deletion_protection = false", ""),
				Check:     resource.TestCheckResourceAttr("vappcloud_monitoring.main", "status", "ready"),
			},
		},
	})
}

func TestAccMonitoringWaitsForItsPool(t *testing.T) {
	server, api := newMonitoringServer(t)
	config := monitoringConfig(server.URL, "deletion_protection = false\n  node_pool_id = \"pool-new\"", "")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             api.checkEmpty,
		Steps: []resource.TestStep{
			// A full pool that is simply too small fails after one more try.
			{PreConfig: api.set(func() { api.joining = -1 }), Config: config, ExpectError: regexp.MustCompile(`cannot host Telemetry`)},
			{
				PreConfig: api.set(func() {
					if api.attempts != 2 {
						t.Errorf("%d attempts for a pool without room, want 2", api.attempts)
					}
					api.joining = 4
				}),
				Config: config,
				Check:  resource.TestCheckResourceAttr("vappcloud_monitoring.main", "status", "ready"),
			},
		},
	})
}

func alertRulesConfig(url, rules string) string {
	return fmt.Sprintf(`
%s

resource "vappcloud_monitoring_alert_rules" "all" {
  account_id = "acc_net"
  rules = {
    %s
  }
}
`, acceptanceProviderBlock(url), rules)
}

func TestAccMonitoringAlertRules(t *testing.T) {
	server, api := newMonitoringServer(t)
	const (
		name = "vappcloud_monitoring_alert_rules.all"
		cpu  = `"High CPU" = { metric = "vapp.container.cpu.utilization", class = "platform", aggregation = "avg", operator = ">", threshold = %s, for_seconds = 300 }`
		app  = `"App restarts" = { metric = "vapp.container.restarts", class = "platform", aggregation = "rate", operator = ">", threshold = 0, severity = "critical", application_id = "appinst_1", enabled = false }`
	)
	ruleID := func(rule string) string {
		for _, item := range api.rules {
			if item.Name == rule {
				return item.ID
			}
		}
		return ""
	}
	var first string
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             api.checkEmpty,
		Steps: []resource.TestStep{
			{Config: alertRulesConfig(server.URL, strings.Replace(fmt.Sprintf(cpu, "1"), `">"`, `"=>"`, 1)), ExpectError: regexp.MustCompile(`value must be one of`)},
			{Config: alertRulesConfig(server.URL, strings.Replace(fmt.Sprintf(cpu, "1"), "High CPU", "High CPU ", 1)), ExpectError: regexp.MustCompile(`not end with a`)},
			{
				PreConfig:   api.set(func() { api.rules = []client.MonitoringAlertRule{{ID: "r", Name: "From the Console"}} }),
				Config:      alertRulesConfig(server.URL, fmt.Sprintf(cpu, "80")),
				ExpectError: regexp.MustCompile(`already has alert rules`),
			},
			{
				PreConfig: api.set(func() { api.rules = nil }),
				Config:    alertRulesConfig(server.URL, fmt.Sprintf(cpu, "80")+"\n"+app),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "rules.%", "2"),
					resource.TestCheckResourceAttr(name, "rules.High CPU.severity", "warning"),
					resource.TestCheckResourceAttr(name, "rules.App restarts.threshold", "0"),
					resource.TestCheckResourceAttr(name, "rules.App restarts.enabled", "false"),
					func(*terraform.State) error { first = ruleID("High CPU"); return nil },
				),
			},
			{Config: alertRulesConfig(server.URL, app+"\n"+fmt.Sprintf(cpu, "80")), PlanOnly: true},
			{ResourceName: name, ImportState: true, ImportStateId: "acc_net", ImportStateVerify: true},
			// A changed rule keeps its ID, and a rule from the Console is taken out again.
			{
				PreConfig: api.set(func() {
					api.rules = append(api.rules, client.MonitoringAlertRule{ID: "x", Name: "From the Console", Metric: "a", Class: "app", Agg: "avg", Op: ">", Severity: "info"})
				}),
				Config: alertRulesConfig(server.URL, fmt.Sprintf(cpu, "92.5")),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "rules.%", "1"),
					resource.TestCheckResourceAttr(name, "rules.High CPU.threshold", "92.5"),
					func(*terraform.State) error {
						if got := ruleID("High CPU"); got != first || len(api.rules) != 1 {
							return fmt.Errorf("rule ID %q, was %q; %d rules", got, first, len(api.rules))
						}
						return nil
					},
				),
			},
			{
				PreConfig: api.set(func() { api.rules = nil }),
				Config:    alertRulesConfig(server.URL, fmt.Sprintf(cpu, "92.5")),
				Check:     resource.TestCheckResourceAttr(name, "rules.%", "1"),
			},
		},
	})
}
