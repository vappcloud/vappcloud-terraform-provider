resource "vappcloud_redis" "sessions" {
  account_id   = vappcloud_account.example.id
  name         = "sessions"
  profile      = "cache-small"
  node_pool_id = vappcloud_node_pool.general.id
}

output "redis_host" {
  value = vappcloud_redis.sessions.host
}

output "redis_password" {
  value     = vappcloud_redis.sessions.password
  sensitive = true
}
