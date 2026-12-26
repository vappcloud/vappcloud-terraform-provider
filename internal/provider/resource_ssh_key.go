package provider

import (
	"context"
	"net/http"
	"strings"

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

type sshKeyResource struct{ resourceBase }

type sshKeyResourceModel struct {
	ID          types.String `tfsdk:"id"`
	Name        types.String `tfsdk:"name"`
	PublicKey   types.String `tfsdk:"public_key"`
	KeyType     types.String `tfsdk:"key_type"`
	Fingerprint types.String `tfsdk:"fingerprint"`
	CreatedAt   types.String `tfsdk:"created_at"`
}

func NewSSHKeyResource() resource.Resource { return &sshKeyResource{} }

func (r *sshKeyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_ssh_key"
}

func (r *sshKeyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "An SSH public key of the person who runs Terraform, for signing in to VMMs. The key belongs " +
			"to that person, not to an account, so it needs a personal sign-in such as `vappctl login`; a CI role cannot " +
			"manage it.\n\n~> **A removed key cannot be added again.** The platform keeps removed keys and refuses the " +
			"same public key later, also after `terraform destroy`. Use a new key pair instead.",
		Attributes: map[string]schema.Attribute{
			"id": computedID(),
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Key name, 1-80 characters. It cannot be changed: the platform has no rename.",
				Validators:          []validator.String{stringvalidator.LengthBetween(1, 80)},
			},
			"public_key": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Public key in OpenSSH format, such as `ssh-ed25519 AAAA...`. Changing it replaces the key.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplaceIf(func(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
						resp.RequiresReplace = !samePublicKey(req.StateValue.ValueString(), req.PlanValue.ValueString())
					}, "Changing the key replaces it; a different comment does not.", "Changing the key replaces it; a different comment does not."),
				},
			},
			"key_type":    immutableComputedString("Key type, such as `ssh-ed25519`."),
			"fingerprint": immutableComputedString("Key fingerprint."),
			"created_at":  immutableComputedString("Creation timestamp in RFC3339 format."),
		},
	}
}

// samePublicKey compares type and key data; the trailing comment is not kept
// by the API.
func samePublicKey(a, b string) bool {
	left, right := strings.Fields(a), strings.Fields(b)
	return len(left) >= 2 && len(right) >= 2 && left[0] == right[0] && left[1] == right[1]
}

func (r *sshKeyResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(false)
}

// ModifyPlan refuses a rename. Replacing the key would remove it first, and
// the platform never accepts a removed key again.
func (r *sshKeyResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || req.State.Raw.IsNull() {
		return
	}
	var plan, state sshKeyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if !resp.Diagnostics.HasError() && !plan.Name.IsUnknown() && !plan.Name.Equal(state.Name) &&
		(plan.PublicKey.IsUnknown() || samePublicKey(plan.PublicKey.ValueString(), state.PublicKey.ValueString())) {
		resp.Diagnostics.AddAttributeError(path.Root("name"), "An SSH key cannot be renamed",
			"Keep the name "+state.Name.String()+", or use a new key pair with the new name. The platform refuses a key that was removed before.")
	}
}

func (r *sshKeyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan sshKeyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_ssh_key.create")
	if resp.Diagnostics.HasError() {
		return
	}
	payload := map[string]any{"name": plan.Name.ValueString(), "public_key": plan.PublicKey.ValueString()}
	var created client.SSHKey
	if err := r.client.Do(ctx, http.MethodPost, "/v1/iam/ssh-keys", payload, &created, key); err != nil {
		resp.Diagnostics.AddError("Unable to add the SSH key", err.Error()+
			"\n\nIf the key is \"already registered\", you have it already, or you removed it before. The platform never accepts a removed key again; use a new key pair.")
		return
	}
	sshKeyToState(created, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, created.ID, "", &resp.Diagnostics)
}

func (r *sshKeyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state sshKeyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	setResourceIdentity(ctx, resp.Identity, id, "", &resp.Diagnostics)
	var keys client.SSHKeyList
	if err := r.client.Do(ctx, http.MethodGet, "/v1/iam/ssh-keys", nil, &keys, ""); err != nil {
		resp.Diagnostics.AddError("Unable to read SSH keys", err.Error())
		return
	}
	for _, item := range keys.Items {
		if item.ID == id && item.RevokedAt == "" {
			sshKeyToState(item, &state)
			resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
			return
		}
	}
	resp.State.RemoveResource(ctx)
}

// Update only ever stores a new comment of the same public key.
func (r *sshKeyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan sshKeyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, plan.ID.ValueString(), "", &resp.Diagnostics)
}

func (r *sshKeyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state sshKeyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_ssh_key.delete")
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.client.Do(ctx, http.MethodDelete, "/v1/iam/ssh-keys/"+client.Escape(state.ID.ValueString()), nil, nil, key); err != nil && !client.IsNotFound(err) {
		addMutationDiagnostic(&resp.Diagnostics, "delete SSH key", err)
	}
}

func (r *sshKeyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughWithIdentity(ctx, path.Root("id"), path.Root("id"), req, resp)
}

func sshKeyToState(item client.SSHKey, state *sshKeyResourceModel) {
	state.ID = types.StringValue(item.ID)
	state.Name = types.StringValue(item.Name)
	state.KeyType = types.StringValue(item.KeyType)
	state.Fingerprint = types.StringValue(item.Fingerprint)
	state.CreatedAt = types.StringValue(item.CreatedAt)
	if !samePublicKey(state.PublicKey.ValueString(), item.PublicKey) {
		state.PublicKey = types.StringValue(item.PublicKey)
	}
}

var (
	_ resource.Resource                = &sshKeyResource{}
	_ resource.ResourceWithConfigure   = &sshKeyResource{}
	_ resource.ResourceWithIdentity    = &sshKeyResource{}
	_ resource.ResourceWithImportState = &sshKeyResource{}
	_ resource.ResourceWithModifyPlan  = &sshKeyResource{}
)
