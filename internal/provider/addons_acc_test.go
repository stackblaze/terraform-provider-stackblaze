package provider

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

func testAccTypedPostgresConfig(project string, withDB bool) string {
	db := ""
	if withDB {
		db = `
  postgresql {
    database = "shop"
    username = "shop"
  }`
	}
	return fmt.Sprintf(`
resource "stackblaze_pipeline" "t" {
  name = %[1]q
  spec_json = jsonencode({
    deploymentstrategy = "docker"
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
  })%[2]s
}
`, project, db)
}

// liveAddons returns the app's attached add-on instances and env var names.
func testAccLiveAddons(project string) ([]string, map[string]bool, error) {
	cr, err := testAccGetApp(project, "production", "web")
	if err != nil {
		return nil, nil, err
	}
	spec, _ := cr["spec"].(map[string]any)
	env := map[string]bool{}
	if l, ok := spec["envVars"].([]any); ok {
		for _, e := range l {
			env[entryName(e)] = true
		}
	}
	return liveAddonInstances(spec), env, nil
}

func testAccPhaseAddons(project string) ([]string, error) {
	var pl map[string]any
	if err := testAccClient().do("GET", "/api/pipelines/"+escape(project), nil, &pl); err != nil {
		return nil, err
	}
	var out []string
	phases, _ := pl["phases"].([]any)
	for _, p := range phases {
		pm, _ := p.(map[string]any)
		sas, _ := pm["sharedAddons"].([]any)
		for _, sa := range sas {
			m, _ := sa.(map[string]any)
			if s, _ := m["instance"].(string); s != "" {
				out = append(out, s)
			}
		}
	}
	return out, nil
}

// Typed add-ons (#7): a postgresql block provisions a database the app is
// connected to, with generated credentials in state; the next plan is
// clean; removing the block tears the database down; a short raw entry
// fails at plan. Uses one database of the org's quota while it runs.
func TestAccTypedPostgresql(t *testing.T) {
	project := testAccProjectName()
	withDB := testAccTypedPostgresConfig(project, true)
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			// First, so the post-test destroy runs against a valid config.
			// The short form fails at plan instead of being stored silently.
			{
				Config: fmt.Sprintf(`
resource "stackblaze_app" "bad" {
  pipeline  = %q
  phase     = "production"
  name      = "bad"
  spec_json = jsonencode({ addons = [{ kind = "postgresql" }] })
}`, project),
				PlanOnly:    true,
				ExpectError: regexp.MustCompile("Use a `postgresql \\{\\}` block"),
			},
			{
				Config: withDB,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("stackblaze_app.web", "postgresql.#", "1"),
					resource.TestMatchResourceAttr("stackblaze_app.web", "postgresql.0.password", regexp.MustCompile(`^[A-Za-z0-9]{24}$`)),
					resource.TestMatchResourceAttr("stackblaze_app.web", "postgresql.0.superuser_password", regexp.MustCompile(`^[A-Za-z0-9]{24}$`)),
					func(*terraform.State) error {
						inst, env, err := testAccLiveAddons(project)
						if err != nil {
							return err
						}
						if !addonAttached("web-postgresql", inst) {
							return fmt.Errorf("no web-postgresql add-on attached: %v", inst)
						}
						for _, v := range []string{"DATABASE_URL", "PGHOST", "PGUSER", "PGPASSWORD", "PGDATABASE"} {
							if !env[v] {
								return fmt.Errorf("app has no %s", v)
							}
						}
						return nil
					},
				),
			},
			{
				Config: withDB,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			// Removing the block detaches the database and removes it from the environment.
			{
				Config: testAccTypedPostgresConfig(project, false),
				Check: func(*terraform.State) error {
					inst, err := testAccPhaseAddons(project)
					if err != nil {
						return err
					}
					if addonAttached("web-postgresql", inst) {
						return fmt.Errorf("database still declared after removing the block: %v", inst)
					}
					return nil
				},
			},
		},
	})
}
