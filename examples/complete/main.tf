terraform {
  required_providers {
    stackblaze = {
      source = "stackblaze/stackblaze"
    }
  }
}

variable "endpoint" {
  type        = string
  description = "StackBlaze API base URL (or set STACKBLAZE_API_URL)."
  default     = null
}

variable "token" {
  type        = string
  description = "StackBlaze API token, sb_pat_... (or set STACKBLAZE_TOKEN)."
  sensitive   = true
  default     = null
}

variable "project" {
  type        = string
  description = "Project (pipeline) name."
  default     = "acme"
}

provider "stackblaze" {
  endpoint = var.endpoint
  token    = var.token
}

# A project (the API calls it a pipeline) with one environment (phase),
# production. Creating a project through Terraform switches Infrastructure
# as Code on for it.
resource "stackblaze_pipeline" "acme" {
  name = var.project

  spec_json = jsonencode({
    deploymentstrategy = "docker"
    reviewapps         = false
    buildpack = {
      name     = "Docker"
      language = "docker"
    }
    phases = [
      { name = "production", enabled = true },
    ]
  })

  # Removing or disabling an environment on a dedicated cluster deletes its
  # namespace and everything in it. The API refuses that while the namespace
  # still has workloads; set this to true to confirm the deletion.
  # confirm_phase_delete = true
}

# A web app in that pipeline, with a managed PostgreSQL database. The
# `postgresql` block expands to the full add-on the API provisions and
# generates its passwords (kept in state as sensitive values); the app
# receives DATABASE_URL, PGHOST, PGPORT, PGUSER, PGPASSWORD and PGDATABASE.
resource "stackblaze_app" "web" {
  pipeline = stackblaze_pipeline.acme.name
  phase    = "production"
  name     = "web"

  spec_json = jsonencode({
    deploymentstrategy = "docker"
    image = {
      repository    = "nginxdemos/hello"
      tag           = "latest"
      containerPort = 80
    }
    web    = { replicaCount = 2 }
    worker = { replicaCount = 0 }
    envVars = [
      { name = "LOG_LEVEL", value = "info" },
    ]
  })

  postgresql {
    database = "web"
    username = "web"
  }
}

# The generated database password, e.g. for a migration job outside the app.
output "database_password" {
  value     = stackblaze_app.web.postgresql[0].password
  sensitive = true
}
