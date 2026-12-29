resource "vappcloud_bucket_access_key" "app" {
  account_id = vappcloud_bucket.files.account_id
  bucket     = vappcloud_bucket.files.name
  name       = "web-app"
  mode       = "read_write"
}

output "s3_access_key" {
  value = vappcloud_bucket_access_key.app.access_key
}

output "s3_secret_key" {
  value     = vappcloud_bucket_access_key.app.secret_key
  sensitive = true
}
