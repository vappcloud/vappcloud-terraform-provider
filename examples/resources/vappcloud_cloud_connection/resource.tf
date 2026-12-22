variable "digitalocean_token" {
  type      = string
  sensitive = true
  ephemeral = true
}

resource "digitalocean_project" "vappcloud" {
  name = "vappcloud"
}

resource "vappcloud_cloud_connection" "do" {
  name           = "digitalocean"
  cloud_provider = "digitalocean"
  project_uuid   = digitalocean_project.vappcloud.id
  api_token_wo   = var.digitalocean_token
  default_region = "fra1"
}
