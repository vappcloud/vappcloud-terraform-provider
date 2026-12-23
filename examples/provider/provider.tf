terraform {
  required_version = ">= 1.5.0"
  required_providers {
    vappcloud = {
      source  = "vappcloud/vappcloud"
      version = "~> 2.0"
    }
  }
}

# Sign in once (opens the browser, like `aws sso login`):
#
#   vappctl login
#
# With no other credentials configured, the provider signs with the vappctl
# `default` profile (or `profile` / VAPPCLOUD_PROFILE) and its api_url.
provider "vappcloud" {}
