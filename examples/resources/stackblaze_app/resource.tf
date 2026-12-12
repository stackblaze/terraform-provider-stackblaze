resource "stackblaze_pipeline" "shop" {
  name = "shop"
  spec_json = jsonencode({
    deploymentstrategy = "docker"
    phases             = [{ name = "production", enabled = true }]
  })
}

# An app in the shop project's production environment, with a PostgreSQL
# database and a Valkey cache. The blocks expand to the full add-ons the API
# provisions and generate their credentials; the app receives DATABASE_URL,
# PG*, REDIS_URL and REDIS_*.
resource "stackblaze_app" "web" {
  pipeline = stackblaze_pipeline.shop.name
  phase    = "production"
  name     = "web"

  spec_json = jsonencode({
    deploymentstrategy = "docker"
    image              = { repository = "nginxdemos/hello", tag = "latest", containerPort = 80 }
    web                = { replicaCount = 1 }
    envVars = [
      { name = "LOG_LEVEL", value = "info" },
    ]
  })

  postgresql {
    database = "shop"
    username = "shop"
  }

  valkey {}
}
