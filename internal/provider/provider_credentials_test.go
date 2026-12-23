package provider

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func clearCredentialEnvironment(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"VAPPCLOUD_ACCESS_KEY_ID", "VAPPCLOUD_SECRET_ACCESS_KEY", "VAPPCLOUD_SESSION_TOKEN",
		"VAPPCLOUD_CREDENTIAL_PROCESS", "VAPPCLOUD_WEB_IDENTITY_TOKEN_FILE", "VAPPCLOUD_ROLE_ARN",
		"VAPPCLOUD_PROFILE", "VAPPCLOUD_API_URL",
	} {
		t.Setenv(name, "")
	}
	// Never read the developer's own vappctl profiles (~/.vappcloud).
	t.Setenv("VAPPCLOUD_CONFIG_DIR", t.TempDir())
}

func hasError(diagnostics diag.Diagnostics, summary string) bool {
	for _, d := range diagnostics.Errors() {
		if strings.Contains(d.Summary(), summary) {
			return true
		}
	}
	return false
}

// `validate` must work without credentials (CI lint, editors); plan/apply
// still fail clearly when no source is configured.
func TestCredentialSourceValidationVersusConfigure(t *testing.T) {
	clearCredentialEnvironment(t)

	var validate diag.Diagnostics
	credentialSourceDiagnostics(providerModel{}, false, &validate)
	if validate.HasError() {
		t.Fatalf("validation without credentials must pass: %v", validate)
	}

	var configure diag.Diagnostics
	credentialSourceDiagnostics(providerModel{}, true, &configure)
	if !hasError(configure, "Missing VAppCloud credentials") {
		t.Fatalf("configure without credentials must fail: %v", configure)
	}

	var incomplete diag.Diagnostics
	credentialSourceDiagnostics(providerModel{AccessKeyID: types.StringValue("AKIA")}, false, &incomplete)
	if !hasError(incomplete, "Incomplete VAppCloud temporary credentials") {
		t.Fatalf("incomplete explicit credentials must fail validation: %v", incomplete)
	}

	var ambiguous diag.Diagnostics
	credentialSourceDiagnostics(providerModel{
		CredentialProcess:    types.StringValue("vappctl"),
		WebIdentityTokenFile: types.StringValue("/tmp/token"), RoleARN: types.StringValue("arn:vapp:iam::1:role/x"),
	}, false, &ambiguous)
	if !hasError(ambiguous, "Ambiguous VAppCloud credentials") {
		t.Fatalf("two explicit sources must fail validation: %v", ambiguous)
	}

	t.Setenv("VAPPCLOUD_CREDENTIAL_PROCESS", "vappctl access credential-process")
	var fromEnvironment diag.Diagnostics
	credentialSourceDiagnostics(providerModel{}, true, &fromEnvironment)
	if fromEnvironment.HasError() {
		t.Fatalf("an environment credential source must satisfy configure: %v", fromEnvironment)
	}
}
