package provider

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
)

// A create the API accepted but whose operation failed must stay in state as
// tainted, so the next apply replaces it instead of orphaning it.
func TestAccFailedCreateIsKeptTainted(t *testing.T) {
	server, api := newAcceptanceServer(t)
	defer server.Close()
	api.failNextAppCreate = true
	config := fmt.Sprintf(`
%s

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
`, acceptanceProviderBlock(server.URL))
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkAcceptanceDestroy(api),
		Steps: []resource.TestStep{
			{Config: config, ExpectError: regexp.MustCompile(`did not converge`)},
			{
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("vappcloud_application_instance.app", plancheck.ResourceActionDestroyBeforeCreate),
				}},
			},
		},
	})
}
