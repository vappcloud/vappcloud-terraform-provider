package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/float64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/float64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

type nodePoolResource struct{ resourceBase }

type nodePoolResourceModel struct {
	ID                      types.String               `tfsdk:"id"`
	AccountID               types.String               `tfsdk:"account_id"`
	Name                    types.String               `tfsdk:"name"`
	Template                *nodePoolTemplateModel     `tfsdk:"template"`
	Zones                   types.Set                  `tfsdk:"zones"`
	Requirements            []nodePoolRequirementModel `tfsdk:"requirement"`
	MinMembers              types.Int64                `tfsdk:"min_members"`
	MaxMembers              types.Int64                `tfsdk:"max_members"`
	CPULimit                types.Float64              `tfsdk:"cpu_limit"`
	MemoryLimitMB           types.Int64                `tfsdk:"memory_limit_mb"`
	ConsolidateAfterSeconds types.Int64                `tfsdk:"consolidate_after_seconds"`
	DisruptionBudget        types.Int64                `tfsdk:"disruption_budget"`
	Labels                  types.Map                  `tfsdk:"labels"`
	Cordoned                types.Bool                 `tfsdk:"cordoned"`
	ResourceVersion         types.String               `tfsdk:"resource_version"`
	LimitReason             types.String               `tfsdk:"limit_reason"`
	CreatedAt               types.String               `tfsdk:"created_at"`
	Members                 types.List                 `tfsdk:"members"`
	ZoneStatuses            types.List                 `tfsdk:"zone_statuses"`
	Timeouts                operationTimeouts          `tfsdk:"timeouts"`
}

type nodePoolTemplateModel struct {
	Capacity    types.String         `tfsdk:"capacity"`
	Size        types.String         `tfsdk:"size"`
	Arch        types.String         `tfsdk:"arch"`
	Image       *nodePoolImageModel  `tfsdk:"image"`
	CustomShape *nodePoolCustomShape `tfsdk:"custom_shape"`
}

type nodePoolImageModel struct {
	Name     types.String `tfsdk:"name"`
	Revision types.Int64  `tfsdk:"revision"`
}

type nodePoolCustomShape struct {
	CPUCores     types.Float64 `tfsdk:"cpu_cores"`
	MemoryMB     types.Int64   `tfsdk:"memory_mb"`
	DiskMB       types.Int64   `tfsdk:"disk_mb"`
	Architecture types.String  `tfsdk:"architecture"`
}

type nodePoolRequirementModel struct {
	Label  types.String `tfsdk:"label"`
	Values types.Set    `tfsdk:"values"`
}

var nodePoolMemberAttributeTypes = map[string]attr.Type{
	"id":        types.StringType,
	"vmm_id":    types.StringType,
	"device_id": types.Int64Type,
	"zone_id":   types.Int64Type,
}

var nodePoolZoneStatusAttributeTypes = map[string]attr.Type{
	"zone_id": types.Int64Type,
	"name":    types.StringType,
	"ready":   types.Int64Type,
	"wanted":  types.Int64Type,
	"reason":  types.StringType,
}

const nodePoolDeleteTimeout = 30 * time.Minute

// Pool and label rules mirror apps/vmm node-pool-intent.ts and pool-image.ts.
var (
	labelKeyPattern   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_./-]{0,127}$`)
	nodePoolImageName = regexp.MustCompile(`^[A-Za-z0-9 ._-]{1,100}$`)
)

func NewNodePoolResource() resource.Resource { return &nodePoolResource{} }

func (r *nodePoolResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_node_pool"
}

func (r *nodePoolResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	keepInt := []planmodifier.Int64{int64planmodifier.UseStateForUnknown()}
	labelKey := stringvalidator.RegexMatches(labelKeyPattern, "must start with a letter or digit and use letters, digits, '_', '.', '/' or '-' (max 128)")
	resp.Schema = schema.Schema{
		MarkdownDescription: "An account-scoped node pool: capacity that application instances install onto " +
			"(`vappcloud_application_instance.pool`). A `digitalocean` pool launches its own droplets through the " +
			"organization's connected DigitalOcean connection, up to `max_members`; a `self_hosted` pool adds VMMs " +
			"to enrolled on-prem devices that match every `requirement`.",
		Attributes: map[string]schema.Attribute{
			"id":         computedID(),
			"account_id": immutableString("Owning account ID (for example `acc_...`). Changing it replaces the pool."),
			"name": schema.StringAttribute{
				Required: true, MarkdownDescription: "Pool name, unique within the account. Applications target it by name.",
				Validators: []validator.String{stringvalidator.LengthBetween(1, 128)},
			},
			"template": schema.SingleNestedAttribute{
				Required: true, MarkdownDescription: "Machine template for pool members.",
				Attributes: map[string]schema.Attribute{
					"capacity": schema.StringAttribute{
						Required: true, PlanModifiers: replace,
						MarkdownDescription: "`digitalocean` or `self_hosted`. Changing it replaces the pool.",
						Validators:          []validator.String{stringvalidator.OneOf("digitalocean", "self_hosted")},
					},
					"size": schema.StringAttribute{
						Required: true,
						MarkdownDescription: "`digitalocean`: a DigitalOcean plan slug (for example `s-2vcpu-4gb-intel`). " +
							"`self_hosted`: a VMM size such as `vmm.g.medium`, or `custom` with `custom_shape`.",
						Validators: []validator.String{stringvalidator.LengthBetween(1, 128)},
					},
					"arch": schema.StringAttribute{
						Optional: true, Computed: true,
						PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplaceIfConfigured(), stringplanmodifier.UseStateForUnknown()},
						MarkdownDescription: "`x86_64` (default; required for `digitalocean`) or `aarch64`.",
						Validators:          []validator.String{stringvalidator.OneOf("x86_64", "aarch64")},
					},
					"image": schema.SingleNestedAttribute{
						Required: true,
						MarkdownDescription: "Named account image in state locked or sealed. `vapp-default` " +
							"(`vapp-default-aarch64`) is the platform default.",
						Attributes: map[string]schema.Attribute{
							"name": schema.StringAttribute{
								Required: true,
								Validators: []validator.String{stringvalidator.RegexMatches(nodePoolImageName,
									"must be 1-100 letters, digits, spaces, '.', '_' or '-'")},
							},
							"revision": schema.Int64Attribute{
								Optional: true, MarkdownDescription: "Pin an image revision. Omitted: follow the latest.",
								Validators: []validator.Int64{int64validator.AtLeast(1)},
							},
						},
					},
					"custom_shape": schema.SingleNestedAttribute{
						Optional: true, MarkdownDescription: "Machine shape; only for `self_hosted` with size `custom`.",
						Attributes: map[string]schema.Attribute{
							"cpu_cores":    schema.Float64Attribute{Required: true, Validators: []validator.Float64{float64validator.AtLeast(0.01)}},
							"memory_mb":    schema.Int64Attribute{Required: true, Validators: []validator.Int64{int64validator.AtLeast(1)}},
							"disk_mb":      schema.Int64Attribute{Required: true, Validators: []validator.Int64{int64validator.AtLeast(1)}},
							"architecture": schema.StringAttribute{Required: true, Validators: []validator.String{stringvalidator.OneOf("x86_64", "aarch64")}},
						},
					},
				},
			},
			"zones": schema.SetAttribute{
				Optional: true, ElementType: types.Int64Type,
				MarkdownDescription: "Zone IDs to use. Omitted: every compatible zone (cloud zones for `digitalocean`, on-prem for `self_hosted`).",
				Validators:          []validator.Set{setvalidator.ValueInt64sAre(int64validator.AtLeast(1))},
			},
			"requirement": schema.ListNestedAttribute{
				Optional: true, MarkdownDescription: "`self_hosted` only: device label requirements; a device matches when its label has one of `values`.",
				Validators: []validator.List{listvalidator.SizeAtMost(64)},
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"label": schema.StringAttribute{Required: true, Validators: []validator.String{labelKey}},
					"values": schema.SetAttribute{
						Required: true, ElementType: types.StringType,
						Validators: []validator.Set{setvalidator.SizeAtLeast(1), setvalidator.ValueStringsAre(stringvalidator.LengthBetween(0, 255))},
					},
				}},
			},
			"min_members": schema.Int64Attribute{
				Optional: true, Computed: true, PlanModifiers: keepInt,
				MarkdownDescription: "Minimum members (API default 0).", Validators: []validator.Int64{int64validator.AtLeast(0)},
			},
			"max_members": schema.Int64Attribute{
				Optional: true, Computed: true, PlanModifiers: keepInt,
				MarkdownDescription: "Maximum members (API default 1).", Validators: []validator.Int64{int64validator.AtLeast(0)},
			},
			"cpu_limit": schema.Float64Attribute{
				Optional: true, Computed: true, PlanModifiers: []planmodifier.Float64{float64planmodifier.UseStateForUnknown()},
				MarkdownDescription: "Total CPU cores across members.", Validators: []validator.Float64{float64validator.AtLeast(0.01)},
			},
			"memory_limit_mb": schema.Int64Attribute{
				Optional: true, Computed: true, PlanModifiers: keepInt,
				MarkdownDescription: "Total memory in MiB across members.", Validators: []validator.Int64{int64validator.AtLeast(1)},
			},
			"consolidate_after_seconds": schema.Int64Attribute{
				Optional: true, Computed: true, PlanModifiers: keepInt,
				MarkdownDescription: "Seconds an underused member stays eligible before consolidation (API default 900).",
				Validators:          []validator.Int64{int64validator.AtLeast(0)},
			},
			"disruption_budget": schema.Int64Attribute{
				Optional: true, Computed: true, PlanModifiers: keepInt,
				MarkdownDescription: "Maximum concurrent planned disruptions (API default 1).",
				Validators:          []validator.Int64{int64validator.AtLeast(0)},
			},
			"labels": schema.MapAttribute{
				Optional: true, ElementType: types.StringType,
				MarkdownDescription: "Pool labels for `pool_selector`. Keys under `vapp.io/` are reserved.",
				Validators: []validator.Map{mapvalidator.SizeAtMost(64), mapvalidator.KeysAre(labelKey),
					mapvalidator.ValueStringsAre(stringvalidator.LengthBetween(0, 255))},
			},
			"cordoned": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(false),
				MarkdownDescription: "Stop new placements on the pool.",
			},
			"resource_version": schema.StringAttribute{
				Computed: true, MarkdownDescription: "Optimistic concurrency version. It also advances in the background while the pool qualifies.",
			},
			"limit_reason": computedString("Why the pool cannot grow right now (for example while its machine template qualifies)."),
			"created_at":   computedString("Creation timestamp."),
			"members": schema.ListNestedAttribute{
				Computed: true, MarkdownDescription: "Current pool members.",
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"id":        schema.StringAttribute{Computed: true},
					"vmm_id":    schema.StringAttribute{Computed: true},
					"device_id": schema.Int64Attribute{Computed: true},
					"zone_id":   schema.Int64Attribute{Computed: true},
				}},
			},
			"zone_statuses": schema.ListNestedAttribute{
				Computed: true, MarkdownDescription: "Per-zone member counts and, while short, the reason (for example a member still provisioning).",
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"zone_id": schema.Int64Attribute{Computed: true},
					"name":    schema.StringAttribute{Computed: true},
					"ready":   schema.Int64Attribute{Computed: true},
					"wanted":  schema.Int64Attribute{Computed: true},
					"reason":  schema.StringAttribute{Computed: true},
				}},
			},
			"timeouts": timeoutAttributes(ctx, nodePoolDeleteTimeout),
		},
	}
}

func (r *nodePoolResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

func (r *nodePoolResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config nodePoolResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() || config.Template == nil || config.Template.Capacity.IsUnknown() {
		return
	}
	t := config.Template
	switch t.Capacity.ValueString() {
	case "digitalocean":
		if len(config.Requirements) > 0 {
			resp.Diagnostics.AddAttributeError(path.Root("requirement"), "Requirements not supported",
				"requirement applies only to self_hosted pools; a digitalocean pool launches its own droplets.")
		}
		if !t.Arch.IsNull() && !t.Arch.IsUnknown() && t.Arch.ValueString() != "x86_64" {
			resp.Diagnostics.AddAttributeError(path.Root("template").AtName("arch"), "Unsupported architecture",
				"digitalocean pools are x86_64.")
		}
		if t.CustomShape != nil {
			resp.Diagnostics.AddAttributeError(path.Root("template").AtName("custom_shape"), "custom_shape not supported",
				"custom_shape applies only to self_hosted pools with size custom.")
		}
	case "self_hosted":
		if !t.Size.IsUnknown() && (t.Size.ValueString() == "custom") != (t.CustomShape != nil) {
			resp.Diagnostics.AddAttributeError(path.Root("template").AtName("custom_shape"), "custom_shape mismatch",
				"Set custom_shape exactly when size is custom.")
		}
	}
	if !config.Labels.IsNull() && !config.Labels.IsUnknown() {
		for key := range config.Labels.Elements() {
			if strings.HasPrefix(key, "vapp.io/") {
				resp.Diagnostics.AddAttributeError(path.Root("labels"), "Reserved label key",
					fmt.Sprintf("Label %q uses the reserved vapp.io/ prefix.", key))
			}
		}
	}
	if !config.MinMembers.IsNull() && !config.MinMembers.IsUnknown() && !config.MaxMembers.IsNull() &&
		!config.MaxMembers.IsUnknown() && config.MinMembers.ValueInt64() > config.MaxMembers.ValueInt64() {
		resp.Diagnostics.AddAttributeError(path.Root("min_members"), "Invalid member limits", "min_members must not exceed max_members.")
	}
}

// nodePoolIntent renders the full pool intent. Update is a full replacement on
// the API side, so create and update send the same document.
func nodePoolIntent(ctx context.Context, plan nodePoolResourceModel, diagnostics *diag.Diagnostics) map[string]any {
	t := plan.Template
	image := map[string]any{"name": t.Image.Name.ValueString()}
	if known(t.Image.Revision) {
		image["revision"] = t.Image.Revision.ValueInt64()
	}
	template := map[string]any{"capacity": t.Capacity.ValueString(), "size": t.Size.ValueString(), "image": image}
	if !t.Arch.IsNull() && !t.Arch.IsUnknown() {
		template["arch"] = t.Arch.ValueString()
	}
	if s := t.CustomShape; s != nil {
		template["custom_shape"] = map[string]any{
			"cpu_cores": s.CPUCores.ValueFloat64(), "memory_mb": s.MemoryMB.ValueInt64(),
			"disk_mb": s.DiskMB.ValueInt64(), "architecture": s.Architecture.ValueString(),
		}
	}
	zones := []int64{}
	if !plan.Zones.IsNull() && !plan.Zones.IsUnknown() {
		diagnostics.Append(plan.Zones.ElementsAs(ctx, &zones, false)...)
	}
	sort.Slice(zones, func(i, j int) bool { return zones[i] < zones[j] })
	requirements := []map[string]any{}
	for _, requirement := range plan.Requirements {
		values := []string{}
		diagnostics.Append(requirement.Values.ElementsAs(ctx, &values, false)...)
		sort.Strings(values)
		requirements = append(requirements, map[string]any{"label": requirement.Label.ValueString(), "values": values})
	}
	labels := map[string]string{}
	if !plan.Labels.IsNull() && !plan.Labels.IsUnknown() {
		diagnostics.Append(plan.Labels.ElementsAs(ctx, &labels, false)...)
	}
	limits := map[string]any{}
	if known(plan.MinMembers) {
		limits["min"] = plan.MinMembers.ValueInt64()
	}
	if known(plan.MaxMembers) {
		limits["max"] = plan.MaxMembers.ValueInt64()
	}
	if !plan.CPULimit.IsNull() && !plan.CPULimit.IsUnknown() {
		limits["cpu"] = plan.CPULimit.ValueFloat64()
	}
	if known(plan.MemoryLimitMB) {
		limits["memory"] = plan.MemoryLimitMB.ValueInt64()
	}
	disruption := map[string]any{}
	if known(plan.ConsolidateAfterSeconds) {
		disruption["consolidate_after"] = plan.ConsolidateAfterSeconds.ValueInt64()
	}
	if known(plan.DisruptionBudget) {
		disruption["budget"] = plan.DisruptionBudget.ValueInt64()
	}
	return map[string]any{
		"account_id": plan.AccountID.ValueString(), "name": plan.Name.ValueString(), "template": template,
		"zones": zones, "requirements": requirements, "labels": labels, "limits": limits, "disruption": disruption,
	}
}

func known(v types.Int64) bool { return !v.IsNull() && !v.IsUnknown() }

func (r *nodePoolResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan nodePoolResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	payload := nodePoolIntent(ctx, plan, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_node_pool.create")
	if resp.Diagnostics.HasError() {
		return
	}
	payload["idempotency_key"] = key
	var pool client.NodePool
	if err := r.client.Do(ctx, http.MethodPost, "/v2/node-pools", payload, &pool, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "create node pool", err)
		return
	}
	if plan.Cordoned.ValueBool() {
		pool, _ = r.action(ctx, plan.AccountID.ValueString(), pool, "cordon", &resp.Diagnostics)
	}
	nodePoolToState(pool, &plan, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, pool.ID, plan.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *nodePoolResource) get(ctx context.Context, accountID, id string, out *client.NodePool) error {
	return r.client.Do(ctx, http.MethodGet, "/v2/node-pools/"+client.Escape(id)+"?account_id="+url.QueryEscape(accountID), nil, out, "")
}

func (r *nodePoolResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state nodePoolResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	setResourceIdentity(ctx, resp.Identity, state.ID.ValueString(), state.AccountID.ValueString(), &resp.Diagnostics)
	var pool client.NodePool
	err := r.get(ctx, state.AccountID.ValueString(), state.ID.ValueString(), &pool)
	if client.IsNotFound(err) || (err == nil && pool.Deleting) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to read node pool", err.Error())
		return
	}
	nodePoolToState(pool, &state, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	setResourceIdentity(ctx, resp.Identity, pool.ID, state.AccountID.ValueString(), &resp.Diagnostics)
}

// withFreshVersion re-reads the pool before a mutation: resource_version also
// advances in the background while the pool qualifies its template.
func (r *nodePoolResource) withFreshVersion(ctx context.Context, accountID, id string, mutate func(client.Version) error) error {
	for attempt := 0; ; attempt++ {
		var current client.NodePool
		if err := r.get(ctx, accountID, id, &current); err != nil {
			return err
		}
		err := mutate(current.ResourceVersion)
		if !client.IsVersionConflict(err) || attempt == 2 {
			return err
		}
	}
}

func (r *nodePoolResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state nodePoolResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	accountID, id := state.AccountID.ValueString(), state.ID.ValueString()
	intent := nodePoolIntent(ctx, plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	var pool client.NodePool
	err := r.withFreshVersion(ctx, accountID, id, func(version client.Version) error {
		payload := map[string]any{"id": id, "resource_version": strconv.FormatInt(version.Int64(), 10)}
		for k, v := range intent {
			payload[k] = v
		}
		key := createMutationKey(&resp.Diagnostics, "vappcloud_node_pool.update")
		payload["idempotency_key"] = key
		return r.client.Do(ctx, http.MethodPatch, "/v2/node-pools/"+client.Escape(id), payload, &pool, key)
	})
	if err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "update node pool", err)
		return
	}
	if plan.Cordoned.ValueBool() != pool.Cordoned {
		action := "uncordon"
		if plan.Cordoned.ValueBool() {
			action = "cordon"
		}
		pool, _ = r.action(ctx, accountID, pool, action, &resp.Diagnostics)
	}
	nodePoolToState(pool, &plan, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, id, accountID, &resp.Diagnostics)
}

func (r *nodePoolResource) action(ctx context.Context, accountID string, pool client.NodePool, action string, diagnostics *diag.Diagnostics) (client.NodePool, bool) {
	var out client.NodePool
	err := r.withFreshVersion(ctx, accountID, pool.ID, func(version client.Version) error {
		key := createMutationKey(diagnostics, "vappcloud_node_pool."+action)
		body := map[string]any{"id": pool.ID, "account_id": accountID,
			"resource_version": strconv.FormatInt(version.Int64(), 10), "idempotency_key": key}
		return r.client.Do(ctx, http.MethodPost, "/v2/node-pools/"+client.Escape(pool.ID)+":"+action, body, &out, key)
	})
	if err != nil {
		addMutationDiagnostic(diagnostics, action+" node pool", err)
		return pool, false
	}
	return out, true
}

func (r *nodePoolResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state nodePoolResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	timeout := deleteTimeout(ctx, state.Timeouts, nodePoolDeleteTimeout, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	accountID, id := state.AccountID.ValueString(), state.ID.ValueString()
	deadline := time.Now().Add(timeout)
	delay := time.Second
	wait := func() bool {
		select {
		case <-ctx.Done():
			resp.Diagnostics.AddError("Node pool deletion interrupted", ctx.Err().Error())
			return false
		case <-time.After(delay):
		}
		delay = min(delay*2, 15*time.Second)
		return true
	}
	for {
		err := r.withFreshVersion(ctx, accountID, id, func(version client.Version) error {
			key := createMutationKey(&resp.Diagnostics, "vappcloud_node_pool.delete")
			query := url.Values{"account_id": {accountID}, "resource_version": {strconv.FormatInt(version.Int64(), 10)}, "idempotency_key": {key}}
			return r.client.Do(ctx, http.MethodDelete, "/v2/node-pools/"+client.Escape(id)+"?"+query.Encode(), nil, nil, key)
		})
		if client.IsNotFound(err) {
			return
		}
		// Refused while an application's install intent, reservation or
		// operation still references the pool. Deleting the app in the same
		// apply releases them shortly after, so keep trying until the timeout.
		if client.IsFailedPrecondition(err) && time.Now().Before(deadline) {
			if !wait() {
				return
			}
			continue
		}
		if err != nil {
			addMutationDiagnostic(&resp.Diagnostics, "delete node pool", err)
			return
		}
		break
	}
	// Members retire asynchronously; the pool reads NOT_FOUND once they are gone.
	delay = time.Second
	for {
		var pool client.NodePool
		err := r.get(ctx, accountID, id, &pool)
		if client.IsNotFound(err) {
			return
		}
		if err != nil {
			resp.Diagnostics.AddError("Unable to confirm node pool deletion", err.Error())
			return
		}
		if time.Now().After(deadline) {
			resp.Diagnostics.AddError("Timed out deleting node pool",
				fmt.Sprintf("Node pool %s still has %d member(s) retiring.", id, len(pool.Members)))
			return
		}
		if !wait() {
			return
		}
	}
}

func (r *nodePoolResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	accountID, poolID, ok := compositeImportID(req.ID, "node pool", &resp.Diagnostics)
	if !ok {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), poolID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
	setResourceIdentity(ctx, resp.Identity, poolID, accountID, &resp.Diagnostics)
}

func nodePoolToState(pool client.NodePool, state *nodePoolResourceModel, diagnostics *diag.Diagnostics) {
	state.ID = types.StringValue(pool.ID)
	// account_id stays as configured: the view may carry the internal number.
	state.Name = types.StringValue(pool.Name)
	t := pool.Template
	template := &nodePoolTemplateModel{
		Capacity: types.StringValue(t.Capacity), Size: types.StringValue(t.Size), Arch: stringOrNull(t.Arch),
		Image: &nodePoolImageModel{Name: types.StringValue(t.Image.Name), Revision: types.Int64Null()},
	}
	// Keep a configured follow-latest pool unpinned; after import (no prior
	// template) take the API's pinned revision.
	imported := state.Template == nil || state.Template.Image == nil
	if t.Image.Revision != nil && (imported || !state.Template.Image.Revision.IsNull()) {
		template.Image.Revision = types.Int64Value(*t.Image.Revision)
	}
	if t.CustomShape != nil {
		template.CustomShape = &nodePoolCustomShape{
			CPUCores: types.Float64Value(t.CustomShape.CPUCores), MemoryMB: types.Int64Value(t.CustomShape.MemoryMB),
			DiskMB: types.Int64Value(t.CustomShape.DiskMB), Architecture: types.StringValue(t.CustomShape.Architecture),
		}
	}
	state.Template = template
	if len(pool.Zones) == 0 && (state.Zones.IsNull() || state.Zones.IsUnknown()) {
		state.Zones = types.SetNull(types.Int64Type)
	} else {
		zones := make([]attr.Value, 0, len(pool.Zones))
		for _, zone := range pool.Zones {
			zones = append(zones, types.Int64Value(zone.Int64()))
		}
		state.Zones = types.SetValueMust(types.Int64Type, zones)
	}
	if len(pool.Requirements) == 0 {
		state.Requirements = nil
	} else {
		state.Requirements = make([]nodePoolRequirementModel, 0, len(pool.Requirements))
		for _, requirement := range pool.Requirements {
			values := make([]attr.Value, 0, len(requirement.Values))
			for _, value := range requirement.Values {
				values = append(values, types.StringValue(value))
			}
			state.Requirements = append(state.Requirements, nodePoolRequirementModel{
				Label: types.StringValue(requirement.Label), Values: types.SetValueMust(types.StringType, values),
			})
		}
	}
	state.MinMembers = int64PtrValue(pool.Limits.Min, 0)
	state.MaxMembers = int64PtrValue(pool.Limits.Max, 1)
	state.CPULimit = types.Float64Null()
	if pool.Limits.CPU != nil {
		state.CPULimit = types.Float64Value(*pool.Limits.CPU)
	}
	state.MemoryLimitMB = types.Int64Null()
	if pool.Limits.Memory != nil {
		state.MemoryLimitMB = types.Int64Value(pool.Limits.Memory.Int64())
	}
	state.ConsolidateAfterSeconds = int64PtrValue(pool.Disruption.ConsolidateAfter, 900)
	state.DisruptionBudget = int64PtrValue(pool.Disruption.Budget, 1)
	if len(pool.Labels) == 0 && (state.Labels.IsNull() || state.Labels.IsUnknown()) {
		state.Labels = types.MapNull(types.StringType)
	} else {
		labels := make(map[string]attr.Value, len(pool.Labels))
		for k, v := range pool.Labels {
			labels[k] = types.StringValue(v)
		}
		state.Labels = types.MapValueMust(types.StringType, labels)
	}
	state.Cordoned = types.BoolValue(pool.Cordoned)
	state.ResourceVersion = types.StringValue(strconv.FormatInt(pool.ResourceVersion.Int64(), 10))
	state.LimitReason = types.StringValue(pool.LimitReason)
	state.CreatedAt = types.StringValue(pool.CreatedAt)
	members := make([]attr.Value, 0, len(pool.Members))
	for _, member := range pool.Members {
		object, diags := types.ObjectValue(nodePoolMemberAttributeTypes, map[string]attr.Value{
			"id": types.StringValue(member.ID), "vmm_id": types.StringValue(member.VMMID),
			"device_id": types.Int64Value(member.DeviceID), "zone_id": types.Int64Value(member.ZoneID.Int64()),
		})
		diagnostics.Append(diags...)
		members = append(members, object)
	}
	list, diags := types.ListValue(types.ObjectType{AttrTypes: nodePoolMemberAttributeTypes}, members)
	diagnostics.Append(diags...)
	state.Members = list
	statuses := make([]attr.Value, 0, len(pool.ZoneStatuses))
	for _, zone := range pool.ZoneStatuses {
		object, diags := types.ObjectValue(nodePoolZoneStatusAttributeTypes, map[string]attr.Value{
			"zone_id": types.Int64Value(zone.ZoneID.Int64()), "name": types.StringValue(zone.Name),
			"ready": types.Int64Value(zone.Ready), "wanted": types.Int64Value(zone.Wanted), "reason": types.StringValue(zone.Reason),
		})
		diagnostics.Append(diags...)
		statuses = append(statuses, object)
	}
	zoneList, diags := types.ListValue(types.ObjectType{AttrTypes: nodePoolZoneStatusAttributeTypes}, statuses)
	diagnostics.Append(diags...)
	state.ZoneStatuses = zoneList
}

// int64PtrValue maps an omitted API default (always_print_primitive_fields does
// not apply to optional fields) to its documented value.
func int64PtrValue(v *int64, fallback int64) types.Int64 {
	if v == nil {
		return types.Int64Value(fallback)
	}
	return types.Int64Value(*v)
}

var (
	_ resource.Resource                   = &nodePoolResource{}
	_ resource.ResourceWithConfigure      = &nodePoolResource{}
	_ resource.ResourceWithIdentity       = &nodePoolResource{}
	_ resource.ResourceWithImportState    = &nodePoolResource{}
	_ resource.ResourceWithValidateConfig = &nodePoolResource{}
)
