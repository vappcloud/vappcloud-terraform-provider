resource "vappcloud_volume" "data" {
  account_id = vappcloud_account.example.id
  device_id  = vappcloud_device.server.id
  name       = "data"
  size_gb    = 20

  lifecycle {
    prevent_destroy = true
  }
}
