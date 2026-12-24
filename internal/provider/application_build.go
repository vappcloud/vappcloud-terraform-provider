package provider

import (
	"context"
	"regexp"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// The typed build of a GitHub application (`build` on create and read).

var interfaceValueTypes = []string{"string", "url", "host", "port", "integer", "boolean", "json"}

var buildOutputSourceAttributeTypes = map[string]attr.Type{
	"kind": types.StringType, "service": types.StringType, "scheme": types.StringType, "input_id": types.StringType,
}

var buildInputAttributeTypes = map[string]attr.Type{
	"id": types.StringType, "key": types.StringType, "type": types.StringType, "sensitive": types.BoolType,
	"required": types.BoolType, "description": types.StringType, "default_value": types.StringType,
}

var buildOutputAttributeTypes = map[string]attr.Type{
	"id": types.StringType, "key": types.StringType, "type": types.StringType, "sensitive": types.BoolType,
	"description": types.StringType, "source": types.ObjectType{AttrTypes: buildOutputSourceAttributeTypes},
}

var buildInterfaceAttributeTypes = map[string]attr.Type{
	"allow_dynamic_inputs": types.BoolType,
	"inputs":               types.ListType{ElemType: types.ObjectType{AttrTypes: buildInputAttributeTypes}},
	"outputs":              types.ListType{ElemType: types.ObjectType{AttrTypes: buildOutputAttributeTypes}},
}

var buildAttributeTypes = map[string]attr.Type{
	"app_type": types.StringType, "version": types.StringType, "port": types.Int64Type,
	"install_command": types.StringType, "build_command": types.StringType, "start_command": types.StringType,
	"interface": types.ObjectType{AttrTypes: buildInterfaceAttributeTypes},
}

type buildModel struct {
	AppType        types.String `tfsdk:"app_type"`
	Version        types.String `tfsdk:"version"`
	Port           types.Int64  `tfsdk:"port"`
	InstallCommand types.String `tfsdk:"install_command"`
	BuildCommand   types.String `tfsdk:"build_command"`
	StartCommand   types.String `tfsdk:"start_command"`
	Interface      types.Object `tfsdk:"interface"`
}

type buildInterfaceModel struct {
	AllowDynamicInputs types.Bool `tfsdk:"allow_dynamic_inputs"`
	Inputs             types.List `tfsdk:"inputs"`
	Outputs            types.List `tfsdk:"outputs"`
}

type buildInputModel struct {
	ID           types.String `tfsdk:"id"`
	Key          types.String `tfsdk:"key"`
	Type         types.String `tfsdk:"type"`
	Sensitive    types.Bool   `tfsdk:"sensitive"`
	Required     types.Bool   `tfsdk:"required"`
	Description  types.String `tfsdk:"description"`
	DefaultValue types.String `tfsdk:"default_value"`
}

type buildOutputModel struct {
	ID          types.String `tfsdk:"id"`
	Key         types.String `tfsdk:"key"`
	Type        types.String `tfsdk:"type"`
	Sensitive   types.Bool   `tfsdk:"sensitive"`
	Description types.String `tfsdk:"description"`
	Source      types.Object `tfsdk:"source"`
}

type buildOutputSourceModel struct {
	Kind    types.String `tfsdk:"kind"`
	Service types.String `tfsdk:"service"`
	Scheme  types.String `tfsdk:"scheme"`
	InputID types.String `tfsdk:"input_id"`
}

func buildSchema() schema.SingleNestedAttribute {
	fieldID := schema.StringAttribute{Optional: true, MarkdownDescription: "Portable field id. Derived from `key` when unset."}
	valueType := schema.StringAttribute{Optional: true, MarkdownDescription: "Value type (default `string`).",
		Validators: []validator.String{stringvalidator.OneOf(interfaceValueTypes...)}}
	return schema.SingleNestedAttribute{
		Optional: true,
		MarkdownDescription: "How a GitHub application is built and what it exposes. Required when `source.kind` is `github`, " +
			"not allowed otherwise. Changing it replaces the application.",
		PlanModifiers: []planmodifier.Object{objectplanmodifier.RequiresReplaceIf(replaceObjectIfStateKnown,
			"Changing the build replaces the application.", "Changing the build replaces the application.")},
		Attributes: map[string]schema.Attribute{
			"app_type": schema.StringAttribute{Required: true, MarkdownDescription: "An enabled application type key, such as `nodejs`."},
			"version":  schema.StringAttribute{Optional: true, MarkdownDescription: "Runtime version. Unset uses the type's default."},
			"port": schema.Int64Attribute{Optional: true, MarkdownDescription: "Service port. Unset uses the type's default.",
				Validators: []validator.Int64{int64validator.Between(1, 65535)}},
			"install_command": schema.StringAttribute{Optional: true, MarkdownDescription: "Unset uses the type's default."},
			"build_command":   schema.StringAttribute{Optional: true, MarkdownDescription: "Unset uses the type's default."},
			"start_command":   schema.StringAttribute{Optional: true, MarkdownDescription: "Unset uses the type's default."},
			"interface": schema.SingleNestedAttribute{
				Optional:            true,
				MarkdownDescription: "The application's inputs and outputs (`vapp.interface/v1`). Unset means none.",
				Attributes: map[string]schema.Attribute{
					"allow_dynamic_inputs": schema.BoolAttribute{Optional: true},
					"inputs": schema.ListNestedAttribute{Optional: true, NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
						"id":            fieldID,
						"key":           schema.StringAttribute{Required: true, MarkdownDescription: "Environment variable name."},
						"type":          valueType,
						"sensitive":     schema.BoolAttribute{Optional: true},
						"required":      schema.BoolAttribute{Optional: true},
						"description":   schema.StringAttribute{Optional: true},
						"default_value": schema.StringAttribute{Optional: true, MarkdownDescription: "Not allowed for a sensitive input."},
					}}},
					"outputs": schema.ListNestedAttribute{Optional: true, NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
						"id":          fieldID,
						"key":         schema.StringAttribute{Required: true},
						"type":        valueType,
						"sensitive":   schema.BoolAttribute{Optional: true},
						"description": schema.StringAttribute{Optional: true},
						"source": schema.SingleNestedAttribute{Required: true, Attributes: map[string]schema.Attribute{
							"kind": schema.StringAttribute{Required: true, Validators: []validator.String{stringvalidator.OneOf(
								"service_endpoint", "service_dns", "service_vip", "service_port", "application_reported", "secret_ref")}},
							"service":  schema.StringAttribute{Optional: true, MarkdownDescription: "`service_endpoint` only."},
							"scheme":   schema.StringAttribute{Optional: true, MarkdownDescription: "`service_endpoint` only."},
							"input_id": schema.StringAttribute{Optional: true, MarkdownDescription: "`secret_ref` only."},
						}},
					}}},
				},
			},
		},
	}
}

// buildPayload is the typed `build` of a create request.
func buildPayload(ctx context.Context, value types.Object, diagnostics *diag.Diagnostics) map[string]any {
	var build buildModel
	diagnostics.Append(value.As(ctx, &build, basetypes.ObjectAsOptions{})...)
	payload := map[string]any{
		"app_type": build.AppType.ValueString(), "version": build.Version.ValueString(), "port": build.Port.ValueInt64(),
		"install_command": build.InstallCommand.ValueString(), "build_command": build.BuildCommand.ValueString(),
		"start_command": build.StartCommand.ValueString(),
	}
	if build.Interface.IsNull() || build.Interface.IsUnknown() {
		return payload
	}
	var iface buildInterfaceModel
	diagnostics.Append(build.Interface.As(ctx, &iface, basetypes.ObjectAsOptions{})...)
	var inputs []buildInputModel
	var outputs []buildOutputModel
	if !iface.Inputs.IsNull() {
		diagnostics.Append(iface.Inputs.ElementsAs(ctx, &inputs, false)...)
	}
	if !iface.Outputs.IsNull() {
		diagnostics.Append(iface.Outputs.ElementsAs(ctx, &outputs, false)...)
	}
	wireInputs := make([]map[string]any, 0, len(inputs))
	for _, input := range inputs {
		wireInputs = append(wireInputs, map[string]any{
			"id": input.ID.ValueString(), "key": input.Key.ValueString(), "type": input.Type.ValueString(),
			"sensitive": input.Sensitive.ValueBool(), "required": input.Required.ValueBool(),
			"description": input.Description.ValueString(), "default_value": input.DefaultValue.ValueString(),
		})
	}
	wireOutputs := make([]map[string]any, 0, len(outputs))
	for _, output := range outputs {
		var source buildOutputSourceModel
		diagnostics.Append(output.Source.As(ctx, &source, basetypes.ObjectAsOptions{})...)
		wireOutputs = append(wireOutputs, map[string]any{
			"id": output.ID.ValueString(), "key": output.Key.ValueString(), "type": output.Type.ValueString(),
			"sensitive": output.Sensitive.ValueBool(), "description": output.Description.ValueString(),
			"source": map[string]any{"kind": source.Kind.ValueString(), "service": source.Service.ValueString(),
				"scheme": source.Scheme.ValueString(), "input_id": source.InputID.ValueString()},
		})
	}
	payload["interface"] = map[string]any{
		"allow_dynamic_inputs": iface.AllowDynamicInputs.ValueBool(), "inputs": wireInputs, "outputs": wireOutputs,
	}
	return payload
}

// Zero values the API returns for unset fields read back as null, so an
// imported build matches a configuration that leaves them out.
func stringOrNullValue(value string) types.String {
	if value == "" {
		return types.StringNull()
	}
	return types.StringValue(value)
}

var nonFieldIDChars = regexp.MustCompile(`[^a-z0-9]+`)

// fieldIDOrNull is null when id is the one the API derives from key (as
// vapp-interface fieldIdFromKey does), so a config that leaves id unset
// matches after import.
func fieldIDOrNull(id, key string) types.String {
	derived := strings.Trim(nonFieldIDChars.ReplaceAllString(strings.ToLower(strings.TrimSpace(key)), "-"), "-")
	if id == derived {
		return types.StringNull()
	}
	return stringOrNullValue(id)
}

func boolOrNull(value bool) types.Bool {
	if !value {
		return types.BoolNull()
	}
	return types.BoolValue(true)
}

// buildFromAPI is the state value of a returned build; null when there is none.
func buildFromAPI(build *client.RepositoryBuild, diagnostics interface{ Append(...diag.Diagnostic) }) types.Object {
	if build == nil || build.AppType == "" {
		return types.ObjectNull(buildAttributeTypes)
	}
	iface := types.ObjectNull(buildInterfaceAttributeTypes)
	if b := build.Interface; b != nil && (b.AllowDynamicInputs || len(b.Inputs) > 0 || len(b.Outputs) > 0) {
		inputs := make([]attr.Value, 0, len(b.Inputs))
		for _, input := range b.Inputs {
			value, diags := types.ObjectValue(buildInputAttributeTypes, map[string]attr.Value{
				"id": fieldIDOrNull(input.ID, input.Key), "key": types.StringValue(input.Key), "type": stringOrNullValue(input.Type),
				"sensitive": boolOrNull(input.Sensitive), "required": boolOrNull(input.Required),
				"description": stringOrNullValue(input.Description), "default_value": stringOrNullValue(input.DefaultValue),
			})
			diagnostics.Append(diags...)
			inputs = append(inputs, value)
		}
		outputs := make([]attr.Value, 0, len(b.Outputs))
		for _, output := range b.Outputs {
			source, diags := types.ObjectValue(buildOutputSourceAttributeTypes, map[string]attr.Value{
				"kind": types.StringValue(output.Source.Kind), "service": stringOrNullValue(output.Source.Service),
				"scheme": stringOrNullValue(output.Source.Scheme), "input_id": stringOrNullValue(output.Source.InputID),
			})
			diagnostics.Append(diags...)
			value, diags := types.ObjectValue(buildOutputAttributeTypes, map[string]attr.Value{
				"id": fieldIDOrNull(output.ID, output.Key), "key": types.StringValue(output.Key), "type": stringOrNullValue(output.Type),
				"sensitive": boolOrNull(output.Sensitive), "description": stringOrNullValue(output.Description), "source": source,
			})
			diagnostics.Append(diags...)
			outputs = append(outputs, value)
		}
		list := func(elements []attr.Value, types_ map[string]attr.Type) types.List {
			if len(elements) == 0 {
				return types.ListNull(types.ObjectType{AttrTypes: types_})
			}
			value, diags := types.ListValue(types.ObjectType{AttrTypes: types_}, elements)
			diagnostics.Append(diags...)
			return value
		}
		value, diags := types.ObjectValue(buildInterfaceAttributeTypes, map[string]attr.Value{
			"allow_dynamic_inputs": boolOrNull(b.AllowDynamicInputs),
			"inputs":               list(inputs, buildInputAttributeTypes),
			"outputs":              list(outputs, buildOutputAttributeTypes),
		})
		diagnostics.Append(diags...)
		iface = value
	}
	port := types.Int64Null()
	if build.Port > 0 {
		port = types.Int64Value(build.Port)
	}
	value, diags := types.ObjectValue(buildAttributeTypes, map[string]attr.Value{
		"app_type": types.StringValue(build.AppType), "version": stringOrNullValue(build.Version), "port": port,
		"install_command": stringOrNullValue(build.InstallCommand), "build_command": stringOrNullValue(build.BuildCommand),
		"start_command": stringOrNullValue(build.StartCommand), "interface": iface,
	})
	diagnostics.Append(diags...)
	return value
}
