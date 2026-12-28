package provider

import (
	"context"
	"net/http"
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

const (
	kmsKeysPath    = "/v1/kms/keys"
	kmsKeyDeleting = "deleting"
	kmsKeyLoss     = "apps can no longer open the data it locked, and after 30 days that is final"
)

// The rules mirror docker/managed-kms/kms.mjs of the API.
var kmsKeyName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

type kmsKeyResource struct{ resourceBase }

type kmsKeyResourceModel struct {
	ID                 types.String `tfsdk:"id"`
	AccountID          types.String `tfsdk:"account_id"`
	Name               types.String `tfsdk:"name"`
	Description        types.String `tfsdk:"description"`
	RenewDays          types.Int64  `tfsdk:"renew_days"`
	DeletionProtection types.Bool   `tfsdk:"deletion_protection"`
	State              types.String `tfsdk:"state"`
	Version            types.Int64  `tfsdk:"version"`
}

func NewKMSKeyResource() resource.Resource { return &kmsKeyResource{} }

func (r *kmsKeyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_kms_key"
}

func (r *kmsKeyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A key in the account's `vappcloud_kms`. Apps use it by its name to lock and open data.\n\n" +
			"Destroying it blocks the key at once and deletes it for good after 30 days. Until then the Console can take that back; " +
			"import the key afterwards. Its name is free again only when it is gone for good.\n\n" +
			"Keys live in the running KMS, so the KMS has to be online for a plan or an apply.",
		Attributes: map[string]schema.Attribute{
			"id": immutableComputedString("The key's name; it is unique in the account."),
			"account_id": immutableString("Owning account ID (for example `acc_...`). Reference `vappcloud_kms.<name>.account_id` so " +
				"that the KMS is created first. Changing it replaces the key."),
			"name": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Name that apps use: 1-63 lowercase letters, digits and dashes. Changing it replaces the key: " +
					"**the new key does not open data of the old one**.",
				Validators: []validator.String{stringvalidator.RegexMatches(kmsKeyName,
					"must be 1-63 lowercase letters, digits and dashes, and start and end with a letter or digit")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"description": schema.StringAttribute{
				Optional: true, Computed: true, Default: stringdefault.StaticString(""),
				MarkdownDescription: "What the key is for, up to 200 characters.",
				Validators:          []validator.String{stringvalidator.UTF8LengthAtMost(200)},
			},
			"renew_days": schema.Int64Attribute{
				Optional: true, Computed: true, Default: int64default.StaticInt64(365),
				MarkdownDescription: "Days after which the key gets a new version by itself, 30-3650 (default 365); `0` renews it only by hand. " +
					"New data is then locked with the new version, and older data still opens.",
				Validators: []validator.Int64{int64validator.Any(int64validator.OneOf(0), int64validator.Between(30, 3650))},
			},
			"deletion_protection": kmsDeletionProtection("key", kmsKeyLoss),
			"state":               immutableComputedString("`active`, or `blocked` when someone blocked it in the Console."),
			"version": schema.Int64Attribute{
				Computed: true, MarkdownDescription: "Version that locks new data.",
				PlanModifiers: []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
		},
	}
}

func (r *kmsKeyResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

func findKMSKey(ctx context.Context, c *client.Client, accountID, name string) (*client.KMSKey, error) {
	var out client.KMSKeyList
	if err := c.Do(ctx, http.MethodGet, registryAccountPath(kmsKeysPath, accountID), nil, &out, ""); err != nil {
		return nil, err
	}
	for i := range out.Items {
		if out.Items[i].Name == name {
			return &out.Items[i], nil
		}
	}
	return nil, nil
}

// gone reports that the key does not exist any more or waits for its deletion. An answer that does not come, for
// example from a KMS that is offline, is not proof.
func (r *kmsKeyResource) gone(ctx context.Context, state kmsKeyResourceModel) bool {
	current, err := findKMSKey(ctx, r.client, state.AccountID.ValueString(), state.ID.ValueString())
	return client.IsNotFound(err) || err == nil && (current == nil || current.State == kmsKeyDeleting)
}

// ModifyPlan refuses the loss of a protected key when planning.
func (r *kmsKeyResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() {
		return
	}
	var state kmsKeyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !req.Plan.Raw.IsNull() {
		var plan kmsKeyResourceModel
		resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
		if resp.Diagnostics.HasError() || plan.AccountID.Equal(state.AccountID) && plan.Name.Equal(state.Name) {
			return
		}
	}
	if r.client != nil && r.gone(ctx, state) {
		return
	}
	refuseProtectedKMS(state.DeletionProtection, "key", kmsKeyLoss, &resp.Diagnostics)
}

func (m kmsKeyResourceModel) payload() map[string]any {
	return map[string]any{
		"account_id": m.AccountID.ValueString(), "name": m.Name.ValueString(), "description": m.Description.ValueString(),
		"renew_days": m.RenewDays.ValueInt64(),
	}
}

func (r *kmsKeyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan kmsKeyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_kms_key.create")
	if resp.Diagnostics.HasError() {
		return
	}
	accountID, name := plan.AccountID.ValueString(), plan.Name.ValueString()
	var created client.KMSKey
	if err := r.client.Do(ctx, http.MethodPost, kmsKeysPath, plan.payload(), &created, key); err != nil {
		if refusedByState(err) {
			if existing, readErr := findKMSKey(ctx, r.client, accountID, name); readErr == nil && existing != nil {
				first := ""
				if existing.State == kmsKeyDeleting {
					first = "This key waits for its deletion on " + existing.DeleteAt + ". Choose another name, or activate it in the Console first. "
				}
				resp.Diagnostics.AddError("The key already exists", err.Error()+"\n\n"+first+"To manage it, import it: "+
					"terraform import vappcloud_kms_key.<name> "+accountID+"/"+name)
				return
			}
		}
		addMutationDiagnostic(&resp.Diagnostics, "create key", err)
		return
	}
	kmsKeyToState(created, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, name, accountID, &resp.Diagnostics)
}

func (r *kmsKeyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state kmsKeyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// Also for a key that is gone, see registryResource.Read.
	setResourceIdentity(ctx, resp.Identity, state.ID.ValueString(), state.AccountID.ValueString(), &resp.Diagnostics)
	// The API answers 404 when the account has no KMS any more.
	current, err := findKMSKey(ctx, r.client, state.AccountID.ValueString(), state.ID.ValueString())
	if client.IsNotFound(err) || err == nil && (current == nil || current.State == kmsKeyDeleting) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to read key", err.Error())
		return
	}
	kmsKeyToState(*current, &state)
	if state.DeletionProtection.IsNull() {
		state.DeletionProtection = types.BoolValue(true)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	setResourceIdentity(ctx, resp.Identity, state.Name.ValueString(), state.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *kmsKeyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state kmsKeyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !plan.RenewDays.Equal(state.RenewDays) || !plan.Description.Equal(state.Description) {
		key := createMutationKey(&resp.Diagnostics, "vappcloud_kms_key.update")
		if resp.Diagnostics.HasError() {
			return
		}
		var updated client.KMSKey
		endpoint := kmsKeysPath + "/" + client.Escape(plan.Name.ValueString())
		if err := r.client.Do(ctx, http.MethodPut, endpoint, plan.payload(), &updated, key); err != nil {
			addMutationDiagnostic(&resp.Diagnostics, "update key", err)
			return
		}
		// State and version stay as planned; the next read shows what else happened to the key.
		plan.Description, plan.RenewDays = types.StringValue(updated.Description), types.Int64Value(updated.RenewDays)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, plan.Name.ValueString(), plan.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *kmsKeyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state kmsKeyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || r.gone(ctx, state) || refuseProtectedKMS(state.DeletionProtection, "key", kmsKeyLoss, &resp.Diagnostics) {
		return
	}
	key := createMutationKey(&resp.Diagnostics, "vappcloud_kms_key.delete")
	if resp.Diagnostics.HasError() {
		return
	}
	endpoint := registryAccountPath(kmsKeysPath+"/"+client.Escape(state.Name.ValueString()), state.AccountID.ValueString())
	if err := r.client.Do(ctx, http.MethodDelete, endpoint, nil, nil, key); err != nil && !client.IsNotFound(err) {
		addMutationDiagnostic(&resp.Diagnostics, "delete key", err)
	}
}

func (r *kmsKeyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	accountID, name, ok := compositeImportID(req.ID, "key", &resp.Diagnostics)
	if !ok {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), name)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
}

func kmsKeyToState(item client.KMSKey, state *kmsKeyResourceModel) {
	state.ID = types.StringValue(item.Name)
	state.Name = types.StringValue(item.Name)
	state.Description = types.StringValue(item.Description)
	state.RenewDays = types.Int64Value(item.RenewDays)
	state.State = types.StringValue(item.State)
	state.Version = types.Int64Value(item.Version)
}

var (
	_ resource.Resource                = &kmsKeyResource{}
	_ resource.ResourceWithConfigure   = &kmsKeyResource{}
	_ resource.ResourceWithIdentity    = &kmsKeyResource{}
	_ resource.ResourceWithImportState = &kmsKeyResource{}
	_ resource.ResourceWithModifyPlan  = &kmsKeyResource{}
)
