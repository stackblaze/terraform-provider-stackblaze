package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Drift detection (#8).
//
// Read compares the live spec with the spec the user declared, field by
// field, and only for what the user declared. It does not ask the server's
// `?dryRun=true` verdict whether anything changed: that verdict reports
// `update` for an unchanged app (the server injects a `PORT` env var) and an
// unchanged pipeline (phases gain `context` and `canvasGroups`), so it
// would plan a change on every run.
//
// The rules, applied recursively over the declared spec:
//
//   - only keys the user declared are compared; a key the server added is
//     ignored (podsize, ingress hosts, scaleToZero, ...);
//   - a declared key that is missing or null in the live spec keeps its
//     declared value (the server leaves omitted fields alone and does not
//     echo every default back);
//   - a masked value (`********`: env values, add-on credentials) keeps its
//     declared value, since the real value cannot be read; so does a text with
//     a masked part (a command with a password: `PGPASSWORD=******** psql`)
//     when the rest of it is as declared;
//   - lists whose entries all carry a `name` (envVars, phases, ...) match
//     entries by name: a declared entry gone from the live list is dropped;
//     a live phase not declared is appended (live env vars not declared are
//     not: add-ons write their connection variables there);
//   - an app's `addons` are checked for presence only (see projectAddons);
//   - other lists compare by position when lengths match, else the live
//     list replaces the declared one;
//   - scalars compare by value, so 80 and "80" are equal.
//
// When nothing differs Read keeps the prior spec_json byte for byte, so a
// config that has not changed plans clean. Otherwise spec_json becomes the
// declared spec with the live values swapped in, and plan shows exactly the
// fields that drifted.

const maskValue = "********"

// serverManagedKeys are bookkeeping fields the server writes on every save.
// They are never compared and are stripped from imported specs.
var serverManagedKeys = map[string]bool{
	"resourceVersion":  true,
	"configRevisionId": true,
	"tenantId":         true,
	"createdAt":        true,
	"updatedAt":        true,
	"createdBy":        true,
	"status":           true,
	"restartedAt":      true,
}

// appIdentityKeys are merged in from the typed attributes on apply. The live
// `name` is the minted resource name (e.g. web-a1b2), not the display name.
var appIdentityKeys = map[string]bool{
	"name":        true,
	"pipeline":    true,
	"phase":       true,
	"displayName": true,
	"installName": true,
}

var pipelineIdentityKeys = map[string]bool{
	"name":         true,
	"pipelineName": true,
}

// serverInjected lists named list entries the server adds by itself, by
// list path. They are neither drift nor part of an imported spec.
var serverInjected = map[string]map[string]bool{
	"envVars": {"PORT": true},
}

// keepExtras lists the named lists whose undeclared live entries are drift.
// envVars is not one: an add-on writes its connection variables (PGHOST,
// DATABASE_URL, ...) into the app's envVars, and they can't be told apart
// from a variable added in the dashboard.
var keepExtras = map[string]bool{
	"phases": true,
}

// pipelineImportDrop are pipeline fields the server sets that a manifest
// does not carry (region placement is chosen at create time).
var pipelineImportDrop = map[string]bool{
	"regionSlug":              true,
	"serverManagedNamespaces": true,
}

func decodeJSON(s string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// canonicalJSON encodes v with sorted keys and no insignificant whitespace,
// the same form Terraform's jsonencode produces.
func canonicalJSON(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(true)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

// reconcileSpec returns the spec_json Read should store: prior unchanged
// when every declared field matches live, else the declared spec with the
// live values that differ. skip names top-level keys never compared.
func reconcileSpec(prior string, live map[string]any, skip map[string]bool) (string, error) {
	declared, err := decodeJSON(prior)
	if err != nil {
		return "", fmt.Errorf("spec_json in state is not valid JSON: %w", err)
	}
	dm, ok := declared.(map[string]any)
	if !ok {
		return "", fmt.Errorf("spec_json in state is not a JSON object")
	}
	out := make(map[string]any, len(dm))
	for k, dv := range dm {
		if skip[k] || serverManagedKeys[k] {
			out[k] = dv
			continue
		}
		if k == "addons" {
			out[k] = projectAddons(dv, live)
			continue
		}
		out[k] = project(dv, live[k], k)
	}
	a, err := canonicalJSON(dm)
	if err != nil {
		return "", err
	}
	b, err := canonicalJSON(out)
	if err != nil {
		return "", err
	}
	if a == b {
		return prior, nil
	}
	return b, nil
}

// project returns the live value shaped like the declared one (see the
// rules at the top of this file). path names the list for serverInjected.
func project(declared, live any, path string) any {
	if live == nil {
		return declared
	}
	if s, ok := live.(string); ok && s == maskValue {
		return declared
	}
	switch d := declared.(type) {
	case map[string]any:
		l, ok := live.(map[string]any)
		if !ok {
			return live
		}
		out := make(map[string]any, len(d))
		for k, dv := range d {
			out[k] = project(dv, l[k], path+"."+k)
		}
		return out
	case []any:
		l, ok := live.([]any)
		if !ok {
			return live
		}
		l = withoutInjected(l, path)
		if len(d) == 0 && len(l) == 0 {
			return declared
		}
		if namedList(d) && namedList(l) {
			return projectNamed(d, l, path)
		}
		if len(d) == len(l) {
			out := make([]any, len(d))
			for i := range d {
				out[i] = project(d[i], l[i], path+"[]")
			}
			return out
		}
		return l
	default:
		if scalarEqual(declared, live) || sameButMasked(declared, live) {
			return declared
		}
		return live
	}
}

func projectNamed(d, l []any, path string) []any {
	byName := make(map[string]any, len(l))
	for _, e := range l {
		byName[entryName(e)] = e
	}
	seen := make(map[string]bool, len(d))
	out := make([]any, 0, len(l))
	for _, de := range d {
		n := entryName(de)
		seen[n] = true
		if le, ok := byName[n]; ok {
			out = append(out, project(de, le, path+"[]"))
		}
	}
	if keepExtras[path] {
		for _, le := range l {
			if !seen[entryName(le)] {
				out = append(out, le)
			}
		}
	}
	return out
}

// projectAddons checks the declared add-ons are still attached.
//
// The server does not keep an app's add-ons in its `addons`: apply turns
// each into an environment (phase) add-on, minted as `<name>-<4 chars>`,
// and lists the instance in the app's `sharedAddons` (its live `addons` is
// then empty). So an entry is compared by presence only: it is kept when an
// attached instance (or a live `addons` entry) carries its name, and
// dropped when none does, so plan shows it being added back. Its settings
// live on the environment add-on and are not compared.
func projectAddons(declared any, live map[string]any) any {
	d, ok := declared.([]any)
	if !ok {
		return project(declared, live["addons"], "addons")
	}
	attached := liveAddonInstances(live)
	out := make([]any, 0, len(d))
	for _, de := range d {
		n := addonName(de)
		app, _ := live["installName"].(string)
		if n == "" || addonAttached(n, attached) || addonAttached(appScoped(app, n), attached) {
			out = append(out, de)
		}
	}
	return out
}

// liveAddonInstances lists the add-on instances attached to a live app:
// its `sharedAddons` and the names of any entries still in its `addons`.
func liveAddonInstances(live map[string]any) []string {
	var attached []string
	if l, ok := live["sharedAddons"].([]any); ok {
		for _, e := range l {
			switch v := e.(type) {
			case string:
				attached = append(attached, v)
			case map[string]any:
				for _, k := range []string{"instance", "name"} {
					if s, ok := v[k].(string); ok && s != "" {
						attached = append(attached, s)
						break
					}
				}
			}
		}
	}
	if l, ok := live["addons"].([]any); ok {
		for _, e := range l {
			if n := addonName(e); n != "" {
				attached = append(attached, n)
			}
		}
	}
	return attached
}

// addonName is the add-on's instance name as the server derives it: the
// metadata.name of its main resource definition (addonInstanceName).
func addonName(e any) string {
	m, _ := e.(map[string]any)
	if m == nil {
		return ""
	}
	rds, _ := m["resourceDefinitions"].(map[string]any)
	kind, _ := m["kind"].(string)
	if def, ok := rds[kind].(map[string]any); ok {
		if n := metadataName(def); n != "" {
			return n
		}
	}
	for _, v := range rds {
		def, _ := v.(map[string]any)
		if k, _ := def["kind"].(string); k != "" && k != "Secret" && k != "ConfigMap" {
			if n := metadataName(def); n != "" {
				return n
			}
		}
	}
	return ""
}

func metadataName(def map[string]any) string {
	md, _ := def["metadata"].(map[string]any)
	n, _ := md["name"].(string)
	return n
}

// addonAttached matches name against instances: the same name, or a name
// the server minted from it (`<name>-<4 lowercase letters or digits>`).
func addonAttached(name string, instances []string) bool {
	for _, inst := range instances {
		if inst == name {
			return true
		}
		if rest, ok := strings.CutPrefix(inst, name+"-"); ok && len(rest) == 4 && isLowerAlnum(rest) {
			return true
		}
	}
	return false
}

func isLowerAlnum(s string) bool {
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

func entryName(e any) string {
	m, _ := e.(map[string]any)
	s, _ := m["name"].(string)
	return s
}

// namedList reports whether every entry is an object with a string name.
// An empty list is "named" so it can be matched against a named one.
func namedList(l []any) bool {
	for _, e := range l {
		if entryName(e) == "" {
			return false
		}
	}
	return true
}

func withoutInjected(l []any, path string) []any {
	inj := serverInjected[path]
	if len(inj) == 0 {
		return l
	}
	out := make([]any, 0, len(l))
	for _, e := range l {
		if inj[entryName(e)] {
			continue
		}
		out = append(out, e)
	}
	return out
}

// sameButMasked reports whether live is declared with parts of it masked.
func sameButMasked(declared, live any) bool {
	d, ok := declared.(string)
	if !ok {
		return false
	}
	l, ok := live.(string)
	if !ok {
		return false
	}
	shown := strings.Split(l, maskValue)
	last := len(shown) - 1
	if last == 0 {
		return false
	}
	rest, ok := strings.CutPrefix(d, shown[0])
	if !ok {
		return false
	}
	for _, part := range shown[1:last] {
		// Every mask stands for at least one character.
		if rest == "" {
			return false
		}
		i := strings.Index(rest[1:], part)
		if i < 0 {
			return false
		}
		rest = rest[1+i+len(part):]
	}
	return len(rest) > len(shown[last]) && strings.HasSuffix(rest, shown[last])
}

func scalarEqual(a, b any) bool {
	if _, ok := a.(map[string]any); ok {
		return false
	}
	if _, ok := a.([]any); ok {
		return false
	}
	if _, ok := b.(map[string]any); ok {
		return false
	}
	if _, ok := b.([]any); ok {
		return false
	}
	return fmt.Sprint(a) == fmt.Sprint(b)
}

// importedSpec turns a live spec into a spec_json for `terraform import`:
// bookkeeping, identity and server-injected entries are left out.
func importedSpec(live map[string]any, identity, drop map[string]bool) (string, error) {
	out := make(map[string]any, len(live))
	for k, v := range live {
		if serverManagedKeys[k] || identity[k] || drop[k] {
			continue
		}
		if l, ok := v.([]any); ok {
			v = withoutInjected(l, k)
		}
		out[k] = v
	}
	return canonicalJSON(out)
}

// pipelineLiveForImport drops per-phase UI layout (canvasGroups) that a
// manifest does not carry.
func pipelineLiveForImport(live map[string]any) map[string]any {
	phases, ok := live["phases"].([]any)
	if !ok {
		return live
	}
	cp := make(map[string]any, len(live))
	for k, v := range live {
		cp[k] = v
	}
	out := make([]any, 0, len(phases))
	for _, p := range phases {
		if m, ok := p.(map[string]any); ok {
			pm := make(map[string]any, len(m))
			for k, v := range m {
				if k == "canvasGroups" || k == "apps" || k == "ingressController" {
					continue
				}
				pm[k] = v
			}
			p = pm
		}
		out = append(out, p)
	}
	cp["phases"] = out
	return cp
}
