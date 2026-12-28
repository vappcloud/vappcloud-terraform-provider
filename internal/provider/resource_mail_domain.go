package provider

import (
	"context"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

type mailDomainModel struct {
	ID             types.String `tfsdk:"id"`
	AccountID      types.String `tfsdk:"account_id"`
	Name           types.String `tfsdk:"name"`
	Use            types.String `tfsdk:"use"`
	AliasOf        types.String `tfsdk:"alias_of"`
	DNSMode        types.String `tfsdk:"dns_mode"`
	PlusAddressing types.Bool   `tfsdk:"plus_addressing"`
	Status         types.String `tfsdk:"status"`
	StatusReason   types.String `tfsdk:"status_reason"`
	Records        types.List   `tfsdk:"records"`
}

func mailDomainSchema() schema.Schema {
	replaceUnless := func(from, to, description string) planmodifier.String {
		return stringplanmodifier.RequiresReplaceIf(func(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
			allowed := req.StateValue.ValueString() == from && req.PlanValue.ValueString() == to
			resp.RequiresReplace = !allowed && !req.StateValue.IsNull() && !req.PlanValue.IsUnknown()
		}, description, description)
	}
	return schema.Schema{
		MarkdownDescription: "A domain of the account's mail service, such as `example.com`. Creating it does not wait for its DNS records: " +
			"publish `records` at your DNS provider, or let the platform do it with `dns_mode = \"automatic\"`.",
		Attributes: map[string]schema.Attribute{
			"id":         computedID(),
			"account_id": immutableString(mailAccountID),
			"name": schema.StringAttribute{
				Required: true, MarkdownDescription: "Domain name in small letters. Changing it replaces the domain.",
				Validators:    []validator.String{stringvalidator.LengthAtMost(253), stringvalidator.RegexMatches(mailDomainName, "must be a domain name in small letters, such as example.com")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"use": schema.StringAttribute{
				Optional: true, Computed: true, Default: stringdefault.StaticString("inboxes"),
				MarkdownDescription: "`inboxes` (the default), `sending` for a domain that only sends, or `alias` for another name of the domain " +
					"in `alias_of`. Only `sending` can change, to `inboxes`; any other change replaces the domain.",
				Validators:    []validator.String{stringvalidator.OneOf("inboxes", "sending", "alias")},
				PlanModifiers: []planmodifier.String{replaceUnless("sending", "inboxes", "Any change but sending to inboxes replaces the domain.")},
			},
			"alias_of": schema.StringAttribute{
				Optional: true, MarkdownDescription: "Name of the domain that owns the addresses; only with `use = \"alias\"`. Changing it replaces the domain.",
				Validators:    []validator.String{stringvalidator.RegexMatches(mailDomainName, "must be a domain name in small letters")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"dns_mode": schema.StringAttribute{
				Optional: true, Computed: true,
				MarkdownDescription: "`automatic` lets the platform write the records in a connected DNS zone; it needs the permission " +
					"`compute:ManageProvider`. With `manual` you publish them. Unset is automatic when that is possible. Only `manual` can " +
					"change, to `automatic`; the other way replaces the domain.",
				Validators: []validator.String{stringvalidator.OneOf("automatic", "manual")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown(),
					replaceUnless("manual", "automatic", "Changing automatic to manual replaces the domain.")},
			},
			"plus_addressing": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(true),
				MarkdownDescription: "Deliver `anna+news@example.com` to `anna@example.com`. Defaults to `true`.",
			},
			"status":        computedString("Status: `pending`, `ready` or `attention`. It changes on its own when the DNS records are found."),
			"status_reason": computedString("What is still missing."),
			"records": mailRecordsAttribute("DNS records this domain needs. The records of the mail server's own name are in " +
				"`hostname_records` of `vappcloud_mail`."),
		},
	}
}

func mailDomainToState(item client.MailDomain, state *mailDomainModel) {
	state.ID, state.Name, state.Use = types.StringValue(item.ID), types.StringValue(item.Name), types.StringValue(item.Use)
	state.AliasOf, state.DNSMode = stringOrNullValue(item.AliasOf), types.StringValue(item.DNSMode)
	state.PlusAddressing = types.BoolValue(item.PlusAddressing)
	state.Status, state.StatusReason = types.StringValue(item.Status), types.StringValue(item.StatusReason)
	state.Records = mailRecords(item.Records)
}

func NewMailDomainResource() resource.Resource {
	return &mailItem[mailDomainModel]{
		typeName: "_mail_domain", noun: "mail domain", schema: mailDomainSchema,
		key: func(m *mailDomainModel) (*types.String, *types.String) { return &m.AccountID, &m.ID },
		create: func(ctx context.Context, c *client.Client, plan, _ *mailDomainModel, saveID func(string), diagnostics *diag.Diagnostics) {
			if (plan.Use.ValueString() == "alias") == plan.AliasOf.IsNull() {
				diagnostics.AddAttributeError(path.Root("alias_of"), "Invalid mail domain", `Give alias_of with use = "alias", and only then.`)
				return
			}
			accountID, wantedMode := plan.AccountID.ValueString(), plan.DNSMode
			payload := map[string]any{"name": plan.Name.ValueString(), "use": plan.Use.ValueString(), "alias_of": plan.AliasOf.ValueString()}
			if !wantedMode.IsUnknown() {
				payload["dns_mode"] = wantedMode.ValueString()
			}
			var item client.MailDomain
			if !mailMutate(ctx, c, http.MethodPost, "/domains", accountID, "create mail domain", payload, &item, diagnostics) {
				return
			}
			saveID(item.ID)
			if item.PlusAddressing != plan.PlusAddressing.ValueBool() && !mailMutate(ctx, c, http.MethodPatch, "/domains/"+client.Escape(item.ID), accountID,
				"update mail domain", map[string]any{"plus_addressing": plan.PlusAddressing.ValueBool()}, &item, diagnostics) {
				return
			}
			mailDomainToState(item, plan)
			// A zone that is connected or lost at this moment shows in the next plan, not as an inconsistent result.
			if !wantedMode.IsUnknown() {
				plan.DNSMode = wantedMode
			}
		},
		read: func(ctx context.Context, c *client.Client, state *mailDomainModel, _ *diag.Diagnostics) (bool, error) {
			var item client.MailDomain
			found, err := mailFound(ctx, c, "/domains/"+client.Escape(state.ID.ValueString()), state.AccountID.ValueString(), &item)
			if found {
				mailDomainToState(item, state)
			}
			return found, err
		},
		update: func(ctx context.Context, c *client.Client, plan, state, _ *mailDomainModel, diagnostics *diag.Diagnostics) {
			payload := map[string]any{"plus_addressing": plan.PlusAddressing.ValueBool()}
			if !plan.Use.Equal(state.Use) {
				payload["use"] = plan.Use.ValueString()
			}
			wantedMode := plan.DNSMode
			if !wantedMode.IsUnknown() && !wantedMode.Equal(state.DNSMode) {
				payload["dns_mode"] = wantedMode.ValueString()
			}
			var item client.MailDomain
			if mailMutate(ctx, c, http.MethodPatch, "/domains/"+client.Escape(state.ID.ValueString()), state.AccountID.ValueString(), "update mail domain", payload, &item, diagnostics) {
				mailDomainToState(item, plan)
				if !wantedMode.IsUnknown() {
					plan.DNSMode = wantedMode
				}
			}
		},
		remove: func(ctx context.Context, c *client.Client, state *mailDomainModel, key string) error {
			return c.Do(ctx, http.MethodDelete, mailPath("/domains/"+client.Escape(state.ID.ValueString()), state.AccountID.ValueString()), nil, nil, key)
		},
	}
}

// The catch-all is a resource of its own: it needs an inbox, which needs the domain.
type mailCatchAllModel struct {
	ID        types.String `tfsdk:"id"`
	AccountID types.String `tfsdk:"account_id"`
	DomainID  types.String `tfsdk:"domain_id"`
	Address   types.String `tfsdk:"address"`
}

func NewMailCatchAllResource() resource.Resource {
	set := func(ctx context.Context, c *client.Client, plan *mailCatchAllModel, diagnostics *diag.Diagnostics) bool {
		return mailMutate(ctx, c, http.MethodPatch, "/domains/"+client.Escape(plan.DomainID.ValueString()), plan.AccountID.ValueString(), "set the catch-all address",
			map[string]any{"unknown_recipients": "catch_all", "catch_all_address": plan.Address.ValueString()}, &client.MailDomain{}, diagnostics)
	}
	return &mailItem[mailCatchAllModel]{
		typeName: "_mail_catch_all", noun: "catch-all address",
		schema: func() schema.Schema {
			return schema.Schema{
				MarkdownDescription: "Collects the mail for unknown addresses of a domain in one address. Without it such mail is refused. " +
					"Use it once for a domain.",
				Attributes: map[string]schema.Attribute{
					"id":         computedID(),
					"account_id": immutableString(mailAccountID),
					"domain_id":  immutableString("ID of the `vappcloud_mail_domain`, which must have `use = \"inboxes\"`. Changing it replaces the resource."),
					"address": schema.StringAttribute{
						Required:            true,
						MarkdownDescription: "Address that gets the mail. It must exist: take it from a `vappcloud_mail_inbox` or `vappcloud_mail_address`.",
						Validators:          []validator.String{stringvalidator.RegexMatches(mailOwnAddress, mailAddressRule)},
					},
				},
			}
		},
		key: func(m *mailCatchAllModel) (*types.String, *types.String) { return &m.AccountID, &m.ID },
		create: func(ctx context.Context, c *client.Client, plan, _ *mailCatchAllModel, _ func(string), diagnostics *diag.Diagnostics) {
			if set(ctx, c, plan, diagnostics) {
				plan.ID = plan.DomainID
			}
		},
		read: func(ctx context.Context, c *client.Client, state *mailCatchAllModel, _ *diag.Diagnostics) (bool, error) {
			var item client.MailDomain
			found, err := mailFound(ctx, c, "/domains/"+client.Escape(state.ID.ValueString()), state.AccountID.ValueString(), &item)
			if !found || item.UnknownRecipients != "catch_all" {
				return false, err
			}
			state.DomainID, state.Address = state.ID, types.StringValue(item.CatchAllAddress)
			return true, nil
		},
		update: func(ctx context.Context, c *client.Client, plan, _, _ *mailCatchAllModel, diagnostics *diag.Diagnostics) {
			set(ctx, c, plan, diagnostics)
			plan.ID = plan.DomainID
		},
		remove: func(ctx context.Context, c *client.Client, state *mailCatchAllModel, key string) error {
			return c.Do(ctx, http.MethodPatch, "/v1/mail/domains/"+client.Escape(state.ID.ValueString()),
				map[string]any{"account_id": state.AccountID.ValueString(), "unknown_recipients": "reject"}, nil, key)
		},
	}
}
