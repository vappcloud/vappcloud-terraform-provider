resource "vappcloud_volume_attachment" "data" {
  account_id = vappcloud_account.example.id
  volume_id  = vappcloud_volume.data.id
  vmm_id     = vappcloud_device.server.default_vmm_id
  mount_path = "/data"
}
