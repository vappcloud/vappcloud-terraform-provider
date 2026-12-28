# Three copies on three devices: one can fail, and the keys keep working.
data "vappcloud_device" "server" {
  for_each = toset(["dev_0123456789abcdef", "dev_123456789abcdef0", "dev_23456789abcdef01"])
  id       = each.value
}

resource "vappcloud_kms" "main" {
  account_id = "acc_example"
  vmm_ids    = [for device in data.vappcloud_device.server : device.default_vmm_id]
}

# An app needs the addresses, this certificate and an access key from the Console.
output "kms" {
  value = {
    urls           = vappcloud_kms.main.urls
    ca_certificate = vappcloud_kms.main.ca_certificate
  }
}
