resource "vappcloud_security_group" "web" {
  account_id  = "acc_example"
  name        = "web"
  description = "Public HTTPS, office SSH"

  rule {
    direction = "ingress"
    protocol  = "tcp"
    from_port = 443
    to_port   = 443
    cidr      = "0.0.0.0/0"
  }

  rule {
    direction     = "ingress"
    protocol      = "tcp"
    from_port     = 22
    to_port       = 22
    named_cidr_id = vappcloud_named_cidr.office.id
    description   = "SSH from the office"
  }

  # Allow members of the app tier to reach this group on any port.
  rule {
    direction         = "ingress"
    protocol          = "all"
    security_group_id = vappcloud_security_group.app.id
  }

  rule {
    direction = "egress"
    protocol  = "all"
    cidr      = "0.0.0.0/0"
  }
}
