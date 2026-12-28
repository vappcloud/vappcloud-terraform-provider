package provider

import (
	"context"
	"net/http"
	"net/url"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

type cidrPoolResource struct{ resourceBase }

type cidrPoolResourceModel struct {
	ID               types.String `tfsdk:"id"`
	AccountID        types.String `tfsdk:"account_id"`
	Name             types.String `tfsdk:"name"`
	Purpose          types.String `tfsdk:"purpose"`
	CIDR             types.String `tfsdk:"cidr"`
	AllocationPrefix types.Int64  `tfsdk:"allocation_prefix"`
	IsDefault        types.Bool   `tfsdk:"is_default"`
	ZoneBlockPrefix  types.Int64  `tfsdk:"zone_block_prefix"`
	Capacity         types.Int64  `tfsdk:"capacity"`
}

func NewCIDRPoolResource() resource.Resource { return &cidrPoolResource{} }

func (r *cidrPoolResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_cidr_pool"
}

func (r *cidrPoolResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "An account-scoped IPv4 address pool. An account needs a default pool for each purpose " +
			"(`vmm`, `vapp_endpoint`, `vapp_service`) before a device can enroll.",
		Attributes: map[string]schema.Attribute{
			"id":         computedID(),
			"account_id": immutableString("Owning account ID (for example `acc_...`). Changing it replaces the pool."),
			"name": schema.StringAttribute{
				Required: true, MarkdownDescription: "Name, 1-80 characters, unique in the account.",
				Validators: []validator.String{stringvalidator.LengthBetween(1, 80)},
			},
			"purpose": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "What the pool addresses: `vmm` (per-device host subnets), `vapp_endpoint` " +
					"(workload addresses) or `vapp_service` (service VIPs). Changing it replaces the pool.",
				Validators:    []validator.String{stringvalidator.OneOf("vmm", "vapp_endpoint", "vapp_service")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"cidr": schema.StringAttribute{
				Required: true, MarkdownDescription: "IPv4 CIDR in network form (for example `10.64.0.0/10`). " +
					"Pools in an account must not overlap. Changing it replaces the pool.",
				Validators:    []validator.String{cidrValidator{}},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"allocation_prefix": schema.Int64Attribute{
				Required: true,
				MarkdownDescription: "Prefix length of each allocation: the per-device subnet for `vmm` (for example " +
					"`24`), the per-VMM slice or `32` for `vapp_endpoint`, and `32` for `vapp_service`. Changing it " +
					"replaces the pool.",
				Validators:    []validator.Int64{int64validator.Between(1, 32)},
				PlanModifiers: []planmodifier.Int64{int64planmodifier.RequiresReplace()},
			},
			"is_default": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(false),
				MarkdownDescription: "Whether this is the account's default pool for its purpose.",
			},
			"zone_block_prefix": schema.Int64Attribute{
				Optional: true, Computed: true,
				MarkdownDescription: "Prefix length of the block reserved per zone. Defaults to the API's choice. " +
					"Changing it replaces the pool.",
				Validators: []validator.Int64{int64validator.Between(1, 32)},
				PlanModifiers: []planmodifier.Int64{
					int64planmodifier.UseStateForUnknown(), int64planmodifier.RequiresReplaceIfConfigured(),
				},
			},
			"capacity": schema.Int64Attribute{Computed: true, MarkdownDescription: "Number of allocations the pool can hold."},
		},
	}
}

func (r *cidrPoolResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

func cidrPoolPayload(plan cidrPoolResourceModel, account int64) map[string]any {
	payload := map[string]any{
		"account_id":        account,
		"name":              plan.Name.ValueString(),
		"purpose":           poolPurposes[plan.Purpose.ValueString()],
		"cidr":              plan.CIDR.ValueString(),
		"allocation_prefix": plan.AllocationPrefix.ValueInt64(),
		"is_default":        plan.IsDefault.ValueBool(),
	}
	if !plan.ZoneBlockPrefix.IsNull() && !plan.ZoneBlockPrefix.IsUnknown() {
		payload["zone_block_prefix"] = plan.ZoneBlockPrefix.ValueInt64()
	}
	return payload
}

func (r *cidrPoolResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan cidrPoolResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	account, err := accountNumber(ctx, r.client, plan.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	key := createMutationKey(&resp.Diagnostics, "vappcloud_cidr_pool.create")
	if resp.Diagnostics.HasError() {
		return
	}
	var created client.CIDRPool
	if err := r.client.Do(ctx, http.MethodPost, "/networking/cidr-pools", cidrPoolPayload(plan, account), &created, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "create CIDR pool", err)
		return
	}
	cidrPoolToState(created, &plan, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, created.ID, plan.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *cidrPoolResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state cidrPoolResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	setResourceIdentity(ctx, resp.Identity, state.ID.ValueString(), state.AccountID.ValueString(), &resp.Diagnostics)
	account, err := accountNumber(ctx, r.client, state.AccountID.ValueString())
	if client.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	current, found, err := findCIDRPool(ctx, r.client, account, state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to read CIDR pool", err.Error())
		return
	}
	if !found {
		resp.State.RemoveResource(ctx)
		return
	}
	cidrPoolToState(current, &state, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	setResourceIdentity(ctx, resp.Identity, current.ID, state.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *cidrPoolResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state cidrPoolResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	account, err := accountNumber(ctx, r.client, state.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	id := state.ID.ValueString()
	current, found, err := findCIDRPool(ctx, r.client, account, id)
	if err != nil || !found {
		resp.Diagnostics.AddError("Unable to read CIDR pool before update", errorOrNotFound(err))
		return
	}
	payload := cidrPoolPayload(plan, account)
	payload["pool_id"] = id
	payload["expected_revision"] = current.Revision
	if plan.ZoneBlockPrefix.IsUnknown() || plan.ZoneBlockPrefix.IsNull() {
		payload["zone_block_prefix"] = current.ZoneBlockPrefix
	}
	key := iamMutationKey(&resp.Diagnostics, "vappcloud_cidr_pool.update", id, payload)
	if resp.Diagnostics.HasError() {
		return
	}
	var updated client.CIDRPool
	if err := r.client.Do(ctx, http.MethodPut, "/networking/cidr-pools/"+client.Escape(id), payload, &updated, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "update CIDR pool", err)
		return
	}
	cidrPoolToState(updated, &plan, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, updated.ID, plan.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *cidrPoolResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state cidrPoolResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	account, err := accountNumber(ctx, r.client, state.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	id := state.ID.ValueString()
	key := iamMutationKey(&resp.Diagnostics, "vappcloud_cidr_pool.delete", id, nil)
	if resp.Diagnostics.HasError() {
		return
	}
	endpoint := networkingPath("/networking/cidr-pools/"+client.Escape(id), account, url.Values{})
	if err := r.client.Do(ctx, http.MethodDelete, endpoint, nil, nil, key); err != nil && !client.IsNotFound(err) {
		addMutationDiagnostic(&resp.Diagnostics, "delete CIDR pool (it may still have allocations)", err)
	}
}

func (r *cidrPoolResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	accountID, id, ok := compositeImportID(req.ID, "CIDR pool", &resp.Diagnostics)
	if !ok {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
	setResourceIdentity(ctx, resp.Identity, id, accountID, &resp.Diagnostics)
}

func cidrPoolToState(item client.CIDRPool, state *cidrPoolResourceModel, diagnostics *diag.Diagnostics) {
	purpose := fromWire(poolPurposes, item.Purpose)
	if purpose == "" {
		diagnostics.AddError("Unexpected CIDR pool purpose", item.Purpose)
		return
	}
	state.ID = types.StringValue(item.ID)
	state.Name = types.StringValue(item.Name)
	state.Purpose = types.StringValue(purpose)
	state.CIDR = types.StringValue(item.CIDR)
	state.AllocationPrefix = types.Int64Value(item.AllocationPrefix)
	state.IsDefault = types.BoolValue(item.IsDefault)
	state.ZoneBlockPrefix = types.Int64Value(item.ZoneBlockPrefix)
	state.Capacity = types.Int64Value(item.Capacity.Int64())
}

var (
	_ resource.Resource                = &cidrPoolResource{}
	_ resource.ResourceWithConfigure   = &cidrPoolResource{}
	_ resource.ResourceWithIdentity    = &cidrPoolResource{}
	_ resource.ResourceWithImportState = &cidrPoolResource{}
)
