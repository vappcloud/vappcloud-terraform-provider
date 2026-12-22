resource "vappcloud_named_cidr" "office" {
  account_id = "acc_example"
  name       = "office"
  cidrs      = ["203.0.113.0/24", "198.51.100.0/24"]
}
