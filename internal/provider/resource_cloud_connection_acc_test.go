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

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfversion"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

const (
	testProjectA = "6f1c2a5e-1b2c-4d3e-8f90-a1b2c3d4e5f6"
	testProjectB = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"
	testDOToken  = "dop_v1_fixture_token_never_in_state"
)

// cloudConnectionAPI mirrors apps/clouds /v1/cloud-connections: the token is
// accepted on create only and never returned.
type cloudConnectionAPI struct {
	mu          sync.Mutex
	seq         int
	connections map[string]client.CloudConnection
	tokens      map[string]string
	ops         []string
}

func newCloudConnectionServer(t *testing.T) (*httptest.Server, *cloudConnectionAPI) {
	t.Helper()
	api := &cloudConnectionAPI{connections: map[string]client.CloudConnection{}, tokens: map[string]string{}}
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
		body := map[string]any{}
		if r.Method == http.MethodPost || r.Method == http.MethodPatch {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		id := strings.TrimPrefix(r.URL.Path, cloudConnectionsPath+"/")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == cloudConnectionsPath:
			token, _ := body["api_token"].(string)
			if token == "" || body["provider"] != "digitalocean" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"code": "INVALID_ARGUMENT", "message": "bad create"})
				return
			}
			api.seq++
			item := client.CloudConnection{
				ID: fmt.Sprintf("cc_%016d", api.seq), Name: body["name"].(string), Provider: "digitalocean",
				State: "bootstrapped", ProjectUUID: body["project_uuid"].(string), AuthMethod: "token",
			}
			if region, _ := body["default_region"].(string); region != "" {
				item.DefaultRegion, item.State = region, "connected"
			}
			api.connections[item.ID] = item
			api.tokens[item.ID] = token
			api.ops = append(api.ops, "create:"+item.ProjectUUID)
			_ = json.NewEncoder(w).Encode(item)
		case r.Method == http.MethodGet:
			item, ok := api.connections[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]string{"code": "NOT_FOUND", "message": "cloud connection not found"})
				return
			}
			_ = json.NewEncoder(w).Encode(item)
		case r.Method == http.MethodPatch:
			item, ok := api.connections[id]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if _, sent := body["api_token"]; sent {
				t.Errorf("update must not send the write-only token")
			}
			if region, _ := body["default_region"].(string); region != "" && region != item.DefaultRegion {
				if item.DefaultRegion != "" {
					w.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(w).Encode(map[string]string{"code": "CONFLICT", "message": "region is immutable"})
					return
				}
				item.DefaultRegion, item.State = region, "connected"
				api.ops = append(api.ops, "region:"+region)
			}
			item.Name = body["name"].(string)
			api.connections[id] = item
			api.ops = append(api.ops, "rename:"+item.Name)
			_ = json.NewEncoder(w).Encode(item)
		case r.Method == http.MethodDelete:
			if _, ok := api.connections[id]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			delete(api.connections, id)
			api.ops = append(api.ops, "delete:"+id)
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	return server, api
}

func TestAccCloudConnection(t *testing.T) {
	server, api := newCloudConnectionServer(t)
	defer server.Close()
	config := func(name, project, region string) string {
		regionLine := ""
		if region != "" {
			regionLine = fmt.Sprintf("default_region = %q", region)
		}
		return fmt.Sprintf(`
%s

resource "vappcloud_cloud_connection" "do" {
  name           = %q
  cloud_provider = "digitalocean"
  project_uuid   = %q
  api_token_wo   = %q
  %s
}
`, acceptanceProviderBlock(server.URL), name, project, testDOToken, regionLine)
	}
	noTokenInState := func(s *terraform.State) error {
		for _, module := range s.Modules {
			for address, rs := range module.Resources {
				for key, value := range rs.Primary.Attributes {
					if strings.Contains(value, testDOToken) {
						return fmt.Errorf("%s.%s leaks the write-only token into state", address, key)
					}
				}
			}
		}
		return nil
	}

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		TerraformVersionChecks:   []tfversion.TerraformVersionCheck{tfversion.SkipBelow(tfversion.Version1_11_0)},
		CheckDestroy: func(_ *terraform.State) error {
			api.mu.Lock()
			defer api.mu.Unlock()
			if len(api.connections) != 0 {
				return fmt.Errorf("%d cloud connections remain", len(api.connections))
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: config("staging", testProjectA, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttrSet("vappcloud_cloud_connection.do", "id"),
					resource.TestCheckResourceAttr("vappcloud_cloud_connection.do", "state", "bootstrapped"),
					resource.TestCheckResourceAttr("vappcloud_cloud_connection.do", "default_region", ""),
					resource.TestCheckResourceAttr("vappcloud_cloud_connection.do", "project_uuid", testProjectA),
					resource.TestCheckNoResourceAttr("vappcloud_cloud_connection.do", "api_token_wo"),
					noTokenInState,
					func(_ *terraform.State) error {
						api.mu.Lock()
						defer api.mu.Unlock()
						for _, token := range api.tokens {
							if token != testDOToken {
								return fmt.Errorf("API received token %q", token)
							}
						}
						return nil
					},
				),
			},
			{Config: config("staging", testProjectA, ""), PlanOnly: true},
			{
				Config: config("staging-renamed", testProjectA, "fra1"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("vappcloud_cloud_connection.do", plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("vappcloud_cloud_connection.do", "name", "staging-renamed"),
					resource.TestCheckResourceAttr("vappcloud_cloud_connection.do", "default_region", "fra1"),
					resource.TestCheckResourceAttr("vappcloud_cloud_connection.do", "state", "connected"),
				),
			},
			{Config: config("staging-renamed", testProjectA, "fra1"), PlanOnly: true},
			{
				Config: config("staging-renamed", testProjectA, "ams3"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("vappcloud_cloud_connection.do", plancheck.ResourceActionDestroyBeforeCreate),
				}},
				Check: resource.TestCheckResourceAttr("vappcloud_cloud_connection.do", "default_region", "ams3"),
			},
			{
				Config: config("staging-renamed", testProjectB, "ams3"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("vappcloud_cloud_connection.do", plancheck.ResourceActionDestroyBeforeCreate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("vappcloud_cloud_connection.do", "project_uuid", testProjectB),
					noTokenInState,
				),
			},
			{
				ResourceName:            "vappcloud_cloud_connection.do",
				ImportState:             true,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"api_token_wo"},
			},
		},
	})
}

func TestAccCloudConnectionValidation(t *testing.T) {
	cases := map[string]struct{ attrs, err string }{
		"unsupported provider": {`cloud_provider = "aws"` + "\n" + `project_uuid = "` + testProjectA + `"`, `value must be one of`},
		"uppercase project":    {`cloud_provider = "digitalocean"` + "\n" + `project_uuid = "` + strings.ToUpper(testProjectA) + `"`, `lowercase provider project UUID`},
		"default project name": {`cloud_provider = "digitalocean"` + "\n" + `project_uuid = "default"`, `lowercase provider project UUID`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: providerFactories(),
				TerraformVersionChecks:   []tfversion.TerraformVersionCheck{tfversion.SkipBelow(tfversion.Version1_11_0)},
				Steps: []resource.TestStep{{
					Config: acceptanceProviderBlock("http://127.0.0.1:1") + `
resource "vappcloud_cloud_connection" "do" {
  name         = "x"
  api_token_wo = "t"
  ` + tc.attrs + `
}`,
					PlanOnly:    true,
					ExpectError: regexp.MustCompile(tc.err),
				}},
			})
		})
	}
}
