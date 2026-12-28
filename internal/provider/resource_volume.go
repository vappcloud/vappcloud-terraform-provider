package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

type volumeResource struct{ resourceBase }

type volumeResourceModel struct {
	ID             types.String      `tfsdk:"id"`
	AccountID      types.String      `tfsdk:"account_id"`
	DeviceID       types.String      `tfsdk:"device_id"`
	Name           types.String      `tfsdk:"name"`
	SizeGB         types.Int64       `tfsdk:"size_gb"`
	ReclaimPolicy  types.String      `tfsdk:"reclaim_policy"`
	FilesystemType types.String      `tfsdk:"filesystem_type"`
	Health         types.String      `tfsdk:"health"`
	CreatedAt      types.String      `tfsdk:"created_at"`
	Timeouts       operationTimeouts `tfsdk:"timeouts"`
}

func NewVolumeResource() resource.Resource { return &volumeResource{} }

func (r *volumeResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_volume"
}

func (r *volumeResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A filesystem volume on a device's own disk. It lives on that one device and can be attached " +
			"to a VMM there with `vappcloud_volume_attachment`. The device must be online to create, attach or delete it.\n\n" +
			"~> **Replacing or destroying a volume deletes its data.** Add `lifecycle { prevent_destroy = true }` to a " +
			"volume you want to keep.",
		Attributes: map[string]schema.Attribute{
			"id":         computedID(),
			"account_id": immutableString("Owning account ID. Changing it replaces the volume."),
			"device_id":  immutableString("ID of the device that stores the volume. Changing it replaces the volume."),
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Volume name. Changing it replaces the volume.",
				Validators:          []validator.String{stringvalidator.LengthBetween(1, 128)},
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"size_gb": schema.Int64Attribute{
				Required: true,
				MarkdownDescription: "Size in GiB. It can only grow, and the platform grows a volume only while an " +
					"application uses it; otherwise the change is refused and the volume stays as it is.",
				Validators: []validator.Int64{int64validator.Between(1, 1<<20)},
			},
			"reclaim_policy": schema.StringAttribute{
				Optional: true, Computed: true, Default: stringdefault.StaticString("retain"),
				MarkdownDescription: "What happens to the volume when an application that uses it is removed: `retain` " +
					"(default) or `delete`. Terraform's own destroy always deletes it. Changing it replaces the volume.",
				Validators:    []validator.String{stringvalidator.OneOf("retain", "delete")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"filesystem_type": immutableComputedString("Filesystem on the volume."),
			"health":          computedString("Volume health, such as `healthy` or `device_offline`."),
			"created_at":      immutableComputedString("Creation timestamp in RFC3339 format."),
			"timeouts":        timeoutAttributes(ctx, operationTimeout),
		},
	}
}

func (r *volumeResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

// ModifyPlan refuses to shrink: a replacement would silently delete the data.
func (r *volumeResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || req.State.Raw.IsNull() {
		return
	}
	var plan, state volumeResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	replaced := !plan.AccountID.Equal(state.AccountID) || !plan.DeviceID.Equal(state.DeviceID) ||
		!plan.Name.Equal(state.Name) || !plan.ReclaimPolicy.Equal(state.ReclaimPolicy)
	if !resp.Diagnostics.HasError() && !replaced && !plan.SizeGB.IsUnknown() && plan.SizeGB.ValueInt64() < state.SizeGB.ValueInt64() {
		resp.Diagnostics.AddAttributeError(path.Root("size_gb"), "A volume cannot shrink",
			fmt.Sprintf("The volume has %d GiB. Create a smaller volume and copy the data instead.", state.SizeGB.ValueInt64()))
	}
}

func (r *volumeResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan volumeResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	timeout := createTimeout(ctx, plan.Timeouts, operationTimeout, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_volume.create")
	if resp.Diagnostics.HasError() {
		return
	}
	account, err := accountNumber(ctx, r.client, plan.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	device, err := deviceNumber(ctx, r.client, account, plan.DeviceID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve device", err.Error())
		return
	}
	payload := map[string]any{
		"account_id":      account,
		"device_id":       device,
		"name":            plan.Name.ValueString(),
		"size_bytes":      client.Version(plan.SizeGB.ValueInt64() * gibibyte),
		"content_mode":    "filesystem",
		"presentation":    "filesystem",
		"reclaim_policy":  plan.ReclaimPolicy.ValueString(),
		"storage_class":   "local-block",
		"idempotency_key": key,
	}
	var created client.VolumeMutation
	if err := r.client.Do(ctx, http.MethodPost, "/v2/volumes", payload, &created, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "create volume", err)
		return
	}
	id := created.Volume.ID
	if id == "" {
		resp.Diagnostics.AddError("Unable to create VAppCloud resource", "The API accepted the volume but returned no ID.")
		return
	}
	// Saved now, so a failed or interrupted create stays in state as tainted.
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), plan.AccountID)...)
	setResourceIdentity(ctx, resp.Identity, id, plan.AccountID.ValueString(), &resp.Diagnostics)
	if err := waitVolumeOperation(ctx, r.client, account, created.Operation, timeout); err != nil {
		resp.Diagnostics.AddError("The volume was not created", err.Error())
		return
	}
	current, err := readVolume(ctx, r.client, account, id)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read the created volume", err.Error())
		return
	}
	volumeToState(current, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *volumeResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state volumeResourceModel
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
	current, err := readVolume(ctx, r.client, account, id)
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
	// The device never changes; it is looked up only after an import.
	if state.DeviceID.IsNull() {
		device, err := devicePublicID(ctx, r.client, account, current.DeviceID)
		if err != nil {
			resp.Diagnostics.AddError("Unable to resolve the volume's device", err.Error())
			return
		}
		state.DeviceID = types.StringValue(device)
	}
	volumeToState(current, &state)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// volumeGone tells a missing volume from a refused one: reads answer 404 for
// both. Only a volume list the caller may see proves it.
func volumeGone(ctx context.Context, c *client.Client, account int64, id string, diagnostics *diag.Diagnostics) bool {
	var list struct {
		Volumes []client.Volume `json:"volumes"`
	}
	if err := c.Do(ctx, http.MethodGet, "/v2/volumes?"+url.Values{"account_id": {fmt.Sprint(account)}}.Encode(), nil, &list, ""); err != nil {
		diagnostics.AddError("Unable to read the volume", "The API answered not found, which also means these credentials may not read volumes: "+err.Error())
		return false
	}
	for _, volume := range list.Volumes {
		if volume.ID == id {
			return false
		}
	}
	return true
}

func (r *volumeResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state volumeResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	timeout := updateTimeout(ctx, plan.Timeouts, operationTimeout, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_volume.expand")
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
	if plan.SizeGB.ValueInt64() > state.SizeGB.ValueInt64() {
		payload := map[string]any{"account_id": account, "new_size_bytes": client.Version(plan.SizeGB.ValueInt64() * gibibyte), "idempotency_key": key}
		var grown client.VolumeMutation
		if err := r.client.Do(ctx, http.MethodPost, "/v2/volumes/"+client.Escape(id)+"/expand", payload, &grown, key); err != nil {
			addMutationDiagnostic(&resp.Diagnostics, "grow volume", err)
			return
		}
		if err := waitVolumeOperation(ctx, r.client, account, grown.Operation, timeout); err != nil {
			resp.Diagnostics.AddError("The volume did not grow", err.Error())
			return
		}
	}
	current, err := readVolume(ctx, r.client, account, id)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read the volume", err.Error())
		return
	}
	volumeToState(current, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *volumeResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state volumeResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	timeout := deleteTimeout(ctx, state.Timeouts, operationTimeout, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_volume.delete")
	if resp.Diagnostics.HasError() {
		return
	}
	account, err := accountNumber(ctx, r.client, state.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	id := state.ID.ValueString()
	var operation client.VolumeOperation
	err = r.client.Do(ctx, http.MethodDelete, volumePath(id, "", account, url.Values{"idempotency_key": {key}}), nil, &operation, key)
	if client.IsNotFound(err) && volumeGone(ctx, r.client, account, id, &resp.Diagnostics) {
		return
	}
	if err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "delete volume", err)
		return
	}
	if err := waitVolumeOperation(ctx, r.client, account, operation, timeout); err != nil {
		resp.Diagnostics.AddError("The volume was not deleted", err.Error())
	}
}

func (r *volumeResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importVolume(ctx, "volume", req, resp)
}

func importVolume(ctx context.Context, kind string, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	accountID, id, ok := compositeImportID(req.ID, kind, &resp.Diagnostics)
	if !ok {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
	setResourceIdentity(ctx, resp.Identity, id, accountID, &resp.Diagnostics)
}

func volumeToState(item client.Volume, state *volumeResourceModel) {
	state.ID = types.StringValue(item.ID)
	state.Name = types.StringValue(item.Name)
	state.SizeGB = types.Int64Value(item.SizeBytes.Int64() / gibibyte)
	state.ReclaimPolicy = types.StringValue(item.ReclaimPolicy)
	state.FilesystemType = types.StringValue(item.FilesystemType)
	state.Health = types.StringValue(item.Health)
	state.CreatedAt = types.StringValue(item.CreatedAt)
}

var (
	_ resource.Resource                = &volumeResource{}
	_ resource.ResourceWithConfigure   = &volumeResource{}
	_ resource.ResourceWithIdentity    = &volumeResource{}
	_ resource.ResourceWithImportState = &volumeResource{}
	_ resource.ResourceWithModifyPlan  = &volumeResource{}
)
