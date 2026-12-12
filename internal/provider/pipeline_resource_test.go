package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// applyServer answers POST /api/pipelines/<p>/apply with status/body and
// records the request's raw query.
func applyServer(t *testing.T, status int, body string, gotQuery *string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/pipelines/acme/apply" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		*gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// runUpdate drives pipelineResource.Update through the framework types, as
// Terraform would on `terraform apply`.
func runUpdate(t *testing.T, endpoint string, confirm bool) diag.Diagnostics {
	t.Helper()
	ctx := context.Background()
	r := &pipelineResource{client: NewClient(endpoint, "sb_pat_x")}

	var sresp resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &sresp)
	typ := sresp.Schema.Type().TerraformType(ctx)
	raw := tftypes.NewValue(typ, map[string]tftypes.Value{
		"id":                   tftypes.NewValue(tftypes.String, "acme"),
		"name":                 tftypes.NewValue(tftypes.String, "acme"),
		"spec_json":            tftypes.NewValue(tftypes.String, `{"phases":[{"name":"production","enabled":true}]}`),
		"confirm_phase_delete": tftypes.NewValue(tftypes.Bool, confirm),
	})
	req := resource.UpdateRequest{Plan: tfsdk.Plan{Schema: sresp.Schema, Raw: raw}}
	resp := resource.UpdateResponse{State: tfsdk.State{Schema: sresp.Schema, Raw: tftypes.NewValue(typ, nil)}}
	r.Update(ctx, req, &resp)
	return resp.Diagnostics
}

const deleteConflict = `{
  "statusCode": 409,
  "code": "PHASE_NAMESPACE_NOT_EMPTY",
  "message": "Phase dev on cluster east holds 3 pods. Nothing was changed.",
  "phases": [
    {"phase": "dev", "kind": "delete", "cluster": "east", "namespace": "acme-dev", "pods": 3, "pvcs": 1, "apps": 2},
    {"phase": "qa", "kind": "delete", "cluster": "east", "namespace": "acme-qa", "error": "cluster unreachable"}
  ],
  "confirmable": true
}`

func TestUpdateConflictDeleteSuggestsConfirm(t *testing.T) {
	var q string
	srv := applyServer(t, http.StatusConflict, deleteConflict, &q)
	diags := runUpdate(t, srv.URL, false)
	if !diags.HasError() || len(diags) != 1 {
		t.Fatalf("expected one error diagnostic, got %v", diags)
	}
	d := diags[0]
	if d.Summary() != "Environments still have workloads" {
		t.Fatalf("summary = %q", d.Summary())
	}
	for _, want := range []string{
		"dev (cluster east, namespace acme-dev): 2 apps, 3 pods, 1 PVC",
		"qa (cluster east, namespace acme-qa): could not be checked: cluster unreachable",
		"Set confirm_phase_delete = true to delete these environments and everything in their namespaces.",
	} {
		if !strings.Contains(d.Detail(), want) {
			t.Errorf("detail missing %q:\n%s", want, d.Detail())
		}
	}
	if strings.Contains(q, "confirmPhaseDelete") {
		t.Errorf("confirmPhaseDelete sent without opt-in: %q", q)
	}
}

func TestUpdateConfirmSendsQueryParam(t *testing.T) {
	var q string
	srv := applyServer(t, http.StatusCreated, `{"dryRun":false,"action":"updated","name":"acme"}`, &q)
	if diags := runUpdate(t, srv.URL, true); diags.HasError() {
		t.Fatalf("unexpected diagnostics: %v", diags)
	}
	if q != "dryRun=false&confirmPhaseDelete=true" {
		t.Fatalf("query = %q, want dryRun=false&confirmPhaseDelete=true", q)
	}
}

func TestUpdateConflictMoveHasNoConfirmHint(t *testing.T) {
	var q string
	srv := applyServer(t, http.StatusConflict, `{
  "statusCode": 409,
  "code": "PHASE_NAMESPACE_NOT_EMPTY",
  "message": "Phase dev moves from east to west but holds 1 pod. Nothing was changed.",
  "phases": [
    {"phase": "dev", "kind": "move", "cluster": "east", "to": "west", "namespace": "acme-dev", "pods": 1}
  ]
}`, &q)
	diags := runUpdate(t, srv.URL, true)
	if !diags.HasError() {
		t.Fatal("expected an error diagnostic")
	}
	d := diags[0]
	if d.Summary() != "Environments still have workloads" {
		t.Fatalf("summary = %q", d.Summary())
	}
	if !strings.Contains(d.Detail(), "dev → west (cluster east, namespace acme-dev): 1 pod") {
		t.Errorf("detail missing move line:\n%s", d.Detail())
	}
	if !strings.Contains(d.Detail(), "Move or delete the workloads first; environments can't move to another cluster while their namespace has workloads.") {
		t.Errorf("detail missing move hint:\n%s", d.Detail())
	}
	if strings.Contains(d.Detail(), "confirm_phase_delete") {
		t.Errorf("move detail must not suggest confirm_phase_delete:\n%s", d.Detail())
	}
}

// Other 409s keep the generic "Updating pipeline" error with the server message.
func TestUpdateOtherConflictIsGeneric(t *testing.T) {
	var q string
	srv := applyServer(t, http.StatusConflict, `{"statusCode":409,"code":"REGION_UNAVAILABLE","message":"no zone"}`, &q)
	diags := runUpdate(t, srv.URL, false)
	if !diags.HasError() {
		t.Fatal("expected an error diagnostic")
	}
	if diags[0].Summary() != "Updating pipeline" || !strings.Contains(diags[0].Detail(), "HTTP 409: no zone") {
		t.Fatalf("got %q / %q", diags[0].Summary(), diags[0].Detail())
	}
}
