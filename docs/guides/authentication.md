---
page_title: "Authentication - VAppCloud"
subcategory: "Guides"
description: |-
  Configure short-lived, SigV4-signed role credentials without storing them in state.
---

# Authentication

VAppCloud provider v2 accepts only temporary role credentials. Generate a
credential set from the **Access Portal → Command line or programmatic access**
screen and expose all three one-time values to the provider:

```shell
VAPPCLOUD_ACCESS_KEY_ID=...
VAPPCLOUD_SECRET_ACCESS_KEY=...
VAPPCLOUD_SESSION_TOKEN=...
```

On your own computer, sign in once with `vappctl login`. The provider then signs
with that profile and renews the credentials itself:

```hcl
provider "vappcloud" {
  # profile = "staging" # only when it is not the profile `default`
}
```

`credential_process` takes any other command that prints the same JSON as
`vappctl sso credential-process --profile <profile>`.

For GitHub Actions or another configured OIDC provider, configure
`web_identity_token_file` and `role_arn`. The provider re-reads the token file
whenever it refreshes the role session. These three modes are mutually
exclusive.

## CI with GitHub Actions (OIDC web identity)

CI needs no stored VAppCloud secret. The workflow exchanges its GitHub OIDC
token (audience `sts.vappcloud.com`) for short-lived role credentials.

**1. Create the role once, with human credentials.** Role administration
requires a human principal, so keep roles in a small bootstrap configuration
applied with Access Portal or `vappctl` credentials, separate from the
configuration CI runs:

```terraform
resource "vappcloud_iam_role" "github_deploy" {
  account_id = "acc_example"
  name       = "GitHub Deploy"
  policy_ids = [vappcloud_iam_policy.deploy.id]

  trust_statement {
    actions    = ["sts:AssumeRoleWithWebIdentity"]
    principals = ["arn:vapp:iam::123:oidc-provider/token.actions.githubusercontent.com"]

    condition {
      operator = "StringEquals"
      key      = "vapp:WebIdentityAudience"
      values   = ["sts.vappcloud.com"]
    }
    condition {
      operator = "StringEquals"
      key      = "vapp:WebIdentityClaim/repository_id"
      values   = ["123456789"]
    }
    condition {
      operator = "StringEquals"
      key      = "vapp:WebIdentityClaim/repository_owner_id"
      values   = ["987654321"]
    }
    condition {
      operator = "StringEquals"
      key      = "vapp:WebIdentityClaim/ref"
      values   = ["refs/heads/main"]
    }
  }
}
```

The `oidc-provider` ARN uses your organization number (`123`). It must match
the number in the role ARN that VAppCloud returns.

The audience is shared by every VAppCloud customer, so **trust statements that
don't pin the workload are rejected at `plan` time** (and by the API). Each
web-identity `Allow` must:
- name an exact `oidc-provider` principal (not `*`), and
- pin the workload with `StringEquals` on `vapp:WebIdentitySubject`,
  `vapp:WebIdentityClaim/repository_id` or
  `vapp:WebIdentityClaim/repository_owner_id`, or with `StringLike` on
  `vapp:WebIdentitySubject` using a fixed owner (`repo:<owner>/...`).

Prefer the immutable numeric IDs over repository names, which can be renamed
or re-registered. Narrow further with `ref`, `environment`,
`job_workflow_ref`, `event_name` or `ref_type`. These claims are available as
`vapp:WebIdentityClaim/<claim>`, along with `sub`, `aud`, `repository`,
`repository_owner`, `sha`, `actor`, `actor_id`, `workflow`, `workflow_ref` and
`runner_environment`.

Sessions are bound to the role's account. Changing the trust policy revokes
the role's live CI sessions. Web-identity assumption requires
`assignment_scope` `users` or `both`.

**2. Use it from the workflow:**

```yaml
permissions:
  id-token: write
  contents: read

steps:
  - uses: actions/checkout@v4
  - name: Fetch the VAppCloud web identity token
    uses: actions/github-script@v7
    with:
      script: |
        const fs = require('node:fs');
        const token = await core.getIDToken('sts.vappcloud.com');
        const file = `${process.env.RUNNER_TEMP}/vappcloud-token`;
        fs.writeFileSync(file, token, { mode: 0o600 });
        core.exportVariable('VAPPCLOUD_WEB_IDENTITY_TOKEN_FILE', file);
  - run: tofu init && tofu apply -auto-approve
    env:
      VAPPCLOUD_ROLE_ARN: arn:vapp:iam::123:role/github-deploy
      VAPPCLOUD_SESSION_NAME: gh-${{ github.run_id }}
```

Every post-exchange API request is signed using `AWS4-HMAC-SHA256` with region
`global` and service `vappcloud`. The session token is never sent as a Bearer
token. Temporary credentials stay in memory and are never written to Terraform
state.

IAM policy attachments are the authorization source of truth. A human or
federated identity may assume a role only when its identity policy allows the
exact role ARN and the role trust policy accepts that identity. Evaluation is
deny-first: an explicit deny overrides every allow. Revoking a session, changing
the trust or permission policy, or disabling the source principal invalidates
the temporary credentials.

Federated automation sessions may provision VMMs, but the VMM SSH, exec, and
managed-tunnel APIs always require a recently authenticated human principal.
Terraform credentials therefore cannot be reused to open an interactive or
remote-exec shell.

VAppCloud resources accept references such as `secret_ids`, not secret values.
Never place temporary credentials in resource arguments, outputs, variable
defaults, logs, or checked-in configuration. Prefer environment variables,
`credential_process`, or a mode-`0600` web identity token file.
