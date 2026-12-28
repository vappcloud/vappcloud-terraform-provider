variable "anna_password" {
  type      = string
  sensitive = true
  ephemeral = true
}

resource "vappcloud_mail_inbox" "anna" {
  account_id  = vappcloud_mail.main.account_id
  address     = "anna@${vappcloud_mail_domain.example.name}"
  name        = "Anna"
  password_wo = var.anna_password
}
