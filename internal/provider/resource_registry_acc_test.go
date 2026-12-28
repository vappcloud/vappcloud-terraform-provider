package provider

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// registryAPI mirrors apps/clouds /v1/registry: one registry per account,
// created and deleted in the background, with a repository per format from the
// start. `polls` is how many reads a create or delete takes.
type registryAPI struct {
	mu           sync.Mutex
	seq          int
	polls        int
	fail         string // the reason the next creates end with
	registry     map[string]any
	left         int
	repositories map[string]map[string]any
	creates      []map[string]any
	deletes      int
	keys         []map[string]any // as stored, with the secret that no answer has
	ownSecrets   bool             // an older platform, which ignores the secret of the caller
}

func (a *registryAPI) start(body map[string]any) {
	a.seq++
	a.left = a.polls
	a.registry = map[string]any{
		"id": fmt.Sprintf("00000000-0000-4000-8000-%012d", a.seq), "accountId": "7", "status": "creating", "statusReason": "Waiting to start.",
		"engineVersion": "1.13.4", "storageBytes": fmt.Sprintf("%.0f", body["storage_bytes"]), "deviceId": 10, "vmmId": body["vmm_id"],
		"createdAt": "2026-12-26T10:00:00.000Z", "updatedAt": "2026-12-26T10:00:00.000Z",
	}
}

func (a *registryAPI) advance() {
	if a.registry == nil || a.registry["status"] != "creating" && a.registry["status"] != "deleting" {
		return
	}
	if a.left--; a.left > 0 {
		return
	}
	switch {
	case a.registry["status"] == "deleting":
		a.registry, a.repositories = nil, nil
	case a.fail != "":
		a.registry["status"], a.registry["statusReason"] = "failed", a.fail
	default:
		a.registry["status"], a.registry["statusReason"] = "ready", ""
		a.registry["url"] = fmt.Sprintf("http://10.44.9.%d:8080", a.seq)
		a.repositories = map[string]map[string]any{}
		for _, format := range []string{"npm", "nuget", "cargo"} {
			a.save(map[string]any{"name": format + "-private", "format": format})
		}
	}
}

func (a *registryAPI) save(body map[string]any) map[string]any {
	name, format := fmt.Sprint(body["name"]), fmt.Sprint(body["format"])
	repo := map[string]any{"name": name, "format": format, "url": fmt.Sprintf("%s/%s/%s/", a.registry["url"], format, name), "storedBytes": "0"}
	// Like the edge, leave out a number that is zero.
	if keep, ok := body["keep_versions"].(float64); ok && keep > 0 {
		repo["keepVersions"] = keep
	}
	a.repositories[name] = repo
	return repo
}

func (a *registryAPI) serveKey(method, id string, body map[string]any, answer func(int, any), notFound, refused func(string)) {
	shown := func(key map[string]any) map[string]any {
		out := maps.Clone(key)
		delete(out, "secret")
		return out
	}
	switch method {
	case http.MethodGet:
		items := []map[string]any{}
		for _, key := range a.keys {
			items = append(items, shown(key))
		}
		answer(http.StatusOK, map[string]any{"items": items})
	case http.MethodPost:
		secret := fmt.Sprint(body["secret"])
		for _, key := range a.keys {
			if fmt.Sprint(key["secret"])[:8] == secret[:8] {
				refused("secret: another key starts with the same 8 characters; use a new value")
				return
			}
		}
		a.seq++
		created := time.Now().UTC()
		key := map[string]any{"id": fmt.Sprintf("key-%d", a.seq), "name": body["name"], "access": body["access"], "secret": secret,
			"createdAt": created.Format(time.RFC3339Nano), "expiresAt": created.AddDate(0, 0, int(body["days"].(float64))).Add(-time.Second).Format(time.RFC3339Nano)}
		a.keys = append(a.keys, key)
		out := map[string]any{"key": shown(key)}
		if a.ownSecrets {
			out["secret"] = "made by the platform"
		}
		answer(http.StatusOK, out)
	case http.MethodDelete:
		for i, key := range a.keys {
			if "/"+fmt.Sprint(key["id"]) == id {
				a.keys = slices.Delete(a.keys, i, i+1)
				answer(http.StatusOK, map[string]any{})
				return
			}
		}
		notFound("access key not found")
	}
}

func newRegistryServer(t *testing.T) (*httptest.Server, *registryAPI) {
	t.Helper()
	previous := registryPollInterval
	registryPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { registryPollInterval = previous })
	api := &registryAPI{polls: 3}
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
		name, isRepository := strings.CutPrefix(r.URL.Path, "/v1/registry/repositories")
		keyID, isKey := strings.CutPrefix(r.URL.Path, "/v1/registry/keys")
		if !isRepository && !isKey {
			switch r.Method {
			case http.MethodGet:
				api.advance()
			case http.MethodPost:
				if api.registry != nil {
					refused("this account already has a registry")
					return
				}
				if body["vmm_id"] == "vmm-in-pool" {
					refused("vmm_id: this VMM belongs to a node pool; choose another VMM")
					return
				}
				api.creates = append(api.creates, body)
				api.start(body)
			case http.MethodDelete:
				api.deletes++
				if api.registry == nil {
					notFound("this account has no registry")
					return
				}
				api.registry["status"], api.left = "deleting", api.polls
			}
			if api.registry == nil {
				answer(http.StatusOK, map[string]any{})
				return
			}
			answer(http.StatusOK, map[string]any{"registry": api.registry})
			return
		}
		if api.registry == nil {
			notFound("this account has no registry")
			return
		}
		if api.registry["status"] != "ready" {
			refused("the registry is not ready")
			return
		}
		if isKey {
			api.serveKey(r.Method, keyID, body, answer, notFound, refused)
			return
		}
		name = strings.TrimPrefix(name, "/")
		_, exists := api.repositories[name]
		switch {
		case r.Method == http.MethodGet:
			items := []map[string]any{}
			for _, repo := range api.repositories {
				items = append(items, repo)
			}
			answer(http.StatusOK, map[string]any{"items": items, "dockerStoredBytes": "0"})
		case r.Method == http.MethodPost:
			if _, taken := api.repositories[fmt.Sprint(body["name"])]; taken {
				refused("name: a repository with this name already exists")
				return
			}
			answer(http.StatusOK, api.save(body))
		case !exists:
			notFound("repository not found")
		case r.Method == http.MethodPut:
			answer(http.StatusOK, api.save(body))
		case r.Method == http.MethodDelete:
			delete(api.repositories, name)
			answer(http.StatusOK, map[string]any{})
		}
	}))
	t.Cleanup(server.Close)
	return server, api
}

func (a *registryAPI) with(work func()) func() {
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		work()
	}
}

func registryConfig(url, vmm string, gib int, extra string) string {
	return fmt.Sprintf(`
%s

resource "vappcloud_registry" "main" {
  account_id  = "acc_net"
  vmm_id      = %q
  storage_gb = %d
  %s
}
`, acceptanceProviderBlock(url), vmm, gib, extra)
}

const unprotected = "deletion_protection = false"

func TestAccRegistry(t *testing.T) {
	server, api := newRegistryServer(t)
	const name = "vappcloud_registry.main"
	repositories := func(keep int) string {
		return fmt.Sprintf(`
resource "vappcloud_registry_repository" "team" {
  account_id          = vappcloud_registry.main.account_id
  name                = "team"
  format              = "npm"
  keep_versions       = %d
  deletion_protection = false
}

data "vappcloud_registry" "main" {
  account_id = vappcloud_registry.main.account_id
  depends_on = [vappcloud_registry_repository.team]
}
`, keep)
	}
	action := func(address string, want plancheck.ResourceActionType) resource.ConfigPlanChecks {
		return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(address, want)}}
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy: func(_ *terraform.State) error {
			api.mu.Lock()
			defer api.mu.Unlock()
			if api.registry != nil {
				return fmt.Errorf("the registry remains: %v", api.registry)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: registryConfig(server.URL, "vmm-a", 50, "") + repositories(10),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet(name, "id"),
					resource.TestCheckResourceAttr(name, "status", "ready"),
					resource.TestCheckResourceAttr(name, "url", "http://10.44.9.1:8080"),
					resource.TestCheckResourceAttr(name, "storage_gb", "50"),
					resource.TestCheckResourceAttr(name, "deletion_protection", "true"),
					resource.TestCheckResourceAttr("vappcloud_registry_repository.team", "url", "http://10.44.9.1:8080/npm/team/"),
					resource.TestCheckResourceAttr("data.vappcloud_registry.main", "repositories.%", "4"),
					resource.TestCheckResourceAttr("data.vappcloud_registry.main", "repositories.cargo-private.url", "http://10.44.9.1:8080/cargo/cargo-private/"),
					resource.TestCheckResourceAttr("data.vappcloud_registry.main", "repositories.team.keep_versions", "10"),
					func(_ *terraform.State) error {
						api.mu.Lock()
						defer api.mu.Unlock()
						// Terraform knows no device number: the platform finds the device from the VMM.
						if _, sent := api.creates[0]["device_id"]; sent || api.creates[0]["storage_bytes"] != float64(50<<30) {
							return fmt.Errorf("unexpected create request: %v", api.creates[0])
						}
						return nil
					},
				),
			},
			{Config: registryConfig(server.URL, "vmm-a", 50, "") + repositories(10), PlanOnly: true},
			{
				Config:           registryConfig(server.URL, "vmm-a", 50, "") + repositories(0),
				ConfigPlanChecks: action("vappcloud_registry_repository.team", plancheck.ResourceActionUpdate),
				Check:            resource.TestCheckResourceAttr("vappcloud_registry_repository.team", "keep_versions", "0"),
			},
			// Deleted in the Console: the next apply creates it again.
			{
				PreConfig:        api.with(func() { delete(api.repositories, "team") }),
				Config:           registryConfig(server.URL, "vmm-a", 50, "") + repositories(0),
				ConfigPlanChecks: action("vappcloud_registry_repository.team", plancheck.ResourceActionCreate),
			},
			// The account alone is enough to import: it has one registry.
			{ResourceName: name, ImportState: true, ImportStateId: "acc_net", ImportStateVerify: true},
			{ResourceName: name, ImportState: true, ImportStateIdFunc: accountScopedImportID(name), ImportStateVerify: true},
			{
				ResourceName: "vappcloud_registry_repository.team", ImportState: true, ImportStateId: "acc_net/team", ImportStateVerify: true,
				ImportStateVerifyIgnore: []string{"deletion_protection"},
			},
			// A protected registry is neither replaced nor destroyed; the plan already says so.
			{Config: registryConfig(server.URL, "vmm-a", 60, "") + repositories(0), ExpectError: regexp.MustCompile("Deletion protection is on")},
			{Config: registryConfig(server.URL, "vmm-b", 50, unprotected) + repositories(0), ExpectError: regexp.MustCompile("Deletion protection is on")},
			{Config: registryConfig(server.URL, "vmm-a", 50, ""), Destroy: true, ExpectError: regexp.MustCompile("Deletion protection is on")},
			{
				Config:           registryConfig(server.URL, "vmm-a", 50, unprotected) + repositories(0),
				ConfigPlanChecks: action(name, plancheck.ResourceActionUpdate),
				Check: func(_ *terraform.State) error {
					api.mu.Lock()
					defer api.mu.Unlock()
					if api.deletes != 0 || len(api.creates) != 1 {
						return fmt.Errorf("the registry was touched: %d creates, %d deletes", len(api.creates), api.deletes)
					}
					return nil
				},
			},
			{
				Config:           registryConfig(server.URL, "vmm-b", 60, unprotected),
				ConfigPlanChecks: action(name, plancheck.ResourceActionDestroyBeforeCreate),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(name, "vmm_id", "vmm-b"),
					resource.TestCheckResourceAttr(name, "url", "http://10.44.9.2:8080"),
				),
			},
			// Deleted in the Console and created again by someone else: the old one is gone from state, the new one is not adopted.
			{
				PreConfig: api.with(func() { api.registry["id"] = "00000000-0000-4000-8000-00000000ffff" }),
				Config:    registryConfig(server.URL, "vmm-b", 60, unprotected), ExpectError: regexp.MustCompile(`(?s)already has a registry.*terraform\s+import`),
			},
			{PreConfig: api.with(func() { api.registry = nil }), Config: registryConfig(server.URL, "vmm-b", 60, unprotected)},
		},
	})
}

// A create that fails stays in state as tainted, so the next apply replaces
// it. It never held a package, so deletion protection does not get in the way.
func TestAccRegistryFailedCreate(t *testing.T) {
	server, api := newRegistryServer(t)
	api.fail = "the registry could not be built on the device; check that the device can reach the internet"
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{
			{Config: registryConfig(server.URL, "vmm-a", 50, ""), ExpectError: regexp.MustCompile(`could\s+not\s+be\s+built\s+on\s+the\s+device`)},
			{
				PreConfig: api.with(func() { api.fail = "" }),
				Config:    registryConfig(server.URL, "vmm-a", 50, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("vappcloud_registry.main", "status", "ready"),
					func(_ *terraform.State) error {
						api.mu.Lock()
						defer api.mu.Unlock()
						if api.deletes != 1 || len(api.creates) != 2 {
							return fmt.Errorf("want one replacement, got %d creates and %d deletes", len(api.creates), api.deletes)
						}
						return nil
					},
				),
			},
			{Config: registryConfig(server.URL, "vmm-a", 50, unprotected)},
		},
	})
}

func TestAccRegistryCreateTimeout(t *testing.T) {
	// Without a refresh Terraform still believes that the create goes on; what the registry is now has to count.
	for name, noRefresh := range map[string]bool{"refresh": false, "no refresh": true} {
		t.Run(name, func(t *testing.T) { testRegistryCreateTimeout(t, noRefresh) })
	}
}

func testRegistryCreateTimeout(t *testing.T, noRefresh bool) {
	server, api := newRegistryServer(t)
	api.polls = 1 << 30
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		AdditionalCLIOptions:     &resource.AdditionalCLIOptions{Plan: resource.PlanOptions{NoRefresh: noRefresh}},
		Steps: []resource.TestStep{
			{
				Config:      registryConfig(server.URL, "vmm-a", 50, `timeouts = { create = "50ms" }`),
				ExpectError: regexp.MustCompile(`(?s)not\s+finished\s+after\s+50ms.*Waiting\s+to\s+start`),
			},
			// The platform finished it later. It may hold packages now, so replacing the tainted registry is refused.
			{
				PreConfig: api.with(func() { api.left, api.polls = 1, 1 }),
				Config:    registryConfig(server.URL, "vmm-a", 50, ""), ExpectError: regexp.MustCompile(`terraform\s+untaint`),
			},
			{
				RefreshState: true, ExpectNonEmptyPlan: true,
				Check: func(_ *terraform.State) error {
					api.mu.Lock()
					defer api.mu.Unlock()
					if api.registry == nil || api.deletes != 0 {
						return fmt.Errorf("the registry was deleted: %d deletes", api.deletes)
					}
					return nil
				},
			},
			// Deleted in the Console, and no longer in the configuration: nothing is left to protect.
			{PreConfig: api.with(func() { api.registry = nil }), Config: acceptanceProviderBlock(server.URL)},
		},
	})
}

// Not every refusal means that a registry exists: the reason has to reach the user without a misleading hint.
func TestAccRegistryPoolMember(t *testing.T) {
	server, api := newRegistryServer(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			Config:      registryConfig(server.URL, "vmm-in-pool", 50, ""),
			ExpectError: regexp.MustCompile(`(?s)Unable to create registry.*belongs\s+to\s+a\s+node\s+pool`),
		}},
	})
	if len(api.creates) != 0 {
		t.Fatalf("a refused registry was created: %v", api.creates)
	}
}

func TestAccRegistryRepositoryExists(t *testing.T) {
	server, _ := newRegistryServer(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{
			{
				Config: registryConfig(server.URL, "vmm-a", 50, unprotected) + `
resource "vappcloud_registry_repository" "npm" {
  account_id = vappcloud_registry.main.account_id
  name       = "npm-private"
  format     = "npm"
}`,
				ExpectError: regexp.MustCompile(`(?s)already\s+exists.*acc_net/npm-private`),
			},
		},
	})
}

func TestAccRegistryValidation(t *testing.T) {
	repository := func(name, format string, keep int) string {
		return fmt.Sprintf(`
resource "vappcloud_registry_repository" "x" {
  account_id    = "acc_net"
  name          = %q
  format        = %q
  keep_versions = %d
}`, name, format, keep)
	}
	registry := func(gib int) string {
		return fmt.Sprintf("\nresource \"vappcloud_registry\" \"x\" {\n  account_id  = \"acc_net\"\n  vmm_id      = \"vmm-a\"\n  storage_gb = %d\n}", gib)
	}
	key := func(access string, days int, secret string) string {
		return registryKeyConfig(`"acc_net"`, access, days, secret, 1, "")
	}
	cases := map[string]struct{ config, err string }{
		"key secret by hand":     {key("read", 30, "0f1e2d3c_00000000000000000000000000000000"), `Invalid secret`},
		"key secret too short":   {key("read", 30, "0f1e2d3c"), `Invalid secret`},
		"key access":             {key("admin", 30, registrySecretA), `must be one of`},
		"key valid for too long": {key("read", 366, registrySecretA), `between 1 and 365`},
		"disk too small":         {registry(9), `between 10 and 2048`},
		"disk too large":         {registry(2049), `between 10 and 2048`},
		"capital letters":        {repository("Team", "npm", 0), `lowercase letters`},
		"the Docker proxy":       {repository("docker", "npm", 0), `none of`},
		"unknown format":         {repository("team", "maven", 0), `must be one of`},
		"too many versions":      {repository("team", "npm", 1001), `between 0 and 1000`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: providerFactories(),
				Steps: []resource.TestStep{{
					Config: acceptanceProviderBlock("http://127.0.0.1:1") + tc.config, PlanOnly: true, ExpectError: regexp.MustCompile(tc.err),
				}},
			})
		})
	}
}

const (
	registryAccountRef = "vappcloud_registry.main.account_id"
	registrySecretA    = "0f1e2d3c_00112233445566778899aabbccddeeff"
	registrySecretB    = "4b5a6978_ffeeddccbbaa99887766554433221100"
)

func registryKeyConfig(account, access string, days int, secret string, version int, extra string) string {
	return fmt.Sprintf(`
resource "vappcloud_registry_access_key" "ci" {
  account_id        = %s
  name              = "build-server"
  access            = %q
  expires_in_days   = %d
  secret_wo         = %q
  secret_wo_version = %d
  %s
}`, account, access, days, secret, version, extra)
}

func TestAccRegistryAccessKey(t *testing.T) {
	server, api := newRegistryServer(t)
	const name = "vappcloud_registry_access_key.ci"
	config := func(access, secret string, version int, extra string) string {
		return registryConfig(server.URL, "vmm-a", 50, unprotected) + registryKeyConfig(registryAccountRef, access, 90, secret, version, extra)
	}
	action := func(want plancheck.ResourceActionType) resource.ConfigPlanChecks {
		return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(name, want)}}
	}
	onlySecret := func(want string) resource.TestCheckFunc {
		return func(state *terraform.State) error {
			api.mu.Lock()
			defer api.mu.Unlock()
			if len(api.keys) != 1 || api.keys[0]["secret"] != want {
				return fmt.Errorf("want one key with the secret of the configuration, got %d keys", len(api.keys))
			}
			if stored := fmt.Sprint(state.RootModule().Resources[name].Primary.Attributes); strings.Contains(stored, want[:8]) || strings.Contains(stored, want[9:]) {
				return fmt.Errorf("the secret is in the state")
			}
			return nil
		}
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy: func(_ *terraform.State) error {
			if len(api.keys) != 0 {
				return fmt.Errorf("%d keys remain", len(api.keys))
			}
			return nil
		},
		Steps: []resource.TestStep{
			{Config: config("publish", registrySecretA, 1, ""), Check: resource.ComposeAggregateTestCheckFunc(
				onlySecret(registrySecretA), resource.TestCheckNoResourceAttr(name, "secret_wo"), resource.TestCheckResourceAttrSet(name, "expires_at"))},
			// A new secret alone does nothing: Terraform cannot see it.
			{Config: config("publish", registrySecretB, 1, ""), PlanOnly: true},
			{ResourceName: name, ImportState: true, ImportStateIdFunc: accountScopedImportID(name), ImportStateVerify: true,
				ImportStateVerifyIgnore: []string{"secret_wo_version"}},
			{Config: config("publish", registrySecretB, 2, "lifecycle { create_before_destroy = true }"),
				ConfigPlanChecks: action(plancheck.ResourceActionCreateBeforeDestroy), Check: onlySecret(registrySecretB)},
			{Config: config("read", registrySecretB, 2, ""), ConfigPlanChecks: action(plancheck.ResourceActionDestroyBeforeCreate), Check: onlySecret(registrySecretB)},
			// Deleted in the Console: the next apply creates it again.
			{PreConfig: api.with(func() { api.keys = nil }), Config: config("read", registrySecretB, 2, ""),
				ConfigPlanChecks: action(plancheck.ResourceActionCreate), Check: onlySecret(registrySecretB)},
			// An expired key only warns; it is not replaced with the same secret by itself.
			{PreConfig: api.with(func() { api.keys[0]["expired"] = true }), Config: config("read", registrySecretB, 2, ""), PlanOnly: true},
		},
	})
}

// Bringing an existing key under Terraform must not replace it, or its secret would stop working.
func TestAccRegistryAccessKeyTakeOver(t *testing.T) {
	server, api := newRegistryServer(t)
	created := time.Now().UTC()
	key := registryKeyConfig(registryAccountRef, "read", 30, registrySecretA, 1, "")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{
			{Config: registryConfig(server.URL, "vmm-a", 50, unprotected)},
			{
				PreConfig: api.with(func() {
					api.keys = []map[string]any{{"id": "key-old", "name": "build-server", "access": "read", "secret": registrySecretA,
						"createdAt": created.Format(time.RFC3339Nano), "expiresAt": created.Add(30*24*time.Hour - time.Second).Format(time.RFC3339Nano)}}
				}),
				Config: registryConfig(server.URL, "vmm-a", 50, unprotected) + key + `
import {
  to = vappcloud_registry_access_key.ci
  id = "acc_net/key-old"
}`,
				Check: resource.TestCheckResourceAttr("vappcloud_registry_access_key.ci", "id", "key-old"),
			},
			{Config: registryConfig(server.URL, "vmm-a", 50, unprotected) + key, PlanOnly: true},
		},
	})
}

func TestAccRegistryAccessKeyRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(*registryAPI)
		err     string
	}{
		"the secret is in use": {func(a *registryAPI) { a.keys = []map[string]any{{"id": "key-old", "secret": registrySecretA}} }, `(?s)same\s+8\s+characters.*choose\s+a\s+new\s+secret`},
		"an older platform":    {func(a *registryAPI) { a.ownSecrets = true }, `did not take the secret`},
	} {
		t.Run(name, func(t *testing.T) {
			server, api := newRegistryServer(t)
			tc.prepare(api)
			resource.Test(t, resource.TestCase{
				ProtoV6ProviderFactories: providerFactories(),
				Steps: []resource.TestStep{{
					Config:      registryConfig(server.URL, "vmm-a", 50, unprotected) + registryKeyConfig(registryAccountRef, "read", 30, registrySecretA, 1, ""),
					ExpectError: regexp.MustCompile(tc.err),
				}},
			})
		})
	}
}
