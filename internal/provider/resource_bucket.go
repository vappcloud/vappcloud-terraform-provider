package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// bucketPollInterval is a variable so tests do not wait for real time.
var bucketPollInterval = 5 * time.Second

type bucketResource struct{ resourceBase }

type bucketResourceModel struct {
	ID                types.String      `tfsdk:"id"`
	AccountID         types.String      `tfsdk:"account_id"`
	Name              types.String      `tfsdk:"name"`
	Region            types.String      `tfsdk:"region"`
	Versioning        types.Bool        `tfsdk:"versioning"`
	DefaultEncryption types.String      `tfsdk:"default_encryption"`
	BlockPublicAccess types.Bool        `tfsdk:"block_public_access"`
	SingleNode        types.Bool        `tfsdk:"single_node"`
	Tags              types.Map         `tfsdk:"tags"`
	ARN               types.String      `tfsdk:"arn"`
	Endpoint          types.String      `tfsdk:"endpoint"`
	Timeouts          operationTimeouts `tfsdk:"timeouts"`
}

func NewBucketResource() resource.Resource { return &bucketResource{} }

func (r *bucketResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_bucket"
}

func (r *bucketResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "An S3-compatible object storage bucket. The first bucket of an account also starts the " +
			"account's storage service in one of its node pools (`vappcloud_node_pool`): on four members, or on one with " +
			"`single_node`. Object " +
			"Storage must be available to the account. A bucket is deleted only when it is empty: it holds no objects, " +
			"old versions or unfinished uploads, and no access key or application uses it.",
		Attributes: map[string]schema.Attribute{
			"id":         immutableComputedString("Bucket name."),
			"account_id": immutableString("Owning account ID. Changing it replaces the bucket."),
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Bucket name, unique in the account's storage. Changing it replaces the bucket.",
				Validators: []validator.String{stringvalidator.RegexMatches(regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`),
					"use 3-63 lowercase letters, numbers, periods or hyphens, starting and ending with a letter or number")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"region": schema.StringAttribute{
				Optional: true, Computed: true,
				MarkdownDescription: "Storage region. All buckets of an account share one region. Unset uses the account's " +
					"region, or the platform's first one. Changing it replaces the bucket.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(), stringplanmodifier.RequiresReplaceIfConfigured(),
				},
			},
			"versioning": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(false),
				MarkdownDescription: "Keep old versions of changed and deleted objects. Turning it off keeps the versions " +
					"that exist. Defaults to `false`.",
			},
			"default_encryption": schema.StringAttribute{
				Optional: true, Computed: true, Default: stringdefault.StaticString("none"),
				MarkdownDescription: "Encryption of new objects: `none` (default) or `AES256`. `AES256` needs a region whose " +
					"storage service has an encryption key.",
				Validators: []validator.String{stringvalidator.OneOf("none", "AES256")},
			},
			"block_public_access": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(true),
				MarkdownDescription: "Refuse public access whatever the bucket policy says. Defaults to `true`. An " +
					"account-wide block still applies when this is `false`.",
			},
			"single_node": schema.BoolAttribute{
				Optional: true,
				MarkdownDescription: "Start the account's storage service on one node pool member instead of four. All objects " +
					"are lost with that machine, so use it for tests. It counts only for the first bucket of an account; " +
					"on a bucket that exists, or in an account that already has storage, it changes nothing.",
			},
			"tags": schema.MapAttribute{
				Optional: true, ElementType: types.StringType,
				MarkdownDescription: "Bucket tags, at most 50.",
				Validators:          []validator.Map{mapvalidator.SizeBetween(1, 50)},
			},
			"arn":      immutableComputedString("Bucket ARN, for IAM policies."),
			"endpoint": computedString("S3 endpoint URL of the account's storage service."),
			"timeouts": timeoutAttributes(ctx, operationTimeout),
		},
	}
}

func (r *bucketResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

func bucketPath(name, setting string) string {
	return "/v1/object-storage/buckets/" + client.Escape(name) + setting
}

func bucketQuery(accountID string) url.Values { return url.Values{"account_id": {accountID}} }

func (r *bucketResource) storage(ctx context.Context, accountID string) (client.ObjectStorage, error) {
	var storage client.ObjectStorage
	err := r.client.Do(ctx, http.MethodGet, "/v1/object-storage?"+bucketQuery(accountID).Encode(), nil, &storage, "")
	return storage, err
}

func listsBucket(storage client.ObjectStorage, name string) bool {
	return slices.ContainsFunc(storage.Buckets, func(bucket client.BucketSummary) bool { return bucket.Name == name })
}

// bucketGone tells an absent bucket from a refused one: the API answers 404
// for both. Only an available storage service that does not list it proves it.
func (r *bucketResource) bucketGone(ctx context.Context, accountID, name string) (bool, error) {
	storage, err := r.storage(ctx, accountID)
	if err != nil {
		return false, fmt.Errorf("the API answered not found, which also means Object Storage is off for this account "+
			"or these credentials may not use it: %w", err)
	}
	if storage.State != "available" {
		return false, fmt.Errorf("object storage of the account is not available (state %q)", storage.State)
	}
	return !listsBucket(storage, name) && !slices.Contains(storage.PreparingBuckets, name), nil
}

// readBucket fills state from the API; tags stay null when there are none.
func (r *bucketResource) readBucket(ctx context.Context, accountID, name string, state *bucketResourceModel, diagnostics *diag.Diagnostics) error {
	query := "?" + bucketQuery(accountID).Encode()
	var properties client.BucketProperties
	if err := r.client.Do(ctx, http.MethodGet, bucketPath(name, "/properties")+query, nil, &properties, ""); err != nil {
		return err
	}
	var access client.BucketAccess
	if err := r.client.Do(ctx, http.MethodGet, bucketPath(name, "/access")+query, nil, &access, ""); err != nil {
		return err
	}
	storage, err := r.storage(ctx, accountID)
	if err != nil {
		return err
	}
	// The storage service could not say: keep nothing rather than a wrong value.
	for setting, value := range map[string]string{"versioning": properties.Versioning,
		"default encryption": properties.DefaultEncryption, "tags": properties.TagsState} {
		if value == "unavailable" {
			return fmt.Errorf("the storage service could not report the bucket's %s; try again", setting)
		}
	}
	state.ID, state.Name = types.StringValue(name), types.StringValue(name)
	state.Region = types.StringValue(properties.Region)
	state.ARN = types.StringValue(properties.ARN)
	state.Endpoint = types.StringValue(storage.Endpoint)
	state.Versioning = types.BoolValue(properties.Versioning == "enabled")
	state.DefaultEncryption = types.StringValue(properties.DefaultEncryption)
	state.BlockPublicAccess = types.BoolValue(access.BucketBlocked)
	state.Tags = types.MapNull(types.StringType)
	if len(properties.Tags) > 0 {
		tags := map[string]string{}
		for _, tag := range properties.Tags {
			tags[tag.Key] = tag.Value
		}
		value, diags := types.MapValueFrom(ctx, types.StringType, tags)
		diagnostics.Append(diags...)
		state.Tags = value
	}
	return nil
}

func (r *bucketResource) putTags(ctx context.Context, plan bucketResourceModel, diagnostics *diag.Diagnostics) {
	account, name := plan.AccountID.ValueString(), plan.Name.ValueString()
	values := map[string]string{}
	if !plan.Tags.IsNull() {
		diagnostics.Append(plan.Tags.ElementsAs(ctx, &values, false)...)
	}
	tags := make([]client.BucketTag, 0, len(values))
	for key, value := range values {
		tags = append(tags, client.BucketTag{Key: key, Value: value})
	}
	sort.Slice(tags, func(i, j int) bool { return tags[i].Key < tags[j].Key })
	var properties client.BucketProperties
	if err := r.client.Do(ctx, http.MethodGet, bucketPath(name, "/properties")+"?"+bucketQuery(account).Encode(), nil, &properties, ""); err != nil {
		diagnostics.AddError("Unable to read the bucket's tags", err.Error())
		return
	}
	r.put(ctx, name, "/tags", map[string]any{"account_id": account, "tags": tags, "expected_revision": properties.TagRevision}, diagnostics)
}

func (r *bucketResource) put(ctx context.Context, name, setting string, payload map[string]any, diagnostics *diag.Diagnostics) {
	key := createMutationKey(diagnostics, "vappcloud_bucket.update")
	if diagnostics.HasError() {
		return
	}
	if err := r.client.Do(ctx, http.MethodPut, bucketPath(name, setting), payload, nil, key); err != nil {
		addMutationDiagnostic(diagnostics, "update bucket "+setting[1:]+" of", err)
	}
}

func (r *bucketResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan bucketResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	timeout := createTimeout(ctx, plan.Timeouts, operationTimeout, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_bucket.create")
	if resp.Diagnostics.HasError() {
		return
	}
	account, name := plan.AccountID.ValueString(), plan.Name.ValueString()
	storage, err := r.storage(ctx, account)
	if err != nil {
		resp.Diagnostics.AddError("Object Storage is not available", "The API refused Object Storage for account "+account+
			". It is off for this account, or these credentials may not use it.\n\n"+err.Error())
		return
	}
	// The API reports success for a bucket that exists with the same settings;
	// taking it over here would let a later destroy delete someone else's bucket.
	if listsBucket(storage, name) || slices.Contains(storage.PreparingBuckets, name) {
		resp.Diagnostics.AddError("The bucket already exists",
			fmt.Sprintf("Bucket %q exists in this account. To manage it, import it with the ID %s/%s.", name, account, name))
		return
	}
	payload := map[string]any{
		"account_id":          account,
		"bucket":              name,
		"region":              plan.Region.ValueString(),
		"versioning":          plan.Versioning.ValueBool(),
		"default_encryption":  plan.DefaultEncryption.ValueString(),
		"block_public_access": plan.BlockPublicAccess.ValueBool(),
	}
	if plan.SingleNode.ValueBool() {
		payload["single_node"] = true
	}
	var created client.BucketCreateResult
	if err := r.client.Do(ctx, http.MethodPost, "/v1/object-storage/buckets", payload, &created, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "create bucket", err)
		return
	}
	// Saved now, so an interrupted create stays in state as tainted.
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), name)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("name"), name)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), account)...)
	setResourceIdentity(ctx, resp.Identity, name, account, &resp.Diagnostics)
	if created.State != "available" {
		if err := r.waitBucket(ctx, account, name, timeout); err != nil {
			resp.Diagnostics.AddError("The bucket was not created", err.Error())
			return
		}
	}
	if !plan.Tags.IsNull() {
		r.putTags(ctx, plan, &resp.Diagnostics)
	}
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.readBucket(ctx, account, name, &plan, &resp.Diagnostics); err != nil {
		resp.Diagnostics.AddError("Unable to read the created bucket", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// waitBucket waits for the platform to start the storage service, which the
// first bucket of an account needs, and to create the bucket in it.
func (r *bucketResource) waitBucket(ctx context.Context, accountID, name string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(client.Waiting(ctx), timeout)
	defer cancel()
	state := "unknown"
	for {
		storage, err := r.storage(ctx, accountID)
		switch {
		case err != nil && ctx.Err() == nil:
			return err
		case err != nil:
		case listsBucket(storage, name):
			return nil
		case storage.State == "failed":
			return fmt.Errorf("the account's storage service failed to start")
		default:
			state = storage.State
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the bucket was not ready within %s (storage service state %q)", timeout, state)
		case <-time.After(bucketPollInterval):
		}
	}
}

func (r *bucketResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state bucketResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	account, name := state.AccountID.ValueString(), state.ID.ValueString()
	setResourceIdentity(ctx, resp.Identity, name, account, &resp.Diagnostics)
	err := r.readBucket(ctx, account, name, &state, &resp.Diagnostics)
	if client.IsNotFound(err) {
		gone, checkErr := r.bucketGone(ctx, account, name)
		if gone {
			resp.State.RemoveResource(ctx)
			return
		}
		if checkErr != nil {
			err = checkErr
		}
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to read the bucket", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	setResourceIdentity(ctx, resp.Identity, name, account, &resp.Diagnostics)
}

func (r *bucketResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state bucketResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	account, name := state.AccountID.ValueString(), state.ID.ValueString()
	if !plan.BlockPublicAccess.Equal(state.BlockPublicAccess) {
		r.put(ctx, name, "/public-access-block", map[string]any{"account_id": account,
			"blocked": plan.BlockPublicAccess.ValueBool(), "expected_blocked": state.BlockPublicAccess.ValueBool()}, &resp.Diagnostics)
	}
	if !resp.Diagnostics.HasError() && !plan.Versioning.Equal(state.Versioning) {
		value := "suspended"
		if plan.Versioning.ValueBool() {
			value = "enabled"
		}
		r.put(ctx, name, "/versioning", map[string]any{"account_id": account, "state": value}, &resp.Diagnostics)
	}
	if !resp.Diagnostics.HasError() && !plan.DefaultEncryption.Equal(state.DefaultEncryption) {
		var current client.BucketEncryption
		if err := r.client.Do(ctx, http.MethodGet, bucketPath(name, "/encryption")+"?"+bucketQuery(account).Encode(), nil, &current, ""); err != nil {
			resp.Diagnostics.AddError("Unable to read the bucket's encryption", err.Error())
			return
		}
		r.put(ctx, name, "/encryption", map[string]any{"account_id": account,
			"algorithm": plan.DefaultEncryption.ValueString(), "expected_revision": current.Revision}, &resp.Diagnostics)
	}
	if !resp.Diagnostics.HasError() && !plan.Tags.Equal(state.Tags) {
		r.putTags(ctx, plan, &resp.Diagnostics)
	}
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.readBucket(ctx, account, name, &plan, &resp.Diagnostics); err != nil {
		resp.Diagnostics.AddError("Unable to read the updated bucket", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, name, account, &resp.Diagnostics)
}

func (r *bucketResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state bucketResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_bucket.delete")
	if resp.Diagnostics.HasError() {
		return
	}
	account, name := state.AccountID.ValueString(), state.ID.ValueString()
	query := bucketQuery(account)
	query.Set("confirmation", name)
	err := r.client.Do(ctx, http.MethodDelete, bucketPath(name, "")+"?"+query.Encode(), nil, nil, key)
	if client.IsNotFound(err) {
		gone, checkErr := r.bucketGone(ctx, account, name)
		if gone {
			return
		}
		if checkErr != nil {
			err = checkErr
		}
	}
	if err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "delete bucket", err)
	}
}

func (r *bucketResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	accountID, name, ok := compositeImportID(req.ID, "bucket", &resp.Diagnostics)
	if !ok {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), name)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
	setResourceIdentity(ctx, resp.Identity, name, accountID, &resp.Diagnostics)
}

var (
	_ resource.Resource                = &bucketResource{}
	_ resource.ResourceWithConfigure   = &bucketResource{}
	_ resource.ResourceWithIdentity    = &bucketResource{}
	_ resource.ResourceWithImportState = &bucketResource{}
)
