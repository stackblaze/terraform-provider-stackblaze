# A project with two environments. In the API and in this provider a
# project is a "pipeline" and an environment is a "phase".
resource "stackblaze_pipeline" "shop" {
  name = "shop"

  spec_json = jsonencode({
    deploymentstrategy = "docker"
    reviewapps         = false
    phases = [
      { name = "staging", enabled = true },
      { name = "production", enabled = true },
    ]
  })

  # Removing or disabling an environment deletes its namespace and every app,
  # pod and volume in it. While it still has workloads the API refuses the
  # change; set this to true to go ahead, then back to false.
  confirm_phase_delete = false
}
