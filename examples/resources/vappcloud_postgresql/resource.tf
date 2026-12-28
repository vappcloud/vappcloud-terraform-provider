variable "postgresql_password" {
  type      = string
  sensitive = true
  ephemeral = true
}

resource "vappcloud_postgresql" "main" {
  account_id   = vappcloud_account.example.id
  name         = "orders"
  node_pool_id = vappcloud_node_pool.general.id
  profile      = "vapp.g.medium"
  storage_gib  = 50

  parameters = {
    max_connections = "200"
  }

  password_wo         = var.postgresql_password
  password_wo_version = 1
}

output "postgresql_host" {
  value = vappcloud_postgresql.main.host
}
