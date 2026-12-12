package provider

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

func testAccKeepConfig(project string, withApp, keep bool) string {
	cfg := fmt.Sprintf(`
resource "stackblaze_pipeline" "t" {
  name = %q
  spec_json = jsonencode({
    deploymentstrategy = "docker"
    phases             = [{ name = "production", enabled = true }]
  })
}
`, project)
	if withApp {
		cfg += fmt.Sprintf(`
resource "stackblaze_app" "web" {
  pipeline = stackblaze_pipeline.t.name
  phase    = "production"
  name     = "web"
  spec_json = jsonencode({
    deploymentstrategy = "docker"
    image              = { repository = "nginxdemos/hello", tag = "latest", containerPort = 80 }
    web                = { replicaCount = 1 }
  })
  postgresql {
    keep_on_destroy = %t
  }
}
`, keep)
	}
	return cfg
}

// testAccKubectl runs kubectl against the cluster behind the API when
// TF_ACC_KUBECONFIG is set; ok is false (and the caller skips the in-cluster
// checks) otherwise.
func testAccKubectl(args ...string) (out string, ok bool, err error) {
	kc := os.Getenv("TF_ACC_KUBECONFIG")
	if kc == "" {
		return "", false, nil
	}
	b, err := exec.Command("kubectl", append([]string{"--kubeconfig", kc}, args...)...).CombinedOutput()
	return strings.TrimSpace(string(b)), true, err
}

// testAccKeptInstance is the phase add-on kept for web-postgresql.
func testAccKeptInstance(project string) (string, error) {
	inst, err := testAccPhaseAddons(project)
	if err != nil {
		return "", err
	}
	for _, i := range inst {
		if addonAttached("web-postgresql", []string{i}) {
			return i, nil
		}
	}
	return "", fmt.Errorf("no web-postgresql add-on in the environment: %v", inst)
}

func testAccPsql(project, instance, sql string) (string, bool, error) {
	// The CNPG primary's local socket, as postgres: no password needed.
	return testAccKubectl("-n", project+"-production", "exec", instance+"-1", "-c", "postgres", "--",
		"psql", "-d", "app", "-tAc", sql)
}

// keep_on_destroy (#7): destroying the app keeps the database and its data;
// a new app with the same block attaches it again. Needs one database of
// the org's quota. With TF_ACC_KUBECONFIG set it also writes a row and
// checks the cluster and its PVC survive the app.
func TestAccKeepOnDestroyPostgresql(t *testing.T) {
	project := testAccProjectName()
	var instance string
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			// Nothing left: the final destroy (keep_on_destroy = false) deleted the add-on, then the project.
			// The project list is authoritative; a GET by name can still answer for a moment while the
			// delete finishes, so the list is polled.
			deadline := time.Now().Add(2 * time.Minute)
			for {
				var out struct {
					Items []struct {
						Name string `json:"name"`
					} `json:"items"`
				}
				if err := testAccClient().do("GET", "/api/pipelines", nil, &out); err != nil {
					return err
				}
				found := false
				for _, p := range out.Items {
					found = found || p.Name == project
				}
				if !found {
					return nil
				}
				if time.Now().After(deadline) {
					return fmt.Errorf("project %s still exists", project)
				}
				time.Sleep(5 * time.Second)
			}
		},
		Steps: []resource.TestStep{
			{
				Config: testAccKeepConfig(project, true, true),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("stackblaze_app.web", "postgresql.0.keep_on_destroy", "true"),
					resource.TestCheckResourceAttrWith("stackblaze_app.web", "postgresql.0.password", func(v string) error {
						if len(v) != addonCredentialLength {
							return fmt.Errorf("password length %d", len(v))
						}
						return nil
					}),
					func(*terraform.State) error {
						var err error
						if instance, err = testAccKeptInstance(project); err != nil {
							return err
						}
						// Wait for the primary, then write a row.
						if _, ok, _ := testAccKubectl("-n", project+"-production", "wait", "--for=condition=Ready",
							"cluster.postgresql.cnpg.io/"+instance, "--timeout=300s"); !ok {
							t.Log("TF_ACC_KUBECONFIG not set: skipping the in-cluster data checks")
							return nil
						}
						out, _, err := testAccPsql(project, instance,
							"CREATE TABLE kept(note text); INSERT INTO kept VALUES ('survives the app')")
						if err != nil {
							return fmt.Errorf("writing a row: %v: %s", err, out)
						}
						return nil
					},
				),
			},
			// The app is destroyed: the add-on stays, with its cluster and volume.
			{
				Config: testAccKeepConfig(project, false, true),
				Check: func(*terraform.State) error {
					got, err := testAccKeptInstance(project)
					if err != nil {
						return err
					}
					if got != instance {
						return fmt.Errorf("kept add-on %s, want %s", got, instance)
					}
					if out, ok, err := testAccKubectl("-n", project+"-production", "get",
						"cluster.postgresql.cnpg.io/"+instance, "pvc/"+instance+"-1", "-o", "name"); ok && err != nil {
						return fmt.Errorf("cluster or PVC gone after the app was destroyed: %v: %s", err, out)
					}
					return nil
				},
			},
			// A new app with the same block attaches the kept database; the row is still there.
			{
				Config: testAccKeepConfig(project, true, true),
				Check: resource.ComposeAggregateTestCheckFunc(
					// Terraform did not create this database's credentials.
					resource.TestCheckResourceAttr("stackblaze_app.web", "postgresql.0.password", ""),
					func(*terraform.State) error {
						live, _, err := testAccLiveAddons(project)
						if err != nil {
							return err
						}
						if len(live) != 1 || live[0] != instance {
							return fmt.Errorf("app attached %v, want the kept %s", live, instance)
						}
						inst, err := testAccPhaseAddons(project)
						if err != nil {
							return err
						}
						if len(inst) != 1 {
							return fmt.Errorf("environment add-ons %v: a second database was created", inst)
						}
						out, ok, err := testAccPsql(project, instance, "SELECT note FROM kept")
						if ok && (err != nil || out != "survives the app") {
							return fmt.Errorf("row after re-attach: %v: %q", err, out)
						}
						return nil
					},
				),
			},
			// Clean-up: without keep_on_destroy the post-test destroy deletes the add-on.
			{
				Config: testAccKeepConfig(project, true, false),
			},
		},
	})
}
