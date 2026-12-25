package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func liveSpec(t *testing.T, s string) map[string]any {
	t.Helper()
	v, err := decodeJSON(s)
	if err != nil {
		t.Fatal(err)
	}
	return v.(map[string]any)
}

// The live app as GET returns it on dev: minted name, injected PORT, masked
// env values, and fields the server fills in (ingress, podsize, ...).
const liveApp = `{
  "configRevisionId": "abc", "deploymentstrategy": "docker", "displayName": "web",
  "enableServiceLinks": false,
  "image": {"containerPort": 80, "repository": "nginxdemos/hello", "tag": "latest"},
  "ingress": {"enabled": true, "hosts": [{"host": "web-auej.example", "paths": [{"path": "/"}]}]},
  "installName": "web", "name": "web-auej", "phase": "production", "pipeline": "acme",
  "podsize": {"name": "custom", "resources": {"limits": {"cpu": "4"}}},
  "tenantId": "t1", "web": {"replicaCount": 1},
  "envVars": [
    {"name": "LOG_LEVEL", "value": "********", "masked": true},
    {"name": "PORT", "value": "********", "masked": true}
  ]
}`

const declaredApp = `{"deploymentstrategy":"docker","envVars":[{"name":"LOG_LEVEL","value":"info"}],` +
	`"image":{"containerPort":80,"repository":"nginxdemos/hello","tag":"latest"},"web":{"replicaCount":1}}`

func TestReconcileUnchangedKeepsPriorBytes(t *testing.T) {
	// Whitespace and key order differ from canonical form on purpose: an
	// unchanged spec must come back byte for byte.
	prior := "{ \"web\": {\"replicaCount\": 1}, \"deploymentstrategy\": \"docker\",\n" +
		"\"image\": {\"tag\": \"latest\", \"repository\": \"nginxdemos/hello\", \"containerPort\": 80},\n" +
		"\"envVars\": [{\"name\": \"LOG_LEVEL\", \"value\": \"info\"}], \"name\": \"web\" }"
	got, err := reconcileSpec(prior, liveSpec(t, liveApp), appIdentityKeys)
	if err != nil {
		t.Fatal(err)
	}
	if got != prior {
		t.Fatalf("unchanged spec rewritten:\n%s", got)
	}
}

func TestReconcileReplicaDrift(t *testing.T) {
	live := liveSpec(t, liveApp)
	live["web"] = map[string]any{"replicaCount": json.Number("3")}
	got, err := reconcileSpec(declaredApp, live, appIdentityKeys)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"deploymentstrategy":"docker","envVars":[{"name":"LOG_LEVEL","value":"info"}],` +
		`"image":{"containerPort":80,"repository":"nginxdemos/hello","tag":"latest"},"web":{"replicaCount":3}}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestReconcileNamedLists(t *testing.T) {
	cases := []struct {
		name, declared, live, want string
	}{
		{
			name:     "entry removed out of band is dropped",
			declared: `{"envVars":[{"name":"A","value":"1"},{"name":"B","value":"2"}]}`,
			live:     `{"envVars":[{"name":"B","value":"********","masked":true},{"name":"PORT","value":"********"}]}`,
			want:     `{"envVars":[{"name":"B","value":"2"}]}`,
		},
		{
			name:     "env vars written by add-ons are not drift",
			declared: `{"envVars":[{"name":"A","value":"1"}]}`,
			live:     `{"envVars":[{"name":"A","value":"********"},{"name":"PGHOST","value":"********","masked":true}]}`,
			want:     `{"envVars":[{"name":"A","value":"1"}]}`,
		},
		{
			name:     "phase added out of band is appended",
			declared: `{"phases":[{"name":"production"}]}`,
			live:     `{"phases":[{"name":"production"},{"name":"staging","enabled":true}]}`,
			want:     `{"phases":[{"name":"production"},{"enabled":true,"name":"staging"}]}`,
		},
		{
			name:     "server-injected PORT alone is no drift",
			declared: `{"envVars":[]}`,
			live:     `{"envVars":[{"name":"PORT","value":"********"}]}`,
			want:     `{"envVars":[]}`,
		},
		{
			name:     "phase field drift, server phase fields ignored",
			declared: `{"phases":[{"name":"production","enabled":true}]}`,
			live:     `{"phases":[{"name":"production","enabled":false,"context":"c1","canvasGroups":[]}]}`,
			want:     `{"phases":[{"enabled":false,"name":"production"}]}`,
		},
		{
			name:     "declared order kept when live order differs",
			declared: `{"phases":[{"name":"b"},{"name":"a"}]}`,
			live:     `{"phases":[{"name":"a","context":"x"},{"name":"b"}]}`,
			want:     `{"phases":[{"name":"b"},{"name":"a"}]}`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := reconcileSpec(c.declared, liveSpec(t, c.live), pipelineIdentityKeys)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("got  %s\nwant %s", got, c.want)
			}
		})
	}
}

func TestReconcileScalarsAndMissing(t *testing.T) {
	cases := []struct {
		name, declared, live, want string
	}{
		{"number vs string is equal", `{"image":{"containerPort":80}}`, `{"image":{"containerPort":"80"}}`, `{"image":{"containerPort":80}}`},
		{"missing live key keeps declared", `{"worker":{"replicaCount":0}}`, `{}`, `{"worker":{"replicaCount":0}}`},
		{"null live key keeps declared", `{"reviewapps":false}`, `{"reviewapps":null}`, `{"reviewapps":false}`},
		{"masked credential keeps declared", `{"addons":[{"pw":"s3cret"}]}`, `{"addons":[{"pw":"********"}]}`, `{"addons":[{"pw":"s3cret"}]}`},
		{"masked part of a command keeps declared", `{"image":{"command":["sh","-c","A_KEY=k1 B_KEY=k2 run"]}}`, `{"image":{"command":["sh","-c","A_KEY=******** B_KEY=******** run"]}}`, `{"image":{"command":["sh","-c","A_KEY=k1 B_KEY=k2 run"]}}`},
		{"masked argument of a command keeps declared", `{"image":{"command":["app","--token","k1"]}}`, `{"image":{"command":["app","--token","********"]}}`, `{"image":{"command":["app","--token","k1"]}}`},
		{"change around a masked part is drift", `{"preDeployCommand":"A_KEY=k1 run"}`, `{"preDeployCommand":"A_KEY=******** run --fast"}`, `{"preDeployCommand":"A_KEY=******** run --fast"}`},
		{"a mask where nothing was declared is drift", `{"preDeployCommand":"A_KEY= run"}`, `{"preDeployCommand":"A_KEY=******** run"}`, `{"preDeployCommand":"A_KEY=******** run"}`},
		{"bool drift", `{"reviewapps":false}`, `{"reviewapps":true}`, `{"reviewapps":true}`},
		{"unnamed list length change takes live", `{"x":[1,2]}`, `{"x":[1,2,3]}`, `{"x":[1,2,3]}`},
		{"type change takes live", `{"x":{"a":1}}`, `{"x":"str"}`, `{"x":"str"}`},
		{"server bookkeeping never compared", `{"resourceVersion":"1"}`, `{"resourceVersion":"2"}`, `{"resourceVersion":"1"}`},
		{"identity never compared", `{"name":"web"}`, `{"name":"web-a1b2"}`, `{"name":"web"}`},
		{"large integers stay exact", `{"n":12345678901234567890}`, `{"n":12345678901234567890}`, `{"n":12345678901234567890}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := reconcileSpec(c.declared, liveSpec(t, c.live), appIdentityKeys)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("got  %s\nwant %s", got, c.want)
			}
		})
	}
}

func TestImportedSpecStripsServerFields(t *testing.T) {
	got, err := importedSpec(liveSpec(t, liveApp), appIdentityKeys, nil)
	if err != nil {
		t.Fatal(err)
	}
	spec := liveSpec(t, got)
	for _, k := range []string{"name", "pipeline", "phase", "displayName", "installName", "tenantId", "configRevisionId"} {
		if _, ok := spec[k]; ok {
			t.Errorf("imported spec keeps %q", k)
		}
	}
	env := spec["envVars"].([]any)
	if len(env) != 1 || entryName(env[0]) != "LOG_LEVEL" {
		t.Errorf("imported envVars = %v, want LOG_LEVEL only", env)
	}
	if spec["web"] == nil || spec["image"] == nil {
		t.Errorf("imported spec lost declared fields: %s", got)
	}

	pl, err := importedSpec(pipelineLiveForImport(liveSpec(t,
		`{"name":"acme","tenantId":"t","resourceVersion":"r","regionSlug":"us","deploymentstrategy":"docker",`+
			`"phases":[{"name":"production","enabled":true,"context":"c1","canvasGroups":[{"name":"g"}],"ingressController":"haproxy"}]}`)),
		pipelineIdentityKeys, pipelineImportDrop)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"deploymentstrategy":"docker","phases":[{"context":"c1","enabled":true,"name":"production"}]}`; pl != want {
		t.Fatalf("pipeline import got  %s\nwant %s", pl, want)
	}
}

// readApp drives appResource.Read against a fake API serving spec.
func readApp(t *testing.T, prior string, status int, body string) (tfsdk.State, bool) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/apps/acme/production/web" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	ctx := context.Background()
	r := &appResource{client: NewClient(srv.URL, "sb_pat_x")}
	var sresp resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &sresp)
	typ := sresp.Schema.Type().TerraformType(ctx)
	spec := tftypes.NewValue(tftypes.String, nil)
	if prior != "" {
		spec = tftypes.NewValue(tftypes.String, prior)
	}
	raw := objectValue(typ, map[string]tftypes.Value{
		"id":        tftypes.NewValue(tftypes.String, "acme/production/web"),
		"pipeline":  tftypes.NewValue(tftypes.String, "acme"),
		"phase":     tftypes.NewValue(tftypes.String, "production"),
		"name":      tftypes.NewValue(tftypes.String, "web"),
		"spec_json": spec,
	})
	state := tfsdk.State{Schema: sresp.Schema, Raw: raw}
	resp := resource.ReadResponse{State: state}
	r.Read(ctx, resource.ReadRequest{State: state}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("read: %v", resp.Diagnostics)
	}
	return resp.State, !resp.State.Raw.IsNull()
}

func TestAppReadReflectsDrift(t *testing.T) {
	live := liveSpec(t, liveApp)
	live["web"] = map[string]any{"replicaCount": 3}
	b, _ := json.Marshal(map[string]any{"spec": live})
	st, ok := readApp(t, declaredApp, 200, string(b))
	if !ok {
		t.Fatal("resource removed")
	}
	var m appModel
	st.Get(context.Background(), &m)
	if got := liveSpec(t, m.SpecJSON.ValueString())["web"].(map[string]any)["replicaCount"]; got != json.Number("3") {
		t.Fatalf("replicaCount in state = %v, want 3", got)
	}
}

func TestAppReadUnchangedAndGone(t *testing.T) {
	b, _ := json.Marshal(map[string]any{"spec": liveSpec(t, liveApp)})
	st, _ := readApp(t, declaredApp, 200, string(b))
	var m appModel
	st.Get(context.Background(), &m)
	if m.SpecJSON.ValueString() != declaredApp {
		t.Fatalf("unchanged app rewritten: %s", m.SpecJSON.ValueString())
	}
	if _, ok := readApp(t, declaredApp, 404, `{"message":"not found"}`); ok {
		t.Fatal("404 must remove the resource")
	}
	if _, ok := readApp(t, declaredApp, 200, ``); ok {
		t.Fatal("empty body must remove the resource")
	}
}

func TestAppImportPopulatesSpec(t *testing.T) {
	b, _ := json.Marshal(map[string]any{"spec": liveSpec(t, liveApp)})
	st, _ := readApp(t, "", 200, string(b))
	var m appModel
	st.Get(context.Background(), &m)
	spec := liveSpec(t, m.SpecJSON.ValueString())
	if spec["image"] == nil || spec["name"] != nil {
		t.Fatalf("imported spec_json = %s", m.SpecJSON.ValueString())
	}
}

// The pipeline read prefers the dry-run's current spec and falls back to
// GET when the dry-run is refused (IaC off, read-only token).
func TestPipelineReadDryRunAndFallback(t *testing.T) {
	for _, dryStatus := range []int{200, 403} {
		var paths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.Method+" "+r.URL.Path)
			if r.Method == http.MethodPost {
				w.WriteHeader(dryStatus)
				if dryStatus == 200 {
					_, _ = w.Write([]byte(`{"dryRun":true,"exists":true,"current":{"name":"acme","reviewapps":true,"phases":[{"name":"production","enabled":true,"context":"c"}]}}`))
				} else {
					_, _ = w.Write([]byte(`{"message":"IaC is not enabled"}`))
				}
				return
			}
			_, _ = w.Write([]byte(`{"name":"acme","reviewapps":true,"phases":[{"name":"production","enabled":true}]}`))
		}))
		ctx := context.Background()
		r := &pipelineResource{client: NewClient(srv.URL, "sb_pat_x")}
		var sresp resource.SchemaResponse
		r.Schema(ctx, resource.SchemaRequest{}, &sresp)
		typ := sresp.Schema.Type().TerraformType(ctx)
		raw := tftypes.NewValue(typ, map[string]tftypes.Value{
			"id":                   tftypes.NewValue(tftypes.String, "acme"),
			"name":                 tftypes.NewValue(tftypes.String, "acme"),
			"spec_json":            tftypes.NewValue(tftypes.String, `{"phases":[{"enabled":true,"name":"production"}],"reviewapps":false}`),
			"confirm_phase_delete": tftypes.NewValue(tftypes.Bool, false),
		})
		state := tfsdk.State{Schema: sresp.Schema, Raw: raw}
		resp := resource.ReadResponse{State: state}
		r.Read(ctx, resource.ReadRequest{State: state}, &resp)
		srv.Close()
		if resp.Diagnostics.HasError() {
			t.Fatalf("dry-run %d: %v", dryStatus, resp.Diagnostics)
		}
		var m pipelineModel
		resp.State.Get(ctx, &m)
		if want := `{"phases":[{"enabled":true,"name":"production"}],"reviewapps":true}`; m.SpecJSON.ValueString() != want {
			t.Fatalf("dry-run %d: spec_json = %s, want %s", dryStatus, m.SpecJSON.ValueString(), want)
		}
		wantCalls := 1
		if dryStatus != 200 {
			wantCalls = 2
		}
		if len(paths) != wantCalls {
			t.Fatalf("dry-run %d: calls = %v", dryStatus, paths)
		}
	}
}

func TestReconcileAddonsByPresence(t *testing.T) {
	pg := `{"kind":"Cluster","resourceDefinitions":{"Cluster":{"kind":"Cluster","metadata":{"name":"web-postgresql"},"spec":{"instances":1}},` +
		`"appUserSecret":{"kind":"Secret","metadata":{"name":"web-postgresql-app"}}}}`
	vk := `{"kind":"Valkey","resourceDefinitions":{"Valkey":{"kind":"Valkey","metadata":{"name":"web-valkey"}}}}`
	smtp := `{"kind":"Smtp","resourceDefinitions":{}}`
	declared := `{"addons":[` + pg + `,` + vk + `,` + smtp + `]}`
	cases := []struct{ name, live, want string }{
		// What dev returns after apply: addons moved to the environment.
		{"all attached", `{"addons":[],"sharedAddons":["web-postgresql-l7tw","web-valkey-ab12"]}`, declared},
		{"still app-level", `{"addons":[` + pg + `,` + vk + `]}`, declared},
		{"one detached", `{"addons":[],"sharedAddons":["web-valkey-ab12"]}`, `{"addons":[` + vk + `,` + smtp + `]}`},
		{"a different add-on with a longer name is not a match", `{"sharedAddons":["web-postgresql-replica-x1y2","web-valkey"]}`, `{"addons":[` + vk + `,` + smtp + `]}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := reconcileSpec(declared, liveSpec(t, c.live), appIdentityKeys)
			if err != nil {
				t.Fatal(err)
			}
			want := c.want
			if want != declared {
				v, _ := decodeJSON(want)
				want, _ = canonicalJSON(v)
			}
			if got != want {
				t.Fatalf("got  %s\nwant %s", got, want)
			}
		})
	}
}

// objectValue builds an object of typ from vals, null for the rest.
func objectValue(typ tftypes.Type, vals map[string]tftypes.Value) tftypes.Value {
	obj := typ.(tftypes.Object)
	all := make(map[string]tftypes.Value, len(obj.AttributeTypes))
	for k, t := range obj.AttributeTypes {
		if v, ok := vals[k]; ok {
			all[k] = v
		} else {
			all[k] = tftypes.NewValue(t, nil)
		}
	}
	return tftypes.NewValue(typ, all)
}
