package provider

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
)

// Acceptance tests run real applies against a StackBlaze API. They are off
// unless TF_ACC is set, and need STACKBLAZE_API_URL and STACKBLAZE_TOKEN for
// an org with IaC available. Every test creates its own project named
// tf-acc-<random> and destroys it at the end.
//
//	TF_ACC=1 STACKBLAZE_API_URL=https://... STACKBLAZE_TOKEN=sb_pat_... go test ./internal/provider -run TestAcc -v -timeout 30m

var testAccProtoV6ProviderFactories = map[string]func() (tfprotov6.ProviderServer, error){
	"stackblaze": providerserver.NewProtocol6WithError(New("test")()),
}

func testAccPreCheck(t *testing.T) {
	t.Helper()
	for _, v := range []string{"STACKBLAZE_API_URL", "STACKBLAZE_TOKEN"} {
		if os.Getenv(v) == "" {
			t.Fatalf("%s must be set for acceptance tests", v)
		}
	}
}

// testAccClient talks to the same API as the provider under test, for
// changes made "outside Terraform" and for checking live state.
func testAccClient() *Client {
	return NewClient(os.Getenv("STACKBLAZE_API_URL"), os.Getenv("STACKBLAZE_TOKEN"))
}

func testAccProjectName() string {
	return "tf-acc-" + acctest.RandStringFromCharSet(6, "abcdefghijklmnopqrstuvwxyz0123456789")
}

// testAccGetApp returns the live app CR.
func testAccGetApp(pipeline, phase, app string) (map[string]any, error) {
	var out map[string]any
	err := testAccClient().do("GET", fmt.Sprintf("/api/apps/%s/%s/%s", escape(pipeline), escape(phase), escape(app)), nil, &out)
	return out, err
}

// testAccScaleApp changes web.replicaCount the way the dashboard does: a PUT
// of the live spec at its resourceVersion.
func testAccScaleApp(pipeline, phase, app string, replicas int) error {
	cr, err := testAccGetApp(pipeline, phase, app)
	if err != nil {
		return err
	}
	spec, _ := cr["spec"].(map[string]any)
	meta, _ := cr["metadata"].(map[string]any)
	if spec == nil || meta == nil {
		return fmt.Errorf("app %s/%s/%s has no spec", pipeline, phase, app)
	}
	spec["web"] = map[string]any{"replicaCount": replicas}
	rv := fmt.Sprint(meta["resourceVersion"])
	return testAccClient().do("PUT", fmt.Sprintf("/api/apps/%s/%s/%s/%s", escape(pipeline), escape(phase), escape(app), escape(rv)), spec, nil)
}

func testAccLiveReplicas(pipeline, phase, app string) (string, error) {
	cr, err := testAccGetApp(pipeline, phase, app)
	if err != nil {
		return "", err
	}
	spec, _ := cr["spec"].(map[string]any)
	web, _ := spec["web"].(map[string]any)
	return fmt.Sprint(web["replicaCount"]), nil
}

// testAccRetryConflict retries a write that hits the API's transient 409
// CONFLICT ("the object has been modified since it was read"), which a
// pipeline update right after another one can get.
func testAccRetryConflict(f func() error) error {
	var err error
	for i := 0; i < 6; i++ {
		if err = f(); err == nil {
			return nil
		}
		if ae, ok := err.(*apiError); !ok || ae.Status != 409 {
			return err
		}
		time.Sleep(5 * time.Second)
	}
	return err
}
