package provider

import (
	"context"
	"net/http"
	"regexp"
	"time"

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

const bucketKeysPath = "/v1/object-storage/keys"

// The platform trims the name, so spaces around it would never read back.
var bucketKeyName = regexp.MustCompile(`^[^\s\x00-\x1f\x7f]([^\x00-\x1f\x7f]{0,78}[^\s\x00-\x1f\x7f])?$`)

type bucketAccessKeyResource struct{ resourceBase }

type bucketAccessKeyResourceModel struct {
	ID        types.String `tfsdk:"id"`
	AccountID types.String `tfsdk:"account_id"`
	Bucket    types.String `tfsdk:"bucket"`
	Name      types.String `tfsdk:"name"`
	Mode      types.String `tfsdk:"mode"`
	ExpiresAt types.String `tfsdk:"expires_at"`
	AccessKey types.String `tfsdk:"access_key"`
	SecretKey types.String `tfsdk:"secret_key"`
}

func NewBucketAccessKeyResource() resource.Resource { return &bucketAccessKeyResource{} }

func (r *bucketAccessKeyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_bucket_access_key"
}

func (r *bucketAccessKeyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	secret := immutableComputedString("Secret key. The platform shows it only once, so Terraform keeps it in its state: store the " +
		"state where only the right people can read it. Empty for an imported key.")
	secret.Sensitive = true
	resp.Schema = schema.Schema{
		MarkdownDescription: "An S3 access key for one `vappcloud_bucket`, for an application or a tool that reads or writes its objects.\n\n" +
			"A key cannot change: every change replaces it, and the old key stops working. To give a key a new secret, replace it with " +
			"`terraform apply -replace=ADDRESS`. To let the old and the new key work for a moment, set `create_before_destroy`.",
		Attributes: map[string]schema.Attribute{
			"id":         immutableComputedString("Access key ID, the same as `access_key`."),
			"account_id": immutableString("Owning account ID. Changing it replaces the key."),
			"bucket": immutableString("Bucket the key works on. Reference `vappcloud_bucket.<name>.name`, so that the bucket is created " +
				"first and deleted last. Changing it replaces the key."),
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Name that tells people what uses the key, 1-80 characters. Changing it replaces the key.",
				Validators: []validator.String{stringvalidator.RegexMatches(bucketKeyName,
					"must be 1-80 characters without control characters, and without spaces at the start or the end")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"mode": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "`read_only` to list and read objects, `read_write` to also write and delete them. Changing it " +
					"replaces the key.",
				Validators:    []validator.String{stringvalidator.OneOf("read_only", "read_write")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"expires_at": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "When the key stops working, in UTC, for example `2027-06-30T00:00:00Z`. Unset means never. Changing " +
					"it replaces the key.",
				Validators:    []validator.String{utcSecondValidator{}},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"access_key": immutableComputedString("Access key ID, the user name of S3 tools."),
			"secret_key": secret,
		},
	}
}

// utcSecondValidator accepts the one spelling that the platform gives back.
type utcSecondValidator struct{}

func (utcSecondValidator) Description(context.Context) string {
	return "a time in UTC with whole seconds, such as 2027-06-30T00:00:00Z"
}

func (v utcSecondValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v utcSecondValidator) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	value := req.ConfigValue.ValueString()
	if moment, err := time.Parse(time.RFC3339, value); err != nil || moment.UTC().Format(time.RFC3339) != value {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid time", "Use "+v.Description(ctx)+".")
	}
}

func (r *bucketAccessKeyResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

func (r *bucketAccessKeyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan bucketAccessKeyResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_bucket_access_key.create")
	if resp.Diagnostics.HasError() {
		return
	}
	bucket := plan.Bucket.ValueString()
	var created client.BucketKey
	if err := r.client.Do(ctx, http.MethodPost, bucketPath(bucket, "/keys"), map[string]any{
		"account_id": plan.AccountID.ValueString(), "bucket": bucket, "mode": plan.Mode.ValueString(),
		"name": plan.Name.ValueString(), "expires_at": plan.ExpiresAt.ValueString(),
	}, &created, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "create access key", err)
		return
	}
	plan.ID, plan.AccessKey = types.StringValue(created.AccessKey), types.StringValue(created.AccessKey)
	plan.SecretKey = types.StringValue(created.SecretKey)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, created.AccessKey, plan.AccountID.ValueString(), &resp.Diagnostics)
}

// storageRemoved tells an account whose storage service was removed, with its
// keys, from a refused request: the API refuses both.
func (r *bucketAccessKeyResource) storageRemoved(ctx context.Context, accountID string) bool {
	var storage client.ObjectStorage
	err := r.client.Do(ctx, http.MethodGet, "/v1/object-storage?"+bucketQuery(accountID).Encode(), nil, &storage, "")
	return err == nil && storage.State == "disabled"
}

func (r *bucketAccessKeyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state bucketAccessKeyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	account, id := state.AccountID.ValueString(), state.ID.ValueString()
	setResourceIdentity(ctx, resp.Identity, id, account, &resp.Diagnostics)
	var keys client.BucketKeyList
	if err := r.client.Do(ctx, http.MethodGet, bucketKeysPath+"?"+bucketQuery(account).Encode(), nil, &keys, ""); err != nil {
		if r.storageRemoved(ctx, account) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Unable to read the access key", err.Error())
		return
	}
	for _, item := range keys.Keys {
		if item.AccessKey != id {
			continue
		}
		state.AccessKey = types.StringValue(id)
		state.Bucket, state.Name, state.Mode = types.StringValue(item.Bucket), types.StringValue(item.Name), types.StringValue(item.Mode)
		state.ExpiresAt = types.StringNull()
		if item.ExpiresAt != "" {
			moment, err := time.Parse(time.RFC3339, item.ExpiresAt)
			if err != nil {
				resp.Diagnostics.AddError("Unable to read the access key", "The API answered with an invalid expiration: "+err.Error())
				return
			}
			state.ExpiresAt = types.StringValue(moment.UTC().Format(time.RFC3339))
		}
		if item.Status == "disabled" {
			resp.Diagnostics.AddWarning("Access key disabled", "The key \""+item.Name+"\" does not work now: it was disabled outside Terraform.")
		}
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		return
	}
	resp.State.RemoveResource(ctx)
}

// Update is never called: every change replaces the key.
func (r *bucketAccessKeyResource) Update(_ context.Context, _ resource.UpdateRequest, resp *resource.UpdateResponse) {
	resp.Diagnostics.AddError("An access key cannot change", "Every change replaces the key. This is a bug in the provider.")
}

func (r *bucketAccessKeyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state bucketAccessKeyResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_bucket_access_key.delete")
	if resp.Diagnostics.HasError() {
		return
	}
	account := state.AccountID.ValueString()
	endpoint := bucketKeysPath + "/" + client.Escape(state.ID.ValueString()) + "?" + bucketQuery(account).Encode()
	// The API answers with success for a key that is gone already.
	if err := r.client.Do(ctx, http.MethodDelete, endpoint, nil, nil, key); err != nil && !r.storageRemoved(ctx, account) {
		addMutationDiagnostic(&resp.Diagnostics, "delete access key", err)
	}
}

func (r *bucketAccessKeyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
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

var (
	_ resource.Resource                = &bucketAccessKeyResource{}
	_ resource.ResourceWithConfigure   = &bucketAccessKeyResource{}
	_ resource.ResourceWithIdentity    = &bucketAccessKeyResource{}
	_ resource.ResourceWithImportState = &bucketAccessKeyResource{}
)
