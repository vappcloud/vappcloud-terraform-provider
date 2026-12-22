# A role that a GitHub Actions workflow can assume through OIDC. Apply this with
# human credentials (Access Portal or `vappctl`); CI then uses `arn` as
# VAPPCLOUD_ROLE_ARN.
resource "vappcloud_iam_role" "github_deploy" {
  account_id  = "acc_example"
  name        = "GitHub Deploy"
  description = "Assumed by the main-branch deploy workflow"

  assume_role_policy = jsonencode({
    Version = "2026-08-01"
    Statement = [{
      Effect    = "Allow"
      Action    = "sts:AssumeRoleWithWebIdentity"
      Principal = "arn:vapp:iam::123:oidc-provider/token.actions.githubusercontent.com"
      Condition = {
        StringEquals = {
          "vapp:WebIdentityAudience"                  = "sts.vappcloud.com"
          "vapp:WebIdentityClaim/repository_id"       = "123456789"
          "vapp:WebIdentityClaim/repository_owner_id" = "987654321"
          "vapp:WebIdentityClaim/ref"                 = "refs/heads/main"
        }
      }
    }]
  })

  policy_ids = [vappcloud_iam_policy.deploy.id]
}
