terraform {
  required_providers {
    stackblaze = {
      source = "stackblaze/stackblaze"
    }
  }
}

# Both settings can come from the environment instead:
# STACKBLAZE_API_URL and STACKBLAZE_TOKEN.
provider "stackblaze" {
  endpoint = "https://dashboard.stackblaze.com" # your StackBlaze URL
  token    = var.stackblaze_token               # sb_pat_...
}

variable "stackblaze_token" {
  type      = string
  sensitive = true
}
