resource "vappcloud_mail_app" "shop" {
  account_id      = vappcloud_mail.main.account_id
  name            = "Online shop"
  allowed_senders = ["orders@${vappcloud_mail_domain.example.name}"]
}
