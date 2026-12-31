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
)

// kmsAPI mirrors apps/clouds /v1/kms: one KMS per account, created and deleted in the background. `polls` is how many
// reads a create or delete takes.
type kmsAPI struct {
	mu        sync.Mutex
	seq       int
	polls     int
	fail      string // the reason the next creates end with
	kms       map[string]any
	left      int
	keys      map[string]map[string]any
	creates   []map[string]any
	deletes   int
	destroyed int // deletions that took keys along
}

func (a *kmsAPI) with(work func()) func() {
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		work()
	}
}

func (a *kmsAPI) start(body map[string]any) {
	a.seq++
	a.left = a.polls
	copies := []any{}
	for i, vmm := range body["vmm_ids"].([]any) {
		copies = append(copies, map[string]any{"number": i + 1, "status": "creating", "vmmId": vmm, "deviceId": 10 + i})
	}
	a.kms = map[string]any{"id": fmt.Sprintf("00000000-0000-4000-8000-%012d", a.seq), "accountId": "7", "status": "creating", "statusReason": "Waiting to start.",
		"engineVersion": "2.7.4", "copies": copies, "caCertificate": "-----BEGIN CERTIFICATE-----\n", "createdAt": "2026-12-28T10:00:00.000Z"}
}

func (a *kmsAPI) advance() {
	if a.kms == nil || a.kms["status"] != "creating" && a.kms["status"] != "deleting" {
		return
	}
	if a.left--; a.left > 0 {
		return
	}
	switch {
	case a.kms["status"] == "deleting":
		a.kms, a.keys = nil, nil
	case a.fail != "":
		a.kms["status"], a.kms["statusReason"] = "failed", a.fail
	default:
		a.kms["status"], a.kms["statusReason"], a.keys = "ready", "", map[string]map[string]any{}
		for i, one := range a.kms["copies"].([]any) {
			one.(map[string]any)["url"] = fmt.Sprintf("https://10.44.%d.%d:8200", a.seq, i+1)
		}
	}
}

// Like the edge, leave out a number that is zero and a text that is empty.
func (a *kmsAPI) save(name string, body map[string]any) map[string]any {
	key := a.keys[name]
	if key == nil {
		key = map[string]any{"name": name, "state": "active", "version": 1, "createdAt": "2026-12-28T10:00:00.000Z"}
	}
	delete(key, "renewDays")
	delete(key, "description")
	if days := body["renew_days"].(float64); days > 0 {
		key["renewDays"] = days
	}
	if text := fmt.Sprint(body["description"]); text != "" {
		key["description"] = text
	}
	a.keys[name] = key
	return key
}

func newKMSServer(t *testing.T) (*httptest.Server, *kmsAPI) {
	t.Helper()
	previous := kmsPollInterval
	kmsPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { kmsPollInterval = previous })
	api := &kmsAPI{polls: 3}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		defer api.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		answer := func(status int, value any) {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(value)
		}
		// The edge answers with the gRPC code as a number; a refusal because of the current state is HTTP 400, not 409.
		notFound := func(message string) { answer(http.StatusNotFound, map[string]any{"code": 5, "message": message}) }
		refused := func(message string) { answer(http.StatusBadRequest, map[string]any{"code": 9, "message": message}) }
		if !requireSigV4(w, r) || r.Method != http.MethodGet && !requireIdempotency(w, r) {
			return
		}
		body := map[string]any{}
		account := r.URL.Query().Get("account_id")
		if r.Method == http.MethodPost || r.Method == http.MethodPut {
			_ = json.NewDecoder(r.Body).Decode(&body)
			account = fmt.Sprint(body["account_id"])
		}
		if account != "acc_net" {
			notFound("account not found")
			return
		}
		name, isKey := strings.CutPrefix(r.URL.Path, "/v1/kms/keys")
		name = strings.TrimPrefix(name, "/")
		if !isKey {
			switch r.Method {
			case http.MethodGet:
				api.advance()
			case http.MethodPost:
				if api.kms != nil {
					refused("this account already has a KMS")
					return
				}
				api.creates = append(api.creates, body)
				api.start(body)
			case http.MethodDelete:
				if api.kms == nil {
					notFound("this account has no KMS")
					return
				}
				if len(api.keys) > 0 {
					if r.URL.Query().Get("destroy_keys") != "true" {
						refused("the KMS still has 1 key")
						return
					}
					api.destroyed++
				}
				api.deletes++
				api.kms["status"], api.left = "deleting", api.polls
			}
			if api.kms == nil {
				answer(http.StatusOK, map[string]any{})
				return
			}
			answer(http.StatusOK, map[string]any{"kms": api.kms})
			return
		}
		if api.kms == nil {
			notFound("this account has no KMS")
			return
		}
		switch key := api.keys[name]; {
		case r.Method == http.MethodGet:
			items := []map[string]any{}
			for _, item := range api.keys {
				items = append(items, item)
			}
			answer(http.StatusOK, map[string]any{"items": items})
		case r.Method == http.MethodPost:
			if api.keys[fmt.Sprint(body["name"])] != nil {
				refused("name: a key with this name already exists")
				return
			}
			answer(http.StatusOK, api.save(fmt.Sprint(body["name"]), body))
		case key == nil:
			notFound("key not found")
		case r.Method == http.MethodPut:
			answer(http.StatusOK, api.save(name, body))
		case r.Method == http.MethodDelete:
			key["state"], key["deleteAt"] = "deleting", "2027-01-27T10:00:00.000Z"
			answer(http.StatusOK, key)
		}
	}))
	t.Cleanup(server.Close)
	return server, api
}

func kmsConfig(url, vmms, extra string) string {
	return fmt.Sprintf(`
%s

resource "vappcloud_kms" "main" {
  account_id = "acc_net"
  vmm_ids    = [%s]
  %s
}
`, acceptanceProviderBlock(url), vmms, extra)
}

func kmsKeyConfig(name, extra string) string {
	return fmt.Sprintf(`
resource "vappcloud_kms_key" "orders" {
  account_id = vappcloud_kms.main.account_id
  name       = %q
  %s
}`, name, extra)
}

const (
	oneVMM    = `"vmm-a"`
	threeVMMs = `"vmm-c", "vmm-a", "vmm-b"`
)

func TestAccKMS(t *testing.T) {
	server, api := newKMSServer(t)
	const name, key = "vappcloud_kms.main", "vappcloud_kms_key.orders"
	action := func(address string, want plancheck.ResourceActionType) resource.ConfigPlanChecks {
		return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(address, want)}}
	}
	protected := regexp.MustCompile("Deletion protection is on")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy: func(_ *terraform.State) error {
			// Keys that wait for their deletion go with the KMS, so the destroy does not stop at them.
			if api.kms != nil || api.destroyed != 1 {
				return fmt.Errorf("the KMS remains, or was not told to take its keys along: %v, %d", api.kms, api.destroyed)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: kmsConfig(server.URL, threeVMMs, "") + kmsKeyConfig("orders", `description = "Orders"`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "status", "ready"),
					resource.TestCheckResourceAttr(name, "urls.#", "3"),
					resource.TestCheckResourceAttr(name, "urls.0", "https://10.44.1.1:8200"),
					resource.TestCheckResourceAttrSet(name, "ca_certificate"),
					resource.TestCheckResourceAttr(name, "deletion_protection", "true"),
					resource.TestCheckResourceAttr(key, "state", "active"),
					resource.TestCheckResourceAttr(key, "renew_days", "365"),
				),
			},
			// The order of the VMMs means nothing.
			{Config: kmsConfig(server.URL, `"vmm-a", "vmm-b", "vmm-c"`, "") + kmsKeyConfig("orders", `description = "Orders"`), PlanOnly: true},
			{
				Config:           kmsConfig(server.URL, threeVMMs, "") + kmsKeyConfig("orders", "renew_days = 0"),
				ConfigPlanChecks: action(key, plancheck.ResourceActionUpdate),
				Check:            resource.ComposeAggregateTestCheckFunc(resource.TestCheckResourceAttr(key, "renew_days", "0"), resource.TestCheckResourceAttr(key, "description", "")),
			},
			// Renewed and blocked in the Console: that is not for Terraform to undo.
			{
				PreConfig: api.with(func() { api.keys["orders"]["state"], api.keys["orders"]["version"] = "blocked", 2 }),
				Config:    kmsConfig(server.URL, threeVMMs, "") + kmsKeyConfig("orders", "renew_days = 0"), PlanOnly: true,
			},
			{ResourceName: name, ImportState: true, ImportStateId: "acc_net", ImportStateVerify: true},
			{ResourceName: name, ImportState: true, ImportStateIdFunc: accountScopedImportID(name), ImportStateVerify: true},
			// The plan above did not store the block, so the state still has the old values.
			{ResourceName: key, ImportState: true, ImportStateId: "acc_net/orders", ImportStateVerify: true, ImportStateVerifyIgnore: []string{"state", "version"}},
			// Neither is replaced nor destroyed while protected; the plan already says so.
			{Config: kmsConfig(server.URL, oneVMM, "") + kmsKeyConfig("orders", "renew_days = 0"), ExpectError: protected},
			{Config: kmsConfig(server.URL, threeVMMs, "") + kmsKeyConfig("other", "renew_days = 0"), ExpectError: protected},
			{Config: kmsConfig(server.URL, threeVMMs, ""), ExpectError: protected},
			// Deleted in the Console: the name is taken for 30 days, and the message says what to do.
			{
				PreConfig: api.with(func() { api.keys["orders"]["state"], api.keys["orders"]["deleteAt"] = "deleting", "2027-01-27" }),
				Config:    kmsConfig(server.URL, threeVMMs, "") + kmsKeyConfig("orders", "renew_days = 0"), ExpectError: regexp.MustCompile(`(?s)waits\s+for\s+its\s+deletion.*terraform\s+import`),
			},
			{
				PreConfig: api.with(func() { api.keys["orders"]["state"] = "active" }),
				Config: kmsConfig(server.URL, threeVMMs, unprotected) + kmsKeyConfig("orders", "renew_days = 0\n"+unprotected) +
					"\nimport {\n  to = vappcloud_kms_key.orders\n  id = \"acc_net/orders\"\n}",
				Check: func(_ *terraform.State) error {
					if api.deletes != 0 || len(api.creates) != 1 || fmt.Sprint(api.creates[0]["vmm_ids"]) != "[vmm-a vmm-b vmm-c]" {
						return fmt.Errorf("the KMS was touched: %v, %d deletes", api.creates, api.deletes)
					}
					return nil
				},
			},
		},
	})
}

// One copy that fails later makes the whole KMS "failed", but the others still hold the keys.
func TestAccKMSProtectsAPartlyFailedKMS(t *testing.T) {
	server, api := newKMSServer(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{
			{Config: kmsConfig(server.URL, threeVMMs, "")},
			{
				PreConfig: api.with(func() { api.kms["status"] = "failed" }),
				Config:    acceptanceProviderBlock(server.URL), ExpectError: regexp.MustCompile("Deletion protection is on"),
			},
			{Config: kmsConfig(server.URL, threeVMMs, unprotected)},
		},
	})
}

// A create that fails stays in state as tainted, so the next apply replaces it. It never held a key.
func TestAccKMSFailedCreate(t *testing.T) {
	server, api := newKMSServer(t)
	api.fail = "the device has no room"
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{
			{Config: kmsConfig(server.URL, oneVMM, ""), ExpectError: regexp.MustCompile(`the\s+device\s+has\s+no\s+room`)},
			{
				PreConfig: api.with(func() { api.fail = "" }), Config: kmsConfig(server.URL, oneVMM, ""),
				Check: resource.TestCheckResourceAttr("vappcloud_kms.main", "status", "ready"),
			},
			// Someone else deleted it and created another one: that one is not adopted.
			{
				PreConfig: api.with(func() { api.kms["id"] = "00000000-0000-4000-8000-00000000ffff" }),
				Config:    kmsConfig(server.URL, oneVMM, ""), ExpectError: regexp.MustCompile(`(?s)already has a KMS.*terraform\s+import`),
			},
			{PreConfig: api.with(func() { api.kms = nil }), Config: kmsConfig(server.URL, oneVMM, unprotected)},
		},
	})
}

func TestAccKMSCreateTimeout(t *testing.T) {
	server, api := newKMSServer(t)
	api.polls = 1 << 30
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{
			{Config: kmsConfig(server.URL, oneVMM, `timeouts = { create = "50ms" }`), ExpectError: regexp.MustCompile(`(?s)not\s+finished\s+after\s+50ms.*Waiting\s+to\s+start`)},
			// The platform finished it later. It may hold keys now, so replacing the tainted KMS is refused.
			{PreConfig: api.with(func() { api.left, api.polls = 1, 1 }), Config: kmsConfig(server.URL, oneVMM, ""), ExpectError: regexp.MustCompile(`terraform\s+untaint`)},
			{PreConfig: api.with(func() { api.kms = nil }), Config: acceptanceProviderBlock(server.URL)},
		},
	})
}

func TestAccKMSValidation(t *testing.T) {
	kms := func(vmms string) string { return kmsConfig("http://127.0.0.1:1", vmms, "") }
	for name, tc := range map[string]struct{ config, err string }{
		"two machines":     {kms(`"a", "b"`), `(?s)vmm_ids.*(at least 1|at least 3|between|Any)`},
		"no machine":       {kms(``), `(?s)vmm_ids`},
		"capital letters":  {kms(oneVMM) + kmsKeyConfig("Orders", ""), `lowercase letters`},
		"renewed too soon": {kms(oneVMM) + kmsKeyConfig("orders", "renew_days = 29"), `(?s)renew_days`},
	} {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: providerFactories(),
				Steps:                    []resource.TestStep{{Config: tc.config, PlanOnly: true, ExpectError: regexp.MustCompile(tc.err)}},
			})
		})
	}
}
