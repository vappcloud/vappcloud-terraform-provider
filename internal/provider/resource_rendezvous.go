package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// rendezvousPollInterval is a variable so tests do not wait for real time.
var rendezvousPollInterval = 5 * time.Second

const (
	rendezvousPath    = "/networking/rendezvous"
	rendezvousTimeout = 30 * time.Minute
)

type rendezvousResource struct{ resourceBase }

type rendezvousResourceModel struct {
	ID                types.String      `tfsdk:"id"`
	AccountID         types.String      `tfsdk:"account_id"`
	CloudConnectionID types.String      `tfsdk:"cloud_connection_id"`
	NodePoolID        types.String      `tfsdk:"node_pool_id"`
	Replicas          types.Int64       `tfsdk:"replicas"`
	Status            types.String      `tfsdk:"status"`
	MeshCIDR          types.String      `tfsdk:"mesh_cidr"`
	CreatedAt         types.String      `tfsdk:"created_at"`
	Timeouts          operationTimeouts `tfsdk:"timeouts"`
}

func NewRendezvousResource() resource.Resource { return &rendezvousResource{} }

func (r *rendezvousResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_rendezvous"
}

func (r *rendezvousResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The Rendezvous service of an account: it lets the account's devices and servers find each other " +
			"and carries traffic between those that cannot connect directly. An account has at most one. It runs on machines " +
			"of a cloud connection, **which the cloud provider bills**, or on a node pool of the account.",
		Attributes: map[string]schema.Attribute{
			"id":         computedID(),
			"account_id": immutableString("Owning account ID. Changing it replaces the service."),
			"cloud_connection_id": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "ID of the `vappcloud_cloud_connection` to create one machine per replica with. Give this or " +
					"`node_pool_id`. Changing it replaces the service.",
				Validators:    []validator.String{stringvalidator.ExactlyOneOf(path.MatchRoot("cloud_connection_id"), path.MatchRoot("node_pool_id"))},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"node_pool_id": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "ID of the `vappcloud_node_pool` whose workers run the replicas, each on its own worker. Changing " +
					"it replaces the service.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"replicas": schema.Int64Attribute{
				Optional: true, Computed: true, Default: int64default.StaticInt64(1),
				MarkdownDescription: "Number of replicas, an odd number; defaults to `1`. Three keep working when one is lost.",
				Validators:          []validator.Int64{int64validator.AtLeast(1), oddNumber{}},
			},
			"status":     computedString("Status, such as `ready`, `resizing` or `degraded`."),
			"mesh_cidr":  immutableComputedString("Address range of the account's private network."),
			"created_at": immutableComputedString("Creation timestamp in RFC3339 format."),
			"timeouts":   timeoutAttributes(ctx, rendezvousTimeout),
		},
	}
}

type oddNumber struct{}

func (oddNumber) Description(context.Context) string               { return "value must be an odd number" }
func (v oddNumber) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }
func (v oddNumber) ValidateInt64(ctx context.Context, req validator.Int64Request, resp *validator.Int64Response) {
	if !req.ConfigValue.IsNull() && !req.ConfigValue.IsUnknown() && req.ConfigValue.ValueInt64()%2 == 0 {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid number of replicas", v.Description(ctx))
	}
}

func (r *rendezvousResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

func (r *rendezvousResource) get(ctx context.Context, account int64) (client.RendezvousCluster, error) {
	var current client.RendezvousCluster
	err := r.client.Do(ctx, http.MethodGet, networkingPath(rendezvousPath, account, nil), nil, &current, "")
	return current, err
}

func rendezvousStatus(wire string) string {
	return strings.ToLower(strings.TrimPrefix(wire, "RENDEZVOUS_STATE_"))
}

// wait polls until the service is ready with every replica, or gone when deleting.
func (r *rendezvousResource) wait(ctx context.Context, account int64, deleting bool, timeout time.Duration) (client.RendezvousCluster, error) {
	ctx, cancel := context.WithTimeout(client.Waiting(ctx), timeout)
	defer cancel()
	var last client.RendezvousCluster
	for {
		current, err := r.get(ctx, account)
		switch {
		case err == nil:
			last = current
		case deleting && client.IsNotFound(err):
			return last, nil
		case ctx.Err() == nil || last.ID == "":
			return last, err
		}
		status := rendezvousStatus(last.Status)
		if !deleting && err == nil {
			if status == "ready" && last.ReadyReplicaCount >= last.DesiredReplicaCount {
				return last, nil
			}
			// Any other error is one the platform repeats by itself, such as an address the cloud did not assign yet.
			if status == "unavailable" && last.LastErrorCode == "PROVISIONING_FAILED" {
				return last, fmt.Errorf("%s: %s", last.LastErrorCode, last.LastErrorMessage)
			}
		}
		select {
		case <-ctx.Done():
			return last, fmt.Errorf("it did not finish within %s (status %q, %d of %d replicas ready): %s", timeout, status,
				last.ReadyReplicaCount, last.DesiredReplicaCount, last.LastErrorMessage)
		case <-time.After(rendezvousPollInterval):
		}
	}
}

func (r *rendezvousResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan rendezvousResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	timeout := createTimeout(ctx, plan.Timeouts, rendezvousTimeout, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_rendezvous.create")
	if resp.Diagnostics.HasError() {
		return
	}
	accountID := plan.AccountID.ValueString()
	account, err := accountNumber(ctx, r.client, accountID)
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	payload := map[string]any{"account_id": account, "desired_replica_count": plan.Replicas.ValueInt64()}
	if !plan.CloudConnectionID.IsNull() {
		payload["provider_connection_id"] = plan.CloudConnectionID.ValueString()
	} else {
		payload["node_pool_id"] = plan.NodePoolID.ValueString()
	}
	var created client.RendezvousCluster
	if err := r.client.Do(ctx, http.MethodPost, rendezvousPath, payload, &created, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "create Rendezvous", err)
		return
	}
	if created.ID == "" {
		resp.Diagnostics.AddError("Unable to create VAppCloud resource", "The API accepted Rendezvous but returned no ID.")
		return
	}
	// Saved now, so a failed or interrupted create stays in state as tainted.
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), created.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
	setResourceIdentity(ctx, resp.Identity, created.ID, accountID, &resp.Diagnostics)
	current, err := r.wait(ctx, account, false, timeout)
	if err != nil {
		resp.Diagnostics.AddError("Rendezvous did not become ready", err.Error())
		return
	}
	rendezvousToState(current, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *rendezvousResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state rendezvousResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	setResourceIdentity(ctx, resp.Identity, state.ID.ValueString(), state.AccountID.ValueString(), &resp.Diagnostics)
	account, err := accountNumber(ctx, r.client, state.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	current, err := r.get(ctx, account)
	// The account has another one when its ID differs: this one was replaced outside Terraform.
	if client.IsNotFound(err) || err == nil && current.ID != state.ID.ValueString() {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to read VAppCloud resource", err.Error())
		return
	}
	rendezvousToState(current, &state)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update only ever changes the number of replicas; everything else replaces the service.
func (r *rendezvousResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state rendezvousResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	timeout := updateTimeout(ctx, plan.Timeouts, rendezvousTimeout, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_rendezvous.resize")
	if resp.Diagnostics.HasError() {
		return
	}
	setResourceIdentity(ctx, resp.Identity, state.ID.ValueString(), state.AccountID.ValueString(), &resp.Diagnostics)
	account, err := accountNumber(ctx, r.client, state.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	current, err := r.get(ctx, account)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read VAppCloud resource", err.Error())
		return
	}
	if current.DesiredReplicaCount != plan.Replicas.ValueInt64() {
		payload := map[string]any{"account_id": account, "desired_replica_count": plan.Replicas.ValueInt64(), "expected_revision": current.Revision}
		if err := r.client.Do(ctx, http.MethodPost, rendezvousPath+"/capacity", payload, nil, key); err != nil {
			addMutationDiagnostic(&resp.Diagnostics, "resize Rendezvous", err)
			return
		}
		if current, err = r.wait(ctx, account, false, timeout); err != nil {
			resp.Diagnostics.AddError("Rendezvous was not resized", err.Error())
			return
		}
	}
	rendezvousToState(current, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *rendezvousResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state rendezvousResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	timeout := deleteTimeout(ctx, state.Timeouts, rendezvousTimeout, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	account, err := accountNumber(ctx, r.client, state.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	// Reports of the replicas change the revision at any time: read it again when it moved.
	for attempt := 0; ; attempt++ {
		current, err := r.get(ctx, account)
		if client.IsNotFound(err) || err == nil && current.ID != state.ID.ValueString() {
			return
		}
		if err == nil {
			key := createMutationKey(&resp.Diagnostics, "vappcloud_rendezvous.delete")
			endpoint := networkingPath(rendezvousPath, account, url.Values{"expected_revision": {fmt.Sprint(current.Revision.Int64())}})
			err = r.client.Do(ctx, http.MethodDelete, endpoint, nil, nil, key)
		}
		if err == nil || client.IsNotFound(err) {
			break
		}
		if !client.IsVersionConflict(err) || attempt == 4 {
			addMutationDiagnostic(&resp.Diagnostics, "delete Rendezvous", err)
			return
		}
	}
	if _, err := r.wait(ctx, account, true, timeout); err != nil {
		resp.Diagnostics.AddError("Rendezvous was not deleted", err.Error()+
			"\n\nMachines of the cloud connection can still be running, and billed. Run the destroy again.")
	}
}

func (r *rendezvousResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	accountID, id, ok := compositeImportID(req.ID, "Rendezvous", &resp.Diagnostics)
	if !ok {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
	setResourceIdentity(ctx, resp.Identity, id, accountID, &resp.Diagnostics)
}

func rendezvousToState(item client.RendezvousCluster, state *rendezvousResourceModel) {
	state.ID = types.StringValue(item.ID)
	state.CloudConnectionID = stringOrNullValue(item.ProviderConnectionID)
	state.NodePoolID = stringOrNullValue(item.NodePoolID)
	state.Replicas = types.Int64Value(item.DesiredReplicaCount)
	state.Status = types.StringValue(rendezvousStatus(item.Status))
	state.MeshCIDR = types.StringValue(item.MeshCIDR)
	state.CreatedAt = types.StringValue(item.CreatedAt)
}

var (
	_ resource.Resource                = &rendezvousResource{}
	_ resource.ResourceWithConfigure   = &rendezvousResource{}
	_ resource.ResourceWithIdentity    = &rendezvousResource{}
	_ resource.ResourceWithImportState = &rendezvousResource{}
)
