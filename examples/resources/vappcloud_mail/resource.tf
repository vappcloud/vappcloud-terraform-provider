resource "vappcloud_mail" "main" {
  account_id  = vappcloud_account.example.id
  hostname    = "mail.example.com"
  profile     = "mail-small"
  storage_gib = 20

  servers = [{
    device_id = vappcloud_device.example.id
    vmm_id    = vappcloud_vmm.example.id
  }]

  spam_level = "strict"
}

# Publish these records at your DNS provider.
output "mail_server_records" {
  value = vappcloud_mail.main.hostname_records
}
