resource "vappcloud_mail_webhook" "shop" {
  account_id = vappcloud_mail.main.account_id
  url        = "https://shop.example.com/mail-events"
  events     = ["message.failed", "message.complained"]
}
