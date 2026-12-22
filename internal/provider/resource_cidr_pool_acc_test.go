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

// cidrPoolAPI mirrors apps/networking /networking/cidr-pools: numeric account
// scope, proto enum purposes, optimistic revisions on update, list-only reads.
type cidrPoolAPI struct {
	mu    sync.Mutex
	seq   int
	pools map[string]client.CIDRPool
}

func newCIDRPoolServer(t *testing.T) (*httptest.Server, *cidrPoolAPI) {
	t.Helper()
	api := &cidrPoolAPI{pools: map[string]client.CIDRPool{}}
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
		if r.Method != http.MethodGet && !requireIdempotency(w, r) {
			return
		}
		if r.URL.Path == "/v1/accounts/acc_net" {
			_ = json.NewEncoder(w).Encode(client.Account{ID: "acc_net", Name: "net", NumericID: 7})
			return
		}
		body := map[string]any{}
		if r.Method == http.MethodPost || r.Method == http.MethodPut {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		account := r.URL.Query().Get("account_id")
		if v, ok := body["account_id"]; ok {
			account = fmt.Sprint(v)
		}
		if account != "7" {
			fail(w, http.StatusForbidden, "PERMISSION_DENIED", "Account access denied (account_id="+account+")")
			return
		}
		number := func(key string) int64 {
			n, _ := strconv.ParseInt(fmt.Sprint(body[key]), 10, 64)
			return n
		}
		fill := func(pool *client.CIDRPool) {
			pool.Name, pool.Purpose, pool.CIDR = fmt.Sprint(body["name"]), fmt.Sprint(body["purpose"]), fmt.Sprint(body["cidr"])
			pool.AllocationPrefix, pool.IsDefault = number("allocation_prefix"), body["is_default"] == true
			pool.ZoneBlockPrefix = 18
			if _, ok := body["zone_block_prefix"]; ok {
				pool.ZoneBlockPrefix = number("zone_block_prefix")
			}
			pool.Ranges, pool.Capacity = []string{pool.CIDR}, 256
		}
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		switch {
		case r.URL.Path == "/networking/cidr-pools" && r.Method == http.MethodGet:
			pools := []client.CIDRPool{}
			for _, pool := range api.pools {
				pools = append(pools, pool)
			}
			_ = json.NewEncoder(w).Encode(client.CIDRPoolList{Pools: pools})
		case r.URL.Path == "/networking/cidr-pools" && r.Method == http.MethodPost:
			if !strings.HasPrefix(fmt.Sprint(body["purpose"]), "CIDR_POOL_PURPOSE_") {
				fail(w, http.StatusBadRequest, "INVALID_ARGUMENT", "purpose must be a proto enum name")
				return
			}
			api.seq++
			pool := client.CIDRPool{ID: fmt.Sprintf("pool-%d", api.seq), AccountID: 7, Revision: 1}
			fill(&pool)
			api.pools[pool.ID] = pool
			_ = json.NewEncoder(w).Encode(pool)
		case len(parts) == 3 && parts[1] == "cidr-pools":
			pool, ok := api.pools[parts[2]]
			if !ok {
				fail(w, http.StatusNotFound, "NOT_FOUND", "pool not found")
				return
			}
			if r.Method == http.MethodDelete {
				delete(api.pools, pool.ID)
				_ = json.NewEncoder(w).Encode(map[string]bool{"deleted": true})
				return
			}
			if number("expected_revision") != pool.Revision.Int64() {
				fail(w, http.StatusConflict, "ABORTED", "pool revision changed")
				return
			}
			fill(&pool)
			pool.Revision++
			api.pools[pool.ID] = pool
			_ = json.NewEncoder(w).Encode(pool)
		default:
			fail(w, http.StatusNotFound, "NOT_FOUND", r.Method+" "+r.URL.Path)
		}
	}))
	return server, api
}

func TestAccCIDRPool(t *testing.T) {
	server, api := newCIDRPoolServer(t)
	defer server.Close()
	config := func(name, cidr string, isDefault bool) string {
		return fmt.Sprintf(`
%s

resource "vappcloud_cidr_pool" "vmm" {
  account_id        = "acc_net"
  name              = %q
  purpose           = "vmm"
  cidr              = %q
  allocation_prefix = 24
  is_default        = %t
}
`, acceptanceProviderBlock(server.URL), name, cidr, isDefault)
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy: func(_ *terraform.State) error {
			api.mu.Lock()
			defer api.mu.Unlock()
			if len(api.pools) != 0 {
				return fmt.Errorf("%d CIDR pools remain", len(api.pools))
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: config("Default VMM", "10.64.0.0/10", true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet("vappcloud_cidr_pool.vmm", "id"),
					resource.TestCheckResourceAttr("vappcloud_cidr_pool.vmm", "purpose", "vmm"),
					resource.TestCheckResourceAttr("vappcloud_cidr_pool.vmm", "is_default", "true"),
					resource.TestCheckResourceAttr("vappcloud_cidr_pool.vmm", "zone_block_prefix", "18"),
					resource.TestCheckResourceAttr("vappcloud_cidr_pool.vmm", "capacity", "256"),
				),
			},
			{Config: config("Default VMM", "10.64.0.0/10", true), PlanOnly: true},
			{
				Config: config("Primary VMM", "10.64.0.0/10", false),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("vappcloud_cidr_pool.vmm", plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("vappcloud_cidr_pool.vmm", "name", "Primary VMM"),
					resource.TestCheckResourceAttr("vappcloud_cidr_pool.vmm", "is_default", "false"),
				),
			},
			{
				Config: config("Primary VMM", "10.128.0.0/10", false),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("vappcloud_cidr_pool.vmm", plancheck.ResourceActionDestroyBeforeCreate),
				}},
				Check: resource.TestCheckResourceAttr("vappcloud_cidr_pool.vmm", "cidr", "10.128.0.0/10"),
			},
			{
				ResourceName:      "vappcloud_cidr_pool.vmm",
				ImportState:       true,
				ImportStateVerify: true,
				ImportStateIdFunc: accountScopedImportID("vappcloud_cidr_pool.vmm"),
			},
		},
	})
}

func TestAccCIDRPoolValidation(t *testing.T) {
	cases := map[string]struct{ attrs, err string }{
		"unknown purpose": {`purpose = "vpn"` + "\n" + `cidr = "10.0.0.0/16"`, `value must be one of`},
		"host bits set":   {`purpose = "vmm"` + "\n" + `cidr = "10.0.0.1/16"`, `network form|CIDR`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: providerFactories(),
				Steps: []resource.TestStep{{
					Config: acceptanceProviderBlock("http://127.0.0.1:1") + `
resource "vappcloud_cidr_pool" "x" {
  account_id        = "acc_net"
  name              = "x"
  allocation_prefix = 24
  ` + tc.attrs + `
}`,
					PlanOnly:    true,
					ExpectError: regexp.MustCompile(tc.err),
				}},
			})
		})
	}
}
