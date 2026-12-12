package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// typedEntry is one typed add-on expanded to the entry the API takes.
type typedEntry struct {
	name  string // instance name requested ("" for email)
	kind  string
	entry map[string]any
}

// typedEntries expands the typed blocks.
func (m *appModel) typedEntries() []typedEntry {
	app := m.Name.ValueString()
	var out []typedEntry
	for _, b := range m.Postgresql {
		out = append(out, typedEntry{b.name(app), "Cluster", b.expand(app)})
	}
	for _, b := range m.Mariadb {
		out = append(out, typedEntry{b.name(app), "MariaDB", b.expand(app)})
	}
	for _, b := range m.Valkey {
		out = append(out, typedEntry{b.name(app), "Valkey", b.expand(app)})
	}
	for _, b := range m.S3 {
		out = append(out, typedEntry{b.name(app), "Tenant", b.expand(app)})
	}
	for _, b := range m.Email {
		out = append(out, typedEntry{"", "Smtp", b.expand()})
	}
	return out
}

// expandAddons returns the entries to send, leaving out the add-ons that
// are re-attached instead (skip, by name).
func (m *appModel) expandAddons(skip map[string]string) []any {
	var out []any
	for _, t := range m.typedEntries() {
		if _, ok := skip[t.name]; ok && t.name != "" {
			continue
		}
		out = append(out, t.entry)
	}
	return out
}

// existingAddons finds typed add-ons the environment already has.
// detached maps name -> instance for those the app does not use (detached
// outside Terraform, or kept after a delete): sent as entries, the API's
// update would mint a new, empty add-on beside the old one, so they are
// attached to the existing instance instead. attached lists those the app
// already uses. A missing app (create) has none attached.
func (r *appResource) existingAddons(m appModel) (detached map[string]string, attached map[string]bool, err error) {
	detached, attached = map[string]string{}, map[string]bool{}
	p, ph := m.Pipeline.ValueString(), m.Phase.ValueString()
	var app map[string]any
	err = r.client.do("GET", fmt.Sprintf("/api/apps/%s/%s/%s", escape(p), escape(ph), escape(m.Name.ValueString())), nil, &app)
	if err != nil && !IsNotFound(err) {
		return nil, nil, err
	}
	live, _ := app["spec"].(map[string]any)
	instances := liveAddonInstances(live)
	var pl map[string]any
	if err := r.client.do("GET", "/api/pipelines/"+escape(p), nil, &pl); err != nil {
		return nil, nil, err
	}
	type decl struct{ instance, kind string }
	var declared []decl
	phases, _ := pl["phases"].([]any)
	for _, x := range phases {
		pm, _ := x.(map[string]any)
		if pm["name"] != ph {
			continue
		}
		sas, _ := pm["sharedAddons"].([]any)
		for _, y := range sas {
			sa, _ := y.(map[string]any)
			inst, _ := sa["instance"].(string)
			kind, _ := sa["kind"].(string)
			declared = append(declared, decl{inst, kind})
		}
	}
	for _, t := range m.typedEntries() {
		if t.name == "" {
			continue
		}
		if addonAttached(t.name, instances) {
			attached[t.name] = true
			continue
		}
		for _, d := range declared {
			if d.kind == t.kind && addonAttached(t.name, []string{d.instance}) {
				detached[t.name] = d.instance
				break
			}
		}
	}
	return detached, attached, nil
}

// planAddons decides, before a create or update, which typed add-ons are
// sent as entries. It generates credentials for new blocks; an add-on that
// already exists is attached as it is instead (skip), and when its
// credentials were not known (an imported app, an add-on created outside
// this configuration) its credential attributes are left empty: generated
// ones would not be the database's.
func (r *appResource) planAddons(m *appModel) (skip, reattach map[string]string, diags diag.Diagnostics) {
	fresh := m.namesWithoutCredentials()
	if err := m.fillCredentials(); err != nil {
		diags.AddError("Generating add-on credentials", err.Error())
		return nil, nil, diags
	}
	if len(m.typedNames()) == 0 {
		return nil, nil, diags
	}
	detached, attached, err := r.existingAddons(*m)
	if err != nil {
		diags.AddError("Reading the app's add-ons", err.Error())
		return nil, nil, diags
	}
	skip = map[string]string{}
	for n, inst := range detached {
		skip[n] = inst
	}
	// An add-on used as is earlier (empty credentials in state) is never
	// sent: its entry would carry empty passwords.
	for n, c := range m.credentials() {
		for _, v := range c {
			if v == "" && attached[n] {
				skip[n] = ""
			}
		}
	}
	for n := range fresh {
		if _, ok := detached[n]; ok || attached[n] {
			skip[n] = detached[n]
			m.clearCredentials(n)
			diags.AddWarning("Add-on credentials unknown",
				fmt.Sprintf("The environment already has the add-on %s, so it is used as it is. Its credentials were "+
					"not created by this configuration, so the block's credential attributes are empty.", n))
		}
	}
	return skip, detached, diags
}

// attach adds instances to the app's sharedAddons (the dashboard canvas's
// connect), keeping the ones it has.
func (r *appResource) attach(m appModel, instances map[string]string) error {
	if len(instances) == 0 {
		return nil
	}
	p, ph, name := m.Pipeline.ValueString(), m.Phase.ValueString(), m.Name.ValueString()
	appPath := fmt.Sprintf("/api/apps/%s/%s/%s", escape(p), escape(ph), escape(name))
	var app map[string]any
	if err := r.client.do("GET", appPath, nil, &app); err != nil {
		return err
	}
	live, _ := app["spec"].(map[string]any)
	refs := []string{}
	seen := map[string]bool{}
	if l, ok := live["sharedAddons"].([]any); ok {
		for _, e := range l {
			if s, ok := e.(string); ok && !seen[s] {
				refs = append(refs, s)
				seen[s] = true
			}
		}
	}
	for _, inst := range instances {
		if !seen[inst] {
			refs = append(refs, inst)
			seen[inst] = true
		}
	}
	return r.client.do("PUT", appPath+"/shared-addons", map[string]any{"sharedAddons": refs}, nil)
}

// fillCredentials generates the credentials a typed add-on does not have
// yet (a new block). Existing ones were carried over by ModifyPlan.
func (m *appModel) fillCredentials() error {
	for i := range m.Postgresql {
		if err := fillCredential(&m.Postgresql[i].Password); err != nil {
			return err
		}
		if err := fillCredential(&m.Postgresql[i].SuperuserPassword); err != nil {
			return err
		}
	}
	for i := range m.Mariadb {
		if err := fillCredential(&m.Mariadb[i].Password); err != nil {
			return err
		}
		if err := fillCredential(&m.Mariadb[i].RootPassword); err != nil {
			return err
		}
	}
	for i := range m.S3 {
		if err := fillCredential(&m.S3[i].AccessKey); err != nil {
			return err
		}
		if err := fillCredential(&m.S3[i].SecretKey); err != nil {
			return err
		}
	}
	return nil
}

// privateDetachedKey holds, in private state, the credentials of typed
// add-ons Read dropped because they were detached outside Terraform. The
// environment add-on (and its data) usually still exists, so when plan adds
// the block back it keeps the credentials the database was created with.
const privateDetachedKey = "detached_addon_credentials"

// credentials returns each typed add-on's generated credentials by name.
func (m *appModel) credentials() map[string]map[string]string {
	app := m.Name.ValueString()
	out := map[string]map[string]string{}
	for _, b := range m.Postgresql {
		out[b.name(app)] = map[string]string{"password": b.Password.ValueString(), "superuser_password": b.SuperuserPassword.ValueString()}
	}
	for _, b := range m.Mariadb {
		out[b.name(app)] = map[string]string{"password": b.Password.ValueString(), "root_password": b.RootPassword.ValueString()}
	}
	for _, b := range m.S3 {
		out[b.name(app)] = map[string]string{"access_key": b.AccessKey.ValueString(), "secret_key": b.SecretKey.ValueString()}
	}
	return out
}

// namesWithoutCredentials lists typed add-ons whose credentials are not
// known yet (new blocks; fillCredentials generates them).
func (m *appModel) namesWithoutCredentials() map[string]bool {
	out := map[string]bool{}
	for n, c := range m.credentials() {
		for _, v := range c {
			if v == "" {
				out[n] = true
			}
		}
	}
	return out
}

// clearCredentials empties the credential attributes of the named add-on.
func (m *appModel) clearCredentials(name string) {
	app := m.Name.ValueString()
	empty := types.StringValue("")
	for i, b := range m.Postgresql {
		if b.name(app) == name {
			m.Postgresql[i].Password, m.Postgresql[i].SuperuserPassword = empty, empty
		}
	}
	for i, b := range m.Mariadb {
		if b.name(app) == name {
			m.Mariadb[i].Password, m.Mariadb[i].RootPassword = empty, empty
		}
	}
	for i, b := range m.S3 {
		if b.name(app) == name {
			m.S3[i].AccessKey, m.S3[i].SecretKey = empty, empty
		}
	}
}

// keepAttachedAddons drops typed add-ons the live app no longer has.
func (m *appModel) keepAttachedAddons(instances []string) {
	app := m.Name.ValueString()
	m.Postgresql = keepAttached(m.Postgresql, func(b postgresqlModel) string { return b.name(app) }, instances)
	m.Mariadb = keepAttached(m.Mariadb, func(b mariadbModel) string { return b.name(app) }, instances)
	m.Valkey = keepAttached(m.Valkey, func(b valkeyModel) string { return b.name(app) }, instances)
	m.S3 = keepAttached(m.S3, func(b s3Model) string { return b.name(app) }, instances)
	m.normalizeBlocks()
}

func keepAttached[T any](blocks []T, name func(T) string, instances []string) []T {
	out := make([]T, 0, len(blocks))
	for _, b := range blocks {
		if addonAttached(name(b), instances) {
			out = append(out, b)
		}
	}
	return out
}

// normalizeBlocks makes absent blocks empty lists rather than null (an
// imported app has none), so state matches a configuration without them.
func (m *appModel) normalizeBlocks() {
	if m.Postgresql == nil {
		m.Postgresql = []postgresqlModel{}
	}
	if m.Mariadb == nil {
		m.Mariadb = []mariadbModel{}
	}
	if m.Valkey == nil {
		m.Valkey = []valkeyModel{}
	}
	if m.S3 == nil {
		m.S3 = []s3Model{}
	}
	if m.Email == nil {
		m.Email = []emailModel{}
	}
}

// typedAddonNames lists each typed block's instance name with its path.
func (m *appModel) typedAddonNames() []struct {
	name string
	at   path.Path
} {
	app := m.Name.ValueString()
	var out []struct {
		name string
		at   path.Path
	}
	add := func(block string, i int, n string) {
		out = append(out, struct {
			name string
			at   path.Path
		}{n, path.Root(block).AtListIndex(i).AtName("name")})
	}
	for i, b := range m.Postgresql {
		add("postgresql", i, b.name(app))
	}
	for i, b := range m.Mariadb {
		add("mariadb", i, b.name(app))
	}
	for i, b := range m.Valkey {
		add("valkey", i, b.name(app))
	}
	for i, b := range m.S3 {
		add("s3", i, b.name(app))
	}
	return out
}

// ValidateConfig fails plan for add-ons that would be stored but never
// provisioned (#7): short or incomplete raw entries in spec_json, and
// clashing typed add-on names.
func (r *appResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	// A dynamic block whose for_each isn't known yet makes the whole block
	// list unknown; it is checked again once it is known.
	if !typedBlocksKnown(ctx, req.Config.GetAttribute) {
		return
	}
	var cfg appModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var rawNames []string
	if !cfg.SpecJSON.IsNull() && !cfg.SpecJSON.IsUnknown() {
		v, err := decodeJSON(cfg.SpecJSON.ValueString())
		spec, ok := v.(map[string]any)
		if err != nil || !ok {
			resp.Diagnostics.AddAttributeError(path.Root("spec_json"), "Invalid spec_json", "spec_json must be a JSON object.")
			return
		}
		for _, msg := range validateRawAddons(spec) {
			resp.Diagnostics.AddAttributeError(path.Root("spec_json"), "Add-on would not be provisioned", msg)
		}
		if l, ok := spec["addons"].([]any); ok {
			for _, e := range l {
				if n := addonName(e); n != "" {
					rawNames = append(rawNames, n)
				}
			}
		}
	}
	if len(cfg.Email) > 1 {
		resp.Diagnostics.AddAttributeError(path.Root("email"), "Too many email blocks", "An app takes at most one `email` block.")
	}
	if cfg.Name.IsUnknown() {
		return
	}
	seen := map[string]bool{}
	for _, n := range rawNames {
		seen[n] = true
	}
	for _, t := range cfg.typedAddonNames() {
		if seen[t.name] {
			resp.Diagnostics.AddAttributeError(t.at, "Duplicate add-on name",
				fmt.Sprintf("Another add-on of this app is already named %q. Set a distinct `name`.", t.name))
		}
		seen[t.name] = true
	}
}

// ModifyPlan keeps each typed add-on's generated credentials with the
// add-on of the same name, whatever its position in the list, and leaves
// them unknown (generated on apply) for a new one.
func (r *appResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	var prior appModel
	if !req.State.Raw.IsNull() {
		resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}
	if req.Plan.Raw.IsNull() {
		// Destroy: say which add-ons stay behind.
		resp.Diagnostics.Append(keptWarnings(prior.keptNames(), "the app is destroyed")...)
		return
	}
	if !typedBlocksKnown(ctx, req.Plan.GetAttribute) {
		return
	}
	var plan appModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if plan.Name.IsUnknown() {
		return
	}
	app := plan.Name.ValueString()
	sameApp := !req.State.Raw.IsNull() && prior.Name.ValueString() == app &&
		prior.Pipeline.ValueString() == plan.Pipeline.ValueString() && prior.Phase.ValueString() == plan.Phase.ValueString()
	if !req.State.Raw.IsNull() {
		kept := prior.keptNames()
		if !sameApp {
			resp.Diagnostics.Append(keptWarnings(kept, "the app is replaced")...)
		} else {
			removed := map[string]bool{}
			for _, n := range removedTypedNames(prior, plan) {
				if kept[n] {
					removed[n] = true
				}
			}
			resp.Diagnostics.Append(keptWarnings(removed, "its block is removed")...)
		}
	}

	// Credentials by add-on name: from state, else from add-ons Read
	// dropped as detached (private state).
	creds := map[string]map[string]string{}
	if sameApp {
		if req.Private != nil {
			if b, d := req.Private.GetKey(ctx, privateDetachedKey); !d.HasError() && len(b) > 0 {
				_ = json.Unmarshal(b, &creds)
			}
		}
		for n, c := range prior.credentials() {
			creds[n] = c
		}
	}
	// A known add-on keeps its values, even empty ones (an add-on attached
	// with unknown credentials stays that way rather than planning a change
	// on every run).
	get := func(name, key string) types.String {
		if c, ok := creds[name]; ok {
			return types.StringValue(c[key])
		}
		return types.StringUnknown()
	}
	for i, b := range plan.Postgresql {
		plan.Postgresql[i].Password = get(b.name(app), "password")
		plan.Postgresql[i].SuperuserPassword = get(b.name(app), "superuser_password")
	}
	for i, b := range plan.Mariadb {
		plan.Mariadb[i].Password = get(b.name(app), "password")
		plan.Mariadb[i].RootPassword = get(b.name(app), "root_password")
	}
	for i, b := range plan.S3 {
		plan.S3[i].AccessKey = get(b.name(app), "access_key")
		plan.S3[i].SecretKey = get(b.name(app), "secret_key")
	}
	plan.normalizeBlocks()
	resp.Diagnostics.Append(resp.Plan.Set(ctx, &plan)...)
}

// typedNames returns the instance names of the typed database, cache and
// storage add-ons (email is the environment's shared node, not the app's).
func (m *appModel) typedNames() []string {
	var out []string
	for _, t := range m.typedAddonNames() {
		out = append(out, t.name)
	}
	return out
}

// addonRemoveTimeout bounds the wait for an add-on's last consumer to go
// (an app delete finishes asynchronously).
var (
	addonRemoveTimeout = 3 * time.Minute
	addonRemoveRetry   = 5 * time.Second
)

// removeTypedAddons tears down typed add-ons the configuration no longer
// has. The server keeps an app's add-ons as environment add-ons: dropping
// the entry from the app spec leaves the database running and attached. So
// each one is detached from the app (when the app still exists) and then
// removed from the environment, which deletes its resources and volumes.
// An add-on another app also uses is detached only, with a warning.
//
// goneInstances is nil while the app exists (its add-ons are read live and
// detached first); after a delete it carries the instances read before.
//
// kept names the add-ons whose block has keep_on_destroy: they are only
// detached, and stay in the environment with their data.
func (r *appResource) removeTypedAddons(m appModel, names []string, goneInstances []string, kept map[string]bool) diag.Diagnostics {
	var diags diag.Diagnostics
	if len(names) == 0 {
		return diags
	}
	p, ph, app := m.Pipeline.ValueString(), m.Phase.ValueString(), m.Name.ValueString()
	appPath := fmt.Sprintf("/api/apps/%s/%s/%s", escape(p), escape(ph), escape(app))

	appGone := goneInstances != nil
	instances := goneInstances
	if !appGone {
		var out map[string]any
		if err := r.client.do("GET", appPath, nil, &out); err != nil {
			diags.AddWarning("Removing add-ons", "Could not read the app to find its add-ons: "+err.Error())
			return diags
		}
		live, _ := out["spec"].(map[string]any)
		instances = liveAddonInstances(live)
	}
	var drop, keep []string
	keptInstance := map[string]bool{}
	for _, inst := range instances {
		matched := ""
		for _, n := range names {
			if addonAttached(n, []string{inst}) {
				matched = n
				break
			}
		}
		if matched != "" {
			drop = append(drop, inst)
			keptInstance[inst] = kept[matched]
		} else {
			keep = append(keep, inst)
		}
	}
	if len(drop) == 0 {
		return diags
	}
	if !appGone {
		body := map[string]any{"sharedAddons": append([]string{}, keep...)}
		if err := r.client.do("PUT", appPath+"/shared-addons", body, nil); err != nil {
			diags.AddError("Detaching removed add-ons", err.Error())
			return diags
		}
	}
	for _, inst := range drop {
		if keptInstance[inst] {
			diags.AddWarning("Add-on kept",
				fmt.Sprintf("keep_on_destroy: the add-on %s was detached from the app and kept, with its data, in "+
					"environment %s/%s. It still counts toward the plan's database and volume limits until it is "+
					"deleted (dashboard, or DELETE /api/pipelines/%s/%s/shared-addons/%s). A block with the same "+
					"add-on name attaches it again.", inst, p, ph, p, ph, inst))
			continue
		}
		if err := r.deletePhaseAddon(p, ph, inst); err != nil {
			diags.AddWarning("Add-on not removed",
				fmt.Sprintf("The add-on %s was detached from the app but is still in environment %s/%s: %s. "+
					"Remove it in the dashboard once nothing uses it.", inst, p, ph, err))
		}
	}
	return diags
}

// deletePhaseAddon removes an environment add-on, retrying while the API
// still sees a consumer (409) or the app delete is still going.
func (r *appResource) deletePhaseAddon(pipeline, phase, instance string) error {
	u := fmt.Sprintf("/api/pipelines/%s/%s/shared-addons/%s?confirm=%s",
		escape(pipeline), escape(phase), escape(instance), url.QueryEscape(instance))
	deadline := time.Now().Add(addonRemoveTimeout)
	for {
		err := r.client.do("DELETE", u, nil, nil)
		if err == nil || IsNotFound(err) {
			return nil
		}
		ae, ok := err.(*apiError)
		if !ok || ae.Status != 409 || time.Now().After(deadline) {
			return err
		}
		time.Sleep(addonRemoveRetry)
	}
}

// keptNames lists the typed add-ons whose block has keep_on_destroy = true.
func (m *appModel) keptNames() map[string]bool {
	app := m.Name.ValueString()
	out := map[string]bool{}
	for _, b := range m.Postgresql {
		if b.KeepOnDestroy.ValueBool() {
			out[b.name(app)] = true
		}
	}
	for _, b := range m.Mariadb {
		if b.KeepOnDestroy.ValueBool() {
			out[b.name(app)] = true
		}
	}
	for _, b := range m.Valkey {
		if b.KeepOnDestroy.ValueBool() {
			out[b.name(app)] = true
		}
	}
	for _, b := range m.S3 {
		if b.KeepOnDestroy.ValueBool() {
			out[b.name(app)] = true
		}
	}
	return out
}

// removedTypedNames lists typed add-on names in prior but not in plan.
func removedTypedNames(prior, plan appModel) []string {
	keep := map[string]bool{}
	for _, n := range plan.typedNames() {
		keep[n] = true
	}
	var out []string
	for _, n := range prior.typedNames() {
		if !keep[n] {
			out = append(out, n)
		}
	}
	return out
}

// managesAddons reports whether this resource declares typed add-ons.
func (m *appModel) managesAddons() bool {
	return len(m.typedEntries()) > 0
}

// liveEnvHas reports whether the live app has the env var name.
func (r *appResource) liveEnvHas(m appModel, name string) (bool, error) {
	var out map[string]any
	if err := r.client.do("GET", fmt.Sprintf("/api/apps/%s/%s/%s", escape(m.Pipeline.ValueString()),
		escape(m.Phase.ValueString()), escape(m.Name.ValueString())), nil, &out); err != nil {
		return false, err
	}
	live, _ := out["spec"].(map[string]any)
	env, _ := live["envVars"].([]any)
	for _, e := range env {
		if entryName(e) == name {
			return true, nil
		}
	}
	return false, nil
}

// warnEmailNotLinked reports an email block the server stored without
// linking. Servers before the kubero-server #3179 fix link Email only when
// they create an app, so an email block added to an existing app has no
// SMTP_* variables there; Email also needs a plan that includes it.
func (r *appResource) warnEmailNotLinked(m appModel) diag.Diagnostics {
	var diags diag.Diagnostics
	if len(m.Email) == 0 {
		return diags
	}
	if has, err := r.liveEnvHas(m, "SMTP_HOST"); err != nil || has {
		return diags
	}
	diags.AddWarning("Email is not linked to this app",
		"The email block was stored, but the app has no SMTP_* variables. Either the plan doesn't include Email, "+
			"or this StackBlaze server version links Email only when it creates an app. "+
			"Link it from the dashboard canvas, or recreate the app.")
	return diags
}

// warnEmailNotUnlinked reports a removed email block the server kept: a
// server before the kubero-server #3179 fix doesn't unlink Email on update.
func (r *appResource) warnEmailNotUnlinked(m appModel) diag.Diagnostics {
	var diags diag.Diagnostics
	if has, err := r.liveEnvHas(m, "SMTP_HOST"); err != nil || !has {
		return diags
	}
	diags.AddWarning("Email is still linked to this app",
		"The email block was removed, but the app still has its SMTP_* variables: this StackBlaze server doesn't "+
			"unlink Email on update (older server version). Detach Email from the app on the dashboard canvas.")
	return diags
}

// keptWarnings tells, at plan time, which add-ons keep_on_destroy leaves in
// the environment.
func keptWarnings(names map[string]bool, when string) diag.Diagnostics {
	var diags diag.Diagnostics
	list := make([]string, 0, len(names))
	for n := range names {
		list = append(list, n)
	}
	sort.Strings(list)
	for _, n := range list {
		diags.AddWarning("Add-on will be kept",
			fmt.Sprintf("%s has keep_on_destroy = true: when %s it is detached, not deleted. It keeps its data "+
				"and still counts toward the plan's database and volume limits until you delete it.", n, when))
	}
	return diags
}

// rememberKeptCredentials adds the credentials of removed keep_on_destroy
// add-ons to the private state ModifyPlan reads them back from.
func rememberKeptCredentials(ctx context.Context, from privateGetter, to privateSetter, prior appModel, removed []string) diag.Diagnostics {
	var diags diag.Diagnostics
	kept := prior.keptNames()
	creds := prior.credentials()
	saved := map[string]map[string]string{}
	if from != nil {
		if b, d := from.GetKey(ctx, privateDetachedKey); !d.HasError() && len(b) > 0 {
			_ = json.Unmarshal(b, &saved)
		}
	}
	changed := false
	for _, n := range removed {
		if c, ok := creds[n]; ok && kept[n] {
			saved[n] = c
			changed = true
		}
	}
	if !changed || to == nil {
		return diags
	}
	b, _ := json.Marshal(saved)
	return to.SetKey(ctx, privateDetachedKey, b)
}

type privateGetter interface {
	GetKey(ctx context.Context, key string) ([]byte, diag.Diagnostics)
}

type privateSetter interface {
	SetKey(ctx context.Context, key string, value []byte) diag.Diagnostics
}

// typedBlocksKnown reports whether every typed add-on block list is known
// (a dynamic block with an unknown for_each is not, until apply).
func typedBlocksKnown(ctx context.Context, get func(context.Context, path.Path, interface{}) diag.Diagnostics) bool {
	for _, b := range []string{"postgresql", "mariadb", "valkey", "s3", "email"} {
		var l types.List
		if d := get(ctx, path.Root(b), &l); d.HasError() || l.IsUnknown() {
			return false
		}
	}
	return true
}
