package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// roundTrip turns an expanded entry into what the API receives.
func roundTrip(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	out, err := decodeJSON(string(b))
	if err != nil {
		t.Fatal(err)
	}
	return out.(map[string]any)
}

func dig(m map[string]any, keys ...string) any {
	var cur any = m
	for _, k := range keys {
		cm, _ := cur.(map[string]any)
		cur = cm[k]
	}
	return cur
}

func TestPostgresqlExpansion(t *testing.T) {
	m := postgresqlModel{Database: types.StringValue("shop"), Username: types.StringValue("shop"),
		Password: types.StringValue("pw1"), SuperuserPassword: types.StringValue("pw2")}
	e := roundTrip(t, m.expand("web"))
	if e["kind"] != "Cluster" || addonName(e) != "web-postgresql" {
		t.Fatalf("kind/name = %v/%q", e["kind"], addonName(e))
	}
	rd := e["resourceDefinitions"].(map[string]any)
	checks := map[string]any{
		"Cluster.apiVersion":                        "postgresql.cnpg.io/v1",
		"Cluster.spec.imageName":                    "ghcr.io/cloudnative-pg/postgresql:16",
		"Cluster.spec.storage.storageClass":         "smart",
		"Cluster.spec.storage.size":                 "1Gi",
		"Cluster.spec.bootstrap.initdb.database":    "shop",
		"Cluster.spec.bootstrap.initdb.owner":       "shop",
		"Cluster.spec.bootstrap.initdb.secret.name": "web-postgresql-app",
		"Cluster.spec.superuserSecret.name":         "web-postgresql-superuser",
		"appUserSecret.metadata.name":               "web-postgresql-app",
		"appUserSecret.stringData.username":         "shop",
		"appUserSecret.stringData.password":         "pw1",
		"superuserSecret.stringData.username":       "postgres",
		"superuserSecret.stringData.password":       "pw2",
		"Cluster.spec.instances":                    json.Number("1"),
	}
	for p, want := range checks {
		if got := dig(rd, strings.Split(p, ".")...); got != want {
			t.Errorf("%s = %v, want %v", p, got, want)
		}
	}
	if errs := validateRawAddons(map[string]any{"addons": []any{e}}); len(errs) != 0 {
		t.Errorf("expanded entry fails validation: %v", errs)
	}
}

func TestOtherExpansionsAreComplete(t *testing.T) {
	cases := []struct {
		entry      map[string]any
		kind, name string
	}{
		{mariadbModel{Password: types.StringValue("a"), RootPassword: types.StringValue("b")}.expand("web"), "MariaDB", "web-mariadb"},
		{valkeyModel{Name: types.StringValue("cache")}.expand("web"), "Valkey", "web-cache"},
		{s3Model{AccessKey: types.StringValue("a"), SecretKey: types.StringValue("b")}.expand("web"), "Tenant", "web-s3"},
	}
	for _, c := range cases {
		e := roundTrip(t, c.entry)
		if e["kind"] != c.kind || addonName(e) != c.name {
			t.Errorf("%s: kind/name = %v/%q, want %s", c.kind, e["kind"], addonName(e), c.name)
		}
		if errs := validateRawAddons(map[string]any{"addons": []any{e}}); len(errs) != 0 {
			t.Errorf("%s: expanded entry fails validation: %v", c.kind, errs)
		}
	}
	md := roundTrip(t, mariadbModel{Version: types.StringValue("11.4")}.expand("web"))
	if got := dig(md, "resourceDefinitions", "MariaDB", "spec", "image"); got != "mariadb:11.4" {
		t.Errorf("mariadb image = %v", got)
	}
	em := emailModel{Env: types.MapValueMust(types.StringType, map[string]attr.Value{"MAIL_HOST": types.StringValue("$(SMTP_HOST)")})}
	e := roundTrip(t, em.expand())
	if e["kind"] != "Smtp" || e["id"] != "kubero-smtp" {
		t.Errorf("email entry = %v", e)
	}
	if env := e["env"].([]any); len(env) != 1 || entryName(env[0]) != "MAIL_HOST" {
		t.Errorf("email env = %v", e["env"])
	}
}

func TestValidateRawAddons(t *testing.T) {
	full := `{"kind":"Cluster","resourceDefinitions":{"Cluster":{"apiVersion":"postgresql.cnpg.io/v1","kind":"Cluster","metadata":{"name":"db"}}}}`
	cases := []struct {
		addons string
		want   string // substring of the single error, "" for none
	}{
		{`[{"kind":"postgresql"}]`, "Use a `postgresql {}` block"},
		{`[{"kind":"redis"}]`, "Use a `valkey {}` block"},
		{`[{"kind":"Cluster"}]`, "is incomplete"},
		{`[{"kind":"Cluster","resourceDefinitions":{"Cluster":{"kind":"Cluster","metadata":{}}}}]`, "is incomplete"},
		{`[{"name":"x"}]`, "has no `kind`"},
		{`["postgresql"]`, "is not an object"},
		{`{"kind":"Cluster"}`, "must be a list"},
		{`[{"kind":"Cluster","resourceDefinitions":{"Cluster":{"apiVersion":"v1","kind":"Cluster","metadata":{"name":"{{STACKBLAZE_APP_NAME}}-db"}}}}]`, "template token"},
		{`[{"kind":"Smtp","id":"kubero-smtp","resourceDefinitions":{}}]`, ""},
		{`[` + full + `]`, ""},
		{`[]`, ""},
	}
	for _, c := range cases {
		spec := liveSpec(t, `{"addons":`+c.addons+`}`)
		errs := validateRawAddons(spec)
		if c.want == "" {
			if len(errs) != 0 {
				t.Errorf("%s: unexpected %v", c.addons, errs)
			}
			continue
		}
		if len(errs) != 1 || !strings.Contains(errs[0], c.want) {
			t.Errorf("%s: errors %v, want one containing %q", c.addons, errs, c.want)
		}
	}
}

func TestGenerateCredential(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		s, err := generateCredential()
		if err != nil {
			t.Fatal(err)
		}
		if len(s) != addonCredentialLength || strings.Trim(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789") != "" {
			t.Fatalf("bad credential %q", s)
		}
		if seen[s] {
			t.Fatal("duplicate credential")
		}
		seen[s] = true
	}
	// An existing credential is kept.
	v := types.StringValue("keep")
	if err := fillCredential(&v); err != nil || v.ValueString() != "keep" {
		t.Fatalf("fillCredential replaced an existing value: %v", v)
	}
	u := types.StringUnknown()
	if err := fillCredential(&u); err != nil || len(u.ValueString()) != addonCredentialLength {
		t.Fatalf("fillCredential left %v", u)
	}
}

func TestRemovedTypedNames(t *testing.T) {
	prior := appModel{Name: types.StringValue("web"),
		Postgresql: []postgresqlModel{{}, {Name: types.StringValue("reports")}},
		Valkey:     []valkeyModel{{}}}
	plan := appModel{Name: types.StringValue("web"),
		Postgresql: []postgresqlModel{{Name: types.StringValue("reports")}}}
	got := removedTypedNames(prior, plan)
	if strings.Join(got, ",") != "web-postgresql,web-valkey" {
		t.Fatalf("removed = %v", got)
	}
}

func TestAddonAttached(t *testing.T) {
	for _, c := range []struct {
		inst string
		want bool
	}{
		{"web-postgresql", true}, {"web-postgresql-l7tw", true},
		{"web-postgresql-replica", false}, {"web-postgresql-L7TW", false}, {"web-postgresql-l7tw9", false},
	} {
		if got := addonAttached("web-postgresql", []string{c.inst}); got != c.want {
			t.Errorf("%s: %v, want %v", c.inst, got, c.want)
		}
	}
}

type recorded struct{ method, path, body string }

// fakeAddonAPI serves the app and pipeline reads used by add-on removal and
// re-attach, and records writes. The first DELETE of an add-on answers 409
// (still in use) to exercise the wait.
func fakeAddonAPI(t *testing.T, appSpec, pipeline string) (*httptest.Server, *[]recorded) {
	t.Helper()
	old := addonRemoveRetry
	addonRemoveRetry = 10 * time.Millisecond
	t.Cleanup(func() { addonRemoveRetry = old })
	var mu sync.Mutex
	var calls []recorded
	deletes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, recorded{r.Method, r.URL.RequestURI(), string(b)})
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/apps/acme/production/web":
			_, _ = w.Write([]byte(`{"spec":` + appSpec + `}`))
		case r.Method == "GET" && r.URL.Path == "/api/pipelines/acme":
			_, _ = w.Write([]byte(pipeline))
		case r.Method == "DELETE" && strings.Contains(r.URL.Path, "/shared-addons/"):
			deletes++
			if deletes == 1 {
				w.WriteHeader(409)
				_, _ = w.Write([]byte(`{"statusCode":409,"message":"still used by web"}`))
				return
			}
			_, _ = w.Write([]byte(`{"removed":"x"}`))
		default:
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestRemoveTypedAddonsDetachesThenDeletes(t *testing.T) {
	srv, calls := fakeAddonAPI(t, `{"sharedAddons":["web-postgresql-ab12","shared-cache"]}`, `{}`)
	r := &appResource{client: NewClient(srv.URL, "sb_pat_x")}
	m := appModel{Pipeline: types.StringValue("acme"), Phase: types.StringValue("production"), Name: types.StringValue("web")}
	if d := r.removeTypedAddons(m, []string{"web-postgresql"}, nil, nil); d.HasError() || d.WarningsCount() > 0 {
		t.Fatalf("diags: %v", d)
	}
	var put, del []recorded
	for _, c := range *calls {
		switch c.method {
		case "PUT":
			put = append(put, c)
		case "DELETE":
			del = append(del, c)
		}
	}
	if len(put) != 1 || put[0].path != "/api/apps/acme/production/web/shared-addons" || put[0].body != `{"sharedAddons":["shared-cache"]}` {
		t.Fatalf("detach = %+v", put)
	}
	if len(del) != 2 || del[1].path != "/api/pipelines/acme/production/shared-addons/web-postgresql-ab12?confirm=web-postgresql-ab12" {
		t.Fatalf("deletes = %+v", del)
	}
}

func TestRemoveTypedAddonsAfterAppDelete(t *testing.T) {
	srv, calls := fakeAddonAPI(t, `{}`, `{}`)
	r := &appResource{client: NewClient(srv.URL, "sb_pat_x")}
	m := appModel{Pipeline: types.StringValue("acme"), Phase: types.StringValue("production"), Name: types.StringValue("web")}
	r.removeTypedAddons(m, []string{"web-postgresql"}, []string{"web-postgresql-ab12", "other"}, nil)
	for _, c := range *calls {
		if c.method == "PUT" || c.method == "GET" {
			t.Fatalf("app is gone, unexpected %s %s", c.method, c.path)
		}
	}
}

func TestExistingAddonsAndPlanAddons(t *testing.T) {
	srv, _ := fakeAddonAPI(t, `{"sharedAddons":["web-valkey-zz99","web-mariadb-ef56"]}`,
		`{"phases":[{"name":"production","sharedAddons":[`+
			`{"instance":"web-postgresql-ab12","kind":"Cluster"},{"instance":"web-valkey-zz99","kind":"Valkey"},`+
			`{"instance":"web-mariadb-ef56","kind":"MariaDB"},{"instance":"web-s3-cd34","kind":"Valkey"}]}]}`)
	r := &appResource{client: NewClient(srv.URL, "sb_pat_x")}
	known := types.StringValue("known")
	m := appModel{Pipeline: types.StringValue("acme"), Phase: types.StringValue("production"), Name: types.StringValue("web"),
		// Postgres: detached, credentials known -> re-attached, not sent.
		Postgresql: []postgresqlModel{{Password: known, SuperuserPassword: known}},
		// Valkey: attached, no credentials -> sent as usual.
		Valkey: []valkeyModel{{}},
		// MariaDB: attached, credentials unknown (imported app) -> used as is, credentials empty.
		Mariadb: []mariadbModel{{Password: types.StringUnknown(), RootPassword: types.StringUnknown()}},
		// S3: a same-named instance of another kind is not it -> new, sent.
		S3: []s3Model{{AccessKey: types.StringUnknown(), SecretKey: types.StringUnknown()}}}
	skip, reattach, diags := r.planAddons(&m)
	if diags.HasError() || diags.WarningsCount() != 1 {
		t.Fatalf("diags = %v", diags)
	}
	if len(reattach) != 1 || reattach["web-postgresql"] != "web-postgresql-ab12" {
		t.Fatalf("reattach = %v", reattach)
	}
	if _, ok := skip["web-mariadb"]; !ok || len(skip) != 2 {
		t.Fatalf("skip = %v", skip)
	}
	if m.Mariadb[0].Password.ValueString() != "" || m.Postgresql[0].Password.ValueString() != "known" ||
		len(m.S3[0].SecretKey.ValueString()) != addonCredentialLength {
		t.Fatalf("credentials: pg=%v mariadb=%v s3=%v", m.Postgresql[0].Password, m.Mariadb[0].Password, m.S3[0].SecretKey)
	}
	sent := m.expandAddons(skip)
	if len(sent) != 2 {
		t.Fatalf("sent %d entries, want valkey and s3", len(sent))
	}
}

func TestCredentialBookkeeping(t *testing.T) {
	m := appModel{Name: types.StringValue("web"),
		Postgresql: []postgresqlModel{{Password: types.StringUnknown(), SuperuserPassword: types.StringUnknown()},
			{Name: types.StringValue("old"), Password: types.StringValue("p"), SuperuserPassword: types.StringValue("s")}}}
	fresh := m.namesWithoutCredentials()
	if !fresh["web-postgresql"] || fresh["web-old"] || len(fresh) != 1 {
		t.Fatalf("fresh = %v", fresh)
	}
	if err := m.fillCredentials(); err != nil {
		t.Fatal(err)
	}
	m.clearCredentials("web-postgresql")
	if m.Postgresql[0].Password.ValueString() != "" || m.Postgresql[1].Password.ValueString() != "p" {
		t.Fatalf("clear touched the wrong add-on: %+v", m.Postgresql)
	}
}

func TestKeepOnDestroyDetachesOnly(t *testing.T) {
	srv, calls := fakeAddonAPI(t, `{"sharedAddons":["web-postgresql-ab12","web-valkey-zz99"]}`, `{}`)
	r := &appResource{client: NewClient(srv.URL, "sb_pat_x")}
	m := appModel{Pipeline: types.StringValue("acme"), Phase: types.StringValue("production"), Name: types.StringValue("web")}
	// Both removed; postgres is kept, valkey is not.
	d := r.removeTypedAddons(m, []string{"web-postgresql", "web-valkey"}, nil, map[string]bool{"web-postgresql": true})
	if d.HasError() || d.WarningsCount() != 1 || !strings.Contains(d[0].Detail(), "web-postgresql-ab12") ||
		!strings.Contains(d[0].Detail(), "database and volume limits") {
		t.Fatalf("diags = %v", d)
	}
	var put, del []recorded
	for _, c := range *calls {
		switch c.method {
		case "PUT":
			put = append(put, c)
		case "DELETE":
			del = append(del, c)
		}
	}
	if len(put) != 1 || put[0].body != `{"sharedAddons":[]}` {
		t.Fatalf("detach = %+v", put)
	}
	for _, c := range del {
		if strings.Contains(c.path, "web-postgresql") {
			t.Fatalf("kept add-on deleted: %s", c.path)
		}
	}
	if len(del) == 0 {
		t.Fatal("valkey (not kept) was not deleted")
	}
}

func TestKeepOnDestroyAfterAppDelete(t *testing.T) {
	srv, calls := fakeAddonAPI(t, `{}`, `{}`)
	r := &appResource{client: NewClient(srv.URL, "sb_pat_x")}
	m := appModel{Pipeline: types.StringValue("acme"), Phase: types.StringValue("production"), Name: types.StringValue("web")}
	d := r.removeTypedAddons(m, []string{"web-postgresql"}, []string{"web-postgresql-ab12"}, map[string]bool{"web-postgresql": true})
	if d.WarningsCount() != 1 || len(*calls) != 0 {
		t.Fatalf("diags = %v, calls = %v", d, *calls)
	}
}

func TestKeptNamesAndWarnings(t *testing.T) {
	m := appModel{Name: types.StringValue("web"),
		Postgresql: []postgresqlModel{{KeepOnDestroy: types.BoolValue(true)}, {Name: types.StringValue("b"), KeepOnDestroy: types.BoolNull()}},
		Valkey:     []valkeyModel{{KeepOnDestroy: types.BoolValue(false)}},
		S3:         []s3Model{{KeepOnDestroy: types.BoolValue(true)}}}
	kept := m.keptNames()
	if len(kept) != 2 || !kept["web-postgresql"] || !kept["web-s3"] {
		t.Fatalf("kept = %v", kept)
	}
	w := keptWarnings(kept, "the app is destroyed")
	if w.WarningsCount() != 2 || !strings.Contains(w[0].Detail(), "web-postgresql has keep_on_destroy = true") {
		t.Fatalf("warnings = %v", w)
	}
}

type fakePrivate map[string][]byte

func (f fakePrivate) GetKey(_ context.Context, k string) ([]byte, diag.Diagnostics) { return f[k], nil }
func (f fakePrivate) SetKey(_ context.Context, k string, v []byte) diag.Diagnostics {
	f[k] = v
	return nil
}

func TestRememberKeptCredentials(t *testing.T) {
	prior := appModel{Name: types.StringValue("web"),
		Postgresql: []postgresqlModel{{KeepOnDestroy: types.BoolValue(true), Password: types.StringValue("p"), SuperuserPassword: types.StringValue("s")}},
		Mariadb:    []mariadbModel{{Password: types.StringValue("m"), RootPassword: types.StringValue("r")}}}
	priv := fakePrivate{privateDetachedKey: []byte(`{"old":{"password":"o"}}`)}
	rememberKeptCredentials(context.Background(), priv, priv, prior, []string{"web-postgresql", "web-mariadb"})
	var got map[string]map[string]string
	if err := json.Unmarshal(priv[privateDetachedKey], &got); err != nil {
		t.Fatal(err)
	}
	if got["web-postgresql"]["password"] != "p" || got["old"]["password"] != "o" || got["web-mariadb"] != nil {
		t.Fatalf("private = %v", got)
	}
}

// A dynamic block with an unknown for_each makes the block list unknown at
// validate/plan time: no "Value Conversion Error", checks wait for apply.
func TestUnknownBlockListIsNotAnError(t *testing.T) {
	ctx := context.Background()
	r := &appResource{}
	var sresp resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &sresp)
	typ := sresp.Schema.Type().TerraformType(ctx)
	pgType := typ.(tftypes.Object).AttributeTypes["postgresql"]
	raw := objectValue(typ, map[string]tftypes.Value{
		"pipeline":   tftypes.NewValue(tftypes.String, "acme"),
		"phase":      tftypes.NewValue(tftypes.String, "production"),
		"name":       tftypes.NewValue(tftypes.String, "web"),
		"spec_json":  tftypes.NewValue(tftypes.String, `{"addons":[{"kind":"postgresql"}]}`),
		"postgresql": tftypes.NewValue(pgType, tftypes.UnknownValue),
	})
	resp := resource.ValidateConfigResponse{}
	r.ValidateConfig(ctx, resource.ValidateConfigRequest{Config: tfsdk.Config{Schema: sresp.Schema, Raw: raw}}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected: %v", resp.Diagnostics)
	}
}

func TestAddonNamesAreAppScoped(t *testing.T) {
	for _, c := range []struct{ name, want string }{
		{"", "web-postgresql"}, {"shop-db", "web-shop-db"}, {"web-db", "web-db"}, {"webdb", "web-webdb"},
	} {
		m := postgresqlModel{Name: types.StringNull()}
		if c.name != "" {
			m.Name = types.StringValue(c.name)
		}
		if got := m.name("web"); got != c.want {
			t.Errorf("%q: %s, want %s", c.name, got, c.want)
		}
	}
	// A raw entry named without the prefix is found under the prefixed instance.
	got, err := reconcileSpec(`{"addons":[{"kind":"Cluster","resourceDefinitions":{"Cluster":{"kind":"Cluster","metadata":{"name":"shop-db"}}}}]}`,
		liveSpec(t, `{"installName":"web","addons":[],"sharedAddons":["web-shop-db-suno"]}`), appIdentityKeys)
	if err != nil || !strings.Contains(got, "shop-db") {
		t.Fatalf("raw add-on dropped: %s %v", got, err)
	}
}
