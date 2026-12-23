# Pin a node pool to the account's DigitalOcean ams3 zone without hard-coding
# its ID (the platform assigns it, and it changes if the zone is re-created).
data "vappcloud_zones" "ams3" {
  account_id = vappcloud_account.example.id
  kind       = "cloud"
  region     = "ams3"
}

resource "vappcloud_node_pool" "web" {
  account_id = vappcloud_account.example.id
  name       = "web"
  zones      = toset(data.vappcloud_zones.ams3.ids)

  template = {
    capacity = "digitalocean"
    size     = "s-2vcpu-4gb-intel"
    image    = { name = "vapp-default", revision = 2 }
  }
}
