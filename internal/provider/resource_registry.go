package provider

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timetypes/timetypes"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// The device builds the registry's image itself on the first create.
const registryOperationTimeout = 30 * time.Minute

// registryPollInterval is a variable so tests do not wait.
var registryPollInterval = 5 * time.Second

type registryResource struct{ resourceBase }

type registryResourceModel struct {
	ID                 types.String      `tfsdk:"id"`
	AccountID          types.String      `tfsdk:"account_id"`
	VMMID              types.String      `tfsdk:"vmm_id"`
	StorageGB          types.Int64       `tfsdk:"storage_gb"`
	DeletionProtection types.Bool        `tfsdk:"deletion_protection"`
	URL                types.String      `tfsdk:"url"`
	Status             types.String      `tfsdk:"status"`
	EngineVersion      types.String      `tfsdk:"engine_version"`
	CreatedAt          timetypes.RFC3339 `tfsdk:"created_at"`
	Timeouts           operationTimeouts `tfsdk:"timeouts"`
}

func NewRegistryResource() resource.Resource { return &registryResource{} }

func (r *registryResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_registry"
}

func (r *registryResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The account's private package registry: its own npm, NuGet and Cargo packages, and a proxy for " +
			"Docker Hub. An account can have one. It runs on one VMM with one disk (2 vCPU, 2 GiB of memory) and starts with the " +
			"repositories `npm-private`, `nuget-private` and `cargo-private`.\n\n" +
			"~> **There is no backup and no second copy.** If the disk is lost, the packages are lost. A deleted registry cannot " +
			"be opened again, although its disk stays under Volumes.",
		Attributes: map[string]schema.Attribute{
			"id":         computedID(),
			"account_id": immutableString("Owning account ID (for example `acc_...`). Changing it replaces the registry."),
			"vmm_id": immutableString("VMM the registry runs on: `default_vmm_id` of a device or compute instance, or a member of a " +
				"node pool. It takes 2 CPUs and 2048 MB there. The default VMM of a new server is recorded with 1 CPU and 512 MB and " +
				"has to be made larger first, in the Console or through the API. Changing it replaces the registry: **its packages " +
				"do not move along**."),
			"storage_gb": schema.Int64Attribute{
				Required: true,
				MarkdownDescription: "Disk size in GiB, 10-2048. Copies of Docker Hub images use at most half of it. The size " +
					"cannot change later: another value replaces the registry, and **its packages do not move along**.",
				Validators:    []validator.Int64{int64validator.Between(10, 2048)},
				PlanModifiers: []planmodifier.Int64{int64planmodifier.RequiresReplace()},
			},
			"deletion_protection": registryDeletionProtection("registry"),
			"url": immutableComputedString("Private address, reachable from every machine of the account. It is also the Docker Hub " +
				"mirror for `registry-mirrors`. A new registry gets a new address."),
			"status":         immutableComputedString("`creating`, `ready`, `failed` or `deleting`."),
			"engine_version": immutableComputedString("Version of the registry software."),
			"created_at":     computedRFC3339("Creation timestamp in RFC3339 format.", true),
			"timeouts":       timeoutAttributes(ctx, registryOperationTimeout),
		},
	}
}

func (r *registryResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

// ModifyPlan refuses the loss of a protected registry when planning, before
// anything else in the configuration has changed. A create that never finished
// holds no packages and is not protected.
func (r *registryResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() {
		return
	}
	var state registryResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || state.Status.ValueString() != registryReady {
		return
	}
	if !req.Plan.Raw.IsNull() {
		var plan registryResourceModel
		resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
		if resp.Diagnostics.HasError() || plan.AccountID.Equal(state.AccountID) && plan.VMMID.Equal(state.VMMID) &&
			plan.StorageGB.Equal(state.StorageGB) {
			return
		}
	}
	// Terraform before 1.12 plans the removal of a registry that it has just found gone.
	if r.client != nil {
		current, err := getRegistry(ctx, r.client, state.AccountID.ValueString())
		if client.IsNotFound(err) || err == nil && (current == nil || current.ID != state.ID.ValueString()) {
			return
		}
	}
	refuseProtected(state.DeletionProtection, "registry", &resp.Diagnostics)
}

func (r *registryResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan registryResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	timeout := createTimeout(ctx, plan.Timeouts, registryOperationTimeout, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_registry.create")
	if resp.Diagnostics.HasError() {
		return
	}
	accountID := plan.AccountID.ValueString()
	payload := map[string]any{
		"account_id": accountID, "vmm_id": plan.VMMID.ValueString(), "storage_bytes": plan.StorageGB.ValueInt64() * gibibyte,
	}
	var created client.RegistryState
	if err := r.client.Do(ctx, http.MethodPost, registryPath, payload, &created, key); err != nil {
		if refusedByState(err) {
			if existing, readErr := getRegistry(ctx, r.client, accountID); readErr == nil && existing != nil {
				resp.Diagnostics.AddError("The account already has a registry", err.Error()+"\n\nAn account can have one registry. To manage "+
					"the existing one, import it: terraform import vappcloud_registry.<name> "+accountID)
				return
			}
		}
		addMutationDiagnostic(&resp.Diagnostics, "create registry", err)
		return
	}
	if created.Registry == nil || created.Registry.ID == "" {
		resp.Diagnostics.AddError("VAppCloud returned no registry", "The create request was accepted, but its answer names no registry.")
		return
	}
	// Saved before the wait: when the create fails or times out, Terraform
	// keeps the registry as tainted instead of forgetting it.
	registryToState(*created.Registry, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, created.Registry.ID, accountID, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	current, err := r.wait(ctx, accountID, timeout, func(current *client.Registry) (bool, error) {
		switch {
		case current == nil || current.ID != plan.ID.ValueString() || current.Status == registryDeleting:
			return false, fmt.Errorf("the registry was deleted while it was being created")
		case current.Status == registryFailed:
			return false, fmt.Errorf("the registry could not be created: %s", current.StatusReason)
		}
		return current.Status == registryReady, nil
	})
	if current != nil && current.ID == plan.ID.ValueString() {
		registryToState(*current, &plan)
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	}
	if err != nil {
		resp.Diagnostics.AddError("Registry is not ready", err.Error())
	}
}

// wait polls the account's registry until done reports true or an error. It
// returns the last registry it saw, also with an error.
func (r *registryResource) wait(ctx context.Context, accountID string, timeout time.Duration,
	done func(*client.Registry) (bool, error),
) (*client.Registry, error) {
	waitCtx, cancel := context.WithTimeout(client.Waiting(ctx), timeout)
	defer cancel()
	var last *client.Registry
	for {
		current, err := getRegistry(waitCtx, r.client, accountID)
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
		case <-time.After(registryPollInterval):
		}
	}
}

func (r *registryResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state registryResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	accountID := state.AccountID.ValueString()
	// Also for a registry that is gone: Terraform and OpenTofu 1.11 store no identity, and the framework requires one after every read.
	setResourceIdentity(ctx, resp.Identity, state.ID.ValueString(), accountID, &resp.Diagnostics)
	current, err := getRegistry(ctx, r.client, accountID)
	if err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Unable to read registry", err.Error())
		return
	}
	// An import by account alone has no ID yet and takes the one there is.
	id := state.ID.ValueString()
	if err != nil || current == nil || current.Status == registryDeleting || id != "" && id != current.ID {
		resp.State.RemoveResource(ctx)
		return
	}
	registryToState(*current, &state)
	if state.DeletionProtection.IsNull() {
		state.DeletionProtection = types.BoolValue(true)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	setResourceIdentity(ctx, resp.Identity, current.ID, accountID, &resp.Diagnostics)
}

// Update only stores provider-side settings; every other change replaces.
func (r *registryResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan registryResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, plan.ID.ValueString(), plan.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *registryResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state registryResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	timeout := deleteTimeout(ctx, state.Timeouts, registryOperationTimeout, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	accountID, id := state.AccountID.ValueString(), state.ID.ValueString()
	gone := func(current *client.Registry) (bool, error) { return current == nil || current.ID != id, nil }
	// The API deletes whichever registry the account has now, so look first:
	// it must not be a newer one that someone else created.
	current, err := getRegistry(ctx, r.client, accountID)
	if done, _ := gone(current); client.IsNotFound(err) || err == nil && done {
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to read registry before its deletion", err.Error())
		return
	}
	// The state may be old: a create that timed out can have finished since.
	if current.Status == registryReady && refuseProtected(state.DeletionProtection, "registry", &resp.Diagnostics) {
		return
	}
	key := createMutationKey(&resp.Diagnostics, "vappcloud_registry.delete")
	if resp.Diagnostics.HasError() {
		return
	}
	err = r.client.Do(ctx, http.MethodDelete, registryAccountPath(registryPath, accountID), nil, nil, key)
	if client.IsNotFound(err) {
		return
	}
	if err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "delete registry", err)
		return
	}
	if _, err := r.wait(ctx, accountID, timeout, gone); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Registry is not deleted yet", err.Error())
	}
}

// ImportState accepts the account alone, because an account has one registry.
func (r *registryResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	accountID, id := req.ID, ""
	if strings.Contains(req.ID, "/") {
		var ok bool
		if accountID, id, ok = compositeImportID(req.ID, "registry", &resp.Diagnostics); !ok {
			return
		}
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
}

func registryToState(item client.Registry, state *registryResourceModel) {
	state.ID = types.StringValue(item.ID)
	state.VMMID = types.StringValue(item.VMMID)
	state.StorageGB = types.Int64Value(item.StorageBytes.Int64() / gibibyte)
	state.URL = types.StringValue(item.URL)
	state.Status = types.StringValue(item.Status)
	state.EngineVersion = types.StringValue(item.EngineVersion)
	state.CreatedAt = formatRFC3339(item.CreatedAt)
}

var (
	_ resource.Resource                = &registryResource{}
	_ resource.ResourceWithConfigure   = &registryResource{}
	_ resource.ResourceWithIdentity    = &registryResource{}
	_ resource.ResourceWithImportState = &registryResource{}
	_ resource.ResourceWithModifyPlan  = &registryResource{}
)
