# Terraform Provider for StackBlaze

Manage [StackBlaze](https://stackblaze.com) projects, environments, apps and
add-ons as code with Terraform (or OpenTofu). The provider is a thin client
over the StackBlaze REST API: every change goes through the same
authenticated, plan-gated, tenant-scoped endpoints the dashboard and the StackBlaze
CLI (`stackblaze`) use.

> **Not published yet.** The provider is not on the Terraform or OpenTofu
> registry and has no releases. Build it from source and point Terraform at
> it with `dev_overrides`; see [Local development](#local-development).

## Terms

The dashboard and the StackBlaze CLI say *project* and *environment*. The API, and
so this provider, still say *pipeline* and *phase*:

| Dashboard / CLI | Provider |
| --- | --- |
| Project | `stackblaze_pipeline`, the `pipeline` attribute |
| Environment (production, staging, ...) | a `phases` entry, the `phase` attribute |
| App (service) | `stackblaze_app` |
| Add-on (database, cache, bucket, email) | typed blocks on `stackblaze_app` |

## Usage

```hcl
terraform {
  required_providers {
    stackblaze = {
      source = "stackblaze/stackblaze"
    }
  }
}

provider "stackblaze" {
  endpoint = "https://dashboard.stackblaze.com" # or STACKBLAZE_API_URL
  token    = var.stackblaze_token               # or STACKBLAZE_TOKEN
}

variable "stackblaze_token" {
  type      = string
  sensitive = true
}

# A project with one environment, production.
resource "stackblaze_pipeline" "acme" {
  name = "acme"
  spec_json = jsonencode({
    deploymentstrategy = "docker"
    phases             = [{ name = "production", enabled = true }]
  })
}

# An app in acme's production environment, with a PostgreSQL database.
resource "stackblaze_app" "web" {
  pipeline = stackblaze_pipeline.acme.name
  phase    = "production"
  name     = "web"
  spec_json = jsonencode({
    deploymentstrategy = "docker"
    image              = { repository = "nginxdemos/hello", tag = "latest", containerPort = 80 }
    web                = { replicaCount = 2 }
  })

  # The app receives DATABASE_URL, PGHOST, PGPORT, PGUSER, PGPASSWORD and PGDATABASE.
  postgresql {}
}
```

More examples:

- [`examples/complete`](examples/complete): a project, an app with a
  database, and an output for the generated password.
- [`examples/resources`](examples/resources): one example per resource, with
  import commands.
- [`docs/`](docs): the generated reference for the provider and every
  resource.

## Authentication

| Setting | Argument | Environment |
| --- | --- | --- |
| API base URL (your dashboard URL) | `endpoint` | `STACKBLAZE_API_URL` |
| API token (`sb_pat_...`) | `token` | `STACKBLAZE_TOKEN` |

Create a token in the dashboard under **Settings > API tokens**. Older
`kbr_pat_...` tokens keep working. The provider checks the endpoint and token
when it starts and fails with a clear message if either is wrong.

## Infrastructure as Code is switched on per project

The API accepts Terraform's changes (its `apply` endpoints) only for projects
with Infrastructure as Code on (`iacEnabled`):

- A project **created with Terraform** has it on.
- For a project **created in the dashboard** or with the CLI, a project editor
  turns it on under **Project Settings > General > Infrastructure as Code**.
  Until then every apply to it fails with HTTP 403:

  ```text
  Error: Updating app

  HTTP 403: Infrastructure as Code is not enabled for project "acme". Enable it
  under Project Settings → General → Infrastructure as Code.
  ```

Reading (refresh, `plan` of unchanged resources, import) works either way.

## Add-ons

Declare add-ons with typed blocks on `stackblaze_app`. Each block expands to
the full add-on the API provisions (the same definitions the stack templates
deploy) and generates its credentials, which are kept in state as sensitive
attributes, e.g. `stackblaze_app.web.postgresql[0].password`.

| Block | Add-on | The app receives |
| --- | --- | --- |
| `postgresql {}` | PostgreSQL (CloudNativePG) | `DATABASE_URL`, `PGHOST`, `PGPORT`, `PGUSER`, `PGPASSWORD`, `PGDATABASE`, `PGHOST_RO`, `PGPORT_RO` |
| `mariadb {}` | MariaDB | `DATABASE_URL`, `MYSQL_URL`, `MYSQL_HOST`, `MYSQL_PORT`, `MYSQL_USER`, `MYSQL_PASSWORD`, `MYSQL_DATABASE` |
| `valkey {}` | Valkey (Redis-compatible), no password | `REDIS_URL`, `REDIS_HOST`, `REDIS_PORT`, `REDISHOST`, `REDISPORT` |
| `s3 {}` | S3-compatible object storage (RustFS) | `S3_ENDPOINT`, `S3_ACCESS_KEY`, `S3_SECRET_KEY` and the `AWS_*` equivalents |
| `email {}` | Platform email (paid plans) | `SMTP_HOST`, `SMTP_PORT`, `SMTP_USER`, `SMTP_PASSWORD`, `SMTP_FROM` |

```hcl
resource "stackblaze_app" "web" {
  # ...
  postgresql {
    database     = "shop"   # default "app"
    username     = "shop"   # default "app"
    storage_size = "5Gi"    # default "1Gi"
  }
  valkey {}
  email {
    env = { MAIL_HOST = "$(SMTP_HOST)" } # map SMTP_* to the names your app reads
  }
}
```

Every setting is in the [`stackblaze_app` reference](docs/resources/app.md).

How add-ons behave:

- **The API runs add-ons in the environment.** An add-on is attached to the
  app that declares it. Its name is prefixed with the app name unless it
  already starts with it (`postgresql` by default, so `web-postgresql`;
  `name = "shop-db"` gives `web-shop-db`), and the Kubernetes resource gets a
  4-character suffix (`web-postgresql-l7tw`).
- **Removing a block, or destroying the app, deletes the add-on and its
  data**, unless the block sets `keep_on_destroy = true` (below). The provider
  detaches it and removes it from the environment. An add-on another app also
  uses is detached only, with a warning. Changing the app's `name`, `pipeline`
  or `phase` replaces the app, and its add-ons with it.
- **`keep_on_destroy = true`** keeps the add-on, its data and its credentials
  in the environment when the block is removed or the app is destroyed or
  replaced: it is only detached, and `plan`/`apply` say so. A later block
  with the same add-on name, on an app with the same name, attaches it again
  instead of creating a new one. Re-added to the same resource, the block
  gets its credentials back. After a destroy they are gone with the state, so
  a new app uses the add-on as is and its credential attributes are empty.
  Because the name carries the app's name, an app that is renamed does not
  pick the kept add-on up: attach it from the dashboard canvas.
  **A kept add-on still counts toward the plan's database and volume
  limits** (HTTP 402 once they are reached) until you delete it, from the
  dashboard or with
  `DELETE /api/pipelines/<project>/<environment>/shared-addons/<instance>`.
  Destroying the project still deletes everything in its environments.

  ```hcl
  postgresql {
    name            = "shop-db"
    keep_on_destroy = true
  }
  ```
- **Settings take effect when the add-on is created.** Changing a block's
  settings later (size, version, ...) is sent with the app, but whether the
  running add-on changes is up to the API; check the dashboard.
- **Detached outside Terraform:** plan shows the block being added back, and
  apply attaches the existing add-on again, with its data and credentials.
- **`email {}`** links the app to its environment's Email when the app is
  created. Adding the block to an existing app links it, and removing it
  unlinks it (its `SMTP_*` variables go), on StackBlaze servers that link and
  unlink Email on update. On an older server, apply warns instead
  (`Email is not linked to this app` / `Email is still linked to this app`):
  link or detach Email from the dashboard canvas.
- **Raw entries.** `spec_json` can still carry add-ons under `addons`, but
  only as full entries (`kind` plus `resourceDefinitions`, as
  `stackblaze export` writes them). Short forms such as
  `addons = [{ kind = "postgresql" }]` used to be stored and never
  provisioned; they now fail at `plan`:

  ```text
  Error: Add-on would not be provisioned

  addons[0] (kind "postgresql") is a short form the server stores but never
  provisions. Use a `postgresql {}` block on the app instead, or the full add-on
  entry as `stackblaze export` writes it.
  ```

## Plan limits (HTTP 402)

Your plan limits how many projects, apps, databases and volumes a workspace
can have, and which add-ons it can use. An apply that would go over a limit
changes nothing and fails with HTTP 402, for example:

```text
Error: Updating app

HTTP 402: Your plan includes 10 databases per workspace. Delete one or upgrade to add another.
```

```text
HTTP 402: The Email add-on isn’t included on your current plan. Upgrade to attach it.
```

PostgreSQL, MariaDB and Valkey all count as databases. The API reports the
current usage and limits:

```bash
curl -s -H "Authorization: Bearer $STACKBLAZE_TOKEN" "$STACKBLAZE_API_URL/api/tenants/current/plan-usage"
```

## Changes made outside Terraform (drift)

On refresh, the provider reads each project and app and compares it with
**every field you set in `spec_json`**. If someone changed one of them in the
dashboard, with the CLI or through the API (say, the app's replicas), `plan`
shows the difference and `apply` puts your value back:

```text
  ~ resource "stackblaze_app" "web" {
      ~ spec_json = jsonencode(
          ~ {
              ~ web                = {
                  ~ replicaCount = 3 -> 1
                }
```

What is not compared:

- **Fields you don't set.** The API fills in many of them (ingress host, pod
  size, the injected `PORT` variable), so they never cause a diff, and a
  change to them is not shown either.
- **Masked values.** The API never returns env var values or add-on
  credentials, so a change to them can't be seen.
- **Env vars you don't declare.** Add-ons write their connection variables
  into the app's env, so extra variables are not reported.
- **Add-on settings.** Typed add-ons are checked for presence only (detached
  or not).

## Removing environments that still have workloads

When an environment (phase) runs on a dedicated cluster, it has its own
namespace there. **Deleting or disabling that environment deletes its
namespace and everything in it**: apps, pods, volumes and their data. If the
namespace still holds workloads (or can't be checked), the API refuses the
update, nothing is changed, and `terraform apply` fails with:

```text
Error: Environments still have workloads

The update was refused because these environments' namespaces still hold
workloads. Nothing was changed.

  - dev (cluster east, namespace acme-dev): 2 apps, 3 pods, 1 PVC

Set confirm_phase_delete = true to delete these environments and everything in their namespaces.
```

To go ahead, set `confirm_phase_delete = true` on the `stackblaze_pipeline`
and apply again. It is sent as the `confirmPhaseDelete=true` query parameter,
never as part of the spec. Set it back to `false` afterwards so a later edit
can't delete an environment by accident.

Moving an environment to another cluster is always refused while its
namespace has workloads, whatever `confirm_phase_delete` says. Move or delete
the workloads first.

## Import

```bash
terraform import stackblaze_pipeline.acme acme
terraform import stackblaze_app.web acme/production/web
```

`spec_json` is filled from the live spec, so the first `plan` after an import
lists the fields the API set that your configuration leaves out. Applying
doesn't remove them: the API keeps fields an apply leaves out. Add-on blocks
are not imported. Declare them and the next apply uses the existing add-ons
as they are; their credential attributes stay empty, since Terraform did not
create them.

## Why `spec_json`?

A StackBlaze app spec is large and changes with the platform. Rather than
freeze a partial schema into the provider, the spec is passed as JSON with
`jsonencode`. To get a valid one, set the app up once in the dashboard, run
`stackblaze export -p <project>` (StackBlaze CLI), and paste the spec. `name`, `pipeline` and
`phase` come from the resource's attributes; leave them out of the spec.

## Local development

Build the provider into a directory of its own and tell Terraform to use it:

```bash
go build -o ~/.terraform.d/stackblaze-dev/terraform-provider-stackblaze .
```

```hcl
# ~/.terraformrc (or a file named by TF_CLI_CONFIG_FILE)
provider_installation {
  dev_overrides {
    "stackblaze/stackblaze" = "/home/you/.terraform.d/stackblaze-dev" # the directory, not the binary
  }
  direct {}
}
```

With the override in place, skip `terraform init` for this provider: run
`terraform plan` / `apply` straight away. Terraform prints a "Provider
development overrides are in effect" warning on every run.

Checks and tests:

```bash
go build ./...
go vet ./...
go test ./...                 # unit tests, no API needed

# Acceptance tests: real applies against an API. Each test creates its own
# project named tf-acc-<random> and destroys it; TestAccTypedPostgresql uses
# one database of the workspace's quota while it runs. Unset
# TF_CLI_CONFIG_FILE first: the tests run the provider in-process.
TF_ACC=1 STACKBLAZE_API_URL=https://... STACKBLAZE_TOKEN=sb_pat_... \
  go test ./internal/provider -run TestAcc -v -timeout 30m

go generate ./...             # regenerate docs/ after a schema or example change
```

## License

MIT
