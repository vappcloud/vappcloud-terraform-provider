package provider

import (
	"context"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// After `terraform import` set_as_default (a request flag the API does not
// return) is null; reading must fill it so the next plan is empty. On staging
// an imported version planned `set_as_default: null -> false`.
func TestIAMPolicyVersionReadFillsSetAsDefaultAfterImport(t *testing.T) {
	document := `{"Version":"2012-10-17","Statement":[{"Effect":"Deny","Action":["vmm:DeleteVm"],"Resource":["*"]}]}`
	for _, isDefault := range []bool{false, true} {
		state := iamPolicyVersionResourceModel{SetAsDefault: types.BoolNull()}
		var diagnostics diag.Diagnostics
		iamPolicyVersionToState(context.Background(), client.IAMPolicyVersion{
			PolicyID: "pol-1", Version: "v2", DocumentJSON: document, IsDefault: isDefault, CreatedAt: time.Now(),
		}, &state, &diagnostics)
		if diagnostics.HasError() {
			t.Fatal(diagnostics)
		}
		if state.SetAsDefault.IsNull() || state.SetAsDefault.ValueBool() != isDefault {
			t.Fatalf("is_default=%v: set_as_default = %v, want %v", isDefault, state.SetAsDefault, isDefault)
		}
	}
	// A configured value is never overwritten by the read.
	state := iamPolicyVersionResourceModel{SetAsDefault: types.BoolValue(false)}
	var diagnostics diag.Diagnostics
	iamPolicyVersionToState(context.Background(), client.IAMPolicyVersion{PolicyID: "pol-1", Version: "v3", DocumentJSON: document, IsDefault: true}, &state, &diagnostics)
	if state.SetAsDefault.ValueBool() {
		t.Fatal("configured set_as_default=false must be kept")
	}
}
