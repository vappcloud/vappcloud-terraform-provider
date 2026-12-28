package provider

import (
	"context"
	"net/http"
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

type volumeAttachmentResource struct{ resourceBase }

type volumeAttachmentResourceModel struct {
	ID        types.String      `tfsdk:"id"`
	AccountID types.String      `tfsdk:"account_id"`
	VolumeID  types.String      `tfsdk:"volume_id"`
	VMMID     types.String      `tfsdk:"vmm_id"`
	MountPath types.String      `tfsdk:"mount_path"`
	ReadOnly  types.Bool        `tfsdk:"read_only"`
	Timeouts  operationTimeouts `tfsdk:"timeouts"`
}

func NewVolumeAttachmentResource() resource.Resource { return &volumeAttachmentResource{} }

func (r *volumeAttachmentResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_volume_attachment"
}

func (r *volumeAttachmentResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Mounts a `vappcloud_volume` in a running VMM on the same device. A volume has one attachment " +
			"at a time. Every change detaches the volume and attaches it again; its data stays.",
		Attributes: map[string]schema.Attribute{
			"id":         immutableComputedString("ID of the attached volume."),
			"account_id": immutableString("Owning account ID."),
			"volume_id":  immutableString("ID of the volume."),
			"vmm_id":     immutableString("ID of the VMM, on the volume's device."),
			"mount_path": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Absolute folder path in the VMM, such as `/data`. System folders are refused.",
				Validators: []validator.String{stringvalidator.RegexMatches(regexp.MustCompile(`^(/[^/]+)+$`),
					"use an absolute path without a slash at the end")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"read_only": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(false),
				MarkdownDescription: "Mount without write access. Defaults to `false`.",
				PlanModifiers:       []planmodifier.Bool{boolplanmodifier.RequiresReplace()},
			},
			"timeouts": timeoutAttributes(ctx, operationTimeout),
		},
	}
}

func (r *volumeAttachmentResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

func (r *volumeAttachmentResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan volumeAttachmentResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	timeout := createTimeout(ctx, plan.Timeouts, operationTimeout, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_volume_attachment.create")
	if resp.Diagnostics.HasError() {
		return
	}
	account, err := accountNumber(ctx, r.client, plan.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	vmm, err := resolveVMM(ctx, r.client, plan.VMMID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve VMM", err.Error())
		return
	}
	id := plan.VolumeID.ValueString()
	payload := map[string]any{
		"account_id":      account,
		"idempotency_key": key,
		"attachment": map[string]any{"target_kind": "vmm_data", "vmm_id": vmm.VMMID,
			"mount_path": plan.MountPath.ValueString(), "read_only": plan.ReadOnly.ValueBool()},
	}
	var attached client.VolumeMutation
	if err := r.client.Do(ctx, http.MethodPost, "/v2/volumes/"+client.Escape(id)+"/attach", payload, &attached, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "attach volume to", err)
		return
	}
	plan.ID = types.StringValue(id)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, id, plan.AccountID.ValueString(), &resp.Diagnostics)
	if err := waitVolumeOperation(ctx, r.client, account, attached.Operation, timeout); err != nil {
		resp.Diagnostics.AddError("The volume was not attached", err.Error())
	}
}

func (r *volumeAttachmentResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state volumeAttachmentResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	setResourceIdentity(ctx, resp.Identity, id, state.AccountID.ValueString(), &resp.Diagnostics)
	account, err := accountNumber(ctx, r.client, state.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	volume, err := readVolume(ctx, r.client, account, id)
	if client.IsNotFound(err) && volumeGone(ctx, r.client, account, id, &resp.Diagnostics) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		if !resp.Diagnostics.HasError() {
			resp.Diagnostics.AddError("Unable to read the volume", err.Error())
		}
		return
	}
	attachment := volume.Attachment
	if attachment == nil || attachment.TargetKind != "vmm_data" {
		resp.State.RemoveResource(ctx)
		return
	}
	// Keep the configured VMM ID while it still names the same VMM.
	vmmID := attachment.VMMID
	if !state.VMMID.IsNull() {
		vmmID = state.VMMID.ValueString()
	}
	vmm, err := resolveVMM(ctx, r.client, vmmID)
	switch {
	case client.IsNotFound(err) && !state.VMMID.IsNull():
		// The VMM is gone or hidden; the volume still reports its attachment.
	case err != nil:
		resp.Diagnostics.AddError("Unable to resolve the volume's VMM", err.Error())
		return
	case vmm.VMMID != attachment.VMMID:
		resp.State.RemoveResource(ctx)
		return
	default:
		state.VMMID = types.StringValue(vmm.ID)
	}
	state.VolumeID = types.StringValue(id)
	state.MountPath = types.StringValue(attachment.MountPath)
	state.ReadOnly = types.BoolValue(attachment.ReadOnly)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update only stores changed timeouts; everything else replaces the attachment.
func (r *volumeAttachmentResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan volumeAttachmentResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, plan.ID.ValueString(), plan.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *volumeAttachmentResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state volumeAttachmentResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	timeout := deleteTimeout(ctx, state.Timeouts, operationTimeout, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_volume_attachment.delete")
	if resp.Diagnostics.HasError() {
		return
	}
	account, err := accountNumber(ctx, r.client, state.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	id := state.ID.ValueString()
	volume, err := readVolume(ctx, r.client, account, id)
	if client.IsNotFound(err) && volumeGone(ctx, r.client, account, id, &resp.Diagnostics) {
		return
	}
	if err != nil {
		if !resp.Diagnostics.HasError() {
			resp.Diagnostics.AddError("Unable to read the volume", err.Error())
		}
		return
	}
	// Never detach what another owner attached in the meantime.
	if volume.Attachment == nil || volume.Attachment.TargetKind != "vmm_data" || volume.Attachment.MountPath != state.MountPath.ValueString() {
		return
	}
	var detached client.VolumeMutation
	payload := map[string]any{"account_id": account, "idempotency_key": key}
	if err := r.client.Do(ctx, http.MethodPost, "/v2/volumes/"+client.Escape(id)+"/detach", payload, &detached, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "detach volume from", err)
		return
	}
	if err := waitVolumeOperation(ctx, r.client, account, detached.Operation, timeout); err != nil {
		resp.Diagnostics.AddError("The volume was not detached", err.Error())
	}
}

func (r *volumeAttachmentResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importVolume(ctx, "volume attachment", req, resp)
}

var (
	_ resource.Resource                = &volumeAttachmentResource{}
	_ resource.ResourceWithConfigure   = &volumeAttachmentResource{}
	_ resource.ResourceWithIdentity    = &volumeAttachmentResource{}
	_ resource.ResourceWithImportState = &volumeAttachmentResource{}
)
