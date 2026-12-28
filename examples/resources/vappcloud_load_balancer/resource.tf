# Public HTTPS load balancer on a node pool, behind Cloudflare.
resource "vappcloud_load_balancer" "shop" {
  account_id         = vappcloud_account.example.id
  name               = "shop"
  domain             = "shop.example.com"
  cloudflare_zone_id = var.cloudflare_zone_id
  http_redirect      = true

  node_pool = {
    id       = vappcloud_node_pool.general.id
    gateways = 2
  }

  listeners = {
    https = {
      port = 443
      rules = [
        { path_prefix = "/api", target_group = "api", timeout_seconds = 60 },
        { target_group = "web" },
      ]
    }
  }

  target_groups = {
    web = {
      application_numeric_id = vappcloud_application_instance.web.numeric_id
      port                   = 8080
    }
    api = {
      application_numeric_id = vappcloud_application_instance.api.numeric_id
      port                   = 3000
      health_check           = { path = "/healthz" }
    }
  }
}

# Private HTTP load balancer on your own server.
resource "vappcloud_load_balancer" "internal" {
  account_id = vappcloud_account.example.id
  name       = "internal"
  domain     = "tools.4lock.internal"
  devices    = { ids = [vappcloud_device.server.id] }

  listeners = {
    http = {
      port  = 8080
      rules = [{ target_group = "web" }]
    }
  }

  target_groups = {
    web = {
      application_numeric_id = vappcloud_application_instance.web.numeric_id
      port                   = 8080
    }
  }
}
