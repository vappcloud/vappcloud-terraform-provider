# 1. Account vending (G13, api#1416): a new account created and deleted through
#    the `vappctl login` STS session (owner, or organizations:CreateAccount).
#    The workload below still runs in var.account_id: entering the new account
#    in the same run needs per-account credentials (follow-up).
resource "vappcloud_account" "vended" {
  name        = "${var.name_prefix}-vended"
  description = local.updated ? "vended by the journey (updated)" : "vended by the journey"
}

locals {
  account_id = var.account_id
  # `round = "updated"` changes every mutable field in place (live update test).
  updated = var.round == "updated"
}

# 2. IAM: an operators group with a read-only policy attached.
resource "vappcloud_iam_policy" "operators" {
  account_id  = local.account_id
  name        = "${var.name_prefix}-operators-readonly"
  description = "Read-only access for journey operators."

  statement {
    actions   = local.updated ? ["vmm:GetVm", "vmm:ListVms", "vmm:UpdateVm"] : ["vmm:GetVm", "vmm:ListVms"]
    resources = ["*"]
  }
}

# An extra, non-default version of the policy (explicit deny).
resource "vappcloud_iam_policy_version" "audit" {
  policy_id      = vappcloud_iam_policy.operators.id
  set_as_default = false

  statement {
    effect    = "Deny"
    actions   = ["vmm:DeleteVm"]
    resources = ["*"]
  }
}

resource "vappcloud_iam_group" "operators" {
  name = "${var.name_prefix}-operators"
}

resource "vappcloud_iam_policy_attachment" "operators" {
  policy_id   = vappcloud_iam_policy.operators.id
  target_type = "group"
  target_id   = vappcloud_iam_group.operators.id
}

# 3. Networking: default pools (needed before enrollment), a named CIDR and a
#    security group that uses it.
locals {
  default_pools = {
    vmm           = { name = "Default VMM", cidr = "10.64.0.0/10", allocation_prefix = 24 }
    vapp_endpoint = { name = "Default vApp Endpoint", cidr = "10.30.0.0/16", allocation_prefix = 32 }
    vapp_service  = { name = "Default vApp Service", cidr = "10.40.0.0/16", allocation_prefix = 32 }
  }
}

# Only for an account without default pools; the Admin account's are owned by
# staging-ci-bootstrap.
resource "vappcloud_cidr_pool" "default" {
  for_each          = var.create_default_pools ? local.default_pools : {}
  account_id        = local.account_id
  name              = each.value.name
  purpose           = each.key
  cidr              = each.value.cidr
  allocation_prefix = each.value.allocation_prefix
  is_default        = true
}

resource "vappcloud_named_cidr" "office" {
  account_id = local.account_id
  name       = "${var.name_prefix}-office"
  cidrs      = local.updated ? ["198.51.100.0/24", "203.0.113.0/24", "192.0.2.0/24"] : ["198.51.100.0/24", "203.0.113.0/24"]
}

resource "vappcloud_security_group" "web" {
  account_id  = local.account_id
  name        = "${var.name_prefix}-web"
  description = local.updated ? "HTTPS and 8443 from the office ranges." : "HTTPS from the office ranges."

  rule {
    direction     = "ingress"
    protocol      = "tcp"
    from_port     = 443
    to_port       = local.updated ? 8443 : 443
    named_cidr_id = vappcloud_named_cidr.office.id
    description   = "office https"
  }

  rule {
    direction = "egress"
    protocol  = "all"
    cidr      = "0.0.0.0/0"
  }
}

# 4. A device backed by a DigitalOcean droplet.
resource "vappcloud_device" "node" {
  account_id = local.account_id
  name       = "${var.name_prefix}-node"

  depends_on = [vappcloud_cidr_pool.default]
}

resource "vappcloud_compute_instance" "node" {
  account_id          = local.account_id
  device_id           = vappcloud_device.node.id
  cloud_connection_id = var.cloud_connection_id
  region              = var.cloud_region
  size                = var.cloud_size
  image               = var.cloud_image
  name                = "${var.name_prefix}-node"
}

# 5. A marketplace app on the droplet's VMM.
data "vappcloud_marketplace_applications" "all" {}

data "vappcloud_marketplace_versions" "selected" {
  count          = var.marketplace_application_id == null ? 0 : 1
  application_id = var.marketplace_application_id
}

data "vappcloud_zones" "pool" {
  account_id = local.account_id
  kind       = "cloud"
  region     = var.cloud_region

  depends_on = [vappcloud_compute_instance.node]

  lifecycle {
    postcondition {
      condition     = length(self.ids) == 1
      error_message = "Expected exactly one cloud zone in ${var.cloud_region}."
    }
  }
}

# Apps install onto node pools. A DigitalOcean pool launches its own droplets
# (an existing /v1/compute droplet cannot join a pool).
resource "vappcloud_node_pool" "web" {
  account_id = local.account_id
  name       = "${var.name_prefix}-web"

  template = {
    capacity = "digitalocean"
    size     = var.cloud_size
    # Pinned: following the latest revision drifted the first member before it
    # launched and wedged it (HANDOFF G16).
    image = { name = "vapp-default", revision = 2 }
  }

  # The region's cloud zone exists once the droplet above runs there; its ID is
  # looked up (it changes when the zone is removed and re-created).
  zones       = toset(data.vappcloud_zones.pool.ids)
  max_members = local.updated ? 2 : 1
  labels      = local.updated ? { journey = var.name_prefix, tier = "web" } : { journey = var.name_prefix }
}

resource "vappcloud_application_instance" "app" {
  count       = var.marketplace_version_id == null ? 0 : 1
  account_id  = local.account_id
  name        = "${var.name_prefix}-app"
  description = local.updated ? "updated by the journey" : null

  source = {
    kind                       = "marketplace"
    marketplace_application_id = var.marketplace_application_id
    marketplace_version_id     = var.marketplace_version_id
  }

  pool      = vappcloud_node_pool.web.name
  replicas  = local.updated ? 2 : 1
  cpu_cores = 0.5
  memory_mb = 512

  timeouts = { create = "40m" }

  lifecycle {
    postcondition {
      condition     = self.ready_replicas >= 1
      error_message = "The application has no ready replicas (state ${self.state})."
    }
  }
}

# 5b. An app built from a public GitHub repository (no GitHub connection).
resource "vappcloud_application_instance" "github" {
  count       = var.github_repository == null ? 0 : 1
  account_id  = local.account_id
  name        = "${var.name_prefix}-gh"
  description = local.updated ? "updated by the journey" : null

  source = {
    kind       = "github"
    repository = var.github_repository
    ref        = "main"
  }

  build = {
    app_type      = "nodejs"
    start_command = "node index.js"
    interface = {
      outputs = [{
        key    = "URL"
        type   = "url"
        source = { kind = "service_endpoint", scheme = "http" }
      }]
    }
  }

  pool      = vappcloud_node_pool.web.name
  replicas  = 1
  cpu_cores = 0.25
  memory_mb = 256

  timeouts = { create = "40m" }

  lifecycle {
    postcondition {
      condition     = self.ready_replicas >= 1
      error_message = "The GitHub application has no ready replicas (state ${self.state})."
    }
  }
}

# 6. The security group on the app.
resource "vappcloud_security_group_attachment" "app" {
  count             = var.marketplace_version_id != null && var.attach_app_security_group ? 1 : 0
  account_id        = local.account_id
  security_group_id = vappcloud_security_group.web.id
  target_type       = "application_instance"
  target_id         = tostring(vappcloud_application_instance.app[0].numeric_id)
  vmm_id            = vappcloud_application_instance.app[0].placements[0].vmm_id
}

output "account_id" {
  value = local.account_id
}

output "vended_account_id" {
  value = vappcloud_account.vended.id
}

output "vmm_id" {
  value = vappcloud_compute_instance.node.default_vmm_id
}

output "marketplace" {
  value = {
    applications = [for i in data.vappcloud_marketplace_applications.all.items : { id = i.id, name = i.name, state = i.state }]
    versions     = var.marketplace_application_id == null ? null : [for i in data.vappcloud_marketplace_versions.selected[0].items : { id = i.id, name = i.name, state = i.state }]
  }
}

output "node_pool" {
  value = {
    id           = vappcloud_node_pool.web.id
    limit_reason = vappcloud_node_pool.web.limit_reason
    members      = vappcloud_node_pool.web.members
  }
}

output "app" {
  value = var.marketplace_version_id == null ? null : {
    id             = vappcloud_application_instance.app[0].id
    state          = vappcloud_application_instance.app[0].state
    ready_replicas = vappcloud_application_instance.app[0].ready_replicas
    placements     = vappcloud_application_instance.app[0].placements
  }
}
