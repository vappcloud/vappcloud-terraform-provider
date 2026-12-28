package provider

import (
	"context"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

type mailInboxModel struct {
	ID                types.String         `tfsdk:"id"`
	AccountID         types.String         `tfsdk:"account_id"`
	Address           types.String         `tfsdk:"address"`
	Name              types.String         `tfsdk:"name"`
	PasswordWO        types.String         `tfsdk:"password_wo"`
	PasswordWOVersion types.Int64          `tfsdk:"password_wo_version"`
	Aliases           types.Set            `tfsdk:"aliases"`
	QuotaMiB          types.Int64          `tfsdk:"quota_mib"`
	DailyLimit        types.Int64          `tfsdk:"daily_limit"`
	CanSend           types.Bool           `tfsdk:"can_send"`
	Suspended         types.Bool           `tfsdk:"suspended"`
	Forwarding        *mailForwardingModel `tfsdk:"forwarding"`
}

type mailForwardingModel struct {
	To       types.Set  `tfsdk:"to"`
	KeepCopy types.Bool `tfsdk:"keep_copy"`
}

func mailInboxSchema() schema.Schema {
	limit := func(description string, checks ...validator.Int64) schema.Int64Attribute {
		return schema.Int64Attribute{Optional: true, Computed: true, MarkdownDescription: description, Validators: checks,
			PlanModifiers: []planmodifier.Int64{int64planmodifier.UseStateForUnknown()}}
	}
	return schema.Schema{
		MarkdownDescription: "An inbox of the account's mail service. Destroying it deletes the inbox with its mail; the platform keeps both for " +
			"`keep_deleted_days` of `vappcloud_mail`, and a person can bring them back in the Console until then.",
		Attributes: map[string]schema.Attribute{
			"id":         computedID(),
			"account_id": immutableString(mailAccountID),
			"address": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Address in small letters, in a `vappcloud_mail_domain` with `use = \"inboxes\"`. **Changing it replaces the " +
					"inbox, and its mail does not move along.**",
				Validators:    []validator.String{stringvalidator.RegexMatches(mailOwnAddress, mailAddressRule)},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"name": schema.StringAttribute{
				Optional: true, Computed: true, Default: stringdefault.StaticString(""), MarkdownDescription: "Name of the person, at most 100 characters.",
				Validators: []validator.String{stringvalidator.UTF8LengthAtMost(100)},
			},
			"password_wo": schema.StringAttribute{
				Required: true, WriteOnly: true, Sensitive: true,
				MarkdownDescription: "First password, at least `password_min_length` characters. Write-only: never stored in the state or in a plan. " +
					"A person can change it later. To set another one, also change `password_wo_version`.",
				Validators: []validator.String{stringvalidator.UTF8LengthBetween(8, 200)},
			},
			"password_wo_version": schema.Int64Attribute{
				Optional: true, MarkdownDescription: "Change this number to send `password_wo` again.",
				Validators: []validator.Int64{int64validator.AtLeast(1)},
			},
			"aliases": schema.SetAttribute{
				ElementType: types.StringType, Optional: true, Computed: true, Default: setdefault.StaticValue(mailSet(nil)),
				MarkdownDescription: "More addresses of this inbox, at most 50.",
				Validators:          mailSetValidators(0, 50, mailOwnAddress, mailAddressRule),
			},
			"quota_mib": limit("Space in MiB, 100-1048576. `0` means no limit. Unset takes `default_quota_mib` of `vappcloud_mail`.",
				int64validator.Any(int64validator.OneOf(0), int64validator.Between(100, 1<<20))),
			"daily_limit": limit("Recipients a day. `0` means no limit. Unset takes `default_daily_limit` of `vappcloud_mail`.",
				int64validator.Between(0, 1_000_000)),
			"can_send": schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(true),
				MarkdownDescription: "Whether the inbox may send mail. Defaults to `true`."},
			"suspended": schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false),
				MarkdownDescription: "Lock the inbox without deleting it. Defaults to `false`."},
			"forwarding": schema.SingleNestedAttribute{
				Optional: true, MarkdownDescription: "Send incoming mail on. Without it nothing is forwarded.",
				Attributes: map[string]schema.Attribute{
					"to": schema.SetAttribute{ElementType: types.StringType, Required: true, MarkdownDescription: "Addresses, here or elsewhere, 1-20.",
						Validators: mailSetValidators(1, 20, mailAnyAddress, mailAddressRule)},
					"keep_copy": schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(true),
						MarkdownDescription: "Keep a copy in the inbox. Defaults to `true`."},
				},
			},
		},
	}
}

func mailInboxToState(item client.MailInbox, state *mailInboxModel) {
	state.ID, state.Address, state.Name = types.StringValue(item.ID), types.StringValue(item.Address), types.StringValue(item.Name)
	state.Aliases = mailSet(item.Aliases)
	state.QuotaMiB, state.DailyLimit = types.Int64Value(item.QuotaBytes.Int64()/mib), types.Int64Value(item.DailyLimit)
	state.CanSend, state.Suspended = types.BoolValue(item.CanSend), types.BoolValue(item.Status == "suspended")
	state.Forwarding = nil
	if item.Forwarding != nil && len(item.Forwarding.To) > 0 {
		state.Forwarding = &mailForwardingModel{To: mailSet(item.Forwarding.To), KeepCopy: types.BoolValue(item.Forwarding.KeepCopy)}
	}
}

// mailInboxChanges is what the plan wants beyond what a new inbox has.
func mailInboxChanges(ctx context.Context, plan *mailInboxModel, current client.MailInbox, diagnostics *diag.Diagnostics) map[string]any {
	var wanted mailInboxModel
	mailInboxToState(current, &wanted)
	changes := map[string]any{}
	if !plan.Name.Equal(wanted.Name) {
		changes["name"] = plan.Name.ValueString()
	}
	if !plan.Suspended.Equal(wanted.Suspended) {
		changes["status"] = map[bool]string{true: "suspended", false: "active"}[plan.Suspended.ValueBool()]
	}
	if !plan.CanSend.Equal(wanted.CanSend) {
		changes["can_send"] = plan.CanSend.ValueBool()
	}
	if !plan.QuotaMiB.IsUnknown() && !plan.QuotaMiB.Equal(wanted.QuotaMiB) {
		changes["quota_bytes"] = client.Version(plan.QuotaMiB.ValueInt64() * mib)
	}
	if !plan.DailyLimit.IsUnknown() && !plan.DailyLimit.Equal(wanted.DailyLimit) {
		changes["daily_limit"] = plan.DailyLimit.ValueInt64()
	}
	if !plan.Aliases.Equal(wanted.Aliases) {
		changes["aliases"] = map[string]any{"items": mailStrings(ctx, plan.Aliases, diagnostics)}
	}
	switch {
	case plan.Forwarding == nil && wanted.Forwarding != nil:
		changes["forwarding"] = map[string]any{"to": []string{}, "keep_copy": true}
	case plan.Forwarding != nil && (wanted.Forwarding == nil || !plan.Forwarding.To.Equal(wanted.Forwarding.To) || !plan.Forwarding.KeepCopy.Equal(wanted.Forwarding.KeepCopy)):
		changes["forwarding"] = map[string]any{"to": mailStrings(ctx, plan.Forwarding.To, diagnostics), "keep_copy": plan.Forwarding.KeepCopy.ValueBool()}
	}
	return changes
}

func NewMailInboxResource() resource.Resource {
	apply := func(ctx context.Context, c *client.Client, plan *mailInboxModel, current client.MailInbox, diagnostics *diag.Diagnostics) {
		changes := mailInboxChanges(ctx, plan, current, diagnostics)
		if len(changes) > 0 && !diagnostics.HasError() {
			mailMutate(ctx, c, http.MethodPatch, "/inboxes/"+client.Escape(current.ID), plan.AccountID.ValueString(), "update inbox", changes, &current, diagnostics)
		}
		if !diagnostics.HasError() {
			mailInboxToState(current, plan)
		}
	}
	return &mailItem[mailInboxModel]{
		typeName: "_mail_inbox", noun: "inbox", schema: mailInboxSchema,
		key: func(m *mailInboxModel) (*types.String, *types.String) { return &m.AccountID, &m.ID },
		create: func(ctx context.Context, c *client.Client, plan, config *mailInboxModel, saveID func(string), diagnostics *diag.Diagnostics) {
			payload := map[string]any{"address": plan.Address.ValueString(), "name": plan.Name.ValueString(), "password": config.PasswordWO.ValueString(),
				"aliases": mailStrings(ctx, plan.Aliases, diagnostics)}
			if !plan.QuotaMiB.IsUnknown() {
				payload["quota_bytes"] = client.Version(plan.QuotaMiB.ValueInt64() * mib)
			}
			var created client.MailInboxSecret
			if diagnostics.HasError() || !mailMutate(ctx, c, http.MethodPost, "/inboxes", plan.AccountID.ValueString(), "create inbox", payload, &created, diagnostics) {
				return
			}
			saveID(created.Inbox.ID)
			apply(ctx, c, plan, created.Inbox, diagnostics)
		},
		read: func(ctx context.Context, c *client.Client, state *mailInboxModel, _ *diag.Diagnostics) (bool, error) {
			var item client.MailInbox
			found, err := mailFound(ctx, c, "/inboxes/"+client.Escape(state.ID.ValueString()), state.AccountID.ValueString(), &item)
			if found {
				mailInboxToState(item, state)
			}
			return found, err
		},
		update: func(ctx context.Context, c *client.Client, plan, state, config *mailInboxModel, diagnostics *diag.Diagnostics) {
			route, accountID := "/inboxes/"+client.Escape(state.ID.ValueString()), state.AccountID.ValueString()
			var current client.MailInbox
			if err := c.Do(ctx, http.MethodGet, mailPath(route, accountID), nil, &current, ""); err != nil {
				diagnostics.AddError("Unable to read VAppCloud resource", err.Error())
				return
			}
			// An import has no number yet; the first one also sends the password, because nobody knows which one is set.
			if !plan.PasswordWOVersion.Equal(state.PasswordWOVersion) && !mailMutate(ctx, c, http.MethodPost, route+"/password", accountID, "set the password of the inbox",
				map[string]any{"password": config.PasswordWO.ValueString()}, &client.MailInboxSecret{}, diagnostics) {
				return
			}
			apply(ctx, c, plan, current, diagnostics)
		},
		remove: func(ctx context.Context, c *client.Client, state *mailInboxModel, key string) error {
			return c.Do(ctx, http.MethodDelete, mailPath("/inboxes/"+client.Escape(state.ID.ValueString()), state.AccountID.ValueString()), nil, nil, key)
		},
	}
}

type mailAddressModel struct {
	ID           types.String `tfsdk:"id"`
	AccountID    types.String `tfsdk:"account_id"`
	Address      types.String `tfsdk:"address"`
	Kind         types.String `tfsdk:"kind"`
	Name         types.String `tfsdk:"name"`
	DeliversTo   types.Set    `tfsdk:"delivers_to"`
	CanSendAs    types.Bool   `tfsdk:"can_send_as"`
	InternalOnly types.Bool   `tfsdk:"internal_only"`
}

func NewMailAddressResource() resource.Resource {
	fields := func(ctx context.Context, plan *mailAddressModel, diagnostics *diag.Diagnostics) map[string]any {
		return map[string]any{"name": plan.Name.ValueString(), "can_send_as": plan.CanSendAs.ValueBool(), "internal_only": plan.InternalOnly.ValueBool(),
			"delivers_to": mailStrings(ctx, plan.DeliversTo, diagnostics)}
	}
	toState := func(item client.MailAddress, state *mailAddressModel) {
		state.ID, state.Address, state.Kind = types.StringValue(item.ID), types.StringValue(item.Address), types.StringValue(item.Kind)
		state.Name, state.DeliversTo = types.StringValue(item.Name), mailSet(item.DeliversTo)
		state.CanSendAs, state.InternalOnly = types.BoolValue(item.CanSendAs), types.BoolValue(item.InternalOnly)
	}
	return &mailItem[mailAddressModel]{
		typeName: "_mail_address", noun: "mail address",
		schema: func() schema.Schema {
			return schema.Schema{
				MarkdownDescription: "An address without an inbox of its own: an alias or a group that delivers to other addresses.",
				Attributes: map[string]schema.Attribute{
					"id":         computedID(),
					"account_id": immutableString(mailAccountID),
					"address": schema.StringAttribute{
						Required: true, MarkdownDescription: "Address in small letters, in a `vappcloud_mail_domain` with `use = \"inboxes\"`. Changing it replaces the resource.",
						Validators:    []validator.String{stringvalidator.RegexMatches(mailOwnAddress, mailAddressRule)},
						PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
					},
					"kind": schema.StringAttribute{
						Optional: true, Computed: true, Default: stringdefault.StaticString("alias"),
						MarkdownDescription: "`alias` (the default) or `group`. Changing it replaces the resource.",
						Validators:          []validator.String{stringvalidator.OneOf("alias", "group")},
						PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
					},
					"name": schema.StringAttribute{Optional: true, Computed: true, Default: stringdefault.StaticString(""),
						MarkdownDescription: "Name to show, at most 100 characters.", Validators: []validator.String{stringvalidator.UTF8LengthAtMost(100)}},
					"delivers_to": schema.SetAttribute{ElementType: types.StringType, Required: true,
						MarkdownDescription: "Inboxes here or addresses elsewhere, 1-500. An address here must be an inbox and must exist first: take it from a `vappcloud_mail_inbox`.",
						Validators:          mailSetValidators(1, 500, mailAnyAddress, mailAddressRule)},
					"can_send_as": schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false),
						MarkdownDescription: "Whether members may send from this address. Defaults to `false`."},
					"internal_only": schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false),
						MarkdownDescription: "Whether only this account's own mail may be sent to it. Defaults to `false`."},
				},
			}
		},
		key: func(m *mailAddressModel) (*types.String, *types.String) { return &m.AccountID, &m.ID },
		create: func(ctx context.Context, c *client.Client, plan, _ *mailAddressModel, _ func(string), diagnostics *diag.Diagnostics) {
			payload := fields(ctx, plan, diagnostics)
			payload["address"], payload["kind"] = plan.Address.ValueString(), plan.Kind.ValueString()
			var item client.MailAddress
			if !diagnostics.HasError() && mailMutate(ctx, c, http.MethodPost, "/addresses", plan.AccountID.ValueString(), "create mail address", payload, &item, diagnostics) {
				toState(item, plan)
			}
		},
		read: func(ctx context.Context, c *client.Client, state *mailAddressModel, _ *diag.Diagnostics) (bool, error) {
			item, found, err := mailListed(ctx, c, "/addresses", state.AccountID.ValueString(), func(item client.MailAddress) bool { return item.ID == state.ID.ValueString() })
			if found {
				toState(item, state)
			}
			return found, err
		},
		update: func(ctx context.Context, c *client.Client, plan, state, _ *mailAddressModel, diagnostics *diag.Diagnostics) {
			payload := fields(ctx, plan, diagnostics)
			payload["delivers_to"] = map[string]any{"items": payload["delivers_to"]}
			var item client.MailAddress
			if !diagnostics.HasError() && mailMutate(ctx, c, http.MethodPatch, "/addresses/"+client.Escape(state.ID.ValueString()), state.AccountID.ValueString(),
				"update mail address", payload, &item, diagnostics) {
				toState(item, plan)
			}
		},
		remove: func(ctx context.Context, c *client.Client, state *mailAddressModel, key string) error {
			return c.Do(ctx, http.MethodDelete, mailPath("/addresses/"+client.Escape(state.ID.ValueString()), state.AccountID.ValueString()), nil, nil, key)
		},
	}
}
