package provider

import (
	"fmt"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

func testAccDriftConfig(project string) string {
	return fmt.Sprintf(`
resource "stackblaze_pipeline" "t" {
  name = %[1]q
  spec_json = jsonencode({
    deploymentstrategy = "docker"
    reviewapps         = false
    phases             = [{ name = "production", enabled = true }]
  })
}

resource "stackblaze_app" "web" {
  pipeline = stackblaze_pipeline.t.name
  phase    = "production"
  name     = "web"
  spec_json = jsonencode({
    deploymentstrategy = "docker"
    image              = { repository = "nginxdemos/hello", tag = "latest", containerPort = 80 }
    web                = { replicaCount = 1 }
    envVars            = [{ name = "LOG_LEVEL", value = "info" }]
  })
}
`, project)
}

// Drift (#8): a change made outside Terraform shows in plan, apply reverts
// it, and an unchanged project plans clean (the framework fails a step whose
// post-apply plan is not empty). Import fills spec_json from the live spec.
func TestAccDrift(t *testing.T) {
	project := testAccProjectName()
	cfg := testAccDriftConfig(project)
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			// Unchanged: refresh + plan is empty.
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			// App replicas changed in the dashboard: plan shows an update, apply reverts it.
			{
				PreConfig: func() {
					if err := testAccScaleApp(project, "production", "web", 3); err != nil {
						t.Fatalf("scaling outside Terraform: %v", err)
					}
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("stackblaze_app.web", plancheck.ResourceActionUpdate),
						plancheck.ExpectResourceAction("stackblaze_pipeline.t", plancheck.ResourceActionNoop),
					},
				},
				Check: func(*terraform.State) error {
					got, err := testAccLiveReplicas(project, "production", "web")
					if err != nil {
						return err
					}
					if got != "1" {
						return fmt.Errorf("live replicaCount = %s after apply, want 1", got)
					}
					return nil
				},
			},
			// Pipeline field changed outside Terraform: plan shows it, apply reverts it.
			{
				PreConfig: func() {
					body := map[string]any{
						"deploymentstrategy": "docker",
						"reviewapps":         true,
						"phases":             []any{map[string]any{"name": "production", "enabled": true}},
					}
					if err := testAccRetryConflict(func() error {
						return testAccClient().do("POST", "/api/pipelines/"+escape(project)+"/apply?dryRun=false", body, nil)
					}); err != nil {
						t.Fatalf("changing the pipeline outside Terraform: %v", err)
					}
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("stackblaze_pipeline.t", plancheck.ResourceActionUpdate),
						plancheck.ExpectResourceAction("stackblaze_app.web", plancheck.ResourceActionNoop),
					},
				},
			},
			// Import populates spec_json from the live spec.
			{
				ResourceName:            "stackblaze_app.web",
				ImportState:             true,
				ImportStateId:           project + "/production/web",
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"spec_json"},
				ImportStateCheck:        importHasSpec,
			},
			{
				ResourceName:            "stackblaze_pipeline.t",
				ImportState:             true,
				ImportStateId:           project,
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"spec_json"},
				ImportStateCheck:        importHasSpec,
			},
		},
	})
}

func importHasSpec(states []*terraform.InstanceState) error {
	if len(states) != 1 {
		return fmt.Errorf("imported %d instances, want 1", len(states))
	}
	spec := states[0].Attributes["spec_json"]
	v, err := decodeJSON(spec)
	if err != nil {
		return fmt.Errorf("imported spec_json is not JSON: %v", err)
	}
	m, _ := v.(map[string]any)
	if m["deploymentstrategy"] != "docker" {
		return fmt.Errorf("imported spec_json lacks the live spec: %s", spec)
	}
	return nil
}
