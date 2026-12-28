package provider

import (
	"context"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// The rules mirror apps/clouds managed-registry-rules.ts.
var (
	registryKeyName   = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N} ._@-]{0,59}$`)
	registryKeySecret = regexp.MustCompile(`^[0-9a-fA-F]{8}_([0-9a-fA-F]{32})$`)
)

const registryKeySecretMinDigits = 8

type registryAccessKeyResource struct{ resourceBase }

type registryAccessKeyResourceModel struct {
	ID              types.String `tfsdk:"id"`
	AccountID       types.String `tfsdk:"account_id"`
	Name            types.String `tfsdk:"name"`
	Access          types.String `tfsdk:"access"`
	ExpiresInDays   types.Int64  `tfsdk:"expires_in_days"`
	SecretWO        types.String `tfsdk:"secret_wo"`
	SecretWOVersion types.Int64  `tfsdk:"secret_wo_version"`
	CreatedAt       types.String `tfsdk:"created_at"`
	ExpiresAt       types.String `tfsdk:"expires_at"`
}

func NewRegistryAccessKeyResource() resource.Resource { return &registryAccessKeyResource{} }

func (r *registryAccessKeyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_registry_access_key"
}

func (r *registryAccessKeyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A key with which package tools sign in to the account's `vappcloud_registry`. It works on every repository. " +
			"You choose the secret, so it never enters the Terraform state.\n\n" +
			"A key cannot change: every change replaces it, and the old secret stops working. To let both work for a moment, set " +
			"`create_before_destroy` and change the secret too.\n\n" +
			"Keys live in the running registry, so the registry has to be online for a plan or an apply.",
		Attributes: map[string]schema.Attribute{
			"id": immutableComputedString("Key ID."),
			"account_id": immutableString("Owning account ID (for example `acc_...`). Reference `vappcloud_registry.<name>.account_id` so " +
				"that the registry is created first. Changing it replaces the key."),
			"name": schema.StringAttribute{
				Required: true, MarkdownDescription: "Name that tells people what uses the key, 1-60 characters. Changing it replaces the key.",
				Validators: []validator.String{stringvalidator.RegexMatches(registryKeyName,
					"must be 1-60 letters, digits, spaces and . _ @ -, and start with a letter or digit")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"access": schema.StringAttribute{
				Required: true, MarkdownDescription: "`read` to install packages, `publish` to also publish them. Changing it replaces the key.",
				Validators:    []validator.String{stringvalidator.OneOf("read", "publish")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"expires_in_days": schema.Int64Attribute{
				Required: true, MarkdownDescription: "Days from its creation until the key stops working, 1-365. Changing it replaces the key.",
				Validators:    []validator.Int64{int64validator.Between(1, 365)},
				PlanModifiers: []planmodifier.Int64{int64planmodifier.RequiresReplace()},
			},
			"secret_wo": schema.StringAttribute{
				Required: true, WriteOnly: true, Sensitive: true,
				MarkdownDescription: "Secret of the key: a random value of 8 hex digits, `_` and 32 hex digits. Write-only: never stored in " +
					"the state or in a plan. To change it, also change `secret_wo_version`.",
				Validators: []validator.String{registryKeySecretValidator{}},
			},
			"secret_wo_version": schema.Int64Attribute{
				Required: true, MarkdownDescription: "Change this number to replace the key with one that has the new `secret_wo`.",
				Validators: []validator.Int64{int64validator.AtLeast(1)},
				PlanModifiers: []planmodifier.Int64{int64planmodifier.RequiresReplaceIf(
					// An imported key has no number yet; taking the first one over changes nothing.
					func(_ context.Context, req planmodifier.Int64Request, resp *int64planmodifier.RequiresReplaceIfFuncResponse) {
						resp.RequiresReplace = !req.StateValue.IsNull()
					}, "Changing the number replaces the key.", "Changing the number replaces the key.")},
			},
			"created_at": immutableComputedString("When the key was created."),
			"expires_at": immutableComputedString("When the key stops working."),
		},
	}
}

// registryKeySecretValidator never repeats the value, which the ready-made
// validators do.
type registryKeySecretValidator struct{}

func (registryKeySecretValidator) Description(context.Context) string {
	return "a random value of 8 hex digits, an underscore and 32 hex digits"
}

func (v registryKeySecretValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v registryKeySecretValidator) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if parts := registryKeySecret.FindStringSubmatch(req.ConfigValue.ValueString()); parts != nil {
		digits := map[rune]bool{}
		for _, digit := range strings.ToLower(parts[1]) {
			digits[digit] = true
		}
		// The registry refuses fewer different digits as made by hand.
		if len(digits) >= registryKeySecretMinDigits {
			return
		}
	}
	resp.Diagnostics.AddAttributeError(req.Path, "Invalid secret", "Use "+v.Description(ctx)+", for example from: "+
		`echo "$(openssl rand -hex 4)_$(openssl rand -hex 16)"`)
}

func (r *registryAccessKeyResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

func (r *registryAccessKeyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan, config registryAccessKeyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_registry_access_key.create")
	if resp.Diagnostics.HasError() {
		return
	}
	var created client.RegistryKeyCreated
	if err := r.client.Do(ctx, http.MethodPost, registryKeysPath, map[string]any{
		"account_id": plan.AccountID.ValueString(), "name": plan.Name.ValueString(), "access": plan.Access.ValueString(),
		"days": plan.ExpiresInDays.ValueInt64(), "secret": config.SecretWO.ValueString(),
	}, &created, key); err != nil {
		if refusedByState(err) {
			resp.Diagnostics.AddError("Unable to create access key", err.Error()+"\n\nIf a key with this secret exists already, for example "+
				"from an apply that was interrupted, delete that key in the Console, import it, or choose a new secret.")
			return
		}
		addMutationDiagnostic(&resp.Diagnostics, "create access key", err)
		return
	}
	registryAccessKeyToState(created.Key, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, plan.ID.ValueString(), plan.AccountID.ValueString(), &resp.Diagnostics)
	// An older platform ignores the secret and makes its own. The key stays in state as tainted, so it is not forgotten.
	if created.Secret != "" {
		resp.Diagnostics.AddError("The platform did not take the secret",
			"This version of the platform chooses the secret of a key itself, so the key cannot be used. `terraform destroy` deletes it.")
	}
}

func (r *registryAccessKeyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state registryAccessKeyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// Also for a key that is gone, see registryResource.Read.
	setResourceIdentity(ctx, resp.Identity, state.ID.ValueString(), state.AccountID.ValueString(), &resp.Diagnostics)
	var keys client.RegistryKeyList
	err := r.client.Do(ctx, http.MethodGet, registryAccountPath(registryKeysPath, state.AccountID.ValueString()), nil, &keys, "")
	// The API answers 404 when the account has no registry any more.
	if err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Unable to read access key", err.Error())
		return
	}
	for _, item := range keys.Items {
		if item.ID != state.ID.ValueString() {
			continue
		}
		registryAccessKeyToState(item, &state)
		if item.Expired {
			resp.Diagnostics.AddWarning("Access key expired", "The key \""+item.Name+"\" stopped working on "+state.ExpiresAt.ValueString()+
				". To replace it, set a new secret_wo and change secret_wo_version.")
		}
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		return
	}
	resp.State.RemoveResource(ctx)
}

// Update only takes over the secret_wo_version of an imported key; every other change replaces the key.
func (r *registryAccessKeyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan registryAccessKeyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, plan.ID.ValueString(), plan.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *registryAccessKeyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state registryAccessKeyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_registry_access_key.delete")
	if resp.Diagnostics.HasError() {
		return
	}
	endpoint := registryAccountPath(registryKeysPath+"/"+client.Escape(state.ID.ValueString()), state.AccountID.ValueString())
	if err := r.client.Do(ctx, http.MethodDelete, endpoint, nil, nil, key); err != nil && !client.IsNotFound(err) {
		addMutationDiagnostic(&resp.Diagnostics, "delete access key", err)
	}
}

func (r *registryAccessKeyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	accountID, id, ok := compositeImportID(req.ID, "access key", &resp.Diagnostics)
	if !ok {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
}

func registryAccessKeyToState(item client.RegistryKey, state *registryAccessKeyResourceModel) {
	state.ID = types.StringValue(item.ID)
	state.Name = types.StringValue(item.Name)
	state.Access = types.StringValue(item.Access)
	// The API keeps the two moments, not the number. The create answer has its own clock, so the state keeps its first values.
	if state.ExpiresInDays.IsNull() {
		state.ExpiresInDays = types.Int64Value(int64(math.Round(item.ExpiresAt.Sub(item.CreatedAt).Hours() / 24)))
	}
	if state.CreatedAt.IsNull() || state.CreatedAt.IsUnknown() {
		state.CreatedAt = types.StringValue(item.CreatedAt.UTC().Format(time.RFC3339))
	}
	state.ExpiresAt = types.StringValue(item.ExpiresAt.UTC().Format(time.RFC3339))
}

var (
	_ resource.Resource                = &registryAccessKeyResource{}
	_ resource.ResourceWithConfigure   = &registryAccessKeyResource{}
	_ resource.ResourceWithIdentity    = &registryAccessKeyResource{}
	_ resource.ResourceWithImportState = &registryAccessKeyResource{}
)
