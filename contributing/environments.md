# Environments and release flow

Every change moves **local → staging → production**, in that order.

| Environment | API base URL | Provider branch | Provider artifact |
|---|---|---|---|
| Local | `http://127.0.0.1:8080` (Envoy edge from `vappcloud/api`) | your feature branch | `go install` + `dev_overrides` |
| Staging | `https://api.stage.4lock.net` (on-prem `vappcloud-stage`) | `staging` | `vX.Y.Z-rc.N` pre-release tag |
| Production | `https://api.vappcloud.ai` (provider default) | `master` | `vX.Y.Z` registry release |

## Branches

- Feature branches start from `staging`, and pull requests target `staging`.
- `master` only receives promotion pull requests from `staging`.
- Dependabot targets `staging`.
- CI (`.github/workflows/ci.yml`) runs on every pull request and on pushes to
  `staging` and `master`.

## API-first rule

A provider resource can only ship to an environment after the API it uses is
live there: public REST route, IAM actions, idempotency and operation
semantics (see `new-resource-checklist.md`). Release order is always
**API in environment N → provider in environment N**.

## Local

1. Run the platform API locally from `vappcloud/api`; see
   `docker/envoy/README.md` there (`nerdctl compose up -d`, then
   `npm run local` for each service you need, at minimum `auth` and
   `identity` plus the services your resource calls).
2. Build and install the provider:

   ```shell
   go install .
   ```

3. Point Terraform/OpenTofu at the local build in `~/.terraformrc` or
   `~/.tofurc`:

   ```hcl
   provider_installation {
     dev_overrides {
       "vappcloud/vappcloud" = "/home/<you>/go/bin"
     }
     direct {}
   }
   ```

4. Configure the provider against the local edge:

   ```shell
   export VAPPCLOUD_API_URL=http://127.0.0.1:8080
   export VAPPCLOUD_ACCESS_KEY_ID=...      # from the local Access Portal
   export VAPPCLOUD_SECRET_ACCESS_KEY=...
   export VAPPCLOUD_SESSION_TOKEN=...
   ```

   Temporary credentials come from `POST /v1/access-portal/credentials` on the
   local auth service after a human sign-in.

5. Gate before opening a pull request:

   ```shell
   task verify
   task test:acceptance:terraform
   task test:acceptance:tofu
   ```

   Then run the live suite against the local stack with
   `VAPPCLOUD_REAL_ACC=1 VAPPCLOUD_REAL_ACCOUNT_ID=... task test:acceptance:live:tofu`.

## Staging

- A merge to `staging` runs CI. Cut `vX.Y.Z-rc.N` from `staging` to produce a
  signed pre-release; staging consumers pin it exactly
  (`version = "X.Y.Z-rc.N"`).
- The nightly workflow (`nightly-acceptance.yml`) runs the full engine matrix
  against the **`staging` GitHub Environment**.
  Staging's API is private on-prem (`api.stage.4lock.net` → `10.233.254.31`),
  so staging jobs run on the in-cluster runner set
  `vappcloud-provider-acceptance-amd64` (runner group
  `vappcloud-provider-acceptance`, admitting only this repository). Its variables:
  `VAPPCLOUD_ACCEPTANCE_API_URL`, `VAPPCLOUD_ACCEPTANCE_ROLE_ARN`,
  `VAPPCLOUD_ACCEPTANCE_ACCOUNT_ID`, `VAPPCLOUD_ACCEPTANCE_DEVICE_ID`,
  `VAPPCLOUD_ACCEPTANCE_VMM_ID`.
- Promote only after consecutive green nightly runs and a manual end-to-end
  scenario.

## Production

- A promotion pull request `staging → master` is followed by a `vX.Y.Z` tag on
  `master`. `release.yml` builds, signs, attests, and mirrors the release
  for the Terraform and OpenTofu registries.
- The nightly workflow runs a smoke pair against the **`production` GitHub
  Environment** (a dedicated QA account).
