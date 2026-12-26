package provider

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strconv"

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

type securityGroupAttachmentResource struct{ resourceBase }

type securityGroupAttachmentModel struct {
	ID              types.String `tfsdk:"id"`
	AccountID       types.String `tfsdk:"account_id"`
	SecurityGroupID types.String `tfsdk:"security_group_id"`
	TargetType      types.String `tfsdk:"target_type"`
	TargetID        types.String `tfsdk:"target_id"`
	VMMID           types.String `tfsdk:"vmm_id"`
}

func NewSecurityGroupAttachmentResource() resource.Resource {
	return &securityGroupAttachmentResource{}
}

func (r *securityGroupAttachmentResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_security_group_attachment"
}

func (r *securityGroupAttachmentResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		MarkdownDescription: "Attaches a security group to a VMM or to an application instance running on a VMM. " +
			"Every target keeps the account's default group; detaching never removes a target's last group.",
		Attributes: map[string]schema.Attribute{
			"id":                computedID(),
			"account_id":        immutableString("Owning account ID (for example `acc_...`)."),
			"security_group_id": immutableString("Security group ID."),
			"target_type": schema.StringAttribute{
				Required: true, PlanModifiers: replace,
				MarkdownDescription: "`vmm` or `application_instance`.",
				Validators:          []validator.String{stringvalidator.OneOf("vmm", "application_instance")},
			},
			"target_id": schema.StringAttribute{
				Required: true, PlanModifiers: replace,
				MarkdownDescription: "VMM ID, or the numeric application instance ID.",
				Validators:          []validator.String{stringvalidator.LengthBetween(1, 64)},
			},
			"vmm_id": schema.StringAttribute{
				Optional: true, Computed: true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplaceIfConfigured(), stringplanmodifier.UseStateForUnknown()},
				MarkdownDescription: "VMM that hosts the target. Defaults to `target_id` for `vmm` targets; required for " +
					"`application_instance` targets.",
				Validators: []validator.String{stringvalidator.LengthBetween(1, 64)},
			},
		},
	}
}

var applicationInstanceTarget = regexp.MustCompile(`^[1-9][0-9]*$`)

func (r *securityGroupAttachmentResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config securityGroupAttachmentModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() || config.TargetType.IsUnknown() || config.TargetType.ValueString() != "application_instance" {
		return
	}
	if config.VMMID.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("vmm_id"), "vmm_id required",
			"application_instance attachments need the hosting vmm_id.")
	}
	if !config.TargetID.IsUnknown() && !applicationInstanceTarget.MatchString(config.TargetID.ValueString()) {
		resp.Diagnostics.AddAttributeError(path.Root("target_id"), "Invalid application instance ID",
			"application_instance target_id must be a positive integer.")
	}
}

func (r *securityGroupAttachmentResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

func (r *securityGroupAttachmentResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan securityGroupAttachmentModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	account, err := accountNumber(ctx, r.client, plan.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	vmmID := plan.VMMID.ValueString()
	if plan.VMMID.IsNull() || plan.VMMID.IsUnknown() {
		vmmID = plan.TargetID.ValueString()
	}
	groupID := plan.SecurityGroupID.ValueString()
	payload := map[string]any{
		"account_id": account, "security_group_id": groupID,
		"target_type": attachmentTypes[plan.TargetType.ValueString()], "target_id": plan.TargetID.ValueString(),
		"vmm_id": vmmID,
	}
	key := createMutationKey(&resp.Diagnostics, "vappcloud_security_group_attachment.create")
	if resp.Diagnostics.HasError() {
		return
	}
	var attachment client.SecurityGroupAttachment
	if err := r.client.Do(ctx, http.MethodPost, "/networking/security-groups/"+client.Escape(groupID)+"/attachments", payload, &attachment, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "attach security group", err)
		return
	}
	attachmentToState(attachment, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, attachment.ID, plan.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *securityGroupAttachmentResource) find(ctx context.Context, account int64, groupID, id string) (client.SecurityGroupAttachment, bool, error) {
	var out client.SecurityGroupAttachmentList
	endpoint := networkingPath("/networking/security-groups/"+client.Escape(groupID)+"/attachments", account, nil)
	if err := r.client.Do(ctx, http.MethodGet, endpoint, nil, &out, ""); err != nil {
		return client.SecurityGroupAttachment{}, false, err
	}
	for _, item := range out.Attachments {
		if item.ID == id {
			return item, true, nil
		}
	}
	return client.SecurityGroupAttachment{}, false, nil
}

func (r *securityGroupAttachmentResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state securityGroupAttachmentModel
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
	attachment, found, err := r.find(ctx, account, state.SecurityGroupID.ValueString(), state.ID.ValueString())
	if client.IsNotFound(err) || (err == nil && !found) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to read security group attachment", err.Error())
		return
	}
	attachmentToState(attachment, &state)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	setResourceIdentity(ctx, resp.Identity, attachment.ID, state.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *securityGroupAttachmentResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	// Every attribute forces replacement; nothing updates in place.
	var plan securityGroupAttachmentModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *securityGroupAttachmentResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state securityGroupAttachmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	account, err := accountNumber(ctx, r.client, state.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	groupID, id := state.SecurityGroupID.ValueString(), state.ID.ValueString()
	attachment, found, err := r.find(ctx, account, groupID, id)
	if client.IsNotFound(err) || (err == nil && !found) {
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to read security group attachment before delete", err.Error())
		return
	}
	key := iamMutationKey(&resp.Diagnostics, "vappcloud_security_group_attachment.delete", id, nil)
	if resp.Diagnostics.HasError() {
		return
	}
	endpoint := networkingPath("/networking/security-groups/"+client.Escape(groupID)+"/attachments/"+client.Escape(id), account,
		url.Values{"expected_revision": {strconv.FormatInt(attachment.Revision.Int64(), 10)}})
	if err := r.client.Do(ctx, http.MethodDelete, endpoint, nil, nil, key); err != nil && !client.IsNotFound(err) {
		addMutationDiagnostic(&resp.Diagnostics, "detach security group", err)
	}
}

func (r *securityGroupAttachmentResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts, err := splitIAMImportID(req.ID, 3, "<account_id>/<security_group_id>/<attachment_id>")
	if err != nil {
		resp.Diagnostics.AddError("Invalid security group attachment import identifier", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), parts[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("security_group_id"), parts[1])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), parts[2])...)
	setResourceIdentity(ctx, resp.Identity, parts[2], parts[0], &resp.Diagnostics)
}

func attachmentToState(attachment client.SecurityGroupAttachment, state *securityGroupAttachmentModel) {
	state.ID = types.StringValue(attachment.ID)
	state.SecurityGroupID = types.StringValue(attachment.SecurityGroupID)
	state.TargetType = types.StringValue(fromWire(attachmentTypes, attachment.TargetType))
	state.TargetID = types.StringValue(attachment.TargetID)
	state.VMMID = types.StringValue(attachment.VMMID)
}

var (
	_ resource.Resource                   = &securityGroupAttachmentResource{}
	_ resource.ResourceWithConfigure      = &securityGroupAttachmentResource{}
	_ resource.ResourceWithIdentity       = &securityGroupAttachmentResource{}
	_ resource.ResourceWithImportState    = &securityGroupAttachmentResource{}
	_ resource.ResourceWithValidateConfig = &securityGroupAttachmentResource{}
)
