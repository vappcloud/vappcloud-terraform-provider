package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/mapvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/objectvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// loadBalancerPollInterval is a variable so tests do not wait for real time.
var loadBalancerPollInterval = 5 * time.Second

const loadBalancerTimeout = 35 * time.Minute

// The API's own defaults for what the configuration leaves out.
var (
	defaultLBResponse    = client.LoadBalancerResponse{StatusCode: 404, Body: "Not found"}
	defaultLBHealthCheck = client.LoadBalancerHealthCheck{Path: "/", IntervalSeconds: 10, TimeoutSeconds: 3,
		HealthyThreshold: 2, UnhealthyThreshold: 3, DrainSeconds: 30}
	defaultLBWeights = []client.LoadBalancerPlacementWeight{
		{Placement: "provider", Weight: 50, Priority: 1}, {Placement: "local", Weight: 50, Priority: 2}}
)

type loadBalancerResource struct{ resourceBase }

type loadBalancerModel struct {
	ID                 types.String               `tfsdk:"id"`
	AccountID          types.String               `tfsdk:"account_id"`
	Name               types.String               `tfsdk:"name"`
	Domain             types.String               `tfsdk:"domain"`
	NodePool           *lbNodePoolModel           `tfsdk:"node_pool"`
	Cloud              *lbCloudModel              `tfsdk:"cloud"`
	Devices            *lbDevicesModel            `tfsdk:"devices"`
	CloudflareZoneID   types.String               `tfsdk:"cloudflare_zone_id"`
	HTTPRedirect       types.Bool                 `tfsdk:"http_redirect"`
	Listeners          map[string]lbListenerModel `tfsdk:"listeners"`
	TargetGroups       map[string]lbTargetModel   `tfsdk:"target_groups"`
	AllowAppDisruption types.Bool                 `tfsdk:"allow_app_disruption"`
	Status             types.String               `tfsdk:"status"`
	Addresses          types.Set                  `tfsdk:"gateway_addresses"`
	CreatedAt          types.String               `tfsdk:"created_at"`
	Timeouts           operationTimeouts          `tfsdk:"timeouts"`
}

type lbNodePoolModel struct {
	ID       types.String `tfsdk:"id"`
	Gateways types.Int64  `tfsdk:"gateways"`
}

type lbCloudModel struct {
	ConnectionID types.String `tfsdk:"cloud_connection_id"`
	Region       types.String `tfsdk:"region"`
	NetworkID    types.String `tfsdk:"network_id"`
	Gateways     types.Int64  `tfsdk:"gateways"`
}

type lbDevicesModel struct {
	IDs types.Set `tfsdk:"ids"`
}

type lbListenerModel struct {
	Port            types.Int64      `tfsdk:"port"`
	Rules           []lbRuleModel    `tfsdk:"rules"`
	DefaultResponse *lbResponseModel `tfsdk:"default_response"`
}

type lbResponseModel struct {
	StatusCode types.Int64  `tfsdk:"status_code"`
	Body       types.String `tfsdk:"body"`
}

type lbRuleModel struct {
	TargetGroup    types.String `tfsdk:"target_group"`
	Hostname       types.String `tfsdk:"hostname"`
	PathPrefix     types.String `tfsdk:"path_prefix"`
	TimeoutSeconds types.Int64  `tfsdk:"timeout_seconds"`
	Websocket      types.Bool   `tfsdk:"websocket"`
}

type lbTargetModel struct {
	ApplicationNumericID types.Int64              `tfsdk:"application_numeric_id"`
	Port                 types.Int64              `tfsdk:"port"`
	HealthCheck          *lbHealthCheckModel      `tfsdk:"health_check"`
	TrafficSplit         map[string]lbWeightModel `tfsdk:"traffic_split"`
}

type lbHealthCheckModel struct {
	Path               types.String `tfsdk:"path"`
	IntervalSeconds    types.Int64  `tfsdk:"interval_seconds"`
	TimeoutSeconds     types.Int64  `tfsdk:"timeout_seconds"`
	HealthyThreshold   types.Int64  `tfsdk:"healthy_threshold"`
	UnhealthyThreshold types.Int64  `tfsdk:"unhealthy_threshold"`
	DrainSeconds       types.Int64  `tfsdk:"drain_seconds"`
}

type lbWeightModel struct {
	Weight            types.Int64 `tfsdk:"weight"`
	Priority          types.Int64 `tfsdk:"priority"`
	MinHealthyPercent types.Int64 `tfsdk:"min_healthy_percent"`
}

func NewLoadBalancerResource() resource.Resource { return &loadBalancerResource{} }

func (r *loadBalancerResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_load_balancer"
}

func (r *loadBalancerResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	number := func(fallback, low, high int64, text string) schema.Int64Attribute {
		return schema.Int64Attribute{Optional: true, Computed: true, Default: int64default.StaticInt64(fallback),
			MarkdownDescription: fmt.Sprintf("%s Defaults to `%d`.", text, fallback),
			Validators:          []validator.Int64{int64validator.Between(low, high)}}
	}
	key := func(text string) validator.Map {
		return mapvalidator.KeysAre(stringvalidator.RegexMatches(regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]{1,63}$`), text))
	}
	replace := []planmodifier.Object{objectplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		MarkdownDescription: "An HTTP load balancer in front of applications. Set exactly one place for its gateways: " +
			"`node_pool` or `cloud` for a public HTTPS load balancer behind Cloudflare, or `devices` for a private HTTP one " +
			"in the account's network.\n\nThe platform keeps changes as a draft until they are applied. Terraform saves and " +
			"applies in one step, so a draft somebody left in the console is overwritten by the next change made here.",
		Attributes: map[string]schema.Attribute{
			"id":         computedID(),
			"account_id": immutableString("Owning account ID. Changing it replaces the load balancer."),
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Name, 1-100 characters. Changing it replaces the load balancer.",
				Validators:          []validator.String{stringvalidator.LengthBetween(1, 100)},
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"domain": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Host name the load balancer answers for: a name in the Cloudflare zone, or one that " +
					"ends in `.4lock.internal` with `devices`.",
				Validators: []validator.String{stringvalidator.RegexMatches(regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)+$`), "use a lowercase host name")},
			},
			"node_pool": schema.SingleNestedAttribute{
				Optional:            true,
				MarkdownDescription: "Public gateways on a node pool of cloud servers, one per member. Changing it replaces the load balancer.",
				PlanModifiers:       replace,
				Validators: []validator.Object{objectvalidator.ExactlyOneOf(
					path.MatchRoot("node_pool"), path.MatchRoot("cloud"), path.MatchRoot("devices"))},
				Attributes: map[string]schema.Attribute{
					"id":       schema.StringAttribute{Required: true, MarkdownDescription: "Node pool ID."},
					"gateways": number(1, 1, 5, "Number of gateways, 1-5."),
				},
			},
			"cloud": schema.SingleNestedAttribute{
				Optional: true,
				MarkdownDescription: "Public gateways on servers the platform creates in your cloud account; they cost what " +
					"that cloud charges. DigitalOcean only. Changing it replaces the load balancer.",
				PlanModifiers: replace,
				Attributes: map[string]schema.Attribute{
					"cloud_connection_id": schema.StringAttribute{Required: true, MarkdownDescription: "Cloud connection ID."},
					"region":              schema.StringAttribute{Required: true, MarkdownDescription: "Cloud region."},
					"network_id":          schema.StringAttribute{Optional: true, MarkdownDescription: "Cloud network ID."},
					"gateways":            number(1, 1, 8, "Number of gateways, 1-8."),
				},
			},
			"devices": schema.SingleNestedAttribute{
				Optional: true,
				MarkdownDescription: "Private gateways on your own devices, one on each. They serve plain HTTP inside the " +
					"account's network. Changing it replaces the load balancer.",
				PlanModifiers: replace,
				Attributes: map[string]schema.Attribute{
					"ids": schema.SetAttribute{Required: true, ElementType: types.StringType, MarkdownDescription: "Device IDs.",
						Validators: []validator.Set{setvalidator.SizeAtLeast(1)}},
				},
			},
			"cloudflare_zone_id": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Cloudflare zone of `domain`. Required for a public load balancer, not allowed with " +
					"`devices`. Changing it replaces the load balancer.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"http_redirect": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(false),
				MarkdownDescription: "Send plain HTTP requests to HTTPS. Defaults to `false`.",
			},
			"listeners": schema.MapNestedAttribute{
				Required: true,
				MarkdownDescription: "Ports the load balancer listens on, by name. A public load balancer has exactly one, on " +
					"port 443. With `devices` there can be 8, on port 80 or 1024-65535.",
				Validators: []validator.Map{mapvalidator.SizeBetween(1, 8), key("use 2-64 letters, numbers or hyphens")},
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"port": schema.Int64Attribute{Required: true,
						MarkdownDescription: "Port. The platform cannot change the port of a listener: use a new listener name.",
						Validators:          []validator.Int64{int64validator.Between(1, 65535)}},
					"rules": schema.ListNestedAttribute{
						Required: true,
						MarkdownDescription: "Where requests go. The first rule that matches wins, so put specific paths before " +
							"general ones.",
						Validators: []validator.List{listvalidator.SizeAtLeast(1)},
						NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
							"target_group": schema.StringAttribute{Required: true, MarkdownDescription: "Name in `target_groups`."},
							"hostname": schema.StringAttribute{Optional: true, Computed: true, Default: stringdefault.StaticString(""),
								MarkdownDescription: "Only requests for this host, such as `shop.example.com` or `*.example.com`. Empty matches every host."},
							"path_prefix": schema.StringAttribute{Optional: true, Computed: true, Default: stringdefault.StaticString("/"),
								MarkdownDescription: "Only paths that start with this. Defaults to `/`.",
								Validators:          []validator.String{stringvalidator.RegexMatches(regexp.MustCompile(`^/[^\s?#]*$`), "start with / and use no spaces, ? or #")}},
							"timeout_seconds": number(0, 0, 3600, "Longest time a request may take; `0` is the platform's 30 seconds. Not with `websocket`."),
							"websocket": schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false),
								MarkdownDescription: "Allow WebSocket connections, which have no time limit. Defaults to `false`."},
						}},
					},
					"default_response": schema.SingleNestedAttribute{
						Optional:            true,
						MarkdownDescription: "Answer when no rule matches. Defaults to status `404` with `Not found`.",
						Attributes: map[string]schema.Attribute{
							"status_code": schema.Int64Attribute{Required: true, MarkdownDescription: "Status, 400-599.",
								Validators: []validator.Int64{int64validator.Between(400, 599)}},
							"body": schema.StringAttribute{Required: true, MarkdownDescription: "Response text."},
						},
					},
				}},
			},
			"target_groups": schema.MapNestedAttribute{
				Required:            true,
				MarkdownDescription: "Applications that receive the requests, by name.",
				Validators:          []validator.Map{mapvalidator.SizeAtLeast(1), key("use 2-64 letters, numbers or hyphens")},
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"application_numeric_id": schema.Int64Attribute{Required: true,
						MarkdownDescription: "`numeric_id` of the `vappcloud_application_instance`."},
					"port": schema.Int64Attribute{Required: true, MarkdownDescription: "The application's service port.",
						Validators: []validator.Int64{int64validator.Between(1, 65535)}},
					"health_check": schema.SingleNestedAttribute{
						Optional: true,
						MarkdownDescription: "How a copy of the application is checked. A copy that fails gets no requests. Unset " +
							"checks `/` every 10 seconds.",
						Attributes: map[string]schema.Attribute{
							"path": schema.StringAttribute{Optional: true, Computed: true, Default: stringdefault.StaticString("/"),
								MarkdownDescription: "Path that must answer successfully. Defaults to `/`."},
							"interval_seconds":    number(10, 2, 3600, "Time between checks."),
							"timeout_seconds":     number(3, 1, 5, "Time a check may take; less than the interval."),
							"healthy_threshold":   number(2, 1, 10, "Good checks before a copy gets requests."),
							"unhealthy_threshold": number(3, 1, 10, "Failed checks before a copy gets none."),
							"drain_seconds":       number(30, 0, 3600, "Time running requests get when a copy is removed."),
						},
					},
					"traffic_split": schema.MapNestedAttribute{
						Optional: true,
						MarkdownDescription: "Share of the requests by where the copies run: `provider` for cloud servers and `local` " +
							"for your own devices. The weights total 100. Unset sends requests to both equally; a side without " +
							"healthy copies gets none.",
						Validators: []validator.Map{mapvalidator.SizeAtLeast(1), mapvalidator.KeysAre(stringvalidator.OneOf("provider", "local"))},
						NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
							"weight": schema.Int64Attribute{Required: true, MarkdownDescription: "Percent of requests, 0-100.",
								Validators: []validator.Int64{int64validator.Between(0, 100)}},
							"priority": schema.Int64Attribute{Required: true, MarkdownDescription: "`1` is preferred when a side has to take over.",
								Validators: []validator.Int64{int64validator.AtLeast(1)}},
							"min_healthy_percent": number(0, 0, 100, "Healthy copies this side needs to get its share."),
						}},
					},
				}},
			},
			"allow_app_disruption": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(false),
				MarkdownDescription: "A gateway on your own device can push optional applications off it when memory or CPU is " +
					"short. The apply stops and names the problem unless this is `true`. Defaults to `false`.",
			},
			"status": computedString("Status, such as `active` or `degraded`."),
			"gateway_addresses": schema.SetAttribute{Computed: true, ElementType: types.StringType,
				MarkdownDescription: "IP addresses of the gateways: public ones, or private ones with `devices`."},
			"created_at": immutableComputedString("Creation timestamp in RFC3339 format."),
			"timeouts":   timeoutAttributes(ctx, loadBalancerTimeout),
		},
	}
}

func (r *loadBalancerResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

// ValidateConfig catches what the API would refuse only after the plan.
func (r *loadBalancerResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	// Whole maps can still be unknown here; the API then checks them.
	var listeners, groups types.Map
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("listeners"), &listeners)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("target_groups"), &groups)...)
	if resp.Diagnostics.HasError() || listeners.IsUnknown() || groups.IsUnknown() {
		return
	}
	var config loadBalancerModel
	if diags := req.Config.Get(ctx, &config); diags.HasError() {
		return // an unknown nested block; nothing to check yet
	}
	private := config.Devices != nil
	if private && !config.CloudflareZoneID.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("cloudflare_zone_id"), "Not allowed with devices", "A private load balancer has no Cloudflare zone.")
	}
	if !private && config.CloudflareZoneID.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("cloudflare_zone_id"), "Required for a public load balancer", "Set the Cloudflare zone of the domain, or use devices for a private load balancer.")
	}
	if private && !config.Domain.IsUnknown() && !strings.HasSuffix(config.Domain.ValueString(), ".4lock.internal") {
		resp.Diagnostics.AddAttributeError(path.Root("domain"), "Private host name required", "With devices the domain must end in .4lock.internal.")
	}
	if !private && len(config.Listeners) > 1 {
		resp.Diagnostics.AddAttributeError(path.Root("listeners"), "One listener only", "A public load balancer has exactly one listener, on port 443.")
	}
	for name, listener := range config.Listeners {
		at := path.Root("listeners").AtMapKey(name)
		if !private && !listener.Port.IsUnknown() && listener.Port.ValueInt64() != 443 {
			resp.Diagnostics.AddAttributeError(at.AtName("port"), "Port 443 required", "A public load balancer listens on port 443.")
		}
		for i, rule := range listener.Rules {
			if _, ok := config.TargetGroups[rule.TargetGroup.ValueString()]; !ok && !rule.TargetGroup.IsUnknown() {
				resp.Diagnostics.AddAttributeError(at.AtName("rules").AtListIndex(i).AtName("target_group"), "Unknown target group",
					fmt.Sprintf("%q is not in target_groups.", rule.TargetGroup.ValueString()))
			}
			if rule.Websocket.ValueBool() && rule.TimeoutSeconds.ValueInt64() > 0 {
				resp.Diagnostics.AddAttributeError(at.AtName("rules").AtListIndex(i).AtName("timeout_seconds"), "Not allowed with websocket", "WebSocket connections have no time limit.")
			}
		}
	}
	for name, group := range config.TargetGroups {
		if len(group.TrafficSplit) == 0 {
			continue
		}
		total, known := int64(0), true
		for _, side := range group.TrafficSplit {
			total, known = total+side.Weight.ValueInt64(), known && !side.Weight.IsUnknown()
		}
		if known && total != 100 {
			resp.Diagnostics.AddAttributeError(path.Root("target_groups").AtMapKey(name).AtName("traffic_split"), "Weights must total 100",
				fmt.Sprintf("They total %d.", total))
		}
	}
}

func lbPlacement(ctx context.Context, plan loadBalancerModel, diagnostics *diag.Diagnostics) client.LoadBalancerPlacement {
	switch {
	case plan.NodePool != nil:
		return client.LoadBalancerPlacement{Kind: "node_pool", NodePoolID: plan.NodePool.ID.ValueString(), GatewayCount: plan.NodePool.Gateways.ValueInt64()}
	case plan.Cloud != nil:
		return client.LoadBalancerPlacement{Kind: "provider", ProviderConnectionID: plan.Cloud.ConnectionID.ValueString(),
			Region: plan.Cloud.Region.ValueString(), NetworkID: plan.Cloud.NetworkID.ValueString(), GatewayCount: plan.Cloud.Gateways.ValueInt64()}
	default:
		placement := client.LoadBalancerPlacement{Kind: "local"}
		diagnostics.Append(plan.Devices.IDs.ElementsAs(ctx, &placement.DeviceIDs, false)...)
		sort.Strings(placement.DeviceIDs)
		return placement
	}
}

func lbConfig(plan loadBalancerModel) client.LoadBalancerConfig {
	protocol, dns := "HTTPS", "cloudflare-proxied"
	if plan.Devices != nil {
		protocol, dns = "HTTP", "internal"
	}
	config := client.LoadBalancerConfig{Domain: plan.Domain.ValueString(), DNSMode: dns, HTTPRedirect: plan.HTTPRedirect.ValueBool(),
		CloudflareZoneID: plan.CloudflareZoneID.ValueString(), DefaultResponse: defaultLBResponse}
	for _, name := range sortedKeys(plan.Listeners) {
		source := plan.Listeners[name]
		listener := client.LoadBalancerListener{ID: name, Protocol: protocol, Port: source.Port.ValueInt64(), DefaultResponse: defaultLBResponse}
		if source.DefaultResponse != nil {
			listener.DefaultResponse = client.LoadBalancerResponse{StatusCode: source.DefaultResponse.StatusCode.ValueInt64(), Body: source.DefaultResponse.Body.ValueString()}
		}
		for i, rule := range source.Rules {
			id := fmt.Sprintf("%s-%d", name, i+1)
			listener.RuleIDs = append(listener.RuleIDs, id)
			config.Rules = append(config.Rules, client.LoadBalancerRule{ID: id, Priority: int64(i + 1), Hostname: rule.Hostname.ValueString(),
				PathPrefix: rule.PathPrefix.ValueString(), TargetGroupID: rule.TargetGroup.ValueString(),
				TimeoutSeconds: rule.TimeoutSeconds.ValueInt64(), Websocket: rule.Websocket.ValueBool()})
		}
		config.Listeners = append(config.Listeners, listener)
	}
	for _, name := range sortedKeys(plan.TargetGroups) {
		source := plan.TargetGroups[name]
		group := client.LoadBalancerTargetGroup{ID: name, Name: name, ApplicationInstanceID: source.ApplicationNumericID.ValueInt64(),
			BackendPort: source.Port.ValueInt64(), HealthCheck: defaultLBHealthCheck, PlacementWeights: defaultLBWeights}
		if h := source.HealthCheck; h != nil {
			group.HealthCheck = client.LoadBalancerHealthCheck{Path: h.Path.ValueString(), IntervalSeconds: h.IntervalSeconds.ValueInt64(),
				TimeoutSeconds: h.TimeoutSeconds.ValueInt64(), HealthyThreshold: h.HealthyThreshold.ValueInt64(),
				UnhealthyThreshold: h.UnhealthyThreshold.ValueInt64(), DrainSeconds: h.DrainSeconds.ValueInt64()}
		}
		if len(source.TrafficSplit) > 0 {
			group.PlacementWeights = nil
			for _, side := range sortedKeys(source.TrafficSplit) {
				w := source.TrafficSplit[side]
				group.PlacementWeights = append(group.PlacementWeights, client.LoadBalancerPlacementWeight{Placement: side,
					Weight: w.Weight.ValueInt64(), Priority: w.Priority.ValueInt64(), MinHealthyPercent: w.MinHealthyPercent.ValueInt64()})
			}
		}
		config.TargetGroups = append(config.TargetGroups, group)
	}
	return config
}

func sortedKeys[T any](values map[string]T) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func lbPath(id, action, accountID string) string {
	return "/v1/load-balancers/" + client.Escape(id) + action + "?" + url.Values{"account_id": {accountID}}.Encode()
}

func (r *loadBalancerResource) get(ctx context.Context, accountID, id string) (client.LoadBalancer, error) {
	var current client.LoadBalancer
	err := r.client.Do(ctx, http.MethodGet, lbPath(id, "", accountID), nil, &current, "")
	return current, err
}

// lbBusy: the platform runs its own applies, for example when replicas move;
// they end by themselves.
func lbBusy(err error) bool {
	var apiErr *client.APIError
	return errors.As(err, &apiErr) && (strings.Contains(apiErr.Message, "in progress") || strings.Contains(apiErr.Message, "is stale") ||
		strings.Contains(apiErr.Message, "revision changed"))
}

func lbSleep(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(loadBalancerPollInterval):
		return nil
	}
}

// waitOperation follows an operation on the load balancer itself.
func (r *loadBalancerResource) waitOperation(ctx context.Context, accountID, id, operationID string) error {
	last := client.LoadBalancer{}
	for {
		current, err := r.get(ctx, accountID, id)
		if err != nil && ctx.Err() == nil {
			return err
		}
		if err == nil {
			last = current
		}
		for _, operation := range last.Operations {
			if operation.ID != operationID {
				continue
			}
			switch operation.State {
			case "succeeded":
				return nil
			case "failed", "cancelled":
				return fmt.Errorf("%s %s: %s %s", operation.Kind, operation.State, operation.ErrorCode, operation.ErrorMessage)
			}
		}
		if lbSleep(ctx) != nil {
			return fmt.Errorf("the load balancer did not finish in time (status %q): %s", last.Status, last.StatusReason)
		}
	}
}

// apply publishes the saved draft and waits until the gateways run it.
func (r *loadBalancerResource) apply(ctx context.Context, plan loadBalancerModel, id string) error {
	account := plan.AccountID.ValueString()
	for {
		current, err := r.get(ctx, account, id)
		if err != nil {
			return err
		}
		var preview client.LoadBalancerPreview
		if err := r.client.Do(ctx, http.MethodGet, lbPath(id, "/apply-preview", account), nil, &preview, ""); err != nil {
			return err
		}
		reasons := strings.Join(preview.Warnings, "; ")
		if !preview.CanApply {
			return fmt.Errorf("the gateway does not fit on its device: %s", reasons)
		}
		if preview.AcknowledgementRequired && !plan.AllowAppDisruption.ValueBool() {
			return fmt.Errorf("this can affect other applications: %s. Set allow_app_disruption = true to go ahead", reasons)
		}
		key, err := client.NewIdempotencyKey("vappcloud_load_balancer.apply")
		if err != nil {
			return err
		}
		payload := map[string]any{"account_id": account, "expected_active_revision": current.ActiveRevision,
			"capacity_preview_token": preview.PreviewToken, "acknowledge_capacity_impact": plan.AllowAppDisruption.ValueBool()}
		var started client.LoadBalancerMutation
		err = r.client.Do(ctx, http.MethodPost, "/v1/load-balancers/"+client.Escape(id)+"/apply", payload, &started, key)
		if err == nil {
			return r.waitOperation(ctx, account, id, started.OperationID)
		}
		if !lbBusy(err) || lbSleep(ctx) != nil {
			return err
		}
	}
}

func (r *loadBalancerResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan loadBalancerModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	timeout := createTimeout(ctx, plan.Timeouts, loadBalancerTimeout, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_load_balancer.create")
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(client.Waiting(ctx), timeout)
	defer cancel()
	account := plan.AccountID.ValueString()
	payload := map[string]any{"account_id": account, "name": plan.Name.ValueString(),
		"placement": lbPlacement(ctx, plan, &resp.Diagnostics), "config": lbConfig(plan)}
	var created client.LoadBalancerMutation
	if err := r.client.Do(ctx, http.MethodPost, "/v1/load-balancers", payload, &created, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "create load balancer", err)
		return
	}
	id := created.Resource.ID
	if id == "" {
		resp.Diagnostics.AddError("Unable to create VAppCloud resource", "The API accepted the load balancer but returned no ID.")
		return
	}
	// Saved now, so a failed or interrupted create stays in state as tainted.
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), account)...)
	setResourceIdentity(ctx, resp.Identity, id, account, &resp.Diagnostics)
	if err := r.apply(ctx, plan, id); err != nil {
		resp.Diagnostics.AddError("The load balancer was created but does not serve yet", err.Error())
		return
	}
	r.store(ctx, &plan, id, &resp.Diagnostics)
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	}
}

func (r *loadBalancerResource) store(ctx context.Context, plan *loadBalancerModel, id string, diagnostics *diag.Diagnostics) {
	current, err := r.get(ctx, plan.AccountID.ValueString(), id)
	if err != nil {
		diagnostics.AddError("Unable to read the load balancer", err.Error())
		return
	}
	lbToState(ctx, current, plan, diagnostics)
}

func (r *loadBalancerResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state loadBalancerModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	account, id := state.AccountID.ValueString(), state.ID.ValueString()
	setResourceIdentity(ctx, resp.Identity, id, account, &resp.Diagnostics)
	current, err := r.get(ctx, account, id)
	if client.IsNotFound(err) {
		// The API also answers 404 to credentials that may not see the account;
		// only a list they may read proves the load balancer is gone.
		var list struct {
			Items []client.LoadBalancer `json:"items"`
		}
		if listErr := r.client.Do(ctx, http.MethodGet, "/v1/load-balancers?"+url.Values{"account_id": {account}}.Encode(), nil, &list, ""); listErr == nil {
			resp.State.RemoveResource(ctx)
			return
		}
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to read the load balancer", err.Error())
		return
	}
	lbToState(ctx, current, &state, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *loadBalancerResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state loadBalancerModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	timeout := updateTimeout(ctx, plan.Timeouts, loadBalancerTimeout, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(client.Waiting(ctx), timeout)
	defer cancel()
	account, id := state.AccountID.ValueString(), state.ID.ValueString()
	setResourceIdentity(ctx, resp.Identity, id, account, &resp.Diagnostics)
	if !reflect.DeepEqual(lbConfig(plan), lbConfig(state)) {
		if err := r.saveDraft(ctx, account, id, lbConfig(plan)); err != nil {
			addMutationDiagnostic(&resp.Diagnostics, "update load balancer", err)
			return
		}
		if err := r.apply(ctx, plan, id); err != nil {
			resp.Diagnostics.AddError("The load balancer change was not applied; the previous settings keep serving", err.Error())
			return
		}
	}
	r.store(ctx, &plan, id, &resp.Diagnostics)
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	}
}

func (r *loadBalancerResource) saveDraft(ctx context.Context, account, id string, config client.LoadBalancerConfig) error {
	for {
		current, err := r.get(ctx, account, id)
		if err != nil {
			return err
		}
		payload := map[string]any{"account_id": account, "config": config,
			"expected_active_revision": current.ActiveRevision, "expected_draft_revision": current.DraftRevision}
		key, err := client.NewIdempotencyKey("vappcloud_load_balancer.draft")
		if err != nil {
			return err
		}
		err = r.client.Do(ctx, http.MethodPut, "/v1/load-balancers/"+client.Escape(id)+"/draft", payload, nil, key)
		if err == nil || !lbBusy(err) || lbSleep(ctx) != nil {
			return err
		}
	}
}

func (r *loadBalancerResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state loadBalancerModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	timeout := deleteTimeout(ctx, state.Timeouts, loadBalancerTimeout, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(client.Waiting(ctx), timeout)
	defer cancel()
	account, id := state.AccountID.ValueString(), state.ID.ValueString()
	var deleted client.LoadBalancerMutation
	for {
		key := createMutationKey(&resp.Diagnostics, "vappcloud_load_balancer.delete")
		err := r.client.Do(ctx, http.MethodDelete, lbPath(id, "", account), nil, &deleted, key)
		if client.IsNotFound(err) {
			return
		}
		if err == nil {
			break
		}
		if !lbBusy(err) || lbSleep(ctx) != nil {
			addMutationDiagnostic(&resp.Diagnostics, "delete load balancer", err)
			return
		}
	}
	if err := r.waitOperation(ctx, account, id, deleted.OperationID); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("The load balancer was not deleted", err.Error())
	}
}

func (r *loadBalancerResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	accountID, id, ok := compositeImportID(req.ID, "load balancer", &resp.Diagnostics)
	if !ok {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
	setResourceIdentity(ctx, resp.Identity, id, accountID, &resp.Diagnostics)
}

// lbToState reports what serves now. Blocks the configuration left out stay
// null while they still have the default.
func lbToState(ctx context.Context, item client.LoadBalancer, state *loadBalancerModel, diagnostics *diag.Diagnostics) {
	config := item.ActiveConfig
	if config == nil {
		config = item.DraftConfig
	}
	if config == nil {
		diagnostics.AddError("Unexpected load balancer", "The API returned no configuration.")
		return
	}
	state.ID, state.Name, state.Status = types.StringValue(item.ID), types.StringValue(item.Name), types.StringValue(item.Status)
	state.CreatedAt = types.StringValue(item.CreatedAt)
	state.Domain, state.HTTPRedirect = types.StringValue(config.Domain), types.BoolValue(config.HTTPRedirect)
	state.CloudflareZoneID = stringOrNull(config.CloudflareZoneID)
	if state.AllowAppDisruption.IsNull() {
		state.AllowAppDisruption = types.BoolValue(false)
	}
	state.NodePool, state.Cloud, state.Devices = nil, nil, nil
	switch place := item.Placement; place.Kind {
	case "node_pool":
		state.NodePool = &lbNodePoolModel{ID: types.StringValue(place.NodePoolID), Gateways: types.Int64Value(place.GatewayCount)}
	case "provider":
		state.Cloud = &lbCloudModel{ConnectionID: types.StringValue(place.ProviderConnectionID), Region: types.StringValue(place.Region),
			NetworkID: stringOrNull(place.NetworkID), Gateways: types.Int64Value(place.GatewayCount)}
	default:
		ids, diags := types.SetValueFrom(ctx, types.StringType, place.DeviceIDs)
		diagnostics.Append(diags...)
		state.Devices = &lbDevicesModel{IDs: ids}
	}
	addresses := []string{}
	for _, gateway := range item.Gateways {
		address := gateway.PublicIP
		if address == "" {
			address = gateway.ServiceVIP
		}
		if address != "" && !slices.Contains(addresses, address) {
			addresses = append(addresses, address)
		}
	}
	set, diags := types.SetValueFrom(ctx, types.StringType, addresses)
	diagnostics.Append(diags...)
	state.Addresses = set

	rules := map[string]client.LoadBalancerRule{}
	for _, rule := range config.Rules {
		rules[rule.ID] = rule
	}
	listeners := map[string]lbListenerModel{}
	for _, item := range config.Listeners {
		listener := lbListenerModel{Port: types.Int64Value(item.Port), Rules: []lbRuleModel{}}
		if state.Listeners[item.ID].DefaultResponse != nil || item.DefaultResponse != defaultLBResponse {
			listener.DefaultResponse = &lbResponseModel{StatusCode: types.Int64Value(item.DefaultResponse.StatusCode), Body: types.StringValue(item.DefaultResponse.Body)}
		}
		for _, id := range item.RuleIDs {
			rule := rules[id]
			listener.Rules = append(listener.Rules, lbRuleModel{TargetGroup: types.StringValue(rule.TargetGroupID), Hostname: types.StringValue(rule.Hostname),
				PathPrefix: types.StringValue(rule.PathPrefix), TimeoutSeconds: types.Int64Value(rule.TimeoutSeconds), Websocket: types.BoolValue(rule.Websocket)})
		}
		listeners[item.ID] = listener
	}
	groups := map[string]lbTargetModel{}
	for _, item := range config.TargetGroups {
		group := lbTargetModel{ApplicationNumericID: types.Int64Value(item.ApplicationInstanceID), Port: types.Int64Value(item.BackendPort)}
		before := state.TargetGroups[item.ID]
		if h := item.HealthCheck; before.HealthCheck != nil || h != defaultLBHealthCheck {
			group.HealthCheck = &lbHealthCheckModel{Path: types.StringValue(h.Path), IntervalSeconds: types.Int64Value(h.IntervalSeconds),
				TimeoutSeconds: types.Int64Value(h.TimeoutSeconds), HealthyThreshold: types.Int64Value(h.HealthyThreshold),
				UnhealthyThreshold: types.Int64Value(h.UnhealthyThreshold), DrainSeconds: types.Int64Value(h.DrainSeconds)}
		}
		if before.TrafficSplit != nil || !slices.Equal(item.PlacementWeights, defaultLBWeights) {
			group.TrafficSplit = map[string]lbWeightModel{}
			for _, w := range item.PlacementWeights {
				group.TrafficSplit[w.Placement] = lbWeightModel{Weight: types.Int64Value(w.Weight), Priority: types.Int64Value(w.Priority), MinHealthyPercent: types.Int64Value(w.MinHealthyPercent)}
			}
		}
		groups[item.ID] = group
	}
	state.Listeners, state.TargetGroups = listeners, groups
}

var (
	_ resource.Resource                   = &loadBalancerResource{}
	_ resource.ResourceWithConfigure      = &loadBalancerResource{}
	_ resource.ResourceWithIdentity       = &loadBalancerResource{}
	_ resource.ResourceWithImportState    = &loadBalancerResource{}
	_ resource.ResourceWithValidateConfig = &loadBalancerResource{}
)
