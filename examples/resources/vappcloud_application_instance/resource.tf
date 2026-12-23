resource "vappcloud_application_instance" "nginx" {
  account_id            = vappcloud_account.example.id
  name                  = "nginx"
  description           = "Example marketplace deployment"
  load_balancing_policy = "round_robin"

  source = {
    kind                       = "marketplace"
    marketplace_application_id = data.vappcloud_marketplace_applications.catalog.items[0].id
    marketplace_version_id     = data.vappcloud_marketplace_versions.nginx.items[0].id
  }

  # Install onto a node pool; the platform picks the member VMMs and reports
  # them in `placements`.
  pool      = vappcloud_node_pool.general.name
  replicas  = 2
  cpu_cores = 0.5
  memory_mb = 512

  topology_spread = {
    max_skew           = 1
    when_unsatisfiable = "DO_NOT_SCHEDULE" # one replica per member where possible
  }
}
