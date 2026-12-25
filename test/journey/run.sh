#!/usr/bin/env bash
# Runs a command (tofu or terraform) against this journey.
# - A provider built from this repo is used when PROVIDER_BIN_DIR is set
#   (dev_overrides); otherwise the registry release.
# - In GitHub Actions a fresh OIDC token is fetched before every command, so a
#   long run never signs in with an expired one.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
if [ -n "${PROVIDER_BIN_DIR:-}" ]; then
  rc="$here/.tofurc"
  printf 'provider_installation {\n  dev_overrides { "vappcloud/vappcloud" = "%s" }\n  direct {}\n}\n' "$PROVIDER_BIN_DIR" >"$rc"
  export TF_CLI_CONFIG_FILE="$rc"
fi
if [ -n "${ACTIONS_ID_TOKEN_REQUEST_URL:-}" ] && [ -n "${VAPPCLOUD_WEB_IDENTITY_TOKEN_FILE:-}" ]; then
  umask 077
  curl -fsS -H "Authorization: bearer $ACTIONS_ID_TOKEN_REQUEST_TOKEN" \
    "$ACTIONS_ID_TOKEN_REQUEST_URL&audience=sts.vappcloud.com" | jq -er .value >"$VAPPCLOUD_WEB_IDENTITY_TOKEN_FILE"
fi
cd "$here"
exec "$@"
