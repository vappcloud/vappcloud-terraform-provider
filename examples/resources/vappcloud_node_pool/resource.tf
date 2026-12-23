# A DigitalOcean pool launches up to max_members droplets through the
# organization's connected DigitalOcean connection.
resource "vappcloud_node_pool" "general" {
  account_id = vappcloud_account.example.id
  name       = "general"

  template = {
    capacity = "digitalocean"
    size     = "s-2vcpu-4gb-intel"
    image    = { name = "vapp-default" }
  }

  min_members = 0
  max_members = 3
  labels      = { tier = "web" }
}

# A self-hosted pool adds VMMs to enrolled on-prem devices that match every
# requirement (device labels, zone labels, or vapp.io/* built-ins).
resource "vappcloud_node_pool" "rack_a" {
  account_id = vappcloud_account.example.id
  name       = "rack-a"

  template = {
    capacity = "self_hosted"
    size     = "vmm.g.medium"
    image    = { name = "vapp-default" }
  }

  requirement = [{ label = "rack", values = ["a"] }]
  max_members = 4
}
