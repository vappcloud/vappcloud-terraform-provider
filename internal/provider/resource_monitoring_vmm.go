package provider

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

type monitoringVMMResource struct{ resourceBase }

type monitoringVMMResourceModel struct {
	ID        types.String      `tfsdk:"id"`
	AccountID types.String      `tfsdk:"account_id"`
	VMMID     types.String      `tfsdk:"vmm_id"`
	Required  types.Bool        `tfsdk:"required"`
	Status    types.String      `tfsdk:"status"`
	Timeouts  operationTimeouts `tfsdk:"timeouts"`
}

func NewMonitoringVMMResource() resource.Resource { return &monitoringVMMResource{} }

func (r *monitoringVMMResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_monitoring_vmm"
}

func (r *monitoringVMMResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Switches monitoring on for one VMM: its metrics, and the metrics and logs of the applications on it, go to " +
			"the account's `vappcloud_monitoring`, which must exist first.",
		Attributes: map[string]schema.Attribute{
			"id":         computedID(),
			"account_id": immutableString("Owning account ID. Take it from the `vappcloud_monitoring` resource, so that one is created first and deleted last."),
			"vmm_id":     immutableString("ID of the VMM to monitor."),
			"required": schema.BoolAttribute{
				Computed: true,
				MarkdownDescription: "`true` when this VMM hosts a part of the storage. The platform keeps monitoring on there, so destroying " +
					"this resource only removes it from the state.",
			},
			"status":   computedString("Status: `enabling`, `enabled`, `disabling` or `failed`."),
			"timeouts": timeoutAttributes(ctx, monitoringTimeout),
		},
	}
}

func (r *monitoringVMMResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

func (r *monitoringVMMResource) find(ctx context.Context, account int64, vmmID string) (client.MonitoringVMM, bool, error) {
	var list client.MonitoringVMMList
	if err := r.client.Do(ctx, http.MethodGet, monitoringPath(account, "vmms"), nil, &list, ""); err != nil {
		return client.MonitoringVMM{}, false, err
	}
	for _, item := range list.Items {
		if item.VMMID == vmmID {
			return item, true, nil
		}
	}
	return client.MonitoringVMM{}, false, nil
}

// wait polls until monitoring is on, or gone from the VMM when deleting.
func (r *monitoringVMMResource) wait(ctx context.Context, account int64, vmmID string, deleting bool, timeout time.Duration) (client.MonitoringVMM, error) {
	ctx, cancel := context.WithTimeout(client.Waiting(ctx), timeout)
	defer cancel()
	var last client.MonitoringVMM
	for {
		current, found, err := r.find(ctx, account, vmmID)
		if err == nil {
			last = current
			switch {
			case !found && deleting:
				return last, nil
			case !found:
				return last, fmt.Errorf("monitoring was switched off for it meanwhile")
			case !deleting && current.State == "enabled":
				return last, nil
			case current.State == "failed":
				return last, fmt.Errorf("the platform gave up: %s", current.Reason)
			}
		} else if ctx.Err() == nil {
			return last, err
		}
		select {
		case <-ctx.Done():
			return last, fmt.Errorf("it did not finish within %s (status %q): %s", timeout, last.State, last.Reason)
		case <-time.After(monitoringPollInterval):
		}
	}
}

func (r *monitoringVMMResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan monitoringVMMResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	timeout := createTimeout(ctx, plan.Timeouts, monitoringTimeout, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_monitoring_vmm.create")
	if resp.Diagnostics.HasError() {
		return
	}
	accountID, vmmID := plan.AccountID.ValueString(), plan.VMMID.ValueString()
	account, err := accountNumber(ctx, r.client, accountID)
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	// The platform itself switches it on where the storage runs, so a VMM that is monitored already is taken over.
	if err := r.client.Do(ctx, http.MethodPut, monitoringPath(account, "vmms/"+client.Escape(vmmID)), map[string]any{}, nil, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "switch on monitoring", err)
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), vmmID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("vmm_id"), vmmID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
	setResourceIdentity(ctx, resp.Identity, vmmID, accountID, &resp.Diagnostics)
	current, err := r.wait(ctx, account, vmmID, false, timeout)
	if err != nil {
		resp.Diagnostics.AddError("Monitoring was not switched on for "+vmmID, err.Error())
		return
	}
	monitoringVMMToState(current, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *monitoringVMMResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state monitoringVMMResourceModel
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
	current, found, err := r.find(ctx, account, state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to read VAppCloud resource", err.Error())
		return
	}
	if !found || current.State == "disabling" {
		resp.State.RemoveResource(ctx)
		return
	}
	monitoringVMMToState(current, &state)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update has only timeouts to store: every other change replaces the resource.
func (r *monitoringVMMResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state monitoringVMMResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	state.Timeouts = plan.Timeouts
	setResourceIdentity(ctx, resp.Identity, state.ID.ValueString(), state.AccountID.ValueString(), &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *monitoringVMMResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state monitoringVMMResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	timeout := deleteTimeout(ctx, state.Timeouts, monitoringTimeout, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_monitoring_vmm.delete")
	if resp.Diagnostics.HasError() {
		return
	}
	account, err := accountNumber(ctx, r.client, state.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	vmmID := state.ID.ValueString()
	current, found, err := r.find(ctx, account, vmmID)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read VAppCloud resource", err.Error())
		return
	}
	// The storage needs it there; it ends together with the storage.
	if !found || current.Required {
		return
	}
	err = r.client.Do(ctx, http.MethodDelete, monitoringPath(account, "vmms/"+client.Escape(vmmID)), nil, nil, key)
	if client.IsNotFound(err) {
		return
	}
	if err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "switch off monitoring", err)
		return
	}
	if _, err := r.wait(ctx, account, vmmID, true, timeout); err != nil {
		resp.Diagnostics.AddError("Monitoring was not switched off for "+vmmID, err.Error())
	}
}

func (r *monitoringVMMResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	accountID, id, ok := compositeImportID(req.ID, "monitored VMM", &resp.Diagnostics)
	if !ok {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
	setResourceIdentity(ctx, resp.Identity, id, accountID, &resp.Diagnostics)
}

func monitoringVMMToState(item client.MonitoringVMM, state *monitoringVMMResourceModel) {
	state.ID = types.StringValue(item.VMMID)
	state.VMMID = types.StringValue(item.VMMID)
	state.Required = types.BoolValue(item.Required)
	state.Status = types.StringValue(item.State)
}

var (
	_ resource.Resource                = &monitoringVMMResource{}
	_ resource.ResourceWithConfigure   = &monitoringVMMResource{}
	_ resource.ResourceWithIdentity    = &monitoringVMMResource{}
	_ resource.ResourceWithImportState = &monitoringVMMResource{}
)
