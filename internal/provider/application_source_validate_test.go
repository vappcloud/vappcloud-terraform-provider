package provider

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// applicationConfig builds a resource config with every attribute null except
// the given source fields (string values, or nil for unknown).
func applicationConfig(t *testing.T, source map[string]any) tfsdk.Config {
	t.Helper()
	return applicationConfigWithBuild(t, source, false)
}

// applicationConfigWithBuild also sets build (unknown, as from a variable) when withBuild is true.
func applicationConfigWithBuild(t *testing.T, source map[string]any, withBuild bool) tfsdk.Config {
	t.Helper()
	ctx := context.Background()
	var schemaResp resource.SchemaResponse
	NewApplicationInstanceResource().Schema(ctx, resource.SchemaRequest{}, &schemaResp)
	objectType := schemaResp.Schema.Type().TerraformType(ctx).(tftypes.Object)
	sourceType := objectType.AttributeTypes["source"].(tftypes.Object)

	sourceValues := map[string]tftypes.Value{}
	for name, typ := range sourceType.AttributeTypes {
		sourceValues[name] = tftypes.NewValue(typ, nil)
	}
	for name, value := range source {
		if value == nil {
			sourceValues[name] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
		} else {
			sourceValues[name] = tftypes.NewValue(tftypes.String, value)
		}
	}
	values := map[string]tftypes.Value{}
	for name, typ := range objectType.AttributeTypes {
		values[name] = tftypes.NewValue(typ, nil)
	}
	values["source"] = tftypes.NewValue(sourceType, sourceValues)
	if withBuild {
		values["build"] = tftypes.NewValue(objectType.AttributeTypes["build"], tftypes.UnknownValue)
	}
	return tfsdk.Config{Schema: schemaResp.Schema, Raw: tftypes.NewValue(objectType, values)}
}

func TestApplicationSourceValidationAllowsUnknownIDs(t *testing.T) {
	cases := map[string]struct {
		source  map[string]any
		build   bool
		wantErr bool
	}{
		"marketplace ids from variables": {map[string]any{"kind": "marketplace", "marketplace_application_id": nil, "marketplace_version_id": nil}, false, false},
		"github fields from variables":   {map[string]any{"kind": "github", "github_connection_id": nil, "repository": nil, "ref": nil}, true, false},
		"public github repository":       {map[string]any{"kind": "github", "repository": "o/r", "ref": "main"}, true, false},
		"github without build":           {map[string]any{"kind": "github", "repository": "o/r", "ref": "main"}, false, true},
		"marketplace with build":         {map[string]any{"kind": "marketplace", "marketplace_application_id": "a", "marketplace_version_id": "v"}, true, true},
		"marketplace version missing":    {map[string]any{"kind": "marketplace", "marketplace_application_id": nil}, false, true},
		"marketplace version empty":      {map[string]any{"kind": "marketplace", "marketplace_application_id": "app", "marketplace_version_id": ""}, false, true},
		"github ref missing":             {map[string]any{"kind": "github", "github_connection_id": nil, "repository": "o/r"}, true, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var resp resource.ValidateConfigResponse
			r := NewApplicationInstanceResource().(resource.ResourceWithValidateConfig)
			r.ValidateConfig(context.Background(), resource.ValidateConfigRequest{Config: applicationConfigWithBuild(t, tc.source, tc.build)}, &resp)
			if got := resp.Diagnostics.HasError(); got != tc.wantErr {
				t.Fatalf("HasError = %v, want %v: %v", got, tc.wantErr, resp.Diagnostics)
			}
		})
	}
}
