# Staging fixtures that are not per-account. account_id and
# cloud_connection_id come from TF_VAR_* (the staging-journey GitHub
# Environment in CI, your own values locally).
marketplace_application_id = "marketplace_2"         # lb http test
marketplace_version_id     = "marketplace_version_3" # 1.0.0
cloud_size                 = "s-2vcpu-4gb-intel"     # DO has no droplet plans in fra1 (2026-12-23)
cloud_region               = "ams3"
attach_app_security_group  = true
github_repository          = "Robert2305/terraform-e2e-hello-node"
