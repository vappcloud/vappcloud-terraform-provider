# Staging end-to-end customer journey, entirely in Terraform:
#   account -> IAM (policy, group, attachment) -> networking (default pools,
#   named CIDR, security group) -> device + DigitalOcean droplet -> marketplace
#   app on the droplet's VMM -> security group on the app -> app running.
# `tofu destroy` then proves teardown, and a second apply proves re-creation.
#
# Run: ./coverage.sh (see README.md)

terraform {
  required_version = ">= 1.11.0"
  required_providers {
    vappcloud = { source = "vappcloud/vappcloud" }
  }
}

variable "cloud_connection_id" {
  type        = string
  description = "Organization-scoped DigitalOcean connection (owned by staging-ci-bootstrap)."
}

variable "account_id" {
  type        = string
  description = "Account the journey runs in; must match the SSO profile's account."
}

variable "create_default_pools" {
  type    = bool
  default = false
}

variable "attach_app_security_group" {
  type        = bool
  default     = false
  description = "Needs the app's numeric_id from the API (vappcloud/api#1390)."
}

variable "round" {
  type        = string
  default     = "base"
  description = "`base`, or `updated` to change every mutable field in place."
  validation {
    condition     = contains(["base", "updated"], var.round)
    error_message = "round is base or updated."
  }
}

variable "name_prefix" {
  type    = string
  default = "tf-e2e"
}

variable "cloud_region" {
  type    = string
  default = "fra1"
}

variable "cloud_size" {
  type    = string
  default = "s-2vcpu-4gb-intel"
}

variable "cloud_image" {
  type    = string
  default = "ubuntu-24-04-x64"
}

variable "marketplace_application_id" {
  type        = string
  default     = null
  description = "Leave null on the first plan: the `marketplace` output lists the catalog."
}

variable "marketplace_version_id" {
  type    = string
  default = null
}

# A public GitHub repository ("owner/name") to build the GitHub app from; null
# skips it. Its main branch must serve HTTP on port 3000 via `npm start`.
variable "github_repository" {
  type    = string
  default = null
}

# Credentials and API URL come from `vappctl login` (the vappctl default profile).
provider "vappcloud" {}
