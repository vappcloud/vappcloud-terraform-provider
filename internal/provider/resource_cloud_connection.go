package provider

import (
	"context"
	"net/http"
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

const cloudConnectionsPath = "/v1/cloud-connections"

var projectUUIDPattern = regexp.MustCompile(`^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)

type cloudConnectionResource struct{ resourceBase }

type cloudConnectionResourceModel struct {
	ID            types.String `tfsdk:"id"`
	Name          types.String `tfsdk:"name"`
	CloudProvider types.String `tfsdk:"cloud_provider"`
	ProjectUUID   types.String `tfsdk:"project_uuid"`
	APITokenWO    types.String `tfsdk:"api_token_wo"`
	State         types.String `tfsdk:"state"`
	StateReason   types.String `tfsdk:"state_reason"`
	DefaultRegion types.String `tfsdk:"default_region"`
	AuthMethod    types.String `tfsdk:"auth_method"`
}

func NewCloudConnectionResource() resource.Resource { return &cloudConnectionResource{} }

func (r *cloudConnectionResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_cloud_connection"
}

func (r *cloudConnectionResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "An organization-scoped connection to a cloud provider account. `vappcloud_compute_instance` " +
			"uses it to provision machines. The API validates the token and the provider project before saving; the " +
			"token is write-only, so it is never stored in Terraform state or plan files (requires Terraform or " +
			"OpenTofu 1.11+). Rotating the token through Terraform is not supported yet: replace the connection, or " +
			"use the console's verify-account flow.",
		Attributes: map[string]schema.Attribute{
			"id": computedID(),
			"name": schema.StringAttribute{
				Required: true, MarkdownDescription: "Connection name, 1-255 characters.",
				Validators: []validator.String{stringvalidator.LengthBetween(1, 255)},
			},
			"cloud_provider": schema.StringAttribute{
				Required: true, MarkdownDescription: "Cloud provider. Supported: `digitalocean`. Changing it replaces the connection.",
				Validators:    []validator.String{stringvalidator.OneOf("digitalocean")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"project_uuid": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Provider project UUID the connection is bound to (lowercase). DigitalOcean requires a " +
					"non-default project, for example `digitalocean_project.example.id`. Changing it replaces the connection.",
				Validators: []validator.String{stringvalidator.RegexMatches(projectUUIDPattern,
					"must be a lowercase provider project UUID")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"api_token_wo": schema.StringAttribute{
				Required: true, WriteOnly: true, Sensitive: true,
				MarkdownDescription: "Provider API token with read and write access. Write-only: sent on create and never " +
					"stored in state.",
				Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"state":        computedString("Provider health, for example `connected`, `bootstrapped` (no default region yet) or `disconnected`."),
			"state_reason": computedString("Reason for a non-connected state, if any."),
			"default_region": schema.StringAttribute{
				Optional: true, Computed: true,
				MarkdownDescription: "Default region slug (for example `fra1`). The connection can't provision " +
					"compute until one is selected. It can be set once; changing a selected region replaces the " +
					"connection.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
					stringplanmodifier.RequiresReplaceIf(selectedRegionChanged,
						"A selected default region is immutable.", "A selected default region is immutable."),
				},
			},
			"auth_method": computedString("Authentication method (`token`)."),
		},
	}
}

func (r *cloudConnectionResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(false)
}

func (r *cloudConnectionResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan, config cloudConnectionResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	payload := map[string]any{
		"name":         plan.Name.ValueString(),
		"provider":     plan.CloudProvider.ValueString(),
		"project_uuid": plan.ProjectUUID.ValueString(),
		"api_token":    config.APITokenWO.ValueString(),
	}
	if region := plan.DefaultRegion.ValueString(); !plan.DefaultRegion.IsUnknown() && region != "" {
		payload["default_region"] = region
	}
	key := createMutationKey(&resp.Diagnostics, "vappcloud_cloud_connection.create")
	if resp.Diagnostics.HasError() {
		return
	}
	var created client.CloudConnection
	if err := r.client.Do(ctx, http.MethodPost, cloudConnectionsPath, payload, &created, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "create cloud connection", err)
		return
	}
	cloudConnectionToState(created, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, created.ID, "", &resp.Diagnostics)
}

func (r *cloudConnectionResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state cloudConnectionResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	setResourceIdentity(ctx, resp.Identity, state.ID.ValueString(), "", &resp.Diagnostics)
	var current client.CloudConnection
	if !readResource(ctx, r.client, cloudConnectionsPath+"/"+client.Escape(state.ID.ValueString()), &current, &resp.State, &resp.Diagnostics) {
		return
	}
	cloudConnectionToState(current, &state)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	setResourceIdentity(ctx, resp.Identity, current.ID, "", &resp.Diagnostics)
}

func (r *cloudConnectionResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state cloudConnectionResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	payload := map[string]any{"name": plan.Name.ValueString()}
	if region := plan.DefaultRegion.ValueString(); !plan.DefaultRegion.IsUnknown() && region != "" {
		payload["default_region"] = region
	}
	key := iamMutationKey(&resp.Diagnostics, "vappcloud_cloud_connection.update", id, payload)
	if resp.Diagnostics.HasError() {
		return
	}
	var updated client.CloudConnection
	if err := r.client.Do(ctx, http.MethodPatch, cloudConnectionsPath+"/"+client.Escape(id), payload, &updated, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "update cloud connection", err)
		return
	}
	cloudConnectionToState(updated, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, updated.ID, "", &resp.Diagnostics)
}

func (r *cloudConnectionResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state cloudConnectionResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	key := iamMutationKey(&resp.Diagnostics, "vappcloud_cloud_connection.delete", id, nil)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.Do(ctx, http.MethodDelete, cloudConnectionsPath+"/"+client.Escape(id), nil, nil, key); err != nil && !client.IsNotFound(err) {
		addMutationDiagnostic(&resp.Diagnostics, "delete cloud connection (compute instances or public endpoints may still use it)", err)
	}
}

func (r *cloudConnectionResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughWithIdentity(ctx, path.Root("id"), path.Root("id"), req, resp)
}

// selectedRegionChanged replaces the connection only when a region was already
// selected and the configuration asks for a different one; selecting the first
// region is an in-place update.
func selectedRegionChanged(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = !req.StateValue.IsNull() && req.StateValue.ValueString() != "" &&
		!req.PlanValue.IsUnknown() && !req.PlanValue.IsNull() && req.PlanValue.ValueString() != req.StateValue.ValueString()
}

// cloudConnectionToState never touches api_token_wo: write-only values are
// always null in state.
func cloudConnectionToState(item client.CloudConnection, state *cloudConnectionResourceModel) {
	state.ID = types.StringValue(item.ID)
	state.Name = types.StringValue(item.Name)
	state.CloudProvider = types.StringValue(item.Provider)
	state.ProjectUUID = types.StringValue(item.ProjectUUID)
	state.APITokenWO = types.StringNull()
	state.State = types.StringValue(item.State)
	state.StateReason = types.StringValue(item.StateReason)
	state.DefaultRegion = types.StringValue(item.DefaultRegion)
	state.AuthMethod = types.StringValue(item.AuthMethod)
}

var (
	_ resource.Resource                = &cloudConnectionResource{}
	_ resource.ResourceWithConfigure   = &cloudConnectionResource{}
	_ resource.ResourceWithIdentity    = &cloudConnectionResource{}
	_ resource.ResourceWithImportState = &cloudConnectionResource{}
)
