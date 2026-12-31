package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// monitoringPollInterval is a variable so tests do not wait for real time.
var monitoringPollInterval = 5 * time.Second

const monitoringTimeout = 20 * time.Minute

type monitoringResource struct{ resourceBase }

type monitoringResourceModel struct {
	ID                   types.String      `tfsdk:"id"`
	AccountID            types.String      `tfsdk:"account_id"`
	NodePoolID           types.String      `tfsdk:"node_pool_id"`
	MetricsRetentionDays types.Int64       `tfsdk:"metrics_retention_days"`
	LogsRetentionDays    types.Int64       `tfsdk:"logs_retention_days"`
	LogsDiskLimitGiB     types.Int64       `tfsdk:"logs_disk_limit_gib"`
	DeletionProtection   types.Bool        `tfsdk:"deletion_protection"`
	NodePoolName         types.String      `tfsdk:"node_pool_name"`
	Status               types.String      `tfsdk:"status"`
	Timeouts             operationTimeouts `tfsdk:"timeouts"`
}

func NewMonitoringResource() resource.Resource { return &monitoringResource{} }

func (r *monitoringResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_monitoring"
}

func (r *monitoringResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	setting := func(description string, low, high int64) schema.Int64Attribute {
		return schema.Int64Attribute{
			Optional: true, Computed: true, MarkdownDescription: description,
			Validators:    []validator.Int64{int64validator.Between(low, high)},
			PlanModifiers: []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
		}
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "Monitoring of an account: it stores the metrics and logs of the account's servers and applications on " +
			"one of the account's own node pools. An account has at most one. Switch it on for each server with " +
			"`vappcloud_monitoring_vmm`.",
		Attributes: map[string]schema.Attribute{
			"id":         computedID(),
			"account_id": immutableString("Owning account ID. Changing it replaces the storage."),
			"node_pool_id": schema.StringAttribute{
				Optional: true, Computed: true,
				MarkdownDescription: "ID of the `vappcloud_node_pool` that hosts the storage. It needs about 1.75 CPU cores and 1.7 GiB of " +
					"memory free. Unset lets the platform choose a pool with room. Changing it replaces the storage, and " +
					"**every stored metric and log is lost**.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplaceIfConfigured(), stringplanmodifier.UseStateForUnknown()},
			},
			"metrics_retention_days": setting("Days to keep metrics, 1-365. Unset keeps the account's current value, `90` at first.", 1, 365),
			"logs_retention_days":    setting("Days to keep logs, 1-365. Unset keeps the account's current value, `30` at first.", 1, 365),
			"logs_disk_limit_gib": schema.Int64Attribute{
				Optional: true, Computed: true,
				MarkdownDescription: "Disk space for logs in GiB. At the limit the oldest days are deleted. `0` means no limit. Unset keeps " +
					"the account's current value, `0` at first.",
				Validators:    []validator.Int64{int64validator.AtLeast(0)},
				PlanModifiers: []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
			"deletion_protection": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(true),
				MarkdownDescription: "Refuse to destroy or replace the storage while `true` (the default). Enforced by this provider only. " +
					"To delete it with all metrics and logs, first apply `false`.",
			},
			"node_pool_name": immutableComputedString("Name of the node pool that hosts the storage."),
			"status":         computedString("Status: `installing`, `ready`, `failed` or `removing`."),
			"timeouts":       timeoutAttributes(ctx, monitoringTimeout),
		},
	}
}

func (r *monitoringResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

func monitoringPath(account int64, suffix string) string {
	return fmt.Sprintf("/v1/telemetry/accounts/%d/%s", account, suffix)
}

func monitoringStorage(ctx context.Context, c *client.Client, account int64) (client.MonitoringStorage, error) {
	var current client.MonitoringStorage
	err := c.Do(ctx, http.MethodGet, monitoringPath(account, "destination"), nil, &current, "")
	return current, err
}

// wait polls until the storage is ready, or gone when deleting.
func (r *monitoringResource) wait(ctx context.Context, account int64, id string, deleting bool, timeout time.Duration) (client.MonitoringStorage, error) {
	ctx, cancel := context.WithTimeout(client.Waiting(ctx), timeout)
	defer cancel()
	var last client.MonitoringStorage
	for {
		current, err := monitoringStorage(ctx, r.client, account)
		if err == nil {
			last = current
			switch {
			case current.ID != id:
				if deleting {
					return last, nil
				}
				return last, fmt.Errorf("it was removed while it was being installed")
			case !deleting && current.State == "ready":
				return last, nil
			case current.State == "failed":
				return last, fmt.Errorf("the platform gave up: %s", current.Reason)
			}
		} else if ctx.Err() == nil {
			return last, err
		}
		select {
		case <-ctx.Done():
			message := fmt.Sprintf("it did not finish within %s (status %q)", timeout, last.State)
			if last.Reason != "" {
				message += ": " + last.Reason
			}
			if len(last.OfflineDeviceIDs) > 0 {
				message += fmt.Sprintf("; the removal waits for %d offline servers, start them or declare them lost in the Console", len(last.OfflineDeviceIDs))
			}
			return last, fmt.Errorf("%s", message)
		case <-time.After(monitoringPollInterval):
		}
	}
}

// saveSettings sends the settings that the plan names and keeps the others.
func (r *monitoringResource) saveSettings(ctx context.Context, account int64, plan *monitoringResourceModel, diagnostics *diag.Diagnostics) bool {
	var current client.MonitoringSettings
	endpoint := monitoringPath(account, "storage-settings")
	if err := r.client.Do(ctx, http.MethodGet, endpoint, nil, &current, ""); err != nil {
		diagnostics.AddError("Unable to read the monitoring settings", err.Error())
		return false
	}
	wanted := current
	for target, value := range map[*int64]types.Int64{
		&wanted.MetricsRetentionDays: plan.MetricsRetentionDays, &wanted.LogsRetentionDays: plan.LogsRetentionDays,
		&wanted.LogsDiskLimitGiB: plan.LogsDiskLimitGiB,
	} {
		if !value.IsNull() && !value.IsUnknown() {
			*target = value.ValueInt64()
		}
	}
	if wanted != current {
		key := createMutationKey(diagnostics, "vappcloud_monitoring.settings")
		if diagnostics.HasError() {
			return false
		}
		if err := r.client.Do(ctx, http.MethodPut, endpoint, wanted, nil, key); err != nil {
			addMutationDiagnostic(diagnostics, "save the monitoring settings", err)
			return false
		}
	}
	monitoringSettingsToState(wanted, plan)
	return true
}

// poolStillFilling tells whether the chosen pool has fewer ready servers than it always keeps.
func (r *monitoringResource) poolStillFilling(ctx context.Context, accountID string, poolID types.String) bool {
	if poolID.IsNull() || poolID.IsUnknown() {
		return false
	}
	var pool client.NodePool
	endpoint := "/v2/node-pools/" + client.Escape(poolID.ValueString()) + "?" + url.Values{"account_id": {accountID}}.Encode()
	if err := r.client.Do(ctx, http.MethodGet, endpoint, nil, &pool, ""); err != nil || pool.Deleting || pool.Limits.Min == nil {
		return false
	}
	ready := int64(0)
	for _, member := range pool.Members {
		for _, condition := range member.Conditions {
			if condition.Type == "READY" && condition.Status {
				ready++
			}
		}
	}
	return ready < *pool.Limits.Min
}

func (r *monitoringResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan monitoringResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	timeout := createTimeout(ctx, plan.Timeouts, monitoringTimeout, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_monitoring.create")
	if resp.Diagnostics.HasError() {
		return
	}
	accountID := plan.AccountID.ValueString()
	account, err := accountNumber(ctx, r.client, accountID)
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	// The API accepts a second create and returns the storage that is there: never take over what Terraform did not make.
	existing, err := monitoringStorage(ctx, r.client, account)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read VAppCloud resource", err.Error())
		return
	}
	if existing.ID != "" {
		resp.Diagnostics.AddError("The account already has monitoring", fmt.Sprintf("Its status is %q. To manage it here, import it: "+
			"`terraform import <address> %s/%s`.", existing.State, accountID, existing.ID))
		return
	}
	// Saved first, so the storage starts with them.
	if !r.saveSettings(ctx, account, &plan, &resp.Diagnostics) {
		return
	}
	payload := map[string]any{}
	if !plan.NodePoolID.IsNull() && !plan.NodePoolID.IsUnknown() {
		payload["node_pool_id"] = plan.NodePoolID.ValueString()
	}
	var created client.MonitoringStorage
	err = r.client.Do(ctx, http.MethodPost, monitoringPath(account, "destination"), payload, &created, key)
	// A pool that was created in the same apply has no room until its servers have joined.
	last := false
	for deadline := time.Now().Add(timeout); client.IsVersionConflict(err) && time.Now().Before(deadline) && !last; {
		// A server can join between the refusal and this look at the pool, so a full pool gets one more try.
		last = !r.poolStillFilling(ctx, accountID, plan.NodePoolID)
		select {
		case <-ctx.Done():
		case <-time.After(monitoringPollInterval):
		}
		if key = createMutationKey(&resp.Diagnostics, "vappcloud_monitoring.create"); resp.Diagnostics.HasError() {
			return
		}
		err = r.client.Do(ctx, http.MethodPost, monitoringPath(account, "destination"), payload, &created, key)
	}
	if err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "create monitoring", err)
		return
	}
	if created.ID == "" {
		resp.Diagnostics.AddError("Unable to create VAppCloud resource", "The API accepted monitoring but returned no ID.")
		return
	}
	// Saved now, so a failed or interrupted create stays in state as tainted. deletion_protection stays unset until it is
	// ready: there is nothing to protect yet, and a tainted storage has to be replaceable.
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), created.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
	setResourceIdentity(ctx, resp.Identity, created.ID, accountID, &resp.Diagnostics)
	current, err := r.wait(ctx, account, created.ID, false, timeout)
	if err != nil {
		resp.Diagnostics.AddError("Monitoring did not become ready", err.Error())
		return
	}
	monitoringToState(current, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *monitoringResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state monitoringResourceModel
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
	current, err := monitoringStorage(ctx, r.client, account)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read VAppCloud resource", err.Error())
		return
	}
	// Another ID is a storage that was installed in its place outside Terraform.
	if current.ID != state.ID.ValueString() {
		resp.State.RemoveResource(ctx)
		return
	}
	var settings client.MonitoringSettings
	if err := r.client.Do(ctx, http.MethodGet, monitoringPath(account, "storage-settings"), nil, &settings, ""); err != nil {
		resp.Diagnostics.AddError("Unable to read the monitoring settings", err.Error())
		return
	}
	monitoringToState(current, &state)
	monitoringSettingsToState(settings, &state)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update only ever changes the settings; everything else replaces the storage.
func (r *monitoringResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state monitoringResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	timeout := updateTimeout(ctx, plan.Timeouts, monitoringTimeout, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	setResourceIdentity(ctx, resp.Identity, state.ID.ValueString(), state.AccountID.ValueString(), &resp.Diagnostics)
	account, err := accountNumber(ctx, r.client, state.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	if !r.saveSettings(ctx, account, &plan, &resp.Diagnostics) {
		return
	}
	current, err := r.wait(ctx, account, state.ID.ValueString(), false, timeout)
	if err != nil {
		resp.Diagnostics.AddError("Monitoring is not ready", err.Error())
		return
	}
	monitoringToState(current, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// ModifyPlan refuses at plan time to destroy or replace protected storage.
func (r *monitoringResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() {
		return
	}
	var state monitoringResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !state.DeletionProtection.ValueBool() {
		return
	}
	if !req.Plan.Raw.IsNull() {
		var plan monitoringResourceModel
		resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
		if resp.Diagnostics.HasError() || plan.AccountID.Equal(state.AccountID) && (plan.NodePoolID.IsUnknown() || plan.NodePoolID.Equal(state.NodePoolID)) {
			return
		}
	}
	// Terraform before 1.12 plans the removal of a resource that it has just found gone.
	if r.client != nil {
		if account, err := accountNumber(ctx, r.client, state.AccountID.ValueString()); err == nil {
			if current, err := monitoringStorage(ctx, r.client, account); err == nil && current.ID != state.ID.ValueString() {
				return
			}
		}
	}
	refuseProtectedMonitoring(&resp.Diagnostics)
}

func refuseProtectedMonitoring(diagnostics *diag.Diagnostics) {
	diagnostics.AddAttributeError(path.Root("deletion_protection"), "Deletion protection is on",
		"This would delete every stored metric and log of the account. To continue, set deletion_protection = false and apply that change first.")
}

func (r *monitoringResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state monitoringResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	timeout := deleteTimeout(ctx, state.Timeouts, monitoringTimeout, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_monitoring.delete")
	if resp.Diagnostics.HasError() {
		return
	}
	if state.DeletionProtection.ValueBool() {
		refuseProtectedMonitoring(&resp.Diagnostics)
		return
	}
	account, err := accountNumber(ctx, r.client, state.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	id := state.ID.ValueString()
	current, err := monitoringStorage(ctx, r.client, account)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read VAppCloud resource", err.Error())
		return
	}
	if current.ID != id {
		return
	}
	endpoint := monitoringPath(account, "destination") + "?" + url.Values{"destination_id": {id}}.Encode()
	if err := r.client.Do(ctx, http.MethodDelete, endpoint, nil, nil, key); err != nil && !client.IsNotFound(err) {
		addMutationDiagnostic(&resp.Diagnostics, "delete monitoring", err)
		return
	}
	if _, err := r.wait(ctx, account, id, true, timeout); err != nil {
		resp.Diagnostics.AddError("Monitoring was not deleted", err.Error())
	}
}

func (r *monitoringResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("deletion_protection"), true)...)
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	accountID, id, ok := compositeImportID(req.ID, "monitoring", &resp.Diagnostics)
	if !ok {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
	setResourceIdentity(ctx, resp.Identity, id, accountID, &resp.Diagnostics)
}

func monitoringToState(item client.MonitoringStorage, state *monitoringResourceModel) {
	state.ID = types.StringValue(item.ID)
	state.NodePoolID = types.StringValue(item.NodePoolID)
	state.NodePoolName = types.StringValue(item.NodePoolName)
	state.Status = types.StringValue(item.State)
}

func monitoringSettingsToState(item client.MonitoringSettings, state *monitoringResourceModel) {
	state.MetricsRetentionDays = types.Int64Value(item.MetricsRetentionDays)
	state.LogsRetentionDays = types.Int64Value(item.LogsRetentionDays)
	state.LogsDiskLimitGiB = types.Int64Value(item.LogsDiskLimitGiB)
}

var (
	_ resource.Resource                = &monitoringResource{}
	_ resource.ResourceWithConfigure   = &monitoringResource{}
	_ resource.ResourceWithModifyPlan  = &monitoringResource{}
	_ resource.ResourceWithIdentity    = &monitoringResource{}
	_ resource.ResourceWithImportState = &monitoringResource{}
)
