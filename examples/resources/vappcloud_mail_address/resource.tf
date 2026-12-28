resource "vappcloud_mail_address" "sales" {
  account_id  = vappcloud_mail.main.account_id
  address     = "sales@${vappcloud_mail_domain.example.name}"
  kind        = "group"
  delivers_to = [vappcloud_mail_inbox.anna.address, "partner@example.net"]
}
