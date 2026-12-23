package provider

import (
	"fmt"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

// A description-only change must keep placements known: on staging a security
// group attachment whose vmm_id references placements was replaced on every
// application update.
func TestAccApplicationMetadataUpdateKeepsPlacements(t *testing.T) {
	server, api := newAcceptanceServer(t)
	defer server.Close()
	config := func(description string) string {
		return fmt.Sprintf(`
%s

resource "vappcloud_application_instance" "app" {
  account_id  = "prj-test"
  name        = "app"
  description = %q
  source = {
    kind                       = "marketplace"
    marketplace_application_id = "catalog-test"
    marketplace_version_id     = "version-test"
  }
  pool      = "general"
  replicas  = 1
  cpu_cores = 0.5
  memory_mb = 512
}
`, acceptanceProviderBlock(server.URL), description)
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkAcceptanceDestroy(api),
		Steps: []resource.TestStep{
			{Config: config("first")},
			{
				Config: config("second"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("vappcloud_application_instance.app", plancheck.ResourceActionUpdate),
					plancheck.ExpectKnownValue("vappcloud_application_instance.app", tfjsonpath.New("placements"), knownvalue.ListSizeExact(1)),
				}},
			},
		},
	})
}

// Importing a pool pinned to an image revision must read the revision back.
func TestAccNodePoolImportPinnedRevision(t *testing.T) {
	server, _ := newNodePoolServer(t)
	defer server.Close()
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{
			{Config: acceptanceProviderBlock(server.URL) + `
resource "vappcloud_node_pool" "pinned" {
  account_id = "acc_net"
  name       = "pinned"
  template = {
    capacity = "digitalocean"
    size     = "s-2vcpu-4gb-intel"
    image    = { name = "vapp-default", revision = 2 }
  }
}
`},
			{
				ResourceName:      "vappcloud_node_pool.pinned",
				ImportState:       true,
				ImportStateVerify: true,
				ImportStateIdFunc: accountScopedImportID("vappcloud_node_pool.pinned"),
				// Background qualification advances these between create and import.
				ImportStateVerifyIgnore: []string{"timeouts", "resource_version", "limit_reason"},
			},
		},
	})
}

// After import the install intent is null in state; the first plan adopts it
// from configuration and must keep placements known.
func TestAccApplicationImportKeepsPlacements(t *testing.T) {
	server, api := newAcceptanceServer(t)
	defer server.Close()
	config := acceptanceProviderBlock(server.URL) + `
resource "vappcloud_application_instance" "app" {
  account_id = "prj-test"
  name       = "app"
  source = {
    kind                       = "marketplace"
    marketplace_application_id = "catalog-test"
    marketplace_version_id     = "version-test"
  }
  pool      = "general"
  replicas  = 1
  cpu_cores = 0.5
  memory_mb = 512
}
`
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkAcceptanceDestroy(api),
		Steps: []resource.TestStep{
			{Config: config},
			// Forget it without destroying, then adopt it with an import block.
			{Config: acceptanceProviderBlock(server.URL) + `
removed {
  from = vappcloud_application_instance.app
  lifecycle { destroy = false }
}
`},
			{
				Config: config + `
import {
  to = vappcloud_application_instance.app
  id = "prj-test/app-test"
}
`,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectKnownValue("vappcloud_application_instance.app", tfjsonpath.New("placements"), knownvalue.ListSizeExact(1)),
				}},
			},
		},
	})
}
