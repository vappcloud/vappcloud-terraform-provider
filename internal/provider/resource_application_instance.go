package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-timetypes/timetypes"
	"github.com/hashicorp/terraform-plugin-framework-validators/float64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

type applicationInstanceResource struct{ resourceBase }

type applicationInstanceResourceModel struct {
	ID                  types.String      `tfsdk:"id"`
	NumericID           types.Int64       `tfsdk:"numeric_id"`
	AccountID           types.String      `tfsdk:"account_id"`
	Name                types.String      `tfsdk:"name"`
	Description         types.String      `tfsdk:"description"`
	Source              types.Object      `tfsdk:"source"`
	Type                types.String      `tfsdk:"type"`
	Pool                types.String      `tfsdk:"pool"`
	PoolSelector        types.Map         `tfsdk:"pool_selector"`
	TopologySpread      types.Object      `tfsdk:"topology_spread"`
	Build               types.Object      `tfsdk:"build"`
	Replicas            types.Int64       `tfsdk:"replicas"`
	CPUCores            types.Float64     `tfsdk:"cpu_cores"`
	MemoryMB            types.Int64       `tfsdk:"memory_mb"`
	Placements          types.List        `tfsdk:"placements"`
	SecretIDs           types.Set         `tfsdk:"secret_ids"`
	LoadBalancingPolicy types.String      `tfsdk:"load_balancing_policy"`
	State               types.String      `tfsdk:"state"`
	ReadyReplicas       types.Int64       `tfsdk:"ready_replicas"`
	DesiredReplicas     types.Int64       `tfsdk:"desired_replicas"`
	OperationStatus     types.String      `tfsdk:"operation_status"`
	OperationID         types.String      `tfsdk:"operation_id"`
	CorrelationID       types.String      `tfsdk:"correlation_id"`
	ResourceVersion     types.Int64       `tfsdk:"resource_version"`
	CreatedAt           timetypes.RFC3339 `tfsdk:"created_at"`
	UpdatedAt           timetypes.RFC3339 `tfsdk:"updated_at"`
	Timeouts            operationTimeouts `tfsdk:"timeouts"`
}

type sourceModel struct {
	Kind                     types.String `tfsdk:"kind"`
	MarketplaceApplicationID types.String `tfsdk:"marketplace_application_id"`
	MarketplaceVersionID     types.String `tfsdk:"marketplace_version_id"`
	GitHubConnectionID       types.String `tfsdk:"github_connection_id"`
	Repository               types.String `tfsdk:"repository"`
	Ref                      types.String `tfsdk:"ref"`
}

type topologySpreadModel struct {
	MaxSkew           types.Int64  `tfsdk:"max_skew"`
	WhenUnsatisfiable types.String `tfsdk:"when_unsatisfiable"`
}

var sourceAttributeTypes = map[string]attr.Type{
	"kind":                       types.StringType,
	"marketplace_application_id": types.StringType,
	"marketplace_version_id":     types.StringType,
	"github_connection_id":       types.StringType,
	"repository":                 types.StringType,
	"ref":                        types.StringType,
}

var placementAttributeTypes = map[string]attr.Type{
	"vmm_id":        types.StringType,
	"replica_count": types.Int64Type,
}

// applicationPoolContract is the install contract CreateV1ApplicationInstance
// accepts; the older per-VMM placements field is reserved by the API.
const applicationPoolContract = "vapp.app.pool/v3"

func NewApplicationInstanceResource() resource.Resource { return &applicationInstanceResource{} }

func (r *applicationInstanceResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_application_instance"
}

// The API does not echo install intent, so an imported instance has these
// attributes null in state. Replace only when a known prior value changes.
func replaceIfStateKnown(req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = !req.StateValue.IsNull()
}

func replaceMapIfStateKnown(_ context.Context, req planmodifier.MapRequest, resp *mapplanmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = !req.StateValue.IsNull()
}

func replaceObjectIfStateKnown(_ context.Context, req planmodifier.ObjectRequest, resp *objectplanmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = !req.StateValue.IsNull()
}

func (r *applicationInstanceResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplaceIf(
		func(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
			replaceIfStateKnown(req, resp)
		}, "Changing this replaces the application.", "Changing this replaces the application.")}
	resp.Schema = schema.Schema{
		Version: 0,
		MarkdownDescription: "A marketplace or GitHub application installed onto a node pool (`vappcloud_node_pool`). " +
			"The platform places replicas on the pool's members; `placements` reports where they run.",
		Attributes: withCommon(map[string]schema.Attribute{
			"account_id": immutableString("Owning account ID."),
			"numeric_id": schema.Int64Attribute{
				Computed: true, PlanModifiers: []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
				MarkdownDescription: "Account-scoped numeric ID. Use it as `target_id` of a `vappcloud_security_group_attachment` " +
					"with `target_type = \"application_instance\"`. Null when the API does not report it.",
			},
			"name":        schema.StringAttribute{Required: true, MarkdownDescription: "Application instance name."},
			"description": schema.StringAttribute{Optional: true, MarkdownDescription: "Mutable description."},
			"source": schema.SingleNestedAttribute{
				Required: true,
				MarkdownDescription: "Exactly one marketplace or GitHub source. Source changes replace the deployment. " +
					"A GitHub source without `github_connection_id` must be a public github.com repository.",
				Attributes: map[string]schema.Attribute{
					"kind": schema.StringAttribute{
						Required:   true,
						Validators: []validator.String{stringvalidator.OneOf("marketplace", "github")},
					},
					"marketplace_application_id": schema.StringAttribute{Optional: true},
					"marketplace_version_id":     schema.StringAttribute{Optional: true},
					"github_connection_id":       schema.StringAttribute{Optional: true},
					"repository":                 schema.StringAttribute{Optional: true},
					"ref":                        schema.StringAttribute{Optional: true},
				},
				PlanModifiers: []planmodifier.Object{objectplanmodifier.RequiresReplace()},
			},
			"build": buildSchema(),
			"type": schema.StringAttribute{
				Optional: true, Computed: true, Default: stringdefault.StaticString("service"), PlanModifiers: replace,
				MarkdownDescription: "Application type. Only `service` is supported by this provider version.",
				Validators:          []validator.String{stringvalidator.OneOf("service")},
			},
			"pool": schema.StringAttribute{
				Optional: true, PlanModifiers: replace,
				MarkdownDescription: "Name of the node pool in this account to install onto. Set exactly one of `pool` or `pool_selector`.",
				Validators: []validator.String{
					stringvalidator.LengthBetween(1, 128),
					stringvalidator.ExactlyOneOf(path.MatchRoot("pool"), path.MatchRoot("pool_selector")),
				},
			},
			"pool_selector": schema.MapAttribute{
				Optional: true, ElementType: types.StringType,
				PlanModifiers: []planmodifier.Map{mapplanmodifier.RequiresReplaceIf(replaceMapIfStateKnown,
					"Changing this replaces the application.", "Changing this replaces the application.")},
				MarkdownDescription: "Node pool labels (`key = value`) that select the target pools.",
				Validators:          []validator.Map{mapvalidator.SizeBetween(1, 64)},
			},
			"topology_spread": schema.SingleNestedAttribute{
				Optional:            true,
				MarkdownDescription: "How replicas spread across pool members.",
				PlanModifiers: []planmodifier.Object{objectplanmodifier.RequiresReplaceIf(replaceObjectIfStateKnown,
					"Changing this replaces the application.", "Changing this replaces the application.")},
				Attributes: map[string]schema.Attribute{
					"max_skew": schema.Int64Attribute{
						Required: true, Validators: []validator.Int64{int64validator.AtLeast(1)},
						MarkdownDescription: "Maximum replica difference between members.",
					},
					"when_unsatisfiable": schema.StringAttribute{
						Required:            true,
						MarkdownDescription: "`DO_NOT_SCHEDULE` (spread strictly) or `SCHEDULE_ANYWAY`.",
						Validators:          []validator.String{stringvalidator.OneOf("DO_NOT_SCHEDULE", "SCHEDULE_ANYWAY")},
					},
				},
			},
			"replicas": schema.Int64Attribute{
				Required: true, MarkdownDescription: "Desired replica count (1-100). Changed in place.",
				Validators: []validator.Int64{int64validator.Between(1, 100)},
			},
			"cpu_cores": schema.Float64Attribute{
				Required: true, MarkdownDescription: "CPU cores per replica. Changed in place by a template rollout.",
				Validators: []validator.Float64{float64validator.AtLeast(0.01)},
			},
			"memory_mb": schema.Int64Attribute{
				Required: true, MarkdownDescription: "Memory per replica in MiB. Changed in place by a template rollout.",
				Validators: []validator.Int64{int64validator.AtLeast(1)},
			},
			"placements": schema.ListNestedAttribute{
				Computed:            true,
				PlanModifiers:       []planmodifier.List{keepPlacementsUnlessMoved{}},
				MarkdownDescription: "Where the platform placed replicas.",
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"vmm_id":        schema.StringAttribute{Computed: true},
					"replica_count": schema.Int64Attribute{Computed: true},
				}},
			},
			"secret_ids": schema.SetAttribute{
				Optional:            true,
				ElementType:         types.StringType,
				MarkdownDescription: "References to preconfigured secret IDs. Secret values are never accepted or stored.",
			},
			"load_balancing_policy": schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				Default:             stringdefault.StaticString("round_robin"),
				MarkdownDescription: "Immutable traffic policy. Round Robin is Maglev five-tuple flow hashing; connection_persistence is source-IP affinity.",
				Validators:          []validator.String{stringvalidator.OneOf("round_robin", "connection_persistence")},
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"state": computedString("Deployment state. `update_paused` means that the platform paused the last change of `cpu_cores` " +
				"or `memory_mb` because a new copy did not become ready; the copies from before keep running. The next apply " +
				"continues the update, or restores the previous version if the configuration no longer asks for the change."),
			"ready_replicas":   schema.Int64Attribute{Computed: true},
			"desired_replicas": schema.Int64Attribute{Computed: true},
			"operation_status": computedString("Latest asynchronous operation state."),
			"operation_id":     computedString("Latest asynchronous operation ID."),
			"correlation_id":   computedString("Latest operation correlation ID."),
			"timeouts":         timeoutAttributes(ctx, operationTimeout),
		}),
	}
}

func (r *applicationInstanceResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

func (r *applicationInstanceResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config applicationInstanceResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if config.Source.IsNull() || config.Source.IsUnknown() {
		return
	}
	var source sourceModel
	resp.Diagnostics.Append(config.Source.As(ctx, &source, basetypes.ObjectAsOptions{})...)
	if resp.Diagnostics.HasError() || source.Kind.IsUnknown() {
		return
	}
	switch source.Kind.ValueString() {
	case "marketplace":
		if !config.Build.IsNull() {
			resp.Diagnostics.AddAttributeError(path.Root("build"), "Build not allowed", "build is only for a GitHub source.")
		}
		if missing(source.MarketplaceApplicationID) || missing(source.MarketplaceVersionID) {
			resp.Diagnostics.AddAttributeError(path.Root("source"), "Incomplete marketplace source", "marketplace_application_id and marketplace_version_id are required when kind is marketplace.")
		}
		if nonempty(source.GitHubConnectionID) || nonempty(source.Repository) || nonempty(source.Ref) {
			resp.Diagnostics.AddAttributeError(path.Root("source"), "Mixed source configuration", "GitHub fields cannot be set for a marketplace source.")
		}
	case "github":
		if missing(source.Repository) || missing(source.Ref) {
			resp.Diagnostics.AddAttributeError(path.Root("source"), "Incomplete GitHub source", "repository and ref are required when kind is github.")
		}
		if config.Build.IsNull() {
			resp.Diagnostics.AddAttributeError(path.Root("build"), "Missing build", "build is required when source.kind is github.")
		}
		if nonempty(source.MarketplaceApplicationID) || nonempty(source.MarketplaceVersionID) {
			resp.Diagnostics.AddAttributeError(path.Root("source"), "Mixed source configuration", "Marketplace fields cannot be set for a GitHub source.")
		}
	}
}

// missing reports a value that is null or known-empty. Unknown values (from
// variables or other resources at validate time) are not missing yet.
func missing(v types.String) bool {
	return v.IsNull() || (!v.IsUnknown() && v.ValueString() == "")
}

func nonempty(v types.String) bool {
	return !v.IsNull() && !v.IsUnknown() && v.ValueString() != ""
}

func (r *applicationInstanceResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan applicationInstanceResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	timeout := createTimeout(ctx, plan.Timeouts, operationTimeout, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	source, secretIDs := applicationPlanValues(ctx, plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	payload := map[string]any{
		"account_id":            plan.AccountID.ValueString(),
		"name":                  plan.Name.ValueString(),
		"description":           plan.Description.ValueString(),
		"source":                source,
		"secret_ids":            secretIDs,
		"load_balancing_policy": plan.LoadBalancingPolicy.ValueString(),
		"contract_version":      applicationPoolContract,
		"type":                  plan.Type.ValueString(),
		"replicas":              plan.Replicas.ValueInt64(),
		"cpu_cores":             plan.CPUCores.ValueFloat64(),
		"memory_mb":             plan.MemoryMB.ValueInt64(),
	}
	if !plan.Pool.IsNull() {
		payload["pool"] = plan.Pool.ValueString()
	} else {
		labels := map[string]string{}
		resp.Diagnostics.Append(plan.PoolSelector.ElementsAs(ctx, &labels, false)...)
		payload["pool_selector"] = map[string]any{"match_labels": labels}
	}
	if !plan.Build.IsNull() {
		payload["build"] = buildPayload(ctx, plan.Build, &resp.Diagnostics)
	}
	if !plan.TopologySpread.IsNull() {
		var spread topologySpreadModel
		resp.Diagnostics.Append(plan.TopologySpread.As(ctx, &spread, basetypes.ObjectAsOptions{})...)
		payload["topology_spread"] = map[string]any{
			"max_skew":           spread.MaxSkew.ValueInt64(),
			"when_unsatisfiable": spread.WhenUnsatisfiable.ValueString(),
		}
	}
	key := createMutationKey(&resp.Diagnostics, "vappcloud_application_instance.create")
	if resp.Diagnostics.HasError() {
		return
	}
	var result client.Mutation[client.ApplicationInstance]
	err := r.client.Do(ctx, http.MethodPost, "/v1/application-instances", payload, &result, key)
	if err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "create", err)
		return
	}
	if !completeMutation(ctx, r.client, &result, timeout,
		func(application client.ApplicationInstance) string { return application.ID },
		func(id string) string { return "/v1/application-instances/" + client.Escape(id) },
		&resp.Diagnostics,
	) {
		keepFailedCreate(ctx, &resp.State, &result, func(application client.ApplicationInstance) string { return application.ID }, plan.AccountID, &resp.Diagnostics)
		return
	}
	applicationToState(result.Resource, &plan, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, plan.ID.ValueString(), plan.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *applicationInstanceResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state applicationInstanceResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	setResourceIdentity(ctx, resp.Identity, state.ID.ValueString(), state.AccountID.ValueString(), &resp.Diagnostics)
	var instance client.ApplicationInstance
	if !readResource(ctx, r.client, "/v1/application-instances/"+client.Escape(state.ID.ValueString()), &instance, &resp.State, &resp.Diagnostics) {
		return
	}
	applicationToState(instance, &state, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	setResourceIdentity(ctx, resp.Identity, state.ID.ValueString(), state.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *applicationInstanceResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan applicationInstanceResourceModel
	var state applicationInstanceResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	timeout := updateTimeout(ctx, plan.Timeouts, operationTimeout, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	_, secretIDs := applicationPlanValues(ctx, plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	// The API refuses to mix metadata, the shared template (cpu/memory) and
	// replica count in one PATCH, so each changed group is its own mutation.
	var groups []applicationUpdateGroup
	if !plan.Name.Equal(state.Name) || !plan.Description.Equal(state.Description) || !plan.SecretIDs.Equal(state.SecretIDs) {
		groups = append(groups, applicationUpdateGroup{"metadata", map[string]any{
			"name": plan.Name.ValueString(), "description": plan.Description.ValueString(), "secret_ids": secretIDs,
		}})
	}
	// After import the API has not told us cpu/memory (state is null): adopt the
	// configuration instead of rolling the template.
	importedTemplate := state.CPUCores.IsNull() && state.MemoryMB.IsNull()
	if !importedTemplate && (!plan.CPUCores.Equal(state.CPUCores) || !plan.MemoryMB.Equal(state.MemoryMB)) {
		groups = append(groups, applicationUpdateGroup{"template", map[string]any{
			"cpu_cores": plan.CPUCores.ValueFloat64(), "memory_mb": plan.MemoryMB.ValueInt64(),
		}})
	}
	if !plan.Replicas.Equal(state.Replicas) {
		groups = append(groups, applicationUpdateGroup{"replicas", map[string]any{"replica_count": plan.Replicas.ValueInt64()}})
	}
	id := state.ID.ValueString()
	version := client.Version(state.ResourceVersion.ValueInt64())
	var result client.Mutation[client.ApplicationInstance]
	result.Resource.ID = id
	settled := r.settlePausedUpdate(ctx, id, plan, timeout, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if settled != nil {
		version = settled.ResourceVersion
		if runsTemplate(*settled, plan) {
			groups = slices.DeleteFunc(groups, func(group applicationUpdateGroup) bool { return group.name == "template" })
		}
	}
	for _, group := range groups {
		result = client.Mutation[client.ApplicationInstance]{}
		mutate := func(version client.Version) error {
			payload := map[string]any{"resource_version": version}
			for k, v := range group.fields {
				payload[k] = v
			}
			key := mutationKey(&resp.Diagnostics, "vappcloud_application_instance.update."+group.name, id, payload)
			if resp.Diagnostics.HasError() {
				return errors.New("unable to derive idempotency key")
			}
			return r.client.Do(ctx, http.MethodPatch, "/v1/application-instances/"+client.Escape(id), payload, &result, key)
		}
		err := mutateWithVersionRetry(version, func() (client.Version, error) {
			var current client.ApplicationInstance
			err := r.client.Do(ctx, http.MethodGet, "/v1/application-instances/"+client.Escape(id), nil, &current, "")
			return current.ResourceVersion, err
		}, mutate)
		if err != nil {
			addMutationDiagnostic(&resp.Diagnostics, "update ("+group.name+")", err)
			return
		}
		if !completeMutation(ctx, r.client, &result, timeout,
			func(application client.ApplicationInstance) string { return application.ID },
			applicationPath, &resp.Diagnostics, r.updateNotPaused(id),
		) {
			return
		}
		version = result.Resource.ResourceVersion
	}
	if len(groups) == 0 {
		if err := r.client.Do(ctx, http.MethodGet, "/v1/application-instances/"+client.Escape(id), nil, &result.Resource, ""); err != nil {
			resp.Diagnostics.AddError("Unable to read VAppCloud resource", err.Error())
			return
		}
	}
	applicationToState(result.Resource, &plan, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, plan.ID.ValueString(), plan.AccountID.ValueString(), &resp.Diagnostics)
}

type applicationUpdateGroup struct {
	name   string
	fields map[string]any
}

func (r *applicationInstanceResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state applicationInstanceResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	timeout := deleteTimeout(ctx, state.Timeouts, operationTimeout, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	var result client.Mutation[client.ApplicationInstance]
	id := state.ID.ValueString()
	mutate := func(version client.Version) error {
		payload := map[string]any{"resource_version": version}
		key := mutationKey(&resp.Diagnostics, "vappcloud_application_instance.delete", id, payload)
		if resp.Diagnostics.HasError() {
			return errors.New("unable to derive idempotency key")
		}
		endpoint := "/v1/application-instances/" + client.Escape(id) +
			"?resource_version=" + strconv.FormatInt(version.Int64(), 10)
		return r.client.Do(ctx, http.MethodDelete, endpoint, nil, &result, key)
	}
	err := mutateWithVersionRetry(client.Version(state.ResourceVersion.ValueInt64()), func() (client.Version, error) {
		var current client.ApplicationInstance
		err := r.client.Do(ctx, http.MethodGet, "/v1/application-instances/"+client.Escape(id), nil, &current, "")
		return current.ResourceVersion, err
	}, mutate)
	if client.IsNotFound(err) {
		return
	}
	if err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "delete", err)
		return
	}
	_, _ = waitMutation(ctx, r.client, result.Operation, result.OperationID, timeout, &resp.Diagnostics)
}

func (r *applicationInstanceResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	parts := strings.Split(req.ID, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		resp.Diagnostics.AddError("Invalid application import identifier", "Expected <account_id>/<application_instance_id>.")
		return
	}
	var application client.ApplicationInstance
	if err := r.client.Do(ctx, http.MethodGet, "/v1/application-instances/"+client.Escape(parts[1]), nil, &application, ""); err != nil {
		resp.Diagnostics.AddError("Unable to import application instance", err.Error())
		return
	}
	if application.AccountID != parts[0] {
		resp.Diagnostics.AddError(
			"Application account mismatch",
			fmt.Sprintf("Application instance %s belongs to account %s, not %s.", parts[1], application.AccountID, parts[0]),
		)
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), parts[1])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), parts[0])...)
}

func applicationPlanValues(
	ctx context.Context,
	plan applicationInstanceResourceModel,
	diagnostics *diag.Diagnostics,
) (client.ApplicationSource, []string) {
	var sourceModelValue sourceModel
	diagnostics.Append(plan.Source.As(ctx, &sourceModelValue, basetypes.ObjectAsOptions{})...)
	source := client.ApplicationSource{
		Kind:               sourceModelValue.Kind.ValueString(),
		MarketplaceAppID:   sourceModelValue.MarketplaceApplicationID.ValueString(),
		MarketplaceVersion: sourceModelValue.MarketplaceVersionID.ValueString(),
		GitHubConnectionID: sourceModelValue.GitHubConnectionID.ValueString(),
		Repository:         sourceModelValue.Repository.ValueString(),
		Ref:                sourceModelValue.Ref.ValueString(),
	}
	secretValues := []string{}
	if !plan.SecretIDs.IsNull() && !plan.SecretIDs.IsUnknown() {
		diagnostics.Append(plan.SecretIDs.ElementsAs(ctx, &secretValues, false)...)
	}
	return source, secretValues
}

func applicationToState(instance client.ApplicationInstance, state *applicationInstanceResourceModel, diagnostics interface {
	Append(...diag.Diagnostic)
}) {
	state.ID = types.StringValue(instance.ID)
	state.NumericID = types.Int64Null()
	if instance.NumericID > 0 {
		state.NumericID = types.Int64Value(instance.NumericID)
	}
	state.AccountID = types.StringValue(instance.AccountID)
	state.Name = types.StringValue(instance.Name)
	if state.Description.IsNull() && instance.Description == "" {
		state.Description = types.StringNull()
	} else {
		state.Description = types.StringValue(instance.Description)
	}
	source, diags := types.ObjectValue(sourceAttributeTypes, map[string]attr.Value{
		"kind":                       types.StringValue(instance.Source.Kind),
		"marketplace_application_id": stringOrNull(instance.Source.MarketplaceAppID),
		"marketplace_version_id":     stringOrNull(instance.Source.MarketplaceVersion),
		"github_connection_id":       stringOrNull(instance.Source.GitHubConnectionID),
		"repository":                 stringOrNull(instance.Source.Repository),
		"ref":                        stringOrNull(instance.Source.Ref),
	})
	diagnostics.Append(diags...)
	state.Source = source
	placementValues := make([]attr.Value, 0, len(instance.Placements))
	for _, placement := range instance.Placements {
		object, objectDiags := types.ObjectValue(placementAttributeTypes, map[string]attr.Value{
			"vmm_id":        types.StringValue(placement.VMMID),
			"replica_count": types.Int64Value(placement.ReplicaCount),
		})
		diagnostics.Append(objectDiags...)
		placementValues = append(placementValues, object)
	}
	placements, placementDiags := types.ListValue(types.ObjectType{AttrTypes: placementAttributeTypes}, placementValues)
	diagnostics.Append(placementDiags...)
	state.Placements = placements
	secretValues := make([]attr.Value, 0, len(instance.SecretIDs))
	for _, id := range instance.SecretIDs {
		secretValues = append(secretValues, types.StringValue(id))
	}
	if state.SecretIDs.IsNull() && len(secretValues) == 0 {
		state.SecretIDs = types.SetNull(types.StringType)
	} else {
		secrets, secretDiags := types.SetValue(types.StringType, secretValues)
		diagnostics.Append(secretDiags...)
		state.SecretIDs = secrets
	}
	installIntentToState(instance, state, diagnostics)
	state.State = types.StringValue(instance.State)
	if pausedRollout(instance) != nil {
		state.State = types.StringValue(applicationUpdatePaused)
	}
	state.ReadyReplicas = types.Int64Value(instance.ReadyReplicas)
	if state.Replicas.IsNull() {
		state.Replicas = types.Int64Value(instance.DesiredReplicas)
	}
	state.DesiredReplicas = types.Int64Value(instance.DesiredReplicas)
	state.LoadBalancingPolicy = types.StringValue(instance.LoadBalancingPolicy)
	state.ResourceVersion = types.Int64Value(instance.ResourceVersion.Int64())
	state.OperationStatus = types.StringValue(instance.Operation.State)
	state.OperationID = types.StringValue(instance.Operation.ID)
	state.CorrelationID = types.StringValue(instance.Operation.CorrelationID)
	state.CreatedAt = formatRFC3339(instance.CreatedAt)
	state.UpdatedAt = formatRFC3339(instance.UpdatedAt)
}

// installIntentToState fills install attributes that are null in state (an
// import) from the install intent the API returns. Configured values are
// kept: they only change through replacement or their own update path, and
// the API reports topology_spread with defaults applied, so a spread equal to
// the default (max_skew 1, DO_NOT_SCHEDULE) stays null for a config without
// one. APIs that predate the intent return none and leave state as it is.
func installIntentToState(instance client.ApplicationInstance, state *applicationInstanceResourceModel, diagnostics interface {
	Append(...diag.Diagnostic)
}) {
	if state.Type.IsNull() && instance.Type != "" {
		state.Type = types.StringValue(instance.Type)
	}
	if state.CPUCores.IsNull() && instance.CPUCores > 0 {
		state.CPUCores = types.Float64Value(instance.CPUCores)
	}
	if state.MemoryMB.IsNull() && instance.MemoryMB.Int64() > 0 {
		state.MemoryMB = types.Int64Value(instance.MemoryMB.Int64())
	}
	if state.Pool.IsNull() && state.PoolSelector.IsNull() {
		switch {
		case instance.Pool != "":
			state.Pool = types.StringValue(instance.Pool)
		case instance.PoolSelector != nil && len(instance.PoolSelector.MatchLabels) > 0:
			labels, diags := types.MapValueFrom(context.Background(), types.StringType, instance.PoolSelector.MatchLabels)
			diagnostics.Append(diags...)
			state.PoolSelector = labels
		}
	}
	if state.Build.IsNull() {
		state.Build = buildFromAPI(instance.Build, diagnostics)
	}
	if spread := instance.TopologySpread; state.TopologySpread.IsNull() && spread != nil {
		maxSkew, policy := spread.MaxSkew, spread.WhenUnsatisfiable
		if maxSkew == 0 {
			maxSkew = 1
		}
		if policy == "" || policy == "TOPOLOGY_SPREAD_POLICY_UNSPECIFIED" {
			policy = "DO_NOT_SCHEDULE"
		}
		if maxSkew != 1 || policy != "DO_NOT_SCHEDULE" {
			object, diags := types.ObjectValue(topologySpreadAttributeTypes, map[string]attr.Value{
				"max_skew":           types.Int64Value(maxSkew),
				"when_unsatisfiable": types.StringValue(policy),
			})
			diagnostics.Append(diags...)
			state.TopologySpread = object
		}
	}
}

var topologySpreadAttributeTypes = map[string]attr.Type{
	"max_skew":           types.Int64Type,
	"when_unsatisfiable": types.StringType,
}

func stringOrNull(value string) types.String {
	if value == "" {
		return types.StringNull()
	}
	return types.StringValue(value)
}

var (
	_ resource.Resource                   = &applicationInstanceResource{}
	_ resource.ResourceWithConfigure      = &applicationInstanceResource{}
	_ resource.ResourceWithIdentity       = &applicationInstanceResource{}
	_ resource.ResourceWithImportState    = &applicationInstanceResource{}
	_ resource.ResourceWithModifyPlan     = &applicationInstanceResource{}
	_ resource.ResourceWithValidateConfig = &applicationInstanceResource{}
)

// keepPlacementsUnlessMoved keeps the known placements from state when nothing
// that decides replica placement changes (replicas, pool, pool_selector,
// topology_spread; a value still null in state, as after import, is not a change). Otherwise a metadata-only update (description, secrets)
// made placements unknown, and anything referencing them, such as a security
// group attachment's vmm_id, was needlessly replaced.
type keepPlacementsUnlessMoved struct{}

func (keepPlacementsUnlessMoved) Description(context.Context) string {
	return "Keeps placements from state unless replicas, pool, pool_selector or topology_spread change."
}

func (m keepPlacementsUnlessMoved) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (keepPlacementsUnlessMoved) PlanModifyList(ctx context.Context, req planmodifier.ListRequest, resp *planmodifier.ListResponse) {
	if req.StateValue.IsNull() || !req.PlanValue.IsUnknown() || req.Plan.Raw.IsNull() {
		return
	}
	for _, name := range []string{"replicas", "pool", "pool_selector", "topology_spread"} {
		var planned, current attr.Value
		if diags := req.Plan.GetAttribute(ctx, path.Root(name), &planned); diags.HasError() {
			return
		}
		if diags := req.State.GetAttribute(ctx, path.Root(name), &current); diags.HasError() {
			return
		}
		if planned == nil || planned.IsUnknown() {
			return
		}
		// Null in state means not yet known (after import the API does not echo
		// the install intent), so adopting the configuration does not move replicas.
		if current == nil || current.IsNull() {
			continue
		}
		if !planned.Equal(current) {
			return
		}
	}
	resp.PlanValue = req.StateValue
}
