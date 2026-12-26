package provider

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timetypes/timetypes"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// A change of cpu_cores or memory_mb is a rolling update: new copies start and the old ones leave. When a new copy
// does not become ready, the platform pauses the update and refuses every other change of the application until the
// update is resumed or rolled back.

// applicationUpdatePaused is the `state` of an application whose update the platform paused.
const applicationUpdatePaused = "update_paused"

type updatePausedError struct{ reason string }

func (e *updatePausedError) Error() string {
	return "The platform paused this update: " + strings.TrimSuffix(e.reason, ".") + ". The copies that ran before keep running.\n\n" +
		"Apply again to continue the update. To go back instead, set the previous cpu_cores and memory_mb and apply."
}

func applicationPath(id string) string { return "/v1/application-instances/" + client.Escape(id) }

func pausedRollout(instance client.ApplicationInstance) *client.ConfigurationRollout {
	if rollout := instance.ConfigurationRollout; rollout != nil && rollout.State == "paused" {
		return rollout
	}
	return nil
}

// updateNotPaused ends the wait for an update once the platform pauses it. Its operation stays "running" then, so
// the apply would otherwise use up its whole timeout and not say why.
func (r *applicationInstanceResource) updateNotPaused(id string) func(context.Context) error {
	return func(ctx context.Context) error {
		var current client.ApplicationInstance
		// A failed read does not end the wait: the operation itself reports what is wrong.
		if r.client.Do(ctx, http.MethodGet, applicationPath(id), nil, &current, "") == nil {
			if rollout := pausedRollout(current); rollout != nil {
				return &updatePausedError{reason: rollout.Reason}
			}
		}
		return nil
	}
}

func addWaitDiagnostic(diagnostics *diag.Diagnostics, err error) {
	summary := "VAppCloud operation failed"
	var paused *updatePausedError
	if errors.As(err, &paused) {
		summary = "VAppCloud paused the update"
	}
	diagnostics.AddError(summary, err.Error())
}

// runsTemplate reports whether the application already has, or is being updated to, the planned size.
func runsTemplate(instance client.ApplicationInstance, plan applicationInstanceResourceModel) bool {
	return instance.CPUCores == plan.CPUCores.ValueFloat64() && instance.MemoryMB.Int64() == plan.MemoryMB.ValueInt64()
}

// settlePausedUpdate finishes an update that paused earlier: it resumes the update when that leads to the planned
// size and otherwise restores the version before it. It returns nil when no update is paused.
func (r *applicationInstanceResource) settlePausedUpdate(ctx context.Context, id string, plan applicationInstanceResourceModel,
	timeout time.Duration, diagnostics *diag.Diagnostics) *client.ApplicationInstance {
	var current client.ApplicationInstance
	if err := r.client.Do(ctx, http.MethodGet, applicationPath(id), nil, &current, ""); err != nil {
		addMutationDiagnostic(diagnostics, "read", err)
		return nil
	}
	rollout := pausedRollout(current)
	if rollout == nil {
		return nil
	}
	action := "resume"
	// Replacing one copy keeps the configuration, so there is no earlier version to restore.
	if !runsTemplate(current, plan) && rollout.ReplacementReplicaID == "" {
		action = "rollback"
	}
	payload := map[string]any{"resource_version": current.ResourceVersion, "rollout_action": action, "rollout_id": rollout.ID}
	key := mutationKey(diagnostics, "vappcloud_application_instance.update."+action, id, payload)
	if diagnostics.HasError() {
		return nil
	}
	var result client.Mutation[client.ApplicationInstance]
	if err := r.client.Do(ctx, http.MethodPatch, applicationPath(id), payload, &result, key); err != nil {
		addMutationDiagnostic(diagnostics, action+" the paused update of", err)
		return nil
	}
	result.Resource.ID = id
	if !completeMutation(ctx, r.client, &result, timeout,
		func(application client.ApplicationInstance) string { return application.ID }, applicationPath,
		diagnostics, r.updateNotPaused(id)) {
		return nil
	}
	return &result.Resource
}

// ModifyPlan plans an update for an application whose update is paused, also when the configuration did not change:
// only an update resumes it.
func (r *applicationInstanceResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var state types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("state"), &state)...)
	if resp.Diagnostics.HasError() || state.ValueString() != applicationUpdatePaused {
		return
	}
	for name, unknown := range map[string]attr.Value{
		"state": types.StringUnknown(), "ready_replicas": types.Int64Unknown(), "desired_replicas": types.Int64Unknown(),
		"placements":       types.ListUnknown(types.ObjectType{AttrTypes: placementAttributeTypes}),
		"operation_status": types.StringUnknown(), "operation_id": types.StringUnknown(), "correlation_id": types.StringUnknown(),
		"resource_version": types.Int64Unknown(), "updated_at": timetypes.NewRFC3339Unknown(),
	} {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(name), unknown)...)
	}
}
