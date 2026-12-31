resource "vappcloud_kms_key" "orders" {
  account_id  = vappcloud_kms.main.account_id
  name        = "orders"
  description = "Order data of the shop"
  renew_days  = 365
}
