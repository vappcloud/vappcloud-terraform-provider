resource "vappcloud_monitoring" "main" {
  account_id             = vappcloud_account.example.id
  node_pool_id           = vappcloud_node_pool.general.id
  metrics_retention_days = 90
  logs_retention_days    = 30
  logs_disk_limit_gib    = 10
}
