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

// networkingAPI mirrors apps/networking: numeric account scope, proto enum
// names on the wire, optimistic revisions, expected_revision=0 for new rules,
// and refusal to delete a group that still owns rules or attachments.
type networkingAPI struct {
	mu          sync.Mutex
	seq         int
	namedCIDRs  map[string]client.NamedCIDR
	groups      map[string]client.SecurityGroup
	attachments map[string]client.SecurityGroupAttachment
	ops         []string
}

func newNetworkingServer(t *testing.T) (*httptest.Server, *networkingAPI) {
	t.Helper()
	api := &networkingAPI{namedCIDRs: map[string]client.NamedCIDR{}, groups: map[string]client.SecurityGroup{},
		attachments: map[string]client.SecurityGroupAttachment{}}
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
		expected := func() int64 {
			if v, ok := body["expected_revision"]; ok {
				n, _ := strconv.ParseInt(fmt.Sprint(v), 10, 64)
				return n
			}
			n, _ := strconv.ParseInt(r.URL.Query().Get("expected_revision"), 10, 64)
			return n
		}
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		switch {
		case r.URL.Path == "/networking/named-cidrs" && r.Method == http.MethodGet:
			items := []client.NamedCIDR{}
			for _, item := range api.namedCIDRs {
				items = append(items, item)
			}
			_ = json.NewEncoder(w).Encode(client.NamedCIDRList{NamedCIDRs: items})
		case r.URL.Path == "/networking/named-cidrs" && r.Method == http.MethodPost:
			api.seq++
			item := client.NamedCIDR{ID: fmt.Sprintf("ncidr-%d", api.seq), AccountID: 7, Name: fmt.Sprint(body["name"]),
				CIDRs: stringsOf(body["cidrs"]), Revision: 1}
			api.namedCIDRs[item.ID] = item
			_ = json.NewEncoder(w).Encode(item)
		case len(parts) == 3 && parts[1] == "named-cidrs":
			item, ok := api.namedCIDRs[parts[2]]
			if !ok {
				fail(w, http.StatusNotFound, "NOT_FOUND", "named CIDR not found")
				return
			}
			if expected() != item.Revision.Int64() {
				fail(w, http.StatusConflict, "ABORTED", "named CIDR revision changed")
				return
			}
			if r.Method == http.MethodDelete {
				delete(api.namedCIDRs, item.ID)
				_ = json.NewEncoder(w).Encode(map[string]bool{"deleted": true})
				return
			}
			item.Name, item.CIDRs, item.Revision = fmt.Sprint(body["name"]), stringsOf(body["cidrs"]), item.Revision+1
			api.namedCIDRs[item.ID] = item
			_ = json.NewEncoder(w).Encode(item)
		case r.URL.Path == "/networking/security-groups" && r.Method == http.MethodGet:
			groups := []client.SecurityGroup{{ID: "sg-default", AccountID: 7, Name: "default", IsDefault: true, Revision: 1}}
			for _, group := range api.groups {
				groups = append(groups, group)
			}
			_ = json.NewEncoder(w).Encode(client.SecurityGroupList{SecurityGroups: groups})
		case r.URL.Path == "/networking/security-groups" && r.Method == http.MethodPost:
			api.seq++
			group := client.SecurityGroup{ID: fmt.Sprintf("sg-%d", api.seq), AccountID: 7, Name: fmt.Sprint(body["name"]),
				Description: fmt.Sprint(body["description"]), Revision: 1}
			api.groups[group.ID] = group
			_ = json.NewEncoder(w).Encode(group)
		case len(parts) == 3 && parts[1] == "security-groups":
			group, ok := api.groups[parts[2]]
			if !ok {
				fail(w, http.StatusNotFound, "NOT_FOUND", "security group not found")
				return
			}
			if expected() != group.Revision.Int64() {
				fail(w, http.StatusConflict, "ABORTED", "security group revision changed")
				return
			}
			if r.Method == http.MethodDelete {
				for _, attachment := range api.attachments {
					if attachment.SecurityGroupID == group.ID {
						fail(w, http.StatusPreconditionFailed, "FAILED_PRECONDITION", "security group is attached or referenced by rules")
						return
					}
				}
				if len(group.Rules) > 0 {
					fail(w, http.StatusPreconditionFailed, "FAILED_PRECONDITION", "security group is attached or referenced by rules")
					return
				}
				delete(api.groups, group.ID)
				_ = json.NewEncoder(w).Encode(map[string]bool{"deleted": true})
				return
			}
			group.Name, group.Description, group.Revision = fmt.Sprint(body["name"]), fmt.Sprint(body["description"]), group.Revision+1
			api.groups[group.ID] = group
			_ = json.NewEncoder(w).Encode(group)
		case len(parts) == 4 && parts[3] == "rules" && r.Method == http.MethodPost:
			group, ok := api.groups[parts[2]]
			if !ok {
				fail(w, http.StatusNotFound, "NOT_FOUND", "security group not found")
				return
			}
			if expected() != 0 {
				fail(w, http.StatusBadRequest, "INVALID_ARGUMENT", "new rules require expected_revision=0")
				return
			}
			direction, protocol, peerType := fmt.Sprint(body["direction"]), fmt.Sprint(body["protocol"]), fmt.Sprint(body["peer_type"])
			if !strings.HasPrefix(direction, "SECURITY_RULE_DIRECTION_") || !strings.HasPrefix(protocol, "SECURITY_RULE_PROTOCOL_") ||
				!strings.HasPrefix(peerType, "SECURITY_PEER_TYPE_") {
				fail(w, http.StatusBadRequest, "INVALID_ARGUMENT", "enum values must be proto names")
				return
			}
			from, _ := strconv.ParseInt(fmt.Sprint(body["from_port"]), 10, 64)
			to, _ := strconv.ParseInt(fmt.Sprint(body["to_port"]), 10, 64)
			if protocol != "SECURITY_RULE_PROTOCOL_TCP" && protocol != "SECURITY_RULE_PROTOCOL_UDP" {
				from, to = 0, 0
			}
			api.seq++
			rule := client.SecurityGroupRule{ID: fmt.Sprintf("sgr-%d", api.seq), SecurityGroupID: group.ID,
				Direction: direction, Protocol: protocol, FromPort: from, ToPort: to, PeerType: peerType,
				PeerID: optionalString(body["peer_id"]), PeerCIDR: optionalString(body["peer_cidr"]),
				Description: optionalString(body["description"]), Revision: 1}
			group.Rules = append(group.Rules, rule)
			group.Revision++
			api.groups[group.ID] = group
			api.ops = append(api.ops, "add:"+rule.ID)
			_ = json.NewEncoder(w).Encode(rule)
		case len(parts) == 5 && parts[3] == "rules" && r.Method == http.MethodDelete:
			group, ok := api.groups[parts[2]]
			if !ok {
				fail(w, http.StatusNotFound, "NOT_FOUND", "security group not found")
				return
			}
			kept := group.Rules[:0]
			found := false
			for _, rule := range group.Rules {
				if rule.ID == parts[4] {
					if rule.Revision.Int64() != expected() {
						fail(w, http.StatusConflict, "ABORTED", "rule revision changed")
						return
					}
					found = true
					continue
				}
				kept = append(kept, rule)
			}
			if !found {
				fail(w, http.StatusNotFound, "NOT_FOUND", "rule not found")
				return
			}
			group.Rules = kept
			group.Revision++
			api.groups[group.ID] = group
			api.ops = append(api.ops, "remove:"+parts[4])
			_ = json.NewEncoder(w).Encode(map[string]bool{"deleted": true})
		case len(parts) == 4 && parts[3] == "attachments":
			if r.Method == http.MethodGet {
				items := []client.SecurityGroupAttachment{}
				for _, item := range api.attachments {
					if item.SecurityGroupID == parts[2] {
						items = append(items, item)
					}
				}
				_ = json.NewEncoder(w).Encode(client.SecurityGroupAttachmentList{Attachments: items})
				return
			}
			if fmt.Sprint(body["vmm_id"]) == "" || !strings.HasPrefix(fmt.Sprint(body["target_type"]), "SECURITY_ATTACHMENT_TYPE_") {
				fail(w, http.StatusBadRequest, "INVALID_ARGUMENT", "target_id and vmm_id are required")
				return
			}
			api.seq++
			item := client.SecurityGroupAttachment{ID: fmt.Sprintf("sga-%d", api.seq), SecurityGroupID: parts[2],
				TargetType: fmt.Sprint(body["target_type"]), TargetID: fmt.Sprint(body["target_id"]),
				VMMID: fmt.Sprint(body["vmm_id"]), Revision: 1}
			api.attachments[item.ID] = item
			_ = json.NewEncoder(w).Encode(item)
		case len(parts) == 5 && parts[3] == "attachments" && r.Method == http.MethodDelete:
			item, ok := api.attachments[parts[4]]
			if !ok {
				fail(w, http.StatusNotFound, "NOT_FOUND", "attachment not found")
				return
			}
			if item.Revision.Int64() != expected() {
				fail(w, http.StatusConflict, "ABORTED", "attachment revision changed")
				return
			}
			delete(api.attachments, item.ID)
			_ = json.NewEncoder(w).Encode(map[string]bool{"deleted": true})
		default:
			http.NotFound(w, r)
		}
	}))
	return server, api
}

func stringsOf(value any) []string {
	items, _ := value.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, fmt.Sprint(item))
	}
	return out
}

func optionalString(value any) string {
	if value == nil {
		return ""
	}
	return fmt.Sprint(value)
}

func (a *networkingAPI) snapshot() (map[string]client.SecurityGroup, []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	groups := map[string]client.SecurityGroup{}
	for id, group := range a.groups {
		groups[id] = group
	}
	return groups, append([]string{}, a.ops...)
}

func TestAccNetworkingResources(t *testing.T) {
	server, api := newNetworkingServer(t)
	defer server.Close()
	config := func(groupName, httpsPort, officeCIDR, extraRule string) string {
		return fmt.Sprintf(`
%s

resource "vappcloud_named_cidr" "office" {
  account_id = "acc_net"
  name       = "office"
  cidrs      = [%q]
}

resource "vappcloud_security_group" "web" {
  account_id  = "acc_net"
  name        = %q
  description = "Public web tier"

  rule {
    direction = "ingress"
    protocol  = "tcp"
    from_port = %s
    to_port   = %s
    cidr      = "0.0.0.0/0"
  }

  rule {
    direction     = "ingress"
    protocol      = "all"
    named_cidr_id = vappcloud_named_cidr.office.id
    description   = "Office access"
  }
  %s
}

resource "vappcloud_security_group_attachment" "web" {
  account_id        = "acc_net"
  security_group_id = vappcloud_security_group.web.id
  target_type       = "vmm"
  target_id         = "vmm-1"
}
`, acceptanceProviderBlock(server.URL), officeCIDR, groupName, httpsPort, httpsPort, extraRule)
	}
	icmp := `
  rule {
    direction = "egress"
    protocol  = "icmp"
    zone_id   = 3
  }`

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy: func(_ *terraform.State) error {
			api.mu.Lock()
			defer api.mu.Unlock()
			if len(api.groups)+len(api.namedCIDRs)+len(api.attachments) != 0 {
				return fmt.Errorf("networking resources remain: %d groups, %d named CIDRs, %d attachments",
					len(api.groups), len(api.namedCIDRs), len(api.attachments))
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: config("web", "443", "203.0.113.0/24", ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("vappcloud_security_group.web", "rule.#", "2"),
					resource.TestCheckResourceAttr("vappcloud_security_group_attachment.web", "vmm_id", "vmm-1"),
					resource.TestCheckResourceAttr("vappcloud_named_cidr.office", "cidrs.#", "1"),
					func(_ *terraform.State) error {
						groups, _ := api.snapshot()
						for _, group := range groups {
							for _, rule := range group.Rules {
								if rule.Protocol == "SECURITY_RULE_PROTOCOL_ALL" && rule.PeerType != "SECURITY_PEER_TYPE_NAMED_CIDR" {
									return fmt.Errorf("named CIDR rule sent wrong peer type %s", rule.PeerType)
								}
							}
						}
						return nil
					},
				),
			},
			{
				Config: config("web-tier", "8443", "198.51.100.0/24", icmp),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("vappcloud_security_group.web", plancheck.ResourceActionUpdate),
						plancheck.ExpectResourceAction("vappcloud_security_group_attachment.web", plancheck.ResourceActionNoop),
					},
					PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("vappcloud_security_group.web", "name", "web-tier"),
					resource.TestCheckResourceAttr("vappcloud_security_group.web", "rule.#", "3"),
					resource.TestCheckTypeSetElemNestedAttrs("vappcloud_security_group.web", "rule.*",
						map[string]string{"protocol": "tcp", "from_port": "8443", "to_port": "8443", "cidr": "0.0.0.0/0"}),
					resource.TestCheckTypeSetElemNestedAttrs("vappcloud_security_group.web", "rule.*",
						map[string]string{"protocol": "icmp", "direction": "egress", "zone_id": "3"}),
					func(_ *terraform.State) error {
						_, ops := api.snapshot()
						// Step 1 added two rules; step 2 must add both new rules before removing the old port.
						step := ops[2:]
						if len(step) != 3 || !strings.HasPrefix(step[0], "add:") || !strings.HasPrefix(step[1], "add:") ||
							!strings.HasPrefix(step[2], "remove:") {
							return fmt.Errorf("rules must be added before old ones are removed, got %v", step)
						}
						return nil
					},
				),
			},
			{ResourceName: "vappcloud_named_cidr.office", ImportState: true, ImportStateVerify: true,
				ImportStateIdFunc: accountScopedImportID("vappcloud_named_cidr.office")},
			{ResourceName: "vappcloud_security_group.web", ImportState: true, ImportStateVerify: true,
				ImportStateIdFunc: accountScopedImportID("vappcloud_security_group.web")},
			{ResourceName: "vappcloud_security_group_attachment.web", ImportState: true, ImportStateVerify: true,
				ImportStateIdFunc: func(state *terraform.State) (string, error) {
					attributes := state.RootModule().Resources["vappcloud_security_group_attachment.web"].Primary.Attributes
					return "acc_net/" + attributes["security_group_id"] + "/" + attributes["id"], nil
				}},
		},
	})
}

func accountScopedImportID(address string) resource.ImportStateIdFunc {
	return func(state *terraform.State) (string, error) {
		return "acc_net/" + state.RootModule().Resources[address].Primary.ID, nil
	}
}

func TestAccSecurityGroupRuleValidation(t *testing.T) {
	server, _ := newNetworkingServer(t)
	defer server.Close()
	cases := map[string]string{
		`rule {
    direction = "ingress"
    protocol  = "tcp"
    cidr      = "10.0.0.0/8"
  }`: `Port range required`,
		`rule {
    direction = "ingress"
    protocol  = "icmp"
    from_port = 1
    to_port   = 1
    cidr      = "10.0.0.0/8"
  }`: `Ports not allowed`,
		`rule {
    direction = "ingress"
    protocol  = "all"
    cidr      = "10.0.0.0/8"
    zone_id   = 2
  }`: `exactly one peer`,
		`rule {
    direction = "ingress"
    protocol  = "all"
    cidr      = "10.0.0.1/8"
  }`: `host bits set`,
	}
	for rule, want := range cases {
		resource.Test(t, resource.TestCase{
			ProtoV6ProviderFactories: providerFactories(),
			Steps: []resource.TestStep{{
				PlanOnly: true,
				Config: acceptanceProviderBlock(server.URL) + `
resource "vappcloud_security_group" "bad" {
  account_id = "acc_net"
  name       = "bad"
  ` + rule + `
}
`,
				ExpectError: regexp.MustCompile(want),
			}},
		})
	}
}
