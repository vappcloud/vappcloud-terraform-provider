resource "vappcloud_registry_repository" "team" {
  account_id    = vappcloud_registry.main.account_id
  name          = "team-npm"
  format        = "npm"
  keep_versions = 20
}

# A repository that every new registry starts with.
import {
  to = vappcloud_registry_repository.cargo
  id = "acc_example/cargo-private"
}

resource "vappcloud_registry_repository" "cargo" {
  account_id = vappcloud_registry.main.account_id
  name       = "cargo-private"
  format     = "cargo"
}
