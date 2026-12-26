package provider

import (
	"fmt"
	"reflect"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// The platform pauses a change of cpu or memory when a new copy does not become ready, keeps its operation "running"
// and refuses every other change. The apply must end with the reason, and the next one must get the app going again.
func TestAccApplicationPausedUpdate(t *testing.T) {
	const name = "vappcloud_application_instance.app"
	for test, next := range map[string]struct {
		memoryMB int
		action   string
	}{
		"apply again resumes it":                       {memoryMB: 512, action: "resume"},
		"the old size restores the version before it":  {memoryMB: 256, action: "rollback"},
		"another size first restores that version too": {memoryMB: 1024, action: "rollback"},
	} {
		t.Run(test, func(t *testing.T) {
			server, api := newAcceptanceServer(t)
			defer server.Close()
			config := func(memoryMB int) string {
				return fmt.Sprintf(`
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
  memory_mb = %d
}
`, acceptanceProviderBlock(server.URL), memoryMB)
			}
			resource.Test(t, resource.TestCase{
				ProtoV6ProviderFactories: providerFactories(),
				CheckDestroy:             checkAcceptanceDestroy(api),
				Steps: []resource.TestStep{
					{Config: config(256)},
					{
						PreConfig:   func() { api.pauseNextAppUpdate = true },
						Config:      config(512),
						ExpectError: regexp.MustCompile(`(?s)paused the update.*Replacement readiness failed`),
					},
					{
						Config: config(next.memoryMB),
						ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
							plancheck.ExpectResourceAction(name, plancheck.ResourceActionUpdate),
						}},
						Check: resource.ComposeAggregateTestCheckFunc(
							resource.TestCheckResourceAttr(name, "state", "running"),
							resource.TestCheckResourceAttr(name, "ready_replicas", "1"),
							resource.TestCheckResourceAttr(name, "memory_mb", fmt.Sprint(next.memoryMB)),
							func(*terraform.State) error {
								if want := []string{next.action}; !reflect.DeepEqual(api.appRolloutActions, want) {
									return fmt.Errorf("the paused update ended with %v, want %v", api.appRolloutActions, want)
								}
								if got := api.apps["app-test"].MemoryMB.Int64(); got != int64(next.memoryMB) {
									return fmt.Errorf("the platform runs %d MB, want %d", got, next.memoryMB)
								}
								return nil
							},
						),
					},
				},
			})
		})
	}
}
