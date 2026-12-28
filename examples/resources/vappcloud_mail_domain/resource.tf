resource "vappcloud_mail_domain" "example" {
  account_id = vappcloud_mail.main.account_id
  name       = "example.com"
}

# Only sends; mail to this domain keeps arriving where it arrives now.
resource "vappcloud_mail_domain" "shop" {
  account_id = vappcloud_mail.main.account_id
  name       = "shop.example.com"
  use        = "sending"
}

# Publish these records at your DNS provider.
output "mail_domain_records" {
  value = vappcloud_mail_domain.example.records
}
