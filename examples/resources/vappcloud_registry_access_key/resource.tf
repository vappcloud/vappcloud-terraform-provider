# For example: export TF_VAR_registry_ci_secret="$(openssl rand -hex 4)_$(openssl rand -hex 16)"
variable "registry_ci_secret" {
  type      = string
  sensitive = true
  ephemeral = true
}

resource "vappcloud_registry_access_key" "ci" {
  account_id        = vappcloud_registry.main.account_id
  name              = "build-server"
  access            = "publish"
  expires_in_days   = 90
  secret_wo         = var.registry_ci_secret
  secret_wo_version = 1
}
