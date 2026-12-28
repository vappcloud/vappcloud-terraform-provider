# Taking account_id from vappcloud_monitoring creates that one first.
resource "vappcloud_monitoring_vmm" "server" {
  account_id = vappcloud_monitoring.main.account_id
  vmm_id     = vappcloud_vmm.example.id
}
