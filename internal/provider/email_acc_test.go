package provider

import (
	"fmt"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

func testAccEmailConfig(project string, withEmail bool) string {
	email := ""
	if withEmail {
		email = `
  email {
    env = { MAIL_HOST = "$(SMTP_HOST)" }
  }`
	}
	return fmt.Sprintf(`
resource "stackblaze_pipeline" "t" {
  name = %q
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
  })%s
}
`, project, email)
}

func testAccEmailLinked(project string, want bool) resource.TestCheckFunc {
	return func(*terraform.State) error {
		_, env, err := testAccLiveAddons(project)
		if err != nil {
			return err
		}
		if env["SMTP_HOST"] != want || env["MAIL_HOST"] != want {
			return fmt.Errorf("SMTP_HOST %v, MAIL_HOST %v; want linked = %v", env["SMTP_HOST"], env["MAIL_HOST"], want)
		}
		return nil
	}
}

// Removing the email block unlinks Email (the provider sends `addons: []`),
// adding it back links it again. Needs a server with the kubero-server
// #3179 fix (link/unlink on update) and a plan that includes Email. No
// database.
func TestAccEmailUnlink(t *testing.T) {
	project := testAccProjectName()
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: testAccEmailConfig(project, true), Check: testAccEmailLinked(project, true)},
			{Config: testAccEmailConfig(project, false), Check: testAccEmailLinked(project, false)},
			{Config: testAccEmailConfig(project, true), Check: testAccEmailLinked(project, true)},
		},
	})
}
