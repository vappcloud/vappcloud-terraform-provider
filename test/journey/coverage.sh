#!/usr/bin/env bash
# Live provider coverage on staging, beyond create/destroy:
#   1. apply the base round
#   2. plan round=updated: every change must be in place (no replacement)
#   3. apply it, then a plan must show no resource changes
#   4. forget and re-import resources, then a plan must show no resource changes
#   5. destroy
# Exits non-zero
# on the first failed expectation; always tries to destroy.
set -uo pipefail
cd "$(dirname "$0")"
# One run at a time: a second copy would fail on the state lock at every step.
exec 9>.coverage.lock
flock -n 9 || { echo "another coverage.sh run is in progress here; wait for it to finish" >&2; exit 1; }
# Credentials: in CI the environment carries them (VAPPCLOUD_API_URL,
# VAPPCLOUD_ROLE_ARN, VAPPCLOUD_WEB_IDENTITY_TOKEN_FILE). Locally they come from
# `vappctl login`; COVERAGE_PROFILE picks the profile (default "default").
if [ -n "${VAPPCLOUD_ROLE_ARN:-}" ]; then
  echo "role $VAPPCLOUD_ROLE_ARN at $VAPPCLOUD_API_URL"
else
  profile=${COVERAGE_PROFILE:-default}
  unset VAPPCLOUD_API_URL VAPPCLOUD_CREDENTIAL_PROCESS
  export VAPPCLOUD_PROFILE=$profile
  echo "profile $profile ($(awk -v p="[profile.$profile]" '$0==p{f=1;next} /^\[/{f=0} f&&/^api_url/{print $3}' ~/.vappcloud/config.toml))"
fi
: "${TF_VAR_account_id:?set TF_VAR_account_id (the staging QA account)}"
: "${TF_VAR_cloud_connection_id:?set TF_VAR_cloud_connection_id (the DigitalOcean connection)}"
tf() { ./run.sh tofu "$@" -no-color -var-file=journey.tfvars 2>&1 | grep -Ev 'dev_overrides|development overrides|provider-bin|may therefore|applying changes|published releases|Still '; }
fail() { echo "FAIL: $*"; status=1; }
status=0
# Resource lines of a plan ("# vappcloud_x.y will be updated in-place" etc).
resource_changes() { grep -E '^  # vappcloud_[a-z_]+\.[a-z_]+(\[[0-9]+\])? (will|must)' || true; }

: "${PROVIDER_BIN_DIR:?set PROVIDER_BIN_DIR to a directory holding a provider built from this repo}"
echo "== 1. base apply $(date -u +%T)"
out=$(tf apply -auto-approve -var round=base); echo "$out" | grep -E 'Apply complete|Error' -A3
echo "$out" | grep -q '^Error' && fail "base apply"

echo "== 2. updated plan $(date -u +%T)"
plan=$(tf plan -var round=updated)
echo "$plan" | resource_changes
# The updated round changes replicas (1 -> 2), which can move replicas, so the
# security group attachment that pins placements[0].vmm_id is the only
# resource allowed to be replaced.
replaced=$(echo "$plan" | grep -E '^  # .* must be replaced' | grep -v 'vappcloud_security_group_attachment.app\[0\]')
[ -n "$replaced" ] && fail "an update would replace: $replaced"
echo "$plan" | grep -E '^Plan:'

echo "== 3. updated apply $(date -u +%T)"
out=$(tf apply -auto-approve -var round=updated); echo "$out" | grep -E 'Apply complete|Error' -A3
echo "$out" | grep -q '^Error' && fail "updated apply"
after=$(tf plan -var round=updated | resource_changes)
[ -n "$after" ] && fail "drift after update: $after"
[ -z "$after" ] && echo "no resource changes after update"

echo "== 4. import round $(date -u +%T)"
if [ $status != 0 ]; then echo "skipped: an earlier step failed"; else
state=$(./run.sh tofu show -json 2>/dev/null)
attr() { jq -r --arg a "$1" --arg k "$2" '.values.root_module.resources[] | select(.address==$a) | .values[$k]' <<<"$state"; }
acc=$(attr vappcloud_named_cidr.office account_id)
declare -A ids=(
  [vappcloud_named_cidr.office]="$acc/$(attr vappcloud_named_cidr.office id)"
  [vappcloud_security_group.web]="$acc/$(attr vappcloud_security_group.web id)"
  [vappcloud_iam_policy.operators]="$acc/$(attr vappcloud_iam_policy.operators id)"
  [vappcloud_iam_policy_version.audit]="$(attr vappcloud_iam_policy_version.audit policy_id)/$(attr vappcloud_iam_policy_version.audit version)"
  [vappcloud_iam_group.operators]="$(attr vappcloud_iam_group.operators id)"
  [vappcloud_iam_policy_attachment.operators]="$(attr vappcloud_iam_policy_attachment.operators id)"
  [vappcloud_node_pool.web]="$acc/$(attr vappcloud_node_pool.web id)"
  ['vappcloud_application_instance.app[0]']="$acc/$(attr 'vappcloud_application_instance.app[0]' id)"
  ['vappcloud_security_group_attachment.app[0]']="$acc/$(attr 'vappcloud_security_group_attachment.app[0]' security_group_id)/$(attr 'vappcloud_security_group_attachment.app[0]' id)"
  [vappcloud_device.node]="$acc/$(attr vappcloud_device.node id)"
  [vappcloud_compute_instance.node]="$acc/$(attr vappcloud_compute_instance.node id)"
  [vappcloud_account.vended]="$(attr vappcloud_account.vended id)"
)
gh_app=$(attr 'vappcloud_application_instance.github[0]' id)
[ -n "$gh_app" ] && [ "$gh_app" != null ] && ids['vappcloud_application_instance.github[0]']="$acc/$gh_app"
# Keep the state as it was: if any import fails (e.g. the API is briefly
# unavailable) it is restored, so the destroy below still sees everything.
cp terraform.tfstate state.pre-import
importlog=$(mktemp)
for address in "${!ids[@]}"; do
  ./run.sh tofu state rm -no-color "$address" >/dev/null 2>&1 || fail "state rm $address"
  if ./run.sh tofu import -no-color -var-file=journey.tfvars -var round=updated "$address" "${ids[$address]}" >"$importlog" 2>&1; then
    echo "imported $address"
  else
    fail "import $address (${ids[$address]}): $(grep -A3 'Error' "$importlog" | tr '\n' ' ' | cut -c1-300)"
  fi
done
rm -f "$importlog"
if [ $status != 0 ]; then
  echo "import round failed; restoring the state from before it so destroy sees every resource"
  cp state.pre-import terraform.tfstate
fi
rm -f state.pre-import
afterplan=$(tf plan -var round=updated -out=after-import.tfplan)
# Terraform never imports `timeouts` (it lives only in config), so a resource
# whose only change is its timeouts block is expected after import and is a
# no-op on apply. Every other change fails the check.
after=$(./run.sh tofu show -json after-import.tfplan | jq -r '
  .resource_changes[]
  | select(.change.actions != ["no-op"])
  # Compare without timeouts and without values only known after apply.
  | ([(.change.after_unknown // {}) | to_entries[] | select(.value == true) | .key] + ["timeouts"]) as $skip
  | select(((.change.before // {}) | delpaths([$skip[] | [.]])) != ((.change.after // {}) | delpaths([$skip[] | [.]]))
           or (.change.actions | index("update") | not))
  | "  # \(.address) \(.change.actions | join(","))"')
rm -f after-import.tfplan
echo "$afterplan" | grep -q 'timeouts' && echo "note: timeouts-only diffs after import ignored (never imported)"
# Changed attribute lines (~ + -), without the "known after apply" noise.
[ -n "$after" ] && fail "changes after import:
$after
$(echo "$afterplan" | grep -E '^\s+[~+-] [a-z_]+ ' | grep -v 'known after apply' | head -30)"
[ -z "$after" ] && echo "no resource changes after import"
fi

echo "== 5. destroy $(date -u +%T)"
for attempt in 1 2 3; do
  tf destroy -auto-approve -var round=updated | grep -E 'Destroy complete|Error' -A3
  left=$(./run.sh tofu state list 2>/dev/null | grep -vc '^data\.')
  [ "$left" = 0 ] && break
  echo "attempt $attempt left $left resources; retrying in 20s"; sleep 20
done
echo "remaining=$left $(date -u +%T)"
[ "$left" = 0 ] || fail "destroy left $left resources"
[ $status = 0 ] && echo "PASS" || echo "FAILED"
exit $status
