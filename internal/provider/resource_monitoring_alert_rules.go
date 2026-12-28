package provider

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"sort"

	"github.com/hashicorp/terraform-plugin-framework-validators/float64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

type monitoringAlertRulesResource struct{ resourceBase }

type monitoringAlertRulesModel struct {
	ID        types.String                        `tfsdk:"id"`
	AccountID types.String                        `tfsdk:"account_id"`
	Rules     map[string]monitoringAlertRuleModel `tfsdk:"rules"`
}

type monitoringAlertRuleModel struct {
	Metric        types.String  `tfsdk:"metric"`
	Class         types.String  `tfsdk:"class"`
	Aggregation   types.String  `tfsdk:"aggregation"`
	Operator      types.String  `tfsdk:"operator"`
	Threshold     types.Float64 `tfsdk:"threshold"`
	ForSeconds    types.Int64   `tfsdk:"for_seconds"`
	Severity      types.String  `tfsdk:"severity"`
	ApplicationID types.String  `tfsdk:"application_id"`
	Enabled       types.Bool    `tfsdk:"enabled"`
}

func NewMonitoringAlertRulesResource() resource.Resource { return &monitoringAlertRulesResource{} }

func (r *monitoringAlertRulesResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_monitoring_alert_rules"
}

func (r *monitoringAlertRulesResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "**All** alert rules of an account. The platform keeps them as one set, so use this resource once for an " +
			"account: a rule that is added in the Console shows up as a change, and the next apply removes it.",
		Attributes: map[string]schema.Attribute{
			"id":         computedID(),
			"account_id": immutableString("Owning account ID. Changing it replaces the rules."),
			"rules": schema.MapNestedAttribute{
				Required:            true,
				MarkdownDescription: "Alert rules by name, at most 200. Names have letters, digits, spaces, dots, dashes and underscores.",
				Validators: []validator.Map{mapvalidator.SizeBetween(1, 200), mapvalidator.KeysAre(stringvalidator.RegexMatches(
					regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9 ._-]{0,126}[A-Za-z0-9._-])?$`),
					"must be 1-128 letters, digits, spaces, dots, dashes or underscores, start with a letter or digit and not end with a space"))},
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"metric": schema.StringAttribute{
						Required:            true,
						MarkdownDescription: "Metric name, such as `vapp.container.cpu.utilization` or `vapp.node.memory.usage`.",
						Validators: []validator.String{stringvalidator.RegexMatches(regexp.MustCompile(`^[a-z][a-z0-9_.]{0,127}$`),
							"must start with a small letter and have only small letters, digits, dots and underscores")},
					},
					"class": schema.StringAttribute{
						Required: true,
						MarkdownDescription: "Where the metric comes from: `platform` (measured by VAppCloud), `app` (sent by an application) or " +
							"`exporter` (read from a Prometheus exporter).",
						Validators: []validator.String{stringvalidator.OneOf("platform", "app", "exporter")},
					},
					"aggregation": schema.StringAttribute{
						Required: true,
						MarkdownDescription: "How the values are combined: `avg`, `max`, `last`, `count`, `rate`, `age_seconds`, `absent`, " +
							"`service_error_fraction` or `disk_used_fraction`.",
						Validators: []validator.String{stringvalidator.OneOf("avg", "max", "last", "count", "rate", "age_seconds", "absent",
							"service_error_fraction", "disk_used_fraction")},
					},
					"operator": schema.StringAttribute{
						Required: true, MarkdownDescription: "Comparison with `threshold`: `>`, `>=`, `<`, `<=`, `==` or `!=`.",
						Validators: []validator.String{stringvalidator.OneOf(">", ">=", "<", "<=", "==", "!=")},
					},
					"threshold": schema.Float64Attribute{
						Required: true, MarkdownDescription: "Limit, in the unit of the metric.",
						Validators: []validator.Float64{float64validator.Between(-1e300, 1e300)},
					},
					"for_seconds": schema.Int64Attribute{
						Optional: true, Computed: true, Default: int64default.StaticInt64(0),
						MarkdownDescription: "How long the condition must hold before the alert fires, 0-86400 seconds. Defaults to `0`.",
						Validators:          []validator.Int64{int64validator.Between(0, 86400)},
					},
					"severity": schema.StringAttribute{
						Optional: true, Computed: true, Default: stringdefault.StaticString("warning"),
						MarkdownDescription: "`info`, `warning` (the default) or `critical`.",
						Validators:          []validator.String{stringvalidator.OneOf("info", "warning", "critical")},
					},
					"application_id": schema.StringAttribute{
						Optional: true, MarkdownDescription: "ID of one application instance to watch. Unset watches everything in the account.",
						Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
					},
					"enabled": schema.BoolAttribute{
						Optional: true, Computed: true, Default: booldefault.StaticBool(true),
						MarkdownDescription: "Whether the rule is evaluated. Defaults to `true`.",
					},
				}},
			},
		},
	}
}

func (r *monitoringAlertRulesResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(false)
}

func (r *monitoringAlertRulesResource) get(ctx context.Context, account int64) ([]client.MonitoringAlertRule, error) {
	var current client.MonitoringAlertRules
	err := r.client.Do(ctx, http.MethodGet, monitoringPath(account, "alert-rules"), nil, &current, "")
	return current.Rules, err
}

// put replaces the whole set. A rule that keeps its name keeps its ID, so an alert that fires now is not started again.
func (r *monitoringAlertRulesResource) put(ctx context.Context, account int64, wanted map[string]monitoringAlertRuleModel,
	existing []client.MonitoringAlertRule, diagnostics *diag.Diagnostics) (map[string]monitoringAlertRuleModel, bool) {
	ids := map[string]string{}
	for _, rule := range existing {
		ids[rule.Name] = rule.ID
	}
	rules := make([]client.MonitoringAlertRule, 0, len(wanted))
	for name, rule := range wanted {
		rules = append(rules, client.MonitoringAlertRule{ID: ids[name], Name: name, AppID: rule.ApplicationID.ValueString(),
			Metric: rule.Metric.ValueString(), Class: rule.Class.ValueString(), Agg: rule.Aggregation.ValueString(),
			Op: rule.Operator.ValueString(), Threshold: rule.Threshold.ValueFloat64(), ForSecs: rule.ForSeconds.ValueInt64(),
			Severity: rule.Severity.ValueString(), Enabled: rule.Enabled.ValueBool()})
	}
	sort.Slice(rules, func(i, j int) bool { return rules[i].Name < rules[j].Name })
	key := createMutationKey(diagnostics, "vappcloud_monitoring_alert_rules.put")
	if diagnostics.HasError() {
		return nil, false
	}
	var saved client.MonitoringAlertRules
	if err := r.client.Do(ctx, http.MethodPut, monitoringPath(account, "alert-rules"), client.MonitoringAlertRules{Rules: rules}, &saved, key); err != nil {
		addMutationDiagnostic(diagnostics, "save the alert rules", err)
		return nil, false
	}
	return alertRulesToState(saved.Rules), true
}

func (r *monitoringAlertRulesResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan monitoringAlertRulesModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	accountID := plan.AccountID.ValueString()
	account, err := accountNumber(ctx, r.client, accountID)
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	existing, err := r.get(ctx, account)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read the alert rules", err.Error())
		return
	}
	if len(existing) > 0 {
		resp.Diagnostics.AddError("The account already has alert rules", fmt.Sprintf("Creating this resource would replace its %d rules. "+
			"To manage them here, import them: `terraform import <address> %s`.", len(existing), accountID))
		return
	}
	saved, ok := r.put(ctx, account, plan.Rules, nil, &resp.Diagnostics)
	if !ok {
		return
	}
	plan.ID, plan.Rules = plan.AccountID, saved
	setResourceIdentity(ctx, resp.Identity, accountID, "", &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *monitoringAlertRulesResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state monitoringAlertRulesModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	accountID := state.ID.ValueString()
	setResourceIdentity(ctx, resp.Identity, accountID, "", &resp.Diagnostics)
	account, err := accountNumber(ctx, r.client, accountID)
	// The rules end with their account.
	if client.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	current, err := r.get(ctx, account)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read the alert rules", err.Error())
		return
	}
	if len(current) == 0 {
		resp.State.RemoveResource(ctx)
		return
	}
	state.AccountID, state.Rules = state.ID, alertRulesToState(current)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *monitoringAlertRulesResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan monitoringAlertRulesModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	setResourceIdentity(ctx, resp.Identity, plan.AccountID.ValueString(), "", &resp.Diagnostics)
	account, err := accountNumber(ctx, r.client, plan.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	existing, err := r.get(ctx, account)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read the alert rules", err.Error())
		return
	}
	saved, ok := r.put(ctx, account, plan.Rules, existing, &resp.Diagnostics)
	if !ok {
		return
	}
	plan.ID, plan.Rules = plan.AccountID, saved
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *monitoringAlertRulesResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state monitoringAlertRulesModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	account, err := accountNumber(ctx, r.client, state.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	r.put(ctx, account, nil, nil, &resp.Diagnostics)
}

func (r *monitoringAlertRulesResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughWithIdentity(ctx, path.Root("id"), path.Root("id"), req, resp)
}

func alertRulesToState(rules []client.MonitoringAlertRule) map[string]monitoringAlertRuleModel {
	state := make(map[string]monitoringAlertRuleModel, len(rules))
	for _, rule := range rules {
		state[rule.Name] = monitoringAlertRuleModel{Metric: types.StringValue(rule.Metric), Class: types.StringValue(rule.Class),
			Aggregation: types.StringValue(rule.Agg), Operator: types.StringValue(rule.Op), Threshold: types.Float64Value(rule.Threshold),
			ForSeconds: types.Int64Value(rule.ForSecs), Severity: types.StringValue(rule.Severity),
			ApplicationID: stringOrNullValue(rule.AppID), Enabled: types.BoolValue(rule.Enabled)}
	}
	return state
}

var (
	_ resource.Resource                = &monitoringAlertRulesResource{}
	_ resource.ResourceWithConfigure   = &monitoringAlertRulesResource{}
	_ resource.ResourceWithIdentity    = &monitoringAlertRulesResource{}
	_ resource.ResourceWithImportState = &monitoringAlertRulesResource{}
)
