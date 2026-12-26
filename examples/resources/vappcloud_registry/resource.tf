# The account's private registry, on the default VMM of an enrolled device.
data "vappcloud_device" "server" {
  id = "dev_0123456789abcdef"
}

resource "vappcloud_registry" "main" {
  account_id  = data.vappcloud_device.server.account_id
  vmm_id      = data.vappcloud_device.server.default_vmm_id
  storage_gib = 50
}

output "docker_mirror" {
  value = vappcloud_registry.main.url
}
