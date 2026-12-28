# Runs on one machine of the cloud provider, which bills it.
resource "vappcloud_rendezvous" "main" {
  account_id          = vappcloud_account.example.id
  cloud_connection_id = vappcloud_cloud_connection.example.id
  replicas            = 1
}
