package provider

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// Typed add-ons (#7).
//
// The API takes an add-on as the full entry the dashboard and the templates
// write: its kind plus the operator resources (`resourceDefinitions`) with
// every name and credential filled in. A short entry such as
// `{ kind = "postgresql" }` is stored and never provisioned. The typed
// blocks below expand to that full entry, following what stack-templates
// deploys (services/*/app.yaml) and the server's add-on plugins
// (server/src/addons/plugins), and generate the credentials, which are kept
// in state as sensitive values.

// addonCredentialLength matches the templates' {{STACKBLAZE_GEN_ALNUM:24}}.
const addonCredentialLength = 24

type postgresqlModel struct {
	Name              types.String `tfsdk:"name"`
	Version           types.String `tfsdk:"version"`
	Instances         types.Int64  `tfsdk:"instances"`
	StorageSize       types.String `tfsdk:"storage_size"`
	StorageClass      types.String `tfsdk:"storage_class"`
	Database          types.String `tfsdk:"database"`
	Username          types.String `tfsdk:"username"`
	Password          types.String `tfsdk:"password"`
	SuperuserPassword types.String `tfsdk:"superuser_password"`
	KeepOnDestroy     types.Bool   `tfsdk:"keep_on_destroy"`
}

type mariadbModel struct {
	Name          types.String `tfsdk:"name"`
	Version       types.String `tfsdk:"version"`
	Replicas      types.Int64  `tfsdk:"replicas"`
	StorageSize   types.String `tfsdk:"storage_size"`
	StorageClass  types.String `tfsdk:"storage_class"`
	Database      types.String `tfsdk:"database"`
	Username      types.String `tfsdk:"username"`
	Password      types.String `tfsdk:"password"`
	RootPassword  types.String `tfsdk:"root_password"`
	KeepOnDestroy types.Bool   `tfsdk:"keep_on_destroy"`
}

type valkeyModel struct {
	Name          types.String `tfsdk:"name"`
	Version       types.String `tfsdk:"version"`
	StorageSize   types.String `tfsdk:"storage_size"`
	StorageClass  types.String `tfsdk:"storage_class"`
	Memory        types.String `tfsdk:"memory"`
	KeepOnDestroy types.Bool   `tfsdk:"keep_on_destroy"`
}

type s3Model struct {
	Name             types.String `tfsdk:"name"`
	Servers          types.Int64  `tfsdk:"servers"`
	VolumesPerServer types.Int64  `tfsdk:"volumes_per_server"`
	StorageSize      types.String `tfsdk:"storage_size"`
	StorageClass     types.String `tfsdk:"storage_class"`
	AccessKey        types.String `tfsdk:"access_key"`
	SecretKey        types.String `tfsdk:"secret_key"`
	KeepOnDestroy    types.Bool   `tfsdk:"keep_on_destroy"`
}

type emailModel struct {
	Env           types.Map  `tfsdk:"env"`
	KeepOnDestroy types.Bool `tfsdk:"keep_on_destroy"`
}

// Defaults, from stack-templates (what deploys and is QA'd today).
const (
	pgDefaultVersion      = "16"
	pgDefaultStorageClass = "smart"
	pgDefaultStorageSize  = "1Gi"
	pgDefaultDatabase     = "app"
	pgDefaultUsername     = "app"

	mariadbDefaultStorageClass = "fast"
	mariadbDefaultStorageSize  = "1Gi"
	mariadbDefaultDatabase     = "app"
	mariadbDefaultUsername     = "app"

	valkeyDefaultVersion      = "8.0"
	valkeyDefaultStorageClass = "fast"
	valkeyDefaultStorageSize  = "1Gi"
	valkeyDefaultMemory       = "256Mi"

	s3DefaultImage        = "docker.io/rustfs/rustfs:1.0.0-beta.10"
	s3DefaultStorageClass = "slow"
	s3DefaultStorageSize  = "2Gi"
)

func strOr(v types.String, def string) string {
	if v.IsNull() || v.IsUnknown() || v.ValueString() == "" {
		return def
	}
	return v.ValueString()
}

func intOr(v types.Int64, def int64) int64 {
	if v.IsNull() || v.IsUnknown() {
		return def
	}
	return v.ValueInt64()
}

// Instance names default to `<app>-<kind>`, as the templates name them.
// The API names an app's add-on `<app>-<name>` unless the name already
// starts with `<app>-` (seen on dev: `shop-db` on app `web` became
// `web-shop-db`), so the provider uses that form throughout.
func (m postgresqlModel) name(app string) string { return appScoped(app, strOr(m.Name, "postgresql")) }
func (m mariadbModel) name(app string) string    { return appScoped(app, strOr(m.Name, "mariadb")) }
func (m valkeyModel) name(app string) string     { return appScoped(app, strOr(m.Name, "valkey")) }
func (m s3Model) name(app string) string         { return appScoped(app, strOr(m.Name, "s3")) }

func appScoped(app, name string) string {
	if app == "" || strings.HasPrefix(name, app+"-") {
		return name
	}
	return app + "-" + name
}

func secret(name string, data map[string]any) map[string]any {
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"name": name},
		"type":       "Opaque",
		"stringData": data,
	}
}

func addonEntry(displayName, icon, kind string, defs map[string]any) map[string]any {
	return map[string]any{
		"displayName":         displayName,
		"env":                 []any{},
		"icon":                icon,
		"id":                  "kubero-operator",
		"kind":                kind,
		"resourceDefinitions": defs,
	}
}

// expand returns the CloudNativePG entry (kind Cluster), as in
// stack-templates services/ntfy/app.yaml.
func (m postgresqlModel) expand(app string) map[string]any {
	name := m.name(app)
	db := strOr(m.Database, pgDefaultDatabase)
	user := strOr(m.Username, pgDefaultUsername)
	appSecret := name + "-app"
	suSecret := name + "-superuser"
	cluster := map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1",
		"kind":       "Cluster",
		"metadata":   map[string]any{"name": name},
		"spec": map[string]any{
			"instances":             intOr(m.Instances, 1),
			"imageName":             "ghcr.io/cloudnative-pg/postgresql:" + strOr(m.Version, pgDefaultVersion),
			"primaryUpdateStrategy": "unsupervised",
			"storage": map[string]any{
				"storageClass": strOr(m.StorageClass, pgDefaultStorageClass),
				"size":         strOr(m.StorageSize, pgDefaultStorageSize),
			},
			"bootstrap": map[string]any{
				"initdb": map[string]any{
					"database": db,
					"owner":    user,
					"secret":   map[string]any{"name": appSecret},
					"postInitApplicationSQL": []any{
						"GRANT ALL ON SCHEMA public TO " + user,
						"GRANT CREATE ON SCHEMA public TO " + user,
						"ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT ALL ON TABLES TO " + user,
					},
				},
			},
			"enableSuperuserAccess": true,
			"superuserSecret":       map[string]any{"name": suSecret},
		},
	}
	su := secret(suSecret, map[string]any{"username": "postgres", "password": m.SuperuserPassword.ValueString()})
	su["type"] = "kubernetes.io/basic-auth"
	as := secret(appSecret, map[string]any{"username": user, "password": m.Password.ValueString()})
	as["type"] = "kubernetes.io/basic-auth"
	return addonEntry("PostgreSQL (CloudNativePG)", "/img/addons/pgsql.svg", "Cluster", map[string]any{
		"Cluster":         cluster,
		"superuserSecret": su,
		"appUserSecret":   as,
	})
}

// expand returns the MariaDB entry, as in stack-templates
// services/akaunting/app.yaml.
func (m mariadbModel) expand(app string) map[string]any {
	name := m.name(app)
	rootSecret := name + "-root"
	appSecret := name + "-app"
	spec := map[string]any{
		"metrics":                  map[string]any{"enabled": true},
		"rootPasswordSecretKeyRef": map[string]any{"name": rootSecret, "key": "password"},
		"database":                 strOr(m.Database, mariadbDefaultDatabase),
		"username":                 strOr(m.Username, mariadbDefaultUsername),
		"passwordSecretKeyRef":     map[string]any{"name": appSecret, "key": "password"},
		"storage": map[string]any{
			"size":             strOr(m.StorageSize, mariadbDefaultStorageSize),
			"storageClassName": strOr(m.StorageClass, mariadbDefaultStorageClass),
		},
		"replicas": intOr(m.Replicas, 1),
	}
	if v := strOr(m.Version, ""); v != "" {
		spec["image"] = "mariadb:" + v
	}
	return addonEntry("MariaDB", "/img/addons/mysql.svg", "MariaDB", map[string]any{
		"MariaDB": map[string]any{
			"apiVersion": "k8s.mariadb.com/v1alpha1",
			"kind":       "MariaDB",
			"metadata":   map[string]any{"name": name},
			"spec":       spec,
		},
		"rootSecret": secret(rootSecret, map[string]any{"password": m.RootPassword.ValueString()}),
		"appSecret":  secret(appSecret, map[string]any{"password": m.Password.ValueString()}),
	})
}

// expand returns the Valkey entry, as in stack-templates
// services/affine/app.yaml. The Valkey add-on has no password.
func (m valkeyModel) expand(app string) map[string]any {
	mem := strOr(m.Memory, valkeyDefaultMemory)
	return addonEntry("Valkey", "/img/addons/redis.svg", "Valkey", map[string]any{
		"Valkey": map[string]any{
			"apiVersion": "rds.valkey.buf.red/v1alpha1",
			"kind":       "Valkey",
			"metadata":   map[string]any{"name": m.name(app)},
			"spec": map[string]any{
				"version":  strOr(m.Version, valkeyDefaultVersion),
				"arch":     "replica",
				"replicas": map[string]any{"shards": 1, "replicasOfShard": 1},
				"access":   map[string]any{"serviceType": "ClusterIP"},
				"storage": map[string]any{
					"capacity":         strOr(m.StorageSize, valkeyDefaultStorageSize),
					"storageClassName": strOr(m.StorageClass, valkeyDefaultStorageClass),
				},
				// Valkey wants requests.memory == limits.memory (plugin note).
				"resources": map[string]any{
					"requests": map[string]any{"cpu": "50m", "memory": mem},
					"limits":   map[string]any{"cpu": "500m", "memory": mem},
				},
			},
		},
	})
}

// expand returns the RustFS (S3) entry (kind Tenant), as in
// stack-templates services/akaunting/app.yaml.
func (m s3Model) expand(app string) map[string]any {
	name := m.name(app)
	creds := name + "-credentials"
	return addonEntry("RustFS", "/img/addons/rustfs.svg", "Tenant", map[string]any{
		"Tenant": map[string]any{
			"apiVersion": "rustfs.com/v1alpha1",
			"kind":       "Tenant",
			"metadata": map[string]any{
				"name": name,
				"annotations": map[string]any{
					"operator.rustfs.com/runtime-default-image-ack": s3DefaultImage,
				},
			},
			"spec": map[string]any{
				"image":       s3DefaultImage,
				"credsSecret": map[string]any{"name": creds},
				"pools": []any{map[string]any{
					"name":    "pool-0",
					"servers": intOr(m.Servers, 1),
					"persistence": map[string]any{
						"volumesPerServer": intOr(m.VolumesPerServer, 4),
						"volumeClaimTemplate": map[string]any{
							"accessModes":      []any{"ReadWriteOnce"},
							"resources":        map[string]any{"requests": map[string]any{"storage": strOr(m.StorageSize, s3DefaultStorageSize)}},
							"storageClassName": strOr(m.StorageClass, s3DefaultStorageClass),
						},
					},
				}},
			},
		},
		"credsSecret": secret(creds, map[string]any{
			"accesskey": m.AccessKey.ValueString(),
			"secretkey": m.SecretKey.ValueString(),
		}),
	})
}

// expand returns the platform Email entry (kind Smtp, no operator resource).
// The app receives SMTP_HOST, SMTP_PORT, SMTP_USER, SMTP_PASSWORD and
// SMTP_FROM; env maps them to the names the app reads.
func (m emailModel) expand() map[string]any {
	env := []any{}
	if !m.Env.IsNull() && !m.Env.IsUnknown() {
		keys := make([]string, 0, len(m.Env.Elements()))
		for k := range m.Env.Elements() {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if s, ok := m.Env.Elements()[k].(types.String); ok {
				env = append(env, map[string]any{"name": k, "value": s.ValueString()})
			}
		}
	}
	return map[string]any{
		"displayName":         "Email",
		"env":                 env,
		"icon":                "/img/addons/email.svg",
		"id":                  "kubero-smtp",
		"kind":                "Smtp",
		"resourceDefinitions": map[string]any{},
	}
}

// generateCredential returns a random alphanumeric credential.
func generateCredential() (string, error) {
	const alnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	max := big.NewInt(int64(len(alnum)))
	b := make([]byte, addonCredentialLength)
	for i := range b {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		b[i] = alnum[n.Int64()]
	}
	return string(b), nil
}

// fillCredential sets v to a new credential when it has no value yet.
func fillCredential(v *types.String) error {
	if !v.IsNull() && !v.IsUnknown() && v.ValueString() != "" {
		return nil
	}
	s, err := generateCredential()
	if err != nil {
		return err
	}
	*v = types.StringValue(s)
	return nil
}

// ---- schema -------------------------------------------------------------

func optString(desc string) schema.StringAttribute {
	return schema.StringAttribute{Optional: true, MarkdownDescription: desc}
}

func optInt(desc string) schema.Int64Attribute {
	return schema.Int64Attribute{Optional: true, MarkdownDescription: desc}
}

func keepOnDestroy() schema.BoolAttribute {
	return schema.BoolAttribute{
		Optional: true,
		MarkdownDescription: "Keep the add-on, its data and its credentials in the environment when this block is " +
			"removed or the app is destroyed or replaced: it is only detached from the app, and a later block with the " +
			"same add-on name attaches it again. A kept add-on still counts toward the plan's database and volume " +
			"limits until you delete it (dashboard, or `DELETE /api/pipelines/<project>/<environment>/shared-addons/<instance>`). " +
			"Defaults to `false`: the add-on and its data are deleted.",
	}
}

func generated(desc string) schema.StringAttribute {
	return schema.StringAttribute{Computed: true, Sensitive: true, MarkdownDescription: desc}
}

func addonBlocks() map[string]schema.Block {
	nameDesc := func(kind string) string {
		return fmt.Sprintf("Add-on name. Defaults to `%[1]s`; the API prefixes it with `<app name>-` when it "+
			"doesn't start with that already (so `web-%[1]s` by default), and adds a 4-character suffix to the "+
			"Kubernetes resource. The add-on is found again by this name.", kind)
	}
	return map[string]schema.Block{
		"postgresql": schema.ListNestedBlock{
			MarkdownDescription: "A PostgreSQL database (CloudNativePG), provisioned with the app. The app receives " +
				"`DATABASE_URL`, `PGHOST`, `PGPORT`, `PGUSER`, `PGPASSWORD`, `PGDATABASE` (and `PGHOST_RO`/`PGPORT_RO`). " +
				"Counts against the plan's database limit.",
			NestedObject: schema.NestedBlockObject{Attributes: map[string]schema.Attribute{
				"name":               optString(nameDesc("postgresql")),
				"version":            optString("PostgreSQL major version (image `ghcr.io/cloudnative-pg/postgresql:<version>`). Defaults to `" + pgDefaultVersion + "`."),
				"instances":          optInt("Number of instances (more than 1 is high availability). Defaults to `1`."),
				"storage_size":       optString("Volume size. Defaults to `" + pgDefaultStorageSize + "`."),
				"storage_class":      optString("Storage class. Defaults to `" + pgDefaultStorageClass + "`."),
				"database":           optString("Database to create. Defaults to `" + pgDefaultDatabase + "`."),
				"username":           optString("Owner of the database (the app connects as this user). Defaults to `" + pgDefaultUsername + "`."),
				"password":           generated("Generated password of `username`."),
				"superuser_password": generated("Generated password of the `postgres` superuser."),
				"keep_on_destroy":    keepOnDestroy(),
			}},
		},
		"mariadb": schema.ListNestedBlock{
			MarkdownDescription: "A MariaDB database, provisioned with the app. The app receives `DATABASE_URL`, " +
				"`MYSQL_URL`, `MYSQL_HOST`, `MYSQL_PORT`, `MYSQL_USER`, `MYSQL_PASSWORD` and `MYSQL_DATABASE`. Counts " +
				"against the plan's database limit.",
			NestedObject: schema.NestedBlockObject{Attributes: map[string]schema.Attribute{
				"name":            optString(nameDesc("mariadb")),
				"version":         optString("MariaDB version (image `mariadb:<version>`, e.g. `11.4`). Defaults to the operator's image."),
				"replicas":        optInt("Number of replicas (more than 1 is Galera high availability). Defaults to `1`."),
				"storage_size":    optString("Volume size. Defaults to `" + mariadbDefaultStorageSize + "`."),
				"storage_class":   optString("Storage class. Defaults to `" + mariadbDefaultStorageClass + "`."),
				"database":        optString("Database to create. Defaults to `" + mariadbDefaultDatabase + "`."),
				"username":        optString("Application user. Defaults to `" + mariadbDefaultUsername + "`."),
				"password":        generated("Generated password of `username`."),
				"root_password":   generated("Generated password of the `root` user."),
				"keep_on_destroy": keepOnDestroy(),
			}},
		},
		"valkey": schema.ListNestedBlock{
			MarkdownDescription: "A Valkey (Redis-compatible) cache, provisioned with the app. The app receives " +
				"`REDIS_URL`, `REDIS_HOST`, `REDIS_PORT`, `REDISHOST` and `REDISPORT`. No password.",
			NestedObject: schema.NestedBlockObject{Attributes: map[string]schema.Attribute{
				"name":            optString(nameDesc("valkey")),
				"version":         optString("Valkey version. Defaults to `" + valkeyDefaultVersion + "`."),
				"storage_size":    optString("Volume size. Defaults to `" + valkeyDefaultStorageSize + "`."),
				"storage_class":   optString("Storage class. Defaults to `" + valkeyDefaultStorageClass + "`."),
				"memory":          optString("Memory (request and limit). Defaults to `" + valkeyDefaultMemory + "`."),
				"keep_on_destroy": keepOnDestroy(),
			}},
		},
		"s3": schema.ListNestedBlock{
			MarkdownDescription: "S3-compatible object storage (RustFS), provisioned with the app. The app receives " +
				"`S3_ENDPOINT`, `S3_ACCESS_KEY`, `S3_SECRET_KEY` and the `AWS_*` equivalents (`AWS_ENDPOINT_URL`, " +
				"`AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_REGION`, ...). Uses `servers` x `volumes_per_server` " +
				"volumes.",
			NestedObject: schema.NestedBlockObject{Attributes: map[string]schema.Attribute{
				"name":               optString(nameDesc("s3")),
				"servers":            optInt("Server pods. Defaults to `1`."),
				"volumes_per_server": optInt("Volumes per server; servers x volumes must be at least 4. Defaults to `4`."),
				"storage_size":       optString("Size of each volume. Defaults to `" + s3DefaultStorageSize + "`."),
				"storage_class":      optString("Storage class. Defaults to `" + s3DefaultStorageClass + "`."),
				"access_key":         generated("Generated access key (root user)."),
				"secret_key":         generated("Generated secret key."),
				"keep_on_destroy":    keepOnDestroy(),
			}},
		},
		"email": schema.ListNestedBlock{
			MarkdownDescription: "Platform email (outbound SMTP), at most one per app. The app receives `SMTP_HOST`, " +
				"`SMTP_PORT`, `SMTP_USER`, `SMTP_PASSWORD` and `SMTP_FROM`. Included on paid plans.",
			NestedObject: schema.NestedBlockObject{Attributes: map[string]schema.Attribute{
				"env": schema.MapAttribute{
					ElementType: types.StringType,
					Optional:    true,
					MarkdownDescription: "Extra env vars for the app, usually mapping the SMTP variables to the names the " +
						"app reads, e.g. `{ MAIL_HOST = \"$(SMTP_HOST)\" }`.",
				},
				"keep_on_destroy": schema.BoolAttribute{
					Optional: true,
					MarkdownDescription: "Accepted for symmetry with the other blocks. Email is the environment's " +
						"shared node and is never deleted by this resource, so it has no effect.",
				},
			}},
		},
	}
}

// ---- validation of raw add-on entries ------------------------------------

// virtualAddonKinds have no operator resource (kubero-server
// VIRTUAL_ADDON_KINDS).
var virtualAddonKinds = map[string]bool{
	"FunctionGroup": true,
	"Tunnel":        true,
	"KuberoWaf":     true,
	"Smtp":          true,
}

// typedAlias maps a short kind people write to the typed block for it.
var typedAlias = map[string]string{
	"postgresql": "postgresql", "postgres": "postgresql", "pg": "postgresql", "cnpg": "postgresql",
	"mariadb": "mariadb", "mysql": "mariadb",
	"valkey": "valkey", "redis": "valkey",
	"s3": "s3", "rustfs": "s3", "minio": "s3",
	"email": "email", "smtp": "email", "mail": "email",
}

// validateRawAddons checks spec_json's add-on entries are complete enough
// to provision. An incomplete entry is stored by the server and never
// provisioned (#7), so it fails plan instead.
func validateRawAddons(spec map[string]any) []string {
	raw, ok := spec["addons"]
	if !ok || raw == nil {
		return nil
	}
	list, ok := raw.([]any)
	if !ok {
		return []string{"`addons` must be a list of add-on entries."}
	}
	var errs []string
	for i, e := range list {
		m, ok := e.(map[string]any)
		if !ok {
			errs = append(errs, fmt.Sprintf("addons[%d] is not an object.", i))
			continue
		}
		kind, _ := m["kind"].(string)
		if kind == "" {
			errs = append(errs, fmt.Sprintf("addons[%d] has no `kind`.", i))
			continue
		}
		if virtualAddonKinds[kind] {
			continue
		}
		if addonName(m) == "" || !hasResource(m, kind) {
			if block, ok := typedAlias[strings.ToLower(kind)]; ok {
				errs = append(errs, fmt.Sprintf("addons[%d] (kind %q) is a short form the server stores but never provisions. "+
					"Use a `%s {}` block on the app instead, or the full add-on entry as `stackblaze export` writes it.", i, kind, block))
				continue
			}
			errs = append(errs, fmt.Sprintf("addons[%d] (kind %q) is incomplete: it needs `resourceDefinitions` with the "+
				"add-on's %s resource (apiVersion, kind, metadata.name), as `stackblaze export` or a template writes it. "+
				"For PostgreSQL, MariaDB, Valkey, S3 and email use the typed blocks (`postgresql {}`, ...).", i, kind, kind))
			continue
		}
		if containsTemplateToken(m) {
			errs = append(errs, fmt.Sprintf("addons[%d] (kind %q) contains a template token (`{{...}}`), which the API "+
				"refuses outside template deploys. Put real values in, or use a typed block, which generates the credentials.", i, kind))
		}
	}
	return errs
}

func hasResource(m map[string]any, kind string) bool {
	rds, _ := m["resourceDefinitions"].(map[string]any)
	for _, v := range rds {
		def, _ := v.(map[string]any)
		if k, _ := def["kind"].(string); k == kind {
			if av, _ := def["apiVersion"].(string); av != "" && metadataName(def) != "" {
				return true
			}
		}
	}
	return false
}

func containsTemplateToken(v any) bool {
	switch t := v.(type) {
	case string:
		return strings.Contains(t, "{{")
	case map[string]any:
		for _, x := range t {
			if containsTemplateToken(x) {
				return true
			}
		}
	case []any:
		for _, x := range t {
			if containsTemplateToken(x) {
				return true
			}
		}
	}
	return false
}
