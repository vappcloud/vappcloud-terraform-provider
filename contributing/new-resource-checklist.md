# New resource checklist

Use this for every new resource or data source. API items must be done in
`vappcloud/api` **before** the provider work starts.

## API contract (vappcloud/api)

- [ ] Each RPC the resource uses is exposed on the public REST edge: an HTTP
      annotation in `packages/proto/<service>/<service>.proto` and an entry in
      the reviewed allowlist (`docker/envoy/assert-public-grpc-surface.mjs`,
      `assert-transcoder-services.mjs`).
- [ ] Requests signed with SigV4 role credentials are authorized by IAM
      actions (`<service>:<Action>`) with a documented resource ARN shape;
      evaluation is deny-first.
- [ ] Create accepts an `idempotency_key`; replaying it returns the same
      resource.
- [ ] The resource has a stable server-assigned ID; Read-by-ID returns 404
      (not 403 or 500) after deletion.
- [ ] Long-running mutations return an operation ID that can be polled via
      `/v1/operations/{id}` (or the service's operation endpoint).
- [ ] Mutable fields and replace-only fields are documented.
- [ ] Secret inputs are write-only: they're never returned by Read and never
      logged.
- [ ] Live on the target environment (local → staging → production) before
      the provider release that uses it.

## Provider (this repo)

- [ ] Typed request/response structs in `internal/client`.
- [ ] Resource with Create/Read/Update/Delete, `ImportState`, resource
      identity, plan-time validators, and `RequiresReplace` on replace-only
      fields.
- [ ] Read repairs drift; a 404 removes the resource from state.
- [ ] Secrets use write-only or sensitive attributes and never appear in
      state, plan, or logs.
- [ ] Unit tests against the mock API; acceptance test for create → update →
      import → empty plan → destroy; live acceptance case.
- [ ] Sweeper support in `cmd/sweep` for leaked test resources.
- [ ] Example in `examples/resources/<name>/`, regenerated docs (`task docs`).
- [ ] Changelog fragment `.changelog/<pr>.added.md`.
- [ ] `task verify` passes; acceptance passes locally, then on staging.
