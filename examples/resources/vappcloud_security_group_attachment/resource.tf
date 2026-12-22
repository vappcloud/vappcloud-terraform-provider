resource "vappcloud_security_group_attachment" "web" {
  account_id        = "acc_example"
  security_group_id = vappcloud_security_group.web.id
  target_type       = "vmm"
  target_id         = vappcloud_vmm.web.id
}
