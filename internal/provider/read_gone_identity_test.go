package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// TestReadOfGoneResourceKeepsIdentity reads every resource the provider has
// after it was deleted outside Terraform. Terraform and OpenTofu before 1.12
// send no stored identity; the read must return one all the same, or the plan
// fails instead of creating the resource again.
func TestReadOfGoneResourceKeepsIdentity(t *testing.T) {
	ctx := context.Background()
	const goneID = "gone-id"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/accounts/acc_gone_test":
			_ = json.NewEncoder(w).Encode(client.Account{ID: "acc_gone_test", NumericID: 7})
		case strings.Contains(r.URL.Path, goneID):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"NOT_FOUND","message":"not found"}`))
		default: // every list is empty; "state" is the storage service of buckets
			_, _ = w.Write([]byte(`{"state":"available"}`))
		}
	}))
	defer api.Close()

	server, err := providerserver.NewProtocol6WithError(New("test")())()
	if err != nil {
		t.Fatal(err)
	}
	schemas, err := server.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	// value builds an object with the given strings and null everywhere else.
	value := func(schema *tfprotov6.Schema, set map[string]string) *tfprotov6.DynamicValue {
		kind := schema.ValueType().(tftypes.Object)
		values := map[string]tftypes.Value{}
		for name, attribute := range kind.AttributeTypes {
			values[name] = tftypes.NewValue(attribute, nil)
			if text, ok := set[name]; ok && attribute.Is(tftypes.String) {
				values[name] = tftypes.NewValue(tftypes.String, text)
			}
		}
		out, err := tfprotov6.NewDynamicValue(kind, tftypes.NewValue(kind, values))
		if err != nil {
			t.Fatal(err)
		}
		return &out
	}
	fail := func(t *testing.T, diagnostics []*tfprotov6.Diagnostic) {
		t.Helper()
		for _, diagnostic := range diagnostics {
			t.Fatalf("%s: %s", diagnostic.Summary, diagnostic.Detail)
		}
	}
	configured, err := server.ConfigureProvider(ctx, &tfprotov6.ConfigureProviderRequest{Config: value(schemas.Provider, map[string]string{
		"access_key_id": "VAPPASIAACCEPTANCE", "secret_access_key": "acceptance-secret",
		"session_token": acceptanceSessionToken(), "api_url": api.URL,
	})})
	if err != nil {
		t.Fatal(err)
	}
	fail(t, configured.Diagnostics)

	for name, schema := range schemas.ResourceSchemas {
		t.Run(name, func(t *testing.T) {
			read, err := server.ReadResource(ctx, &tfprotov6.ReadResourceRequest{TypeName: name, CurrentState: value(schema, map[string]string{
				"id": goneID, "account_id": "acc_gone_test", "policy_id": "policy", "version": "v1",
				"target_type": "group", "target_id": "target", "security_group_id": "group",
			})})
			if err != nil {
				t.Fatal(err)
			}
			fail(t, read.Diagnostics)
			state, err := read.NewState.Unmarshal(schema.ValueType())
			if err != nil {
				t.Fatal(err)
			}
			if !state.IsNull() {
				t.Fatal("the gone resource stayed in the state")
			}
			if read.NewIdentity == nil || read.NewIdentity.IdentityData == nil {
				t.Fatal("the read returned no identity")
			}
		})
	}
}
