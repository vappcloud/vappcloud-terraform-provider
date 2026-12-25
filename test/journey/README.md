# Staging customer journey

The whole customer path on staging, in Terraform, checked the way a customer
runs it:

1. **account** vending, **IAM** (custom policy, extra version, group, attachment)
2. **networking** (named CIDR, security group)
3. a **device** and a DigitalOcean **droplet** joining it
4. a **marketplace app** and an app **built from a GitHub repository**, with
   the security group attached

`coverage.sh` then proves more than create/destroy:

| Step | Must hold |
|---|---|
| 1. base apply | everything is created and the apps run |
| 2. updated plan | every change is in place (only the SG attachment may be replaced) |
| 3. updated apply | a plan afterwards shows no changes (no drift) |
| 4. import | every resource is forgotten, re-imported, and plans clean |
| 5. destroy | nothing is left |

## In CI

`.github/workflows/staging-journey.yml` runs it from a GitHub-hosted runner
(public internet, no VPN) against the public staging edge, signed in with the
workflow's own GitHub OIDC token. Its `staging-journey` GitHub Environment and
CI role are managed by the staging CI bootstrap stack.

## Locally

```bash
vappctl login --profile stage-public --sso-start-url https://api.stage.4lock.dev --sso-only
go build -o /tmp/provider-bin/terraform-provider-vappcloud ../..
PROVIDER_BIN_DIR=/tmp/provider-bin COVERAGE_PROFILE=stage-public \
  TF_VAR_account_id=acc_... TF_VAR_cloud_connection_id=cc_... ./coverage.sh
```

Only one run at a time per checkout (it takes a lock).
