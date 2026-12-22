package provider

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func TestRenderIAMDocumentIsDeterministicAndTyped(t *testing.T) {
	statements := []iamStatement{{
		Sid: "DenyUnsecured", Effect: "Deny",
		Actions: []string{"vmm:DeleteVm", "vmm:CreateVm"}, Targets: []string{"*"},
		Conditions: []iamCondition{
			{Operator: "Bool", Key: "vapp:WebIdentityClaim/secure", Values: []string{"false"}},
			{Operator: "StringEquals", Key: "vapp:accountId", Values: []string{"9", "7"}},
		},
	}}
	got, err := renderIAMDocument(iamPermissionDocument, statements)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(got), &decoded); err != nil {
		t.Fatal(err)
	}
	statement := decoded["Statement"].([]any)[0].(map[string]any)
	if decoded["Version"] != iamPolicyVersion || statement["Sid"] != "DenyUnsecured" || statement["Effect"] != "Deny" {
		t.Fatalf("unexpected document: %s", got)
	}
	if !reflect.DeepEqual(statement["Action"], []any{"vmm:CreateVm", "vmm:DeleteVm"}) {
		t.Fatalf("actions must be sorted arrays: %v", statement["Action"])
	}
	condition := statement["Condition"].(map[string]any)
	if !reflect.DeepEqual(condition["Bool"], map[string]any{"vapp:WebIdentityClaim/secure": []any{false}}) {
		t.Fatalf("Bool values must render as JSON booleans: %v", condition["Bool"])
	}
	again, _ := renderIAMDocument(iamPermissionDocument, statements)
	if again != got {
		t.Fatal("rendering is not deterministic")
	}
}

func TestParseIAMDocumentRoundTripsAndAcceptsScalars(t *testing.T) {
	document := `{"Version":"2026-08-01","Statement":[{"Effect":"Allow","Action":"sts:AssumeRoleWithWebIdentity",
		"Principal":"arn:vapp:iam::42:oidc-provider/token.actions.githubusercontent.com",
		"Condition":{"StringEquals":{"vapp:WebIdentityClaim/repository_id":"7654321"},"Bool":{"vapp:WebIdentityClaim/x":true}}}]}`
	statements, err := parseIAMDocument(iamTrustDocument, document)
	if err != nil {
		t.Fatal(err)
	}
	want := []iamStatement{{
		Effect: "Allow", Actions: []string{"sts:AssumeRoleWithWebIdentity"},
		Targets: []string{"arn:vapp:iam::42:oidc-provider/token.actions.githubusercontent.com"},
		Conditions: []iamCondition{
			{Operator: "Bool", Key: "vapp:WebIdentityClaim/x", Values: []string{"true"}},
			{Operator: "StringEquals", Key: "vapp:WebIdentityClaim/repository_id", Values: []string{"7654321"}},
		},
	}}
	if !reflect.DeepEqual(statements, want) {
		t.Fatalf("parsed %#v", statements)
	}
	rendered, err := renderIAMDocument(iamTrustDocument, statements)
	if err != nil {
		t.Fatal(err)
	}
	reparsed, err := parseIAMDocument(iamTrustDocument, rendered)
	if err != nil || !reflect.DeepEqual(reparsed, want) {
		t.Fatalf("round trip changed the document: %v %#v", err, reparsed)
	}
}

func TestParseIAMDocumentRejectsUnrepresentableFields(t *testing.T) {
	_, err := parseIAMDocument(iamPermissionDocument, `{"Version":"2026-08-01","Statement":[{"Effect":"Allow","Action":"*","Principal":"*"}]}`)
	if err == nil || !strings.Contains(err.Error(), "Principal") {
		t.Fatalf("a trust field in a permission policy must be rejected, got %v", err)
	}
}

func TestRenderIAMDocumentRefusesUnknownValues(t *testing.T) {
	if _, err := renderIAMDocument(iamPermissionDocument, []iamStatement{{Effect: "Allow", Actions: []string{"*"}, unknown: true}}); err == nil {
		t.Fatal("unknown statements must not render")
	}
}

func TestValidateIAMStatementsWebIdentityPinning(t *testing.T) {
	provider := "arn:vapp:iam::42:oidc-provider/token.actions.githubusercontent.com"
	webIdentity := func(principal string, conditions ...iamCondition) []iamStatement {
		return []iamStatement{{Effect: "Allow", Actions: []string{"sts:AssumeRoleWithWebIdentity"}, Targets: []string{principal}, Conditions: conditions}}
	}
	audience := iamCondition{Operator: "StringEquals", Key: "vapp:WebIdentityAudience", Values: []string{"sts.vappcloud.com"}}
	cases := []struct {
		name       string
		statements []iamStatement
		wantError  string
	}{
		{"audience only", webIdentity(provider, audience), "must pin the workload"},
		{"wildcard principal", webIdentity("*", iamCondition{Operator: "StringEquals", Key: "vapp:WebIdentityClaim/repository_id", Values: []string{"1"}}), "exact OIDC provider"},
		{"wildcard subject", webIdentity(provider, iamCondition{Operator: "StringLike", Key: "vapp:WebIdentitySubject", Values: []string{"repo:*"}}), "must pin the workload"},
		{"repository id", webIdentity(provider, iamCondition{Operator: "StringEquals", Key: "vapp:WebIdentityClaim/repository_id", Values: []string{"7654321"}}), ""},
		{"owner pattern", webIdentity(provider, iamCondition{Operator: "StringLike", Key: "vapp:WebIdentitySubject", Values: []string{"repo:vappcloud/*"}}), ""},
		{"deny needs no pin", []iamStatement{{Effect: "Deny", Actions: []string{"sts:AssumeRoleWithWebIdentity"}, Targets: []string{"*"}}}, ""},
		{"unknown key", []iamStatement{{Effect: "Allow", Actions: []string{"sts:AssumeRole"}, Targets: []string{"*"},
			Conditions: []iamCondition{{Operator: "StringEquals", Key: "vapp:Nope", Values: []string{"x"}}}}}, "Unsupported condition key"},
		{"bad bool", []iamStatement{{Effect: "Allow", Actions: []string{"sts:AssumeRole"}, Targets: []string{"*"},
			Conditions: []iamCondition{{Operator: "Bool", Key: "vapp:WebIdentityClaim/x", Values: []string{"yes"}}}}}, "Invalid Bool"},
		{"duplicate condition", []iamStatement{{Effect: "Allow", Actions: []string{"sts:AssumeRole"}, Targets: []string{"*"},
			Conditions: []iamCondition{
				{Operator: "StringEquals", Key: "vapp:accountId", Values: []string{"1"}},
				{Operator: "StringEquals", Key: "vapp:accountId", Values: []string{"2"}},
			}}}, "Duplicate condition"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var diagnostics diag.Diagnostics
			validateIAMStatements(iamTrustDocument, "trust_statement", tc.statements, &diagnostics)
			if tc.wantError == "" {
				if diagnostics.HasError() {
					t.Fatalf("unexpected error: %v", diagnostics)
				}
				return
			}
			found := false
			for _, d := range diagnostics.Errors() {
				found = found || strings.Contains(d.Summary(), tc.wantError)
			}
			if !found {
				t.Fatalf("want %q, got %v", tc.wantError, diagnostics)
			}
		})
	}
}

func TestSetStringsReportsUnknownElementsWithoutError(t *testing.T) {
	ctx := context.Background()
	set := types.SetValueMust(types.StringType, []attr.Value{
		types.StringValue("arn:vapp:iam::42:role/known"),
		types.StringUnknown(),
	})
	var diagnostics diag.Diagnostics
	values, unknown := setStrings(ctx, set, &diagnostics)
	if diagnostics.HasError() {
		t.Fatalf("unknown elements must not produce a conversion error: %v", diagnostics)
	}
	if !unknown || values != nil {
		t.Fatalf("want unknown=true and no values, got %v %v", unknown, values)
	}
}
