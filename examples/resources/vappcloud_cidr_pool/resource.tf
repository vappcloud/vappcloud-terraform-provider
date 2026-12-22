# The default pools an account needs before a device can enroll.
locals {
  pools = {
    vmm           = { name = "Default VMM", cidr = "10.64.0.0/10", allocation_prefix = 24 }
    vapp_endpoint = { name = "Default vApp Endpoint", cidr = "10.30.0.0/16", allocation_prefix = 32 }
    vapp_service  = { name = "Default vApp Service", cidr = "10.40.0.0/16", allocation_prefix = 32 }
  }
}

resource "vappcloud_cidr_pool" "default" {
  for_each          = local.pools
  account_id        = "acc_example"
  name              = each.value.name
  purpose           = each.key
  cidr              = each.value.cidr
  allocation_prefix = each.value.allocation_prefix
  is_default        = true
}
