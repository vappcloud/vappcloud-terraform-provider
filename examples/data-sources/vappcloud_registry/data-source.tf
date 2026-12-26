data "vappcloud_registry" "main" {
  account_id = "acc_example"
}

output "npm_address" {
  value = data.vappcloud_registry.main.repositories["npm-private"].url
}
