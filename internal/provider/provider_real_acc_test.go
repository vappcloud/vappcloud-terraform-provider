package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

func realAPIClient(apiURL string) (*client.Client, error) {
	return client.NewWithConfig(client.Config{
		BaseURL:              apiURL,
		AccessKeyID:          os.Getenv("VAPPCLOUD_ACCESS_KEY_ID"),
		SecretAccessKey:      os.Getenv("VAPPCLOUD_SECRET_ACCESS_KEY"),
		SessionToken:         os.Getenv("VAPPCLOUD_SESSION_TOKEN"),
		CredentialProcess:    os.Getenv("VAPPCLOUD_CREDENTIAL_PROCESS"),
		WebIdentityTokenFile: os.Getenv("VAPPCLOUD_WEB_IDENTITY_TOKEN_FILE"),
		RoleARN:              os.Getenv("VAPPCLOUD_ROLE_ARN"),
		SessionName:          os.Getenv("VAPPCLOUD_SESSION_NAME"),
		ProviderVersion:      "acceptance",
		MaxRetries:           5,
	})
}

var nonFixtureNameCharacter = regexp.MustCompile(`[^a-z0-9-]+`)

func realAcceptanceFixtureName(prefix string) string {
	identity := strings.ToLower(strings.TrimSpace(os.Getenv("VAPPCLOUD_ACCEPTANCE_SUFFIX")))
	identity = strings.Trim(nonFixtureNameCharacter.ReplaceAllString(identity, "-"), "-")
	if identity == "" {
		identity = "local"
	}
	return fmt.Sprintf("%s-%s-%d", prefix, identity, time.Now().UTC().UnixNano())
}

// CI credentials come from GitHub OIDC (sts:AssumeRoleWithWebIdentity) and
// are bound to the role's own account, so the live suite exercises resources
// inside that account rather than organization-level operations such as
// account creation, which an account-scoped session cannot perform by design.
func requireRealAPI(t *testing.T, extra ...string) (string, *client.Client) {
	t.Helper()
	if os.Getenv("VAPPCLOUD_REAL_ACC") != "1" {
		t.Skip("set VAPPCLOUD_REAL_ACC=1 to run credentialed real API acceptance")
	}
	apiURL := os.Getenv("VAPPCLOUD_API_URL")
	if apiURL == "" {
		t.Fatal("VAPPCLOUD_API_URL and a supported temporary credential source are required")
	}
	for _, name := range extra {
		if os.Getenv(name) == "" {
			t.Skipf("%s is not configured for this environment; skipping", name)
		}
	}
	api, err := realAPIClient(apiURL)
	if err != nil {
		t.Fatal(err)
	}
	return apiURL, api
}

func TestAccRealAPIWebIdentitySession(t *testing.T) {
	_, api := requireRealAPI(t)
	var authorization struct {
		Principal map[string]any `json:"principal"`
	}
	if err := api.Do(context.Background(), http.MethodGet, "/v1/iam/me", nil, &authorization, ""); err != nil {
		t.Fatalf("resolve STS session principal: %v", err)
	}
	if valueFromJSON(authorization.Principal, "principalType", "principal_type") != "sts_session" {
		t.Fatal("acceptance credentials must resolve to an STS role session")
	}
	if os.Getenv("VAPPCLOUD_WEB_IDENTITY_TOKEN_FILE") != "" {
		arn := valueFromJSON(authorization.Principal, "arn")
		if !strings.Contains(arn, ":assumed-role/") {
			t.Fatalf("web identity credentials must resolve to an assumed-role session, got %q", arn)
		}
	}
}

func TestAccRealAPINetworkingLifecycle(t *testing.T) {
	apiURL, api := requireRealAPI(t, "VAPPCLOUD_REAL_ACCOUNT_ID")
	accountID := os.Getenv("VAPPCLOUD_REAL_ACCOUNT_ID")
	name := realAcceptanceFixtureName("tf-nightly")
	config := func(port int, cidr string) string {
		return fmt.Sprintf(`
provider "vappcloud" {
  api_url = %q
}

resource "vappcloud_named_cidr" "nightly" {
  account_id = %q
  name       = "%s-office"
  cidrs      = [%q]
}

resource "vappcloud_security_group" "nightly" {
  account_id  = %q
  name        = %q
  description = "nightly provider lifecycle verification"

  rule {
    direction = "ingress"
    protocol  = "tcp"
    from_port = %d
    to_port   = %d
    cidr      = "0.0.0.0/0"
  }

  rule {
    direction     = "ingress"
    protocol      = "all"
    named_cidr_id = vappcloud_named_cidr.nightly.id
    description   = "office"
  }
}
`, apiURL, accountID, name, cidr, accountID, name, port, port)
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy: func(state *terraform.State) error {
			account, err := accountNumber(context.Background(), api, accountID)
			if err != nil {
				return err
			}
			for _, managed := range state.RootModule().Resources {
				if managed.Type != "vappcloud_security_group" || managed.Primary.ID == "" {
					continue
				}
				if _, found, err := findSecurityGroup(context.Background(), api, account, managed.Primary.ID); err != nil {
					return err
				} else if found {
					return fmt.Errorf("security group %s still exists", managed.Primary.ID)
				}
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: config(443, "203.0.113.0/24"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("vappcloud_security_group.nightly", "name", name),
					resource.TestCheckResourceAttr("vappcloud_security_group.nightly", "rule.#", "2"),
				),
			},
			{
				Config: config(8443, "198.51.100.0/24"),
				Check: resource.TestCheckTypeSetElemNestedAttrs("vappcloud_security_group.nightly", "rule.*",
					map[string]string{"protocol": "tcp", "from_port": "8443", "to_port": "8443"}),
			},
			{Config: config(8443, "198.51.100.0/24"), PlanOnly: true},
			{
				ResourceName: "vappcloud_security_group.nightly", ImportState: true, ImportStateVerify: true,
				ImportStateIdFunc: func(state *terraform.State) (string, error) {
					return accountID + "/" + state.RootModule().Resources["vappcloud_security_group.nightly"].Primary.ID, nil
				},
			},
		},
	})
}

// TestAccRealAPIDevice reads the enrolled fixture device through the data
// source: it must be online with a default VMM.
func TestAccRealAPIDevice(t *testing.T) {
	apiURL, _ := requireRealAPI(t, "VAPPCLOUD_REAL_ACCOUNT_ID", "VAPPCLOUD_REAL_DEVICE_ID")
	accountID := os.Getenv("VAPPCLOUD_REAL_ACCOUNT_ID")
	deviceID := os.Getenv("VAPPCLOUD_REAL_DEVICE_ID")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(`
provider "vappcloud" {
  api_url = %q
}
data "vappcloud_device" "fixture" {
  id = %q
}`, apiURL, deviceID),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr("data.vappcloud_device.fixture", "account_id", accountID),
				resource.TestCheckResourceAttr("data.vappcloud_device.fixture", "state", "online"),
				resource.TestCheckResourceAttrSet("data.vappcloud_device.fixture", "default_vmm_id"),
			),
		}},
	})
}

// TestAccRealAPIVMMShellDenial checks that a federated (CI) session can read a
// VMM but can't open a shell on it.
func TestAccRealAPIVMMShellDenial(t *testing.T) {
	_, api := requireRealAPI(t, "VAPPCLOUD_REAL_ACC_VMM_ID")
	fixtureVMMID := os.Getenv("VAPPCLOUD_REAL_ACC_VMM_ID")
	var existingVMM client.VMM
	if err := api.Do(
		context.Background(),
		http.MethodGet,
		"/v1/vmms/"+client.Escape(fixtureVMMID),
		nil,
		&existingVMM,
		"",
	); err != nil {
		t.Fatalf("read VMM used by federated-session shell-denial check: %v", err)
	}
	if existingVMM.ID != fixtureVMMID {
		t.Fatalf("VMM denial fixture mismatch: requested %q, received %q", fixtureVMMID, existingVMM.ID)
	}
	idempotencyKey, err := client.NewIdempotencyKey("federated-session-shell-denial")
	if err != nil {
		t.Fatalf("create shell-denial idempotency key: %v", err)
	}
	var shell any
	err = api.Do(
		context.Background(),
		http.MethodPost,
		"/v1/vmms/"+client.Escape(fixtureVMMID)+"/sessions",
		map[string]any{"purpose": "ssh", "keyId": "federated-sessions-have-no-ssh-keys"},
		&shell,
		idempotencyKey,
	)
	if err == nil {
		t.Fatal("federated STS session unexpectedly opened a VMM shell session")
	}
	var apiErr *client.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("federated-session shell denial returned a non-API error: %v", err)
	}
	if apiErr.StatusCode != http.StatusUnauthorized ||
		apiErr.Code != "UNAUTHENTICATED" ||
		apiErr.Message != "human authentication required" {
		t.Fatalf(
			"unexpected federated-session shell denial: status=%d code=%q message=%q",
			apiErr.StatusCode,
			apiErr.Code,
			apiErr.Message,
		)
	}
}

// TestAccRealAPIVMMLifecycle manages a secondary VMM. It needs a device that
// can host more than one VMM: cloud (server node) devices run only their
// default VMM, so this uses its own variable, VAPPCLOUD_REAL_VMM_HOST_DEVICE_ID.
func TestAccRealAPIVMMLifecycle(t *testing.T) {
	apiURL, api := requireRealAPI(t, "VAPPCLOUD_REAL_ACCOUNT_ID", "VAPPCLOUD_REAL_VMM_HOST_DEVICE_ID")
	accountID := os.Getenv("VAPPCLOUD_REAL_ACCOUNT_ID")
	deviceID := os.Getenv("VAPPCLOUD_REAL_VMM_HOST_DEVICE_ID")
	name := realAcceptanceFixtureName("qa-e2e-provider")
	config := func(cpu int) string {
		return fmt.Sprintf(`
provider "vappcloud" {
  api_url = %q
}
resource "vappcloud_vmm" "qa" {
  account_id          = %q
  device_id           = %q
  name                = %q
  cpu_cores           = %d
  memory_mb           = 2048
  deletion_protection = false
  retain_disk         = false
}`, apiURL, accountID, deviceID, name, cpu)
	}

	var vmmID string
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy: func(state *terraform.State) error {
			if vmmID == "" {
				return nil
			}
			var vmm client.VMM
			err := api.Do(context.Background(), http.MethodGet, "/v1/vmms/"+client.Escape(vmmID), nil, &vmm, "")
			if err == nil {
				return fmt.Errorf("QA VMM %s still exists", vmmID)
			}
			if !client.IsNotFound(err) {
				return err
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: config(2),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("vappcloud_vmm.qa", "name", name),
					resource.TestCheckResourceAttr("vappcloud_vmm.qa", "is_default", "false"),
					func(state *terraform.State) error {
						managed := state.RootModule().Resources["vappcloud_vmm.qa"]
						if managed == nil || managed.Primary.ID == "" {
							return fmt.Errorf("QA VMM ID was not recorded")
						}
						vmmID = managed.Primary.ID
						return nil
					},
				),
			},
			{
				PreConfig: func() {
					if err := injectLiveVMMDrift(api, vmmID, name+"-drift"); err != nil {
						t.Fatalf("inject controlled VMM drift: %v", err)
					}
				},
				Config: config(4),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("vappcloud_vmm.qa", "name", name),
					resource.TestCheckResourceAttr("vappcloud_vmm.qa", "cpu_cores", "4"),
				),
			},
			{Config: config(4), PlanOnly: true},
			{
				ResourceName:      "vappcloud_vmm.qa",
				ImportState:       true,
				ImportStateVerify: true,
				ImportStateIdFunc: func(*terraform.State) (string, error) {
					return accountID + "/" + vmmID, nil
				},
			},
		},
	})
}

func injectLiveVMMDrift(api *client.Client, vmmID, name string) error {
	if vmmID == "" {
		return fmt.Errorf("QA VMM ID is empty")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	var current client.VMM
	if err := api.Do(ctx, http.MethodGet, "/v1/vmms/"+client.Escape(vmmID), nil, &current, ""); err != nil {
		return err
	}
	payload := map[string]any{
		"name":                name,
		"cpu_cores":           current.CPUCores,
		"memory_mb":           current.MemoryMB,
		"deletion_protection": false,
		"retain_disk":         false,
		"resource_version":    current.ResourceVersion,
	}
	var mutation client.Mutation[client.VMM]
	key := fmt.Sprintf("qa-drift-%s-%d", vmmID, time.Now().UTC().UnixNano())
	if err := api.Do(ctx, http.MethodPatch, "/v1/vmms/"+client.Escape(vmmID), payload, &mutation, key); err != nil {
		return err
	}

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		var observed client.VMM
		if err := api.Do(ctx, http.MethodGet, "/v1/vmms/"+client.Escape(vmmID), nil, &observed, ""); err == nil && observed.Name == name {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for controlled drift: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func valueFromJSON(value map[string]any, keys ...string) string {
	for _, key := range keys {
		if raw, ok := value[key]; ok && raw != nil {
			if text, ok := raw.(string); ok {
				return text
			}
			return fmt.Sprint(raw)
		}
	}
	return ""
}
