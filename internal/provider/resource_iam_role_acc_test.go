package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// iamRoleAPI mirrors the identity service's role contract: the role's policy
// set is replaced wholesale on PATCH, and updates must carry the current
// resource_version.
type iamRoleAPI struct {
	mu      sync.Mutex
	roles   map[string]client.IAMRole
	patches int
}

func newIAMRoleServer(t *testing.T) (*httptest.Server, *iamRoleAPI) {
	t.Helper()
	api := &iamRoleAPI{roles: map[string]client.IAMRole{}}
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
		var in struct {
			AccountID          string         `json:"account_id"`
			DisplayName        string         `json:"display_name"`
			Description        string         `json:"description"`
			Trust              string         `json:"assume_role_policy_json"`
			AssignmentScope    string         `json:"assignment_scope"`
			MaxSessionDuration int64          `json:"max_session_duration"`
			PolicyIDs          []string       `json:"policy_ids"`
			ResourceVersion    client.Version `json:"resource_version"`
		}
		if r.Method == http.MethodPost || r.Method == http.MethodPatch {
			_ = json.NewDecoder(r.Body).Decode(&in)
		}
		id := strings.TrimPrefix(r.URL.Path, "/v1/iam/roles/")
		switch {
		case r.URL.Path == "/v1/iam/roles" && r.Method == http.MethodPost:
			if in.AccountID == "" || in.Trust == "" {
				http.Error(w, `{"code":"INVALID_ARGUMENT","message":"account_id and trust are required"}`, http.StatusBadRequest)
				return
			}
			scope := in.AssignmentScope
			if scope == "" {
				scope = "users"
			}
			duration := in.MaxSessionDuration
			if duration == 0 {
				duration = 3600
			}
			slug := strings.ToLower(strings.ReplaceAll(in.DisplayName, " ", "-"))
			role := client.IAMRole{
				ID: "role-test", OrganizationID: 42, Name: slug, DisplayName: in.DisplayName,
				Description: in.Description, ResourceVersion: 1, ARN: "arn:vapp:iam::42:role/" + slug,
				AssumeRolePolicyJSON: in.Trust, MaxSessionDuration: duration, Origin: "customer",
				AccountID: 7, PolicyIDs: append([]string{}, in.PolicyIDs...), AssignmentScope: scope,
			}
			api.roles[role.ID] = role
			_ = json.NewEncoder(w).Encode(role)
		case strings.HasPrefix(r.URL.Path, "/v1/iam/roles/"):
			role, ok := api.roles[id]
			if !ok {
				http.Error(w, `{"code":"NOT_FOUND","message":"role not found"}`, http.StatusNotFound)
				return
			}
			switch r.Method {
			case http.MethodGet:
				_ = json.NewEncoder(w).Encode(role)
			case http.MethodPatch:
				if in.ResourceVersion != role.ResourceVersion {
					http.Error(w, `{"code":"ABORTED","message":"role changed"}`, http.StatusConflict)
					return
				}
				api.patches++
				role.DisplayName = in.DisplayName
				role.Description = in.Description
				role.AssumeRolePolicyJSON = in.Trust
				if in.AssignmentScope != "" {
					role.AssignmentScope = in.AssignmentScope
				}
				if in.MaxSessionDuration != 0 {
					role.MaxSessionDuration = in.MaxSessionDuration
				}
				role.PolicyIDs = append([]string{}, in.PolicyIDs...)
				role.ResourceVersion++
				api.roles[id] = role
				_ = json.NewEncoder(w).Encode(role)
			case http.MethodDelete:
				delete(api.roles, id)
				_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	return server, api
}

func (a *iamRoleAPI) policyIDs(id string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	ids := append([]string{}, a.roles[id].PolicyIDs...)
	sort.Strings(ids)
	return ids
}

func TestAccIAMRoleResource(t *testing.T) {
	server, api := newIAMRoleServer(t)
	defer server.Close()
	trust := `
  trust_statement {
    actions    = ["sts:AssumeRoleWithWebIdentity"]
    principals = ["arn:vapp:iam::42:oidc-provider/token.actions.githubusercontent.com"]

    condition {
      operator = "StringEquals"
      key      = "vapp:WebIdentityAudience"
      values   = ["sts.vappcloud.com"]
    }
    condition {
      operator = "StringEquals"
      key      = "vapp:WebIdentityClaim/repository_id"
      values   = ["7654321"]
    }
    condition {
      operator = "StringEquals"
      key      = "vapp:WebIdentityClaim/ref"
      values   = [%q]
    }
  }`
	config := func(description, ref, policyIDs string) string {
		return fmt.Sprintf(`
%s

resource "vappcloud_iam_role" "ci" {
  account_id         = "acc_release"
  name               = "GitHub Release"
  description        = %q
  %s
  %s
}
`, acceptanceProviderBlock(server.URL), description, fmt.Sprintf(trust, ref), policyIDs)
	}

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy: func(_ *terraform.State) error {
			api.mu.Lock()
			defer api.mu.Unlock()
			if len(api.roles) != 0 {
				return fmt.Errorf("IAM roles remain after destroy")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: config("CI deploy role", "refs/heads/main", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("vappcloud_iam_role.ci", "arn", "arn:vapp:iam::42:role/github-release"),
					resource.TestCheckResourceAttr("vappcloud_iam_role.ci", "role_name", "github-release"),
					resource.TestCheckResourceAttr("vappcloud_iam_role.ci", "assignment_scope", "users"),
					resource.TestCheckResourceAttr("vappcloud_iam_role.ci", "max_session_duration", "3600"),
					resource.TestCheckResourceAttr("vappcloud_iam_role.ci", "policy_ids.#", "0"),
				),
			},
			{
				// A policy attached outside this resource (e.g. by
				// vappcloud_iam_policy_attachment) must survive an in-place
				// update while policy_ids is not configured.
				PreConfig: func() {
					api.mu.Lock()
					role := api.roles["role-test"]
					role.PolicyIDs = []string{"pol-external"}
					role.ResourceVersion++
					api.roles["role-test"] = role
					api.mu.Unlock()
				},
				Config: config("CI deploy role for releases", "refs/heads/release", ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("vappcloud_iam_role.ci", plancheck.ResourceActionUpdate),
					},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("vappcloud_iam_role.ci", "description", "CI deploy role for releases"),
					resource.TestCheckResourceAttr("vappcloud_iam_role.ci", "policy_ids.#", "1"),
					resource.TestCheckTypeSetElemAttr("vappcloud_iam_role.ci", "policy_ids.*", "pol-external"),
					func(_ *terraform.State) error {
						if got := api.policyIDs("role-test"); len(got) != 1 || got[0] != "pol-external" {
							return fmt.Errorf("update dropped externally attached policies: %v", got)
						}
						return nil
					},
				),
			},
			{
				// When configured, policy_ids is authoritative.
				Config: config("CI deploy role for releases", "refs/heads/release", `policy_ids = ["pol-deploy"]`),
				Check: func(_ *terraform.State) error {
					if got := api.policyIDs("role-test"); len(got) != 1 || got[0] != "pol-deploy" {
						return fmt.Errorf("policy_ids not applied authoritatively: %v", got)
					}
					return nil
				},
			},
			{
				ResourceName:      "vappcloud_iam_role.ci",
				ImportState:       true,
				ImportStateId:     "acc_release/role-test",
				ImportStateVerify: true,
			},
		},
	})
}

func TestAccIAMRoleRejectsUnpinnedWebIdentityTrust(t *testing.T) {
	server, _ := newIAMRoleServer(t)
	defer server.Close()
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			PlanOnly: true,
			Config: acceptanceProviderBlock(server.URL) + `
resource "vappcloud_iam_role" "open" {
  account_id = "acc_release"
  name       = "Open"

  trust_statement {
    actions    = ["sts:AssumeRoleWithWebIdentity"]
    principals = ["arn:vapp:iam::42:oidc-provider/token.actions.githubusercontent.com"]

    condition {
      operator = "StringEquals"
      key      = "vapp:WebIdentityAudience"
      values   = ["sts.vappcloud.com"]
    }
  }
}
`,
			ExpectError: regexp.MustCompile(`Web identity trust must pin the workload`),
		}},
	})
}

// Trust values interpolated from variables or other resources are unknown
// during validate and plan; validation must defer them to apply.
func TestAccIAMRoleTrustWithUnknownValues(t *testing.T) {
	server, api := newIAMRoleServer(t)
	defer server.Close()
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy: func(_ *terraform.State) error {
			api.mu.Lock()
			defer api.mu.Unlock()
			if len(api.roles) != 0 {
				return fmt.Errorf("IAM roles remain after destroy")
			}
			return nil
		},
		Steps: []resource.TestStep{{
			Config: acceptanceProviderBlock(server.URL) + `
resource "terraform_data" "org" {
  input = "42"
}

resource "vappcloud_iam_role" "ci" {
  account_id = "acc_release"
  name       = "Interpolated"

  trust_statement {
    actions    = ["sts:AssumeRoleWithWebIdentity"]
    principals = ["arn:vapp:iam::${terraform_data.org.output}:oidc-provider/token.actions.githubusercontent.com"]

    condition {
      operator = "StringEquals"
      key      = "vapp:WebIdentityClaim/repository_id"
      values   = [terraform_data.org.output]
    }
  }
}
`,
			Check: resource.TestCheckTypeSetElemAttr("vappcloud_iam_role.ci", "trust_statement.0.principals.*",
				"arn:vapp:iam::42:oidc-provider/token.actions.githubusercontent.com"),
		}},
	})
}
