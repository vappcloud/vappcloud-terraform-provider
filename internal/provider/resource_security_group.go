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

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

type securityGroupResource struct{ resourceBase }

type securityGroupRuleModel struct {
	Direction       types.String `tfsdk:"direction"`
	Protocol        types.String `tfsdk:"protocol"`
	FromPort        types.Int64  `tfsdk:"from_port"`
	ToPort          types.Int64  `tfsdk:"to_port"`
	CIDR            types.String `tfsdk:"cidr"`
	NamedCIDRID     types.String `tfsdk:"named_cidr_id"`
	SecurityGroupID types.String `tfsdk:"security_group_id"`
	ZoneID          types.Int64  `tfsdk:"zone_id"`
	Label           types.String `tfsdk:"label"`
	Description     types.String `tfsdk:"description"`
}

type securityGroupResourceModel struct {
	ID          types.String             `tfsdk:"id"`
	AccountID   types.String             `tfsdk:"account_id"`
	Name        types.String             `tfsdk:"name"`
	Description types.String             `tfsdk:"description"`
	Rules       []securityGroupRuleModel `tfsdk:"rule"`
}

var labelPeerPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_./-]{0,127}=[^\x00]{0,255}$`)

func NewSecurityGroupResource() resource.Resource { return &securityGroupResource{} }

func (r *securityGroupResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_security_group"
}

func (r *securityGroupResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	optionalPeer := func(description string, validators ...validator.String) schema.StringAttribute {
		return schema.StringAttribute{Optional: true, MarkdownDescription: description, Validators: validators}
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "An account-scoped security group and its complete rule set. Rules are typed `rule` " +
			"blocks; Terraform adds new rules before removing old ones so access never lapses during an update. " +
			"Attach the group with `vappcloud_security_group_attachment`.",
		Attributes: map[string]schema.Attribute{
			"id":         computedID(),
			"account_id": immutableString("Owning account ID (for example `acc_...`). Changing it replaces the group."),
			"name": schema.StringAttribute{
				Required: true, MarkdownDescription: "Group name, 1-80 characters, unique within the account.",
				Validators: []validator.String{stringvalidator.LengthBetween(1, 80), stringvalidator.NoneOf("default", "sg-legacy-open")},
			},
			"description": schema.StringAttribute{
				Optional: true, MarkdownDescription: "Group description.",
				Validators: []validator.String{stringvalidator.LengthBetween(1, 255)},
			},
		},
		Blocks: map[string]schema.Block{
			"rule": schema.SetNestedBlock{
				MarkdownDescription: "Allow rule. Each rule sets exactly one peer: `cidr`, `named_cidr_id`, " +
					"`security_group_id`, `zone_id` or `label`. Traffic not allowed by any rule is denied.",
				NestedObject: schema.NestedBlockObject{
					Attributes: map[string]schema.Attribute{
						"direction": schema.StringAttribute{
							Required: true, MarkdownDescription: "`ingress` or `egress`.",
							Validators: []validator.String{stringvalidator.OneOf("ingress", "egress")},
						},
						"protocol": schema.StringAttribute{
							Required: true, MarkdownDescription: "`tcp`, `udp`, `icmp` or `all`.",
							Validators: []validator.String{stringvalidator.OneOf("tcp", "udp", "icmp", "all")},
						},
						"from_port": schema.Int64Attribute{
							Optional: true, MarkdownDescription: "First port (1-65535). Required for `tcp`/`udp`; not allowed otherwise.",
							Validators: []validator.Int64{int64validator.Between(1, 65535)},
						},
						"to_port": schema.Int64Attribute{
							Optional: true, MarkdownDescription: "Last port (1-65535, at least `from_port`). Required for `tcp`/`udp`; not allowed otherwise.",
							Validators: []validator.Int64{int64validator.Between(1, 65535)},
						},
						"cidr":              optionalPeer("Peer IPv4 CIDR in network form.", cidrValidator{}),
						"named_cidr_id":     optionalPeer("Peer `vappcloud_named_cidr` ID."),
						"security_group_id": optionalPeer("Peer security group ID (members of that group)."),
						"zone_id": schema.Int64Attribute{
							Optional: true, MarkdownDescription: "Peer zone ID.",
							Validators: []validator.Int64{int64validator.AtLeast(1)},
						},
						"label": optionalPeer("Peer label selector `key=value`.",
							stringvalidator.RegexMatches(labelPeerPattern, "must be key=value")),
						"description": optionalPeer("Rule description.", stringvalidator.LengthBetween(1, 255)),
					},
				},
			},
		},
	}
}

func (r *securityGroupResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

func (r *securityGroupResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config securityGroupResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	for _, rule := range config.Rules {
		at := path.Root("rule")
		peers := 0
		for _, set := range []bool{
			!rule.CIDR.IsNull(), !rule.NamedCIDRID.IsNull(), !rule.SecurityGroupID.IsNull(),
			!rule.ZoneID.IsNull(), !rule.Label.IsNull(),
		} {
			if set {
				peers++
			}
		}
		if peers != 1 {
			resp.Diagnostics.AddAttributeError(at, "Rule needs exactly one peer",
				"Set exactly one of cidr, named_cidr_id, security_group_id, zone_id or label.")
		}
		if rule.Protocol.IsUnknown() || rule.FromPort.IsUnknown() || rule.ToPort.IsUnknown() {
			continue
		}
		ported := rule.Protocol.ValueString() == "tcp" || rule.Protocol.ValueString() == "udp"
		switch {
		case ported && (rule.FromPort.IsNull() || rule.ToPort.IsNull()):
			resp.Diagnostics.AddAttributeError(at, "Port range required", "tcp and udp rules need from_port and to_port.")
		case ported && rule.FromPort.ValueInt64() > rule.ToPort.ValueInt64():
			resp.Diagnostics.AddAttributeError(at, "Invalid port range", "from_port must not exceed to_port.")
		case !ported && (!rule.FromPort.IsNull() || !rule.ToPort.IsNull()):
			resp.Diagnostics.AddAttributeError(at, "Ports not allowed",
				fmt.Sprintf("%s rules cover every port; remove from_port and to_port.", rule.Protocol.ValueString()))
		}
	}
}

// securityRule is the comparable, wire-independent form of a rule.
type securityRule struct {
	Direction, Protocol string
	FromPort, ToPort    int64
	PeerType, Peer      string
	Description         string
}

func (rule securityRule) key() string {
	return strings.Join([]string{rule.Direction, rule.Protocol, strconv.FormatInt(rule.FromPort, 10),
		strconv.FormatInt(rule.ToPort, 10), rule.PeerType, rule.Peer, rule.Description}, "\x1f")
}

func rulesFromModel(models []securityGroupRuleModel) []securityRule {
	rules := make([]securityRule, 0, len(models))
	for _, model := range models {
		rule := securityRule{
			Direction: model.Direction.ValueString(), Protocol: model.Protocol.ValueString(),
			FromPort: model.FromPort.ValueInt64(), ToPort: model.ToPort.ValueInt64(),
			Description: model.Description.ValueString(),
		}
		switch {
		case !model.CIDR.IsNull():
			rule.PeerType, rule.Peer = "cidr", model.CIDR.ValueString()
		case !model.NamedCIDRID.IsNull():
			rule.PeerType, rule.Peer = "named_cidr", model.NamedCIDRID.ValueString()
		case !model.SecurityGroupID.IsNull():
			rule.PeerType, rule.Peer = "security_group", model.SecurityGroupID.ValueString()
		case !model.ZoneID.IsNull():
			rule.PeerType, rule.Peer = "zone", strconv.FormatInt(model.ZoneID.ValueInt64(), 10)
		case !model.Label.IsNull():
			rule.PeerType, rule.Peer = "label", model.Label.ValueString()
		}
		rules = append(rules, rule)
	}
	return rules
}

func ruleFromWire(wire client.SecurityGroupRule) securityRule {
	rule := securityRule{
		Direction: fromWire(ruleDirections, wire.Direction), Protocol: fromWire(ruleProtocols, wire.Protocol),
		FromPort: wire.FromPort, ToPort: wire.ToPort,
		PeerType: fromWire(peerTypes, wire.PeerType), Description: wire.Description,
	}
	if rule.PeerType == "cidr" {
		rule.Peer = wire.PeerCIDR
	} else {
		rule.Peer = wire.PeerID
	}
	if rule.Protocol != "tcp" && rule.Protocol != "udp" {
		rule.FromPort, rule.ToPort = 0, 0
	}
	return rule
}

func ruleModel(rule securityRule) securityGroupRuleModel {
	model := securityGroupRuleModel{
		Direction: types.StringValue(rule.Direction), Protocol: types.StringValue(rule.Protocol),
		FromPort: types.Int64Null(), ToPort: types.Int64Null(),
		CIDR: types.StringNull(), NamedCIDRID: types.StringNull(), SecurityGroupID: types.StringNull(),
		ZoneID: types.Int64Null(), Label: types.StringNull(), Description: types.StringNull(),
	}
	if rule.Protocol == "tcp" || rule.Protocol == "udp" {
		model.FromPort, model.ToPort = types.Int64Value(rule.FromPort), types.Int64Value(rule.ToPort)
	}
	if rule.Description != "" {
		model.Description = types.StringValue(rule.Description)
	}
	switch rule.PeerType {
	case "cidr":
		model.CIDR = types.StringValue(rule.Peer)
	case "named_cidr":
		model.NamedCIDRID = types.StringValue(rule.Peer)
	case "security_group":
		model.SecurityGroupID = types.StringValue(rule.Peer)
	case "zone":
		if zone, err := strconv.ParseInt(rule.Peer, 10, 64); err == nil {
			model.ZoneID = types.Int64Value(zone)
		}
	case "label":
		model.Label = types.StringValue(rule.Peer)
	}
	return model
}

func (r *securityGroupResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan securityGroupResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	account, err := accountNumber(ctx, r.client, plan.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	payload := map[string]any{
		"account_id": account, "name": plan.Name.ValueString(), "description": plan.Description.ValueString(),
	}
	key := createMutationKey(&resp.Diagnostics, "vappcloud_security_group.create")
	if resp.Diagnostics.HasError() {
		return
	}
	var group client.SecurityGroup
	if err := r.client.Do(ctx, http.MethodPost, "/networking/security-groups", payload, &group, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "create security group", err)
		return
	}
	// Record the group before adding rules: if a rule fails, Terraform still
	// tracks (and can repair or destroy) what was created.
	r.reconcileRules(ctx, account, group.ID, nil, rulesFromModel(plan.Rules), &resp.Diagnostics)
	r.refresh(ctx, account, plan.AccountID.ValueString(), group.ID, &plan, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, group.ID, plan.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *securityGroupResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state securityGroupResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	setResourceIdentity(ctx, resp.Identity, state.ID.ValueString(), state.AccountID.ValueString(), &resp.Diagnostics)
	account, err := accountNumber(ctx, r.client, state.AccountID.ValueString())
	if client.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	group, found, err := findSecurityGroup(ctx, r.client, account, state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to read security group", err.Error())
		return
	}
	if !found {
		resp.State.RemoveResource(ctx)
		return
	}
	if group.IsDefault {
		resp.Diagnostics.AddError("Default security group cannot be managed",
			"The account's default security group is platform-managed. Reference its ID instead.")
		return
	}
	securityGroupToState(group, &state)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	setResourceIdentity(ctx, resp.Identity, group.ID, state.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *securityGroupResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state securityGroupResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	account, err := accountNumber(ctx, r.client, state.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	group, found, err := findSecurityGroup(ctx, r.client, account, id)
	if err != nil || !found {
		resp.Diagnostics.AddError("Unable to read security group before update", errorOrNotFound(err))
		return
	}
	if group.Name != plan.Name.ValueString() || group.Description != plan.Description.ValueString() {
		payload := map[string]any{
			"account_id": account, "security_group_id": id, "name": plan.Name.ValueString(),
			"description": plan.Description.ValueString(), "expected_revision": group.Revision,
		}
		key := iamMutationKey(&resp.Diagnostics, "vappcloud_security_group.update", id, payload)
		if resp.Diagnostics.HasError() {
			return
		}
		if err := r.client.Do(ctx, http.MethodPut, "/networking/security-groups/"+client.Escape(id), payload, nil, key); err != nil {
			addMutationDiagnostic(&resp.Diagnostics, "update security group", err)
			return
		}
	}
	r.reconcileRules(ctx, account, id, group.Rules, rulesFromModel(plan.Rules), &resp.Diagnostics)
	r.refresh(ctx, account, plan.AccountID.ValueString(), id, &plan, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, id, plan.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *securityGroupResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state securityGroupResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	account, err := accountNumber(ctx, r.client, state.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	group, found, err := findSecurityGroup(ctx, r.client, account, id)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read security group before delete", err.Error())
		return
	}
	if !found {
		return
	}
	// The API refuses to delete a group that still owns rules.
	r.reconcileRules(ctx, account, id, group.Rules, nil, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	group, found, err = findSecurityGroup(ctx, r.client, account, id)
	if err != nil || !found {
		if err != nil {
			resp.Diagnostics.AddError("Unable to read security group before delete", err.Error())
		}
		return
	}
	key := iamMutationKey(&resp.Diagnostics, "vappcloud_security_group.delete", id, nil)
	if resp.Diagnostics.HasError() {
		return
	}
	endpoint := networkingPath("/networking/security-groups/"+client.Escape(id), account,
		url.Values{"expected_revision": {strconv.FormatInt(group.Revision.Int64(), 10)}})
	if err := r.client.Do(ctx, http.MethodDelete, endpoint, nil, nil, key); err != nil && !client.IsNotFound(err) {
		addMutationDiagnostic(&resp.Diagnostics,
			"delete security group (detach it and remove rules in other groups that reference it first)", err)
	}
}

func (r *securityGroupResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	accountID, id, ok := compositeImportID(req.ID, "security group", &resp.Diagnostics)
	if !ok {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
	setResourceIdentity(ctx, resp.Identity, id, accountID, &resp.Diagnostics)
}

// reconcileRules converges the group's rules on desired: missing rules are
// created first, then rules no longer configured are removed.
func (r *securityGroupResource) reconcileRules(
	ctx context.Context, account int64, groupID string,
	current []client.SecurityGroupRule, desired []securityRule, diagnostics *diag.Diagnostics,
) {
	have := map[string]client.SecurityGroupRule{}
	for _, wire := range current {
		have[ruleFromWire(wire).key()] = wire
	}
	want := map[string]securityRule{}
	for _, rule := range desired {
		want[rule.key()] = rule
	}
	keys := make([]string, 0, len(want))
	for key := range want {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if _, ok := have[key]; ok {
			continue
		}
		rule := want[key]
		payload := map[string]any{
			"account_id": account, "security_group_id": groupID, "expected_revision": 0,
			"direction": ruleDirections[rule.Direction], "protocol": ruleProtocols[rule.Protocol],
			"from_port": rule.FromPort, "to_port": rule.ToPort, "peer_type": peerTypes[rule.PeerType],
			"description": rule.Description,
		}
		if rule.PeerType == "cidr" {
			payload["peer_cidr"] = rule.Peer
		} else {
			payload["peer_id"] = rule.Peer
		}
		mutation := iamMutationKey(diagnostics, "vappcloud_security_group.rule.create", groupID, payload)
		if diagnostics.HasError() {
			return
		}
		if err := r.client.Do(ctx, http.MethodPost, "/networking/security-groups/"+client.Escape(groupID)+"/rules", payload, nil, mutation); err != nil {
			addMutationDiagnostic(diagnostics, "add security group rule", err)
			return
		}
	}
	for key, wire := range have {
		if _, ok := want[key]; ok {
			continue
		}
		mutation := iamMutationKey(diagnostics, "vappcloud_security_group.rule.delete", wire.ID, nil)
		if diagnostics.HasError() {
			return
		}
		endpoint := networkingPath("/networking/security-groups/"+client.Escape(groupID)+"/rules/"+client.Escape(wire.ID), account,
			url.Values{"expected_revision": {strconv.FormatInt(wire.Revision.Int64(), 10)}})
		if err := r.client.Do(ctx, http.MethodDelete, endpoint, nil, nil, mutation); err != nil && !client.IsNotFound(err) {
			addMutationDiagnostic(diagnostics, "remove security group rule", err)
			return
		}
	}
}

func (r *securityGroupResource) refresh(ctx context.Context, account int64, accountID, id string, state *securityGroupResourceModel, diagnostics *diag.Diagnostics) {
	group, found, err := findSecurityGroup(ctx, r.client, account, id)
	if err != nil || !found {
		diagnostics.AddError("Unable to read security group after changes", errorOrNotFound(err))
		state.ID = types.StringValue(id)
		state.AccountID = types.StringValue(accountID)
		return
	}
	securityGroupToState(group, state)
}

func securityGroupToState(group client.SecurityGroup, state *securityGroupResourceModel) {
	state.ID = types.StringValue(group.ID)
	state.Name = types.StringValue(group.Name)
	if group.Description == "" {
		state.Description = types.StringNull()
	} else {
		state.Description = types.StringValue(group.Description)
	}
	rules := make([]securityGroupRuleModel, 0, len(group.Rules))
	for _, wire := range group.Rules {
		rules = append(rules, ruleModel(ruleFromWire(wire)))
	}
	if len(rules) == 0 {
		rules = nil
	}
	state.Rules = rules
}

var (
	_ resource.Resource                   = &securityGroupResource{}
	_ resource.ResourceWithConfigure      = &securityGroupResource{}
	_ resource.ResourceWithIdentity       = &securityGroupResource{}
	_ resource.ResourceWithImportState    = &securityGroupResource{}
	_ resource.ResourceWithValidateConfig = &securityGroupResource{}
)
