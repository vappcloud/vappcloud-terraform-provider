package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timetypes/timetypes"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

const (
	kmsPath     = "/v1/kms"
	kmsReady    = "ready"
	kmsFailed   = "failed"
	kmsDeleting = "deleting"

	// The devices build the image of the KMS themselves on the first create.
	kmsOperationTimeout = 30 * time.Minute
)

// kmsPollInterval is a variable so tests do not wait.
var kmsPollInterval = 5 * time.Second

type kmsResource struct{ resourceBase }

type kmsResourceModel struct {
	ID                 types.String      `tfsdk:"id"`
	AccountID          types.String      `tfsdk:"account_id"`
	VMMIDs             types.Set         `tfsdk:"vmm_ids"`
	DeletionProtection types.Bool        `tfsdk:"deletion_protection"`
	URLs               types.List        `tfsdk:"urls"`
	CACertificate      types.String      `tfsdk:"ca_certificate"`
	Status             types.String      `tfsdk:"status"`
	EngineVersion      types.String      `tfsdk:"engine_version"`
	CreatedAt          timetypes.RFC3339 `tfsdk:"created_at"`
	Timeouts           operationTimeouts `tfsdk:"timeouts"`
}

func NewKMSResource() resource.Resource { return &kmsResource{} }

func (r *kmsResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_kms"
}

func (r *kmsResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The account's own key service (KMS). Apps lock and open data with its keys, and the keys never leave it. " +
			"An account can have one. Apps talk to it like to OpenBao or Vault transit; tools for AWS KMS do not work with it.\n\n" +
			"An app also needs an access key. Create it in the Console: its secret is shown only once and must not be in a Terraform state.\n\n" +
			"~> **There is no backup.** On one VMM, a lost disk means that the keys are lost, and with them all data they locked. " +
			"On three VMMs one of them can fail.",
		Attributes: map[string]schema.Attribute{
			"id":         computedID(),
			"account_id": immutableString("Owning account ID (for example `acc_...`). Changing it replaces the KMS."),
			"vmm_ids": schema.SetAttribute{
				Required: true, ElementType: types.StringType,
				MarkdownDescription: "VMMs the KMS runs on: one, or three on three different devices. It takes 1 CPU, 512 MB of memory " +
					"and 10 GiB of disk on each. Changing them replaces the KMS: **its keys do not move along**.",
				Validators: []validator.Set{
					setvalidator.Any(setvalidator.SizeBetween(1, 1), setvalidator.SizeBetween(3, 3)),
					setvalidator.ValueStringsAre(stringvalidator.LengthAtLeast(1)),
				},
				PlanModifiers: []planmodifier.Set{setplanmodifier.RequiresReplace()},
			},
			"deletion_protection": kmsDeletionProtection("KMS", "its keys, and all data they locked, are lost for good"),
			"urls": schema.ListAttribute{
				Computed: true, ElementType: types.StringType,
				MarkdownDescription: "Private addresses, one per VMM, reachable from every machine of the account. Each of them works, so " +
					"give an app all of them.",
				PlanModifiers: []planmodifier.List{listplanmodifier.UseStateForUnknown()},
			},
			"ca_certificate": immutableComputedString("Certificate in PEM form by which apps recognize the KMS. It is not a secret."),
			"status":         immutableComputedString("`creating`, `ready`, `failed` or `deleting`."),
			"engine_version": immutableComputedString("Version of the key service software."),
			"created_at":     computedRFC3339("Creation timestamp in RFC3339 format.", true),
			"timeouts":       timeoutAttributes(ctx, kmsOperationTimeout),
		},
	}
}

func (r *kmsResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

func kmsDeletionProtection(what, loss string) schema.BoolAttribute {
	return schema.BoolAttribute{
		Optional: true, Computed: true, Default: booldefault.StaticBool(true),
		MarkdownDescription: "Refuse to destroy or replace the " + what + " while `true` (the default), because " + loss + ". " +
			"Enforced by this provider only. To delete the " + what + ", first apply `false`.",
	}
}

// refuseProtectedKMS reports whether deletion protection stops the action.
func refuseProtectedKMS(protection types.Bool, what, loss string, diagnostics *diag.Diagnostics) bool {
	if !protection.ValueBool() {
		return false
	}
	diagnostics.AddAttributeError(path.Root("deletion_protection"), "Deletion protection is on",
		"This would delete the "+what+": "+loss+". To continue, set deletion_protection = false and apply that change first. "+
			"If the "+what+" is only marked as tainted, `terraform untaint` keeps it.")
	return true
}

const kmsLoss = "all its keys are lost for good, and nobody can open the data they locked"

// getKMS returns the account's KMS, or nil when it has none.
func getKMS(ctx context.Context, c *client.Client, accountID string) (*client.KMS, error) {
	var out client.KMSState
	if err := c.Do(ctx, http.MethodGet, registryAccountPath(kmsPath, accountID), nil, &out, ""); err != nil {
		return nil, err
	}
	if out.KMS == nil || out.KMS.ID == "" {
		return nil, nil
	}
	return out.KMS, nil
}

// kmsMayHoldKeys: one ready copy is enough to create keys, whatever happens to the others.
func kmsMayHoldKeys(item client.KMS) bool {
	return slices.ContainsFunc(item.Copies, func(one client.KMSCopy) bool { return one.URL != "" })
}

// ModifyPlan refuses the loss of a protected KMS when planning, before anything else in the configuration has changed.
func (r *kmsResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() {
		return
	}
	var state kmsResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || len(state.URLs.Elements()) == 0 {
		return
	}
	if !req.Plan.Raw.IsNull() {
		var plan kmsResourceModel
		resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
		if resp.Diagnostics.HasError() || plan.AccountID.Equal(state.AccountID) && plan.VMMIDs.Equal(state.VMMIDs) {
			return
		}
	}
	// Terraform before 1.12 plans the removal of a KMS that it has just found gone.
	if r.client != nil {
		current, err := getKMS(ctx, r.client, state.AccountID.ValueString())
		if client.IsNotFound(err) || err == nil && (current == nil || current.ID != state.ID.ValueString()) {
			return
		}
	}
	refuseProtectedKMS(state.DeletionProtection, "KMS", kmsLoss, &resp.Diagnostics)
}

func (r *kmsResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan kmsResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	timeout := createTimeout(ctx, plan.Timeouts, kmsOperationTimeout, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_kms.create")
	var vmmIDs []string
	resp.Diagnostics.Append(plan.VMMIDs.ElementsAs(ctx, &vmmIDs, false)...)
	if resp.Diagnostics.HasError() {
		return
	}
	slices.Sort(vmmIDs)
	accountID := plan.AccountID.ValueString()
	var created client.KMSState
	if err := r.client.Do(ctx, http.MethodPost, kmsPath, map[string]any{"account_id": accountID, "vmm_ids": vmmIDs}, &created, key); err != nil {
		if refusedByState(err) {
			if existing, readErr := getKMS(ctx, r.client, accountID); readErr == nil && existing != nil {
				resp.Diagnostics.AddError("The account already has a KMS", err.Error()+"\n\nAn account can have one KMS. To manage "+
					"the existing one, import it: terraform import vappcloud_kms.<name> "+accountID)
				return
			}
		}
		addMutationDiagnostic(&resp.Diagnostics, "create KMS", err)
		return
	}
	if created.KMS == nil || created.KMS.ID == "" {
		resp.Diagnostics.AddError("VAppCloud returned no KMS", "The create request was accepted, but its answer names no KMS.")
		return
	}
	// Saved before the wait: when the create fails or times out, Terraform keeps the KMS as tainted instead of forgetting it.
	resp.Diagnostics.Append(kmsToState(ctx, *created.KMS, &plan)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, created.KMS.ID, accountID, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	current, err := r.wait(ctx, accountID, timeout, func(current *client.KMS) (bool, error) {
		switch {
		case current == nil || current.ID != plan.ID.ValueString() || current.Status == kmsDeleting:
			return false, fmt.Errorf("the KMS was deleted while it was being created")
		case current.Status == kmsFailed:
			return false, fmt.Errorf("the KMS could not be created: %s", current.StatusReason)
		}
		return current.Status == kmsReady, nil
	})
	if current != nil && current.ID == plan.ID.ValueString() {
		resp.Diagnostics.Append(kmsToState(ctx, *current, &plan)...)
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	}
	if err != nil {
		resp.Diagnostics.AddError("KMS is not ready", err.Error())
	}
}

// wait polls the account's KMS until done reports true or an error. It returns the last KMS it saw, also with an error.
func (r *kmsResource) wait(ctx context.Context, accountID string, timeout time.Duration, done func(*client.KMS) (bool, error)) (*client.KMS, error) {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var last *client.KMS
	for {
		current, err := getKMS(waitCtx, r.client, accountID)
		if err == nil {
			last = current
			if finished, err := done(current); finished || err != nil {
				return last, err
			}
		} else if waitCtx.Err() == nil {
			return last, err
		}
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return last, ctx.Err()
			}
			reason := "no reason given"
			if last != nil && last.StatusReason != "" {
				reason = last.StatusReason
			}
			return last, fmt.Errorf("not finished after %s; the platform keeps trying. Last reported: %s", timeout, reason)
		case <-time.After(kmsPollInterval):
		}
	}
}

func (r *kmsResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state kmsResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	accountID, id := state.AccountID.ValueString(), state.ID.ValueString()
	// Also for a KMS that is gone, see registryResource.Read.
	setResourceIdentity(ctx, resp.Identity, id, accountID, &resp.Diagnostics)
	current, err := getKMS(ctx, r.client, accountID)
	if err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Unable to read KMS", err.Error())
		return
	}
	// An import by account alone has no ID yet and takes the one there is.
	if err != nil || current == nil || current.Status == kmsDeleting || id != "" && id != current.ID {
		resp.State.RemoveResource(ctx)
		return
	}
	resp.Diagnostics.Append(kmsToState(ctx, *current, &state)...)
	if state.DeletionProtection.IsNull() {
		state.DeletionProtection = types.BoolValue(true)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	setResourceIdentity(ctx, resp.Identity, current.ID, accountID, &resp.Diagnostics)
}

// Update only stores provider-side settings; every other change replaces.
func (r *kmsResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan kmsResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, plan.ID.ValueString(), plan.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *kmsResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state kmsResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	timeout := deleteTimeout(ctx, state.Timeouts, kmsOperationTimeout, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	accountID, id := state.AccountID.ValueString(), state.ID.ValueString()
	gone := func(current *client.KMS) (bool, error) { return current == nil || current.ID != id, nil }
	// The API deletes whichever KMS the account has now, so look first: it must not be a newer one that someone else created.
	current, err := getKMS(ctx, r.client, accountID)
	if done, _ := gone(current); client.IsNotFound(err) || err == nil && done {
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to read KMS before its deletion", err.Error())
		return
	}
	// The state may be old: a create that timed out can have finished since.
	if kmsMayHoldKeys(*current) && refuseProtectedKMS(state.DeletionProtection, "KMS", kmsLoss, &resp.Diagnostics) {
		return
	}
	key := createMutationKey(&resp.Diagnostics, "vappcloud_kms.delete")
	if resp.Diagnostics.HasError() {
		return
	}
	endpoint := kmsPath + "?" + url.Values{"account_id": {accountID}}.Encode()
	if !state.DeletionProtection.ValueBool() {
		// Keys that Terraform deleted a moment ago still wait for 30 days, and the API asks about those too.
		endpoint += "&destroy_keys=true"
	}
	err = r.client.Do(ctx, http.MethodDelete, endpoint, nil, nil, key)
	if client.IsNotFound(err) {
		return
	}
	if err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "delete KMS", err)
		return
	}
	if _, err := r.wait(ctx, accountID, timeout, gone); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("KMS is not deleted yet", err.Error())
	}
}

// ImportState accepts the account alone, because an account has one KMS.
func (r *kmsResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	accountID, id := req.ID, ""
	if strings.Contains(req.ID, "/") {
		var ok bool
		if accountID, id, ok = compositeImportID(req.ID, "KMS", &resp.Diagnostics); !ok {
			return
		}
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
}

func kmsToState(ctx context.Context, item client.KMS, state *kmsResourceModel) diag.Diagnostics {
	vmmIDs, urls := []string{}, []string{}
	for _, one := range item.Copies {
		vmmIDs = append(vmmIDs, one.VMMID)
		if one.URL != "" {
			urls = append(urls, one.URL)
		}
	}
	var diagnostics, more diag.Diagnostics
	state.VMMIDs, diagnostics = types.SetValueFrom(ctx, types.StringType, vmmIDs)
	state.URLs, more = types.ListValueFrom(ctx, types.StringType, urls)
	diagnostics.Append(more...)
	state.ID = types.StringValue(item.ID)
	state.CACertificate = types.StringValue(item.CACertificate)
	state.Status = types.StringValue(item.Status)
	state.EngineVersion = types.StringValue(item.EngineVersion)
	state.CreatedAt = formatRFC3339(item.CreatedAt)
	return diagnostics
}

var (
	_ resource.Resource                = &kmsResource{}
	_ resource.ResourceWithConfigure   = &kmsResource{}
	_ resource.ResourceWithIdentity    = &kmsResource{}
	_ resource.ResourceWithImportState = &kmsResource{}
	_ resource.ResourceWithModifyPlan  = &kmsResource{}
)
