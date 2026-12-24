package provider

import (
	"encoding/json"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// importedModel is the state right after ImportState: every install attribute null.
func importedModel() applicationInstanceResourceModel {
	return applicationInstanceResourceModel{
		Type: types.StringNull(), Pool: types.StringNull(), PoolSelector: types.MapNull(types.StringType),
		TopologySpread: types.ObjectNull(topologySpreadAttributeTypes),
		CPUCores:       types.Float64Null(), MemoryMB: types.Int64Null(),
	}
}

func decodeInstance(t *testing.T, body string) client.ApplicationInstance {
	t.Helper()
	var instance client.ApplicationInstance
	if err := json.Unmarshal([]byte(body), &instance); err != nil {
		t.Fatal(err)
	}
	return instance
}

func TestInstallIntentFillsImportedState(t *testing.T) {
	// Envoy's JSON: camelCase, int64 as a string, enums by name.
	instance := decodeInstance(t, `{"cpuCores":0.5,"memoryMb":"512","type":"service","pool":"web",
		"topologySpread":{"maxSkew":1,"whenUnsatisfiable":"DO_NOT_SCHEDULE"}}`)
	state := importedModel()
	var diags diag.Diagnostics
	installIntentToState(instance, &state, &diags)
	if diags.HasError() {
		t.Fatal(diags)
	}
	if state.CPUCores.ValueFloat64() != 0.5 || state.MemoryMB.ValueInt64() != 512 || state.Type.ValueString() != "service" ||
		state.Pool.ValueString() != "web" || !state.PoolSelector.IsNull() {
		t.Fatalf("install intent not filled: %+v", state)
	}
	if !state.TopologySpread.IsNull() {
		t.Fatalf("the default spread must stay null for a config without one: %v", state.TopologySpread)
	}
}

func TestInstallIntentSelectorAndNonDefaultSpread(t *testing.T) {
	instance := decodeInstance(t, `{"cpuCores":1,"memoryMb":"256","type":"service",
		"poolSelector":{"matchLabels":{"tier":"edge"}},"topologySpread":{"maxSkew":2,"whenUnsatisfiable":"SCHEDULE_ANYWAY"}}`)
	state := importedModel()
	var diags diag.Diagnostics
	installIntentToState(instance, &state, &diags)
	if diags.HasError() {
		t.Fatal(diags)
	}
	labels := map[string]string{}
	state.PoolSelector.ElementsAs(t.Context(), &labels, false)
	if !state.Pool.IsNull() || labels["tier"] != "edge" {
		t.Fatalf("selector not filled: pool=%v selector=%v", state.Pool, state.PoolSelector)
	}
	var spread topologySpreadModel
	state.TopologySpread.As(t.Context(), &spread, basetypes.ObjectAsOptions{})
	if spread.MaxSkew.ValueInt64() != 2 || spread.WhenUnsatisfiable.ValueString() != "SCHEDULE_ANYWAY" {
		t.Fatalf("spread not filled: %v", state.TopologySpread)
	}
}

func TestInstallIntentKeepsConfiguredValuesAndOldAPIs(t *testing.T) {
	configured := applicationInstanceResourceModel{
		Type: types.StringValue("service"), Pool: types.StringValue("mine"), PoolSelector: types.MapNull(types.StringType),
		TopologySpread: types.ObjectNull(topologySpreadAttributeTypes),
		CPUCores:       types.Float64Value(2), MemoryMB: types.Int64Value(1024),
	}
	state := configured
	var diags diag.Diagnostics
	installIntentToState(decodeInstance(t, `{"cpuCores":0.5,"memoryMb":"512","type":"forwarding","pool":"other"}`), &state, &diags)
	if state.Pool.ValueString() != "mine" || state.CPUCores.ValueFloat64() != 2 || state.MemoryMB.ValueInt64() != 1024 || state.Type.ValueString() != "service" {
		t.Fatalf("configured values must be kept: %+v", state)
	}
	// An API without the intent leaves an imported state as it is.
	state = importedModel()
	installIntentToState(decodeInstance(t, `{}`), &state, &diags)
	if !state.Pool.IsNull() || !state.CPUCores.IsNull() || !state.MemoryMB.IsNull() || !state.Type.IsNull() || !state.TopologySpread.IsNull() {
		t.Fatalf("an old API must not fill anything: %+v", state)
	}
}

func TestBuildFromAPIMatchesAConfigThatLeavesDefaultsOut(t *testing.T) {
	instance := decodeInstance(t, `{"build":{"appType":"nodejs","version":"","port":3000,"installCommand":"","startCommand":"node index.js",
		"interface":{"allowDynamicInputs":false,"inputs":[{"id":"greeting","key":"GREETING","type":"string","sensitive":false,"required":false,
		"description":"","defaultValue":"hello"}],"outputs":[{"id":"custom-url","key":"URL","type":"url","source":{"kind":"service_endpoint","scheme":"http"}}]}}}`)
	var diags diag.Diagnostics
	build := buildFromAPI(instance.Build, &diags)
	if diags.HasError() {
		t.Fatal(diags)
	}
	var model buildModel
	build.As(t.Context(), &model, basetypes.ObjectAsOptions{})
	if model.AppType.ValueString() != "nodejs" || model.Port.ValueInt64() != 3000 || !model.Version.IsNull() || !model.InstallCommand.IsNull() ||
		model.StartCommand.ValueString() != "node index.js" {
		t.Fatalf("build: %+v", model)
	}
	var iface buildInterfaceModel
	model.Interface.As(t.Context(), &iface, basetypes.ObjectAsOptions{})
	var inputs []buildInputModel
	var outputs []buildOutputModel
	iface.Inputs.ElementsAs(t.Context(), &inputs, false)
	iface.Outputs.ElementsAs(t.Context(), &outputs, false)
	if !iface.AllowDynamicInputs.IsNull() || !inputs[0].ID.IsNull() || !inputs[0].Sensitive.IsNull() || inputs[0].DefaultValue.ValueString() != "hello" {
		t.Fatalf("an id derived from the key and false/empty values read as null: %+v", inputs[0])
	}
	if outputs[0].ID.ValueString() != "custom-url" {
		t.Fatalf("a chosen id is kept: %+v", outputs[0])
	}
	// No build (a marketplace app, or an API without it) is null.
	if !buildFromAPI(nil, &diags).IsNull() {
		t.Fatal("no build must be null")
	}
}
