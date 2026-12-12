package provider

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// appValue builds an app object with the given number of email blocks and
// postgresql blocks (credentials known).
func appValue(t *testing.T, typ tftypes.Type, emails, pgs int) tftypes.Value {
	t.Helper()
	obj := typ.(tftypes.Object)
	emailType := obj.AttributeTypes["email"].(tftypes.List)
	pgType := obj.AttributeTypes["postgresql"].(tftypes.List)
	var e, p []tftypes.Value
	for i := 0; i < emails; i++ {
		e = append(e, objectValue(emailType.ElementType, nil))
	}
	for i := 0; i < pgs; i++ {
		p = append(p, objectValue(pgType.ElementType, map[string]tftypes.Value{
			"password":           tftypes.NewValue(tftypes.String, "pw"),
			"superuser_password": tftypes.NewValue(tftypes.String, "su"),
		}))
	}
	return objectValue(typ, map[string]tftypes.Value{
		"id":         tftypes.NewValue(tftypes.String, "acme/production/web"),
		"pipeline":   tftypes.NewValue(tftypes.String, "acme"),
		"phase":      tftypes.NewValue(tftypes.String, "production"),
		"name":       tftypes.NewValue(tftypes.String, "web"),
		"spec_json":  tftypes.NewValue(tftypes.String, `{"web":{"replicaCount":1}}`),
		"email":      tftypes.NewValue(emailType, e),
		"postgresql": tftypes.NewValue(pgType, p),
		"mariadb":    tftypes.NewValue(obj.AttributeTypes["mariadb"], []tftypes.Value{}),
		"valkey":     tftypes.NewValue(obj.AttributeTypes["valkey"], []tftypes.Value{}),
		"s3":         tftypes.NewValue(obj.AttributeTypes["s3"], []tftypes.Value{}),
	})
}

// updateBody runs Update from prior to plan against a fake API and returns
// the apply body it sent.
func updateBody(t *testing.T, priorEmails, priorPGs, planEmails, planPGs int) map[string]any {
	t.Helper()
	srv, calls := fakeAddonAPI(t, `{"sharedAddons":["web-postgresql-ab12"]}`,
		`{"phases":[{"name":"production","sharedAddons":[{"instance":"web-postgresql-ab12","kind":"Cluster"}]}]}`)
	ctx := context.Background()
	r := &appResource{client: NewClient(srv.URL, "sb_pat_x")}
	var sresp resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &sresp)
	typ := sresp.Schema.Type().TerraformType(ctx)
	req := resource.UpdateRequest{
		Plan:  tfsdk.Plan{Schema: sresp.Schema, Raw: appValue(t, typ, planEmails, planPGs)},
		State: tfsdk.State{Schema: sresp.Schema, Raw: appValue(t, typ, priorEmails, priorPGs)},
	}
	resp := resource.UpdateResponse{State: tfsdk.State{Schema: sresp.Schema, Raw: tftypes.NewValue(typ, nil)}}
	r.Update(ctx, req, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("update: %v", resp.Diagnostics)
	}
	for _, c := range *calls {
		if c.method == "POST" {
			var body map[string]any
			if err := json.Unmarshal([]byte(c.body), &body); err != nil {
				t.Fatal(err)
			}
			return body
		}
	}
	t.Fatal("no apply call")
	return nil
}

func kinds(body map[string]any) []string {
	out := []string{}
	for _, a := range body["addons"].([]any) {
		out = append(out, a.(map[string]any)["kind"].(string))
	}
	return out
}

func TestUpdateSendsAddonsSoRemovalsApply(t *testing.T) {
	// Email removed, nothing else: `addons: []`, so the API unlinks Email.
	b := updateBody(t, 1, 0, 0, 0)
	if a, ok := b["addons"]; !ok || len(a.([]any)) != 0 {
		t.Fatalf("addons = %v (present %v), want []", a, ok)
	}
	// Email removed, database kept: the database entry is sent, Email isn't.
	b = updateBody(t, 1, 1, 0, 1)
	if k := kinds(b); len(k) != 1 || k[0] != "Cluster" {
		t.Fatalf("kinds = %v, want [Cluster]", k)
	}
	// Email added to an app with a database: both are sent.
	b = updateBody(t, 0, 1, 1, 1)
	if k := kinds(b); len(k) != 2 || k[0] != "Cluster" || k[1] != "Smtp" {
		t.Fatalf("kinds = %v, want [Cluster Smtp]", k)
	}
}

// An app that never had typed add-ons keeps leaving `addons` alone (spec_json
// owns it), so dashboard-attached add-ons are untouched.
func TestUpdateWithoutTypedAddonsOmitsAddons(t *testing.T) {
	b := updateBody(t, 0, 0, 0, 0)
	if _, ok := b["addons"]; ok {
		t.Fatalf("addons sent: %v", b["addons"])
	}
}
