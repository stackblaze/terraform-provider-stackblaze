# Examples

| Directory | What it shows |
| --- | --- |
| [`complete/`](complete) | A project with one environment, an app with a PostgreSQL database, and an output for the generated password. |
| [`provider/`](provider) | Provider configuration (used in the generated docs). |
| [`resources/stackblaze_pipeline/`](resources/stackblaze_pipeline) | A project with two environments, and its import command. |
| [`resources/stackblaze_app/`](resources/stackblaze_app) | An app with PostgreSQL and Valkey, and its import command. |

The provider isn't published yet, so build it and set up `dev_overrides`
first (see **Local development** in the [root README](../README.md)). With
the override in place there is no `terraform init` step:

```bash
export STACKBLAZE_API_URL="https://dashboard.stackblaze.com"   # your StackBlaze URL
export STACKBLAZE_TOKEN="sb_pat_..."

cd complete
terraform plan
terraform apply
terraform destroy   # deletes the project, the app and its database
```

In `complete/` you can copy `terraform.tfvars.example` to `terraform.tfvars`
and set the values there instead. The resource examples set `endpoint` in the
provider block and take the token from the `stackblaze_token` variable
(`TF_VAR_stackblaze_token`).

Project names are unique per workspace: change `acme` / `shop` if they are
already in use.
