package provider

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

type namedCIDRResource struct{ resourceBase }

type namedCIDRResourceModel struct {
	ID        types.String `tfsdk:"id"`
	AccountID types.String `tfsdk:"account_id"`
	Name      types.String `tfsdk:"name"`
	CIDRs     types.Set    `tfsdk:"cidrs"`
}

func NewNamedCIDRResource() resource.Resource { return &namedCIDRResource{} }

func (r *namedCIDRResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_named_cidr"
}

func (r *namedCIDRResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A reusable, account-scoped set of IPv4 CIDRs. Security group rules reference it " +
			"with `named_cidr_id`, so changing the set updates every rule that uses it.",
		Attributes: map[string]schema.Attribute{
			"id":         computedID(),
			"account_id": immutableString("Owning account ID (for example `acc_...`). Changing it replaces the resource."),
			"name": schema.StringAttribute{
				Required: true, MarkdownDescription: "Name, 1-80 characters.",
				Validators: []validator.String{stringvalidator.LengthBetween(1, 80)},
			},
			"cidrs": schema.SetAttribute{
				Required: true, ElementType: types.StringType,
				MarkdownDescription: "IPv4 CIDRs in network form (for example `10.20.0.0/16`).",
				Validators:          []validator.Set{setvalidator.SizeAtLeast(1), setvalidator.ValueStringsAre(cidrValidator{})},
			},
		},
	}
}

func (r *namedCIDRResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

func (r *namedCIDRResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan namedCIDRResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	account, err := accountNumber(ctx, r.client, plan.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	payload := map[string]any{
		"account_id": account,
		"name":       plan.Name.ValueString(),
		"cidrs":      roleStringSet(ctx, plan.CIDRs, &resp.Diagnostics),
	}
	key := createMutationKey(&resp.Diagnostics, "vappcloud_named_cidr.create")
	if resp.Diagnostics.HasError() {
		return
	}
	var created client.NamedCIDR
	if err := r.client.Do(ctx, http.MethodPost, "/networking/named-cidrs", payload, &created, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "create named CIDR", err)
		return
	}
	namedCIDRToState(ctx, created, &plan, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, created.ID, plan.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *namedCIDRResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state namedCIDRResourceModel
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
	current, found, err := findNamedCIDR(ctx, r.client, account, state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to read named CIDR", err.Error())
		return
	}
	if !found {
		resp.State.RemoveResource(ctx)
		return
	}
	namedCIDRToState(ctx, current, &state, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	setResourceIdentity(ctx, resp.Identity, current.ID, state.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *namedCIDRResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state namedCIDRResourceModel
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
	current, found, err := findNamedCIDR(ctx, r.client, account, state.ID.ValueString())
	if err != nil || !found {
		resp.Diagnostics.AddError("Unable to read named CIDR before update", errorOrNotFound(err))
		return
	}
	id := state.ID.ValueString()
	payload := map[string]any{
		"account_id":        account,
		"named_cidr_id":     id,
		"name":              plan.Name.ValueString(),
		"cidrs":             roleStringSet(ctx, plan.CIDRs, &resp.Diagnostics),
		"expected_revision": current.Revision,
	}
	key := iamMutationKey(&resp.Diagnostics, "vappcloud_named_cidr.update", id, payload)
	if resp.Diagnostics.HasError() {
		return
	}
	var updated client.NamedCIDR
	if err := r.client.Do(ctx, http.MethodPut, "/networking/named-cidrs/"+client.Escape(id), payload, &updated, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "update named CIDR", err)
		return
	}
	namedCIDRToState(ctx, updated, &plan, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, updated.ID, plan.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *namedCIDRResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state namedCIDRResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	account, err := accountNumber(ctx, r.client, state.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	current, found, err := findNamedCIDR(ctx, r.client, account, state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to read named CIDR before delete", err.Error())
		return
	}
	if !found {
		return
	}
	id := state.ID.ValueString()
	key := iamMutationKey(&resp.Diagnostics, "vappcloud_named_cidr.delete", id, nil)
	if resp.Diagnostics.HasError() {
		return
	}
	endpoint := networkingPath("/networking/named-cidrs/"+client.Escape(id), account,
		url.Values{"expected_revision": {strconv.FormatInt(current.Revision.Int64(), 10)}})
	if err := r.client.Do(ctx, http.MethodDelete, endpoint, nil, nil, key); err != nil && !client.IsNotFound(err) {
		addMutationDiagnostic(&resp.Diagnostics, "delete named CIDR (it may still be referenced by security group rules)", err)
	}
}

func (r *namedCIDRResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	accountID, id, ok := compositeImportID(req.ID, "named CIDR", &resp.Diagnostics)
	if !ok {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
	setResourceIdentity(ctx, resp.Identity, id, accountID, &resp.Diagnostics)
}

func namedCIDRToState(ctx context.Context, item client.NamedCIDR, state *namedCIDRResourceModel, diagnostics *diag.Diagnostics) {
	state.ID = types.StringValue(item.ID)
	state.Name = types.StringValue(item.Name)
	state.CIDRs = stringSet(ctx, sortedCopy(item.CIDRs), diagnostics)
}

var (
	_ resource.Resource                = &namedCIDRResource{}
	_ resource.ResourceWithConfigure   = &namedCIDRResource{}
	_ resource.ResourceWithIdentity    = &namedCIDRResource{}
	_ resource.ResourceWithImportState = &namedCIDRResource{}
)
