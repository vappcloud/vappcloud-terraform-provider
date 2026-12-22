# A role that a GitHub Actions workflow can assume through OIDC. Apply this with
# human credentials (Access Portal or `vappctl`); CI then uses `arn` as
# VAPPCLOUD_ROLE_ARN.
resource "vappcloud_iam_role" "github_deploy" {
  account_id  = "acc_example"
  name        = "GitHub Deploy"
  description = "Assumed by the main-branch deploy workflow"
  policy_ids  = [vappcloud_iam_policy.deploy.id]

  trust_statement {
    actions    = ["sts:AssumeRoleWithWebIdentity"]
    principals = ["arn:vapp:iam::123:oidc-provider/token.actions.githubusercontent.com"]

    condition {
      operator = "StringEquals"
      key      = "vapp:WebIdentityAudience"
      values   = ["sts.vappcloud.com"]
    }

    # Pin the workload with immutable numeric IDs; names can be renamed.
    condition {
      operator = "StringEquals"
      key      = "vapp:WebIdentityClaim/repository_id"
      values   = ["123456789"]
    }

    condition {
      operator = "StringEquals"
      key      = "vapp:WebIdentityClaim/ref"
      values   = ["refs/heads/main"]
    }
  }
}
