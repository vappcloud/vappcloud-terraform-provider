resource "vappcloud_bucket" "files" {
  account_id = vappcloud_account.example.id
  name       = "app-files"
  versioning = true

  tags = {
    team = "web"
  }
}
