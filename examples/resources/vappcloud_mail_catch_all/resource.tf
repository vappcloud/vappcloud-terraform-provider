resource "vappcloud_mail_catch_all" "example" {
  account_id = vappcloud_mail.main.account_id
  domain_id  = vappcloud_mail_domain.example.id
  address    = vappcloud_mail_inbox.anna.address
}
