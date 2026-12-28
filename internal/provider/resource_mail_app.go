package provider

import (
	"context"
	"net/http"
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

func secretVersion() schema.Int64Attribute {
	return schema.Int64Attribute{Optional: true, MarkdownDescription: "Change this number to get a new secret. The old one stops working at once.",
		Validators: []validator.Int64{int64validator.AtLeast(1)}}
}

func pausedAttribute(description string) schema.BoolAttribute {
	return schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false), MarkdownDescription: description + " Defaults to `false`."}
}

func mailStatus(paused types.Bool) string {
	if paused.ValueBool() {
		return "paused"
	}
	return "active"
}

type mailAppModel struct {
	ID             types.String `tfsdk:"id"`
	AccountID      types.String `tfsdk:"account_id"`
	Name           types.String `tfsdk:"name"`
	AllowedSenders types.Set    `tfsdk:"allowed_senders"`
	DailyLimit     types.Int64  `tfsdk:"daily_limit"`
	Paused         types.Bool   `tfsdk:"paused"`
	SecretVersion  types.Int64  `tfsdk:"secret_version"`
	Username       types.String `tfsdk:"username"`
	Password       types.String `tfsdk:"password"`
	APIKey         types.String `tfsdk:"api_key"`
}

func NewMailAppResource() resource.Resource {
	toState := func(item client.MailApp, state *mailAppModel) {
		state.ID, state.Name, state.Username = types.StringValue(item.ID), types.StringValue(item.Name), types.StringValue(item.Username)
		state.AllowedSenders, state.DailyLimit = mailSet(item.AllowedSenders), types.Int64Value(item.DailyLimit)
		state.Paused = types.BoolValue(item.Status == "paused")
	}
	return &mailItem[mailAppModel]{
		typeName: "_mail_app", noun: "app credential",
		schema: func() schema.Schema {
			return schema.Schema{
				MarkdownDescription: "A login with which one of your applications sends mail: over SMTP with `username` and `password`, or over HTTPS " +
					"with `api_key` to `send_api_url` of `vappcloud_mail`.",
				Attributes: map[string]schema.Attribute{
					"id":         computedID(),
					"account_id": immutableString(mailAccountID),
					"name": schema.StringAttribute{Required: true, MarkdownDescription: "Name of the application, 1-100 characters.",
						Validators: []validator.String{stringvalidator.UTF8LengthBetween(1, 100)}},
					"allowed_senders": schema.SetAttribute{ElementType: types.StringType, Required: true,
						MarkdownDescription: "Addresses it may send from: `orders@example.com`, or `*@example.com` for a whole domain. The domain must be a `vappcloud_mail_domain`.",
						Validators:          mailSetValidators(1, 200, mailAppSender, "must be an address in small letters, such as orders@example.com, or *@example.com")},
					"daily_limit": schema.Int64Attribute{Optional: true, Computed: true, Default: int64default.StaticInt64(0),
						MarkdownDescription: "Recipients a day. `0`, the default, means no limit.", Validators: []validator.Int64{int64validator.Between(0, 10_000_000)}},
					"paused":         pausedAttribute("Stop the application from sending without deleting its login."),
					"secret_version": secretVersion(),
					"username":       immutableComputedString("SMTP user name."),
					"password":       onceShown("SMTP password."),
					"api_key":        onceShown("Key for the HTTPS API; the same secret in another form."),
				},
			}
		},
		key: func(m *mailAppModel) (*types.String, *types.String) { return &m.AccountID, &m.ID },
		create: func(ctx context.Context, c *client.Client, plan, _ *mailAppModel, saveID func(string), diagnostics *diag.Diagnostics) {
			accountID, paused := plan.AccountID.ValueString(), plan.Paused
			payload := map[string]any{"name": plan.Name.ValueString(), "allowed_senders": mailStrings(ctx, plan.AllowedSenders, diagnostics), "daily_limit": plan.DailyLimit.ValueInt64()}
			var created client.MailAppSecret
			if diagnostics.HasError() || !mailMutate(ctx, c, http.MethodPost, "/apps", accountID, "create app credential", payload, &created, diagnostics) {
				return
			}
			saveID(created.App.ID)
			if paused.ValueBool() && !mailMutate(ctx, c, http.MethodPatch, "/apps/"+client.Escape(created.App.ID), accountID, "pause app credential",
				map[string]any{"status": "paused"}, &created.App, diagnostics) {
				return
			}
			toState(created.App, plan)
			plan.Password, plan.APIKey = types.StringValue(created.Password), types.StringValue(created.APIKey)
		},
		read: func(ctx context.Context, c *client.Client, state *mailAppModel, _ *diag.Diagnostics) (bool, error) {
			item, found, err := mailListed(ctx, c, "/apps", state.AccountID.ValueString(), func(item client.MailApp) bool { return item.ID == state.ID.ValueString() })
			if found {
				toState(item, state)
			}
			return found, err
		},
		update: func(ctx context.Context, c *client.Client, plan, state, _ *mailAppModel, diagnostics *diag.Diagnostics) {
			route, accountID := "/apps/"+client.Escape(state.ID.ValueString()), state.AccountID.ValueString()
			payload := map[string]any{"name": plan.Name.ValueString(), "status": mailStatus(plan.Paused), "daily_limit": plan.DailyLimit.ValueInt64(),
				"allowed_senders": map[string]any{"items": mailStrings(ctx, plan.AllowedSenders, diagnostics)}}
			var item client.MailApp
			if diagnostics.HasError() || !mailMutate(ctx, c, http.MethodPatch, route, accountID, "update app credential", payload, &item, diagnostics) {
				return
			}
			// Last, so that a secret is never made and then lost by a change that fails after it.
			if plan.SecretVersion.Equal(state.SecretVersion) {
				plan.Password, plan.APIKey = state.Password, state.APIKey
			} else {
				var rotated client.MailAppSecret
				if !mailMutate(ctx, c, http.MethodPost, route+"/rotate", accountID, "change the secret of the app credential", map[string]any{}, &rotated, diagnostics) {
					return
				}
				plan.Password, plan.APIKey = types.StringValue(rotated.Password), types.StringValue(rotated.APIKey)
			}
			toState(item, plan)
		},
		remove: func(ctx context.Context, c *client.Client, state *mailAppModel, key string) error {
			return c.Do(ctx, http.MethodDelete, mailPath("/apps/"+client.Escape(state.ID.ValueString()), state.AccountID.ValueString()), nil, nil, key)
		},
	}
}

type mailWebhookModel struct {
	ID            types.String `tfsdk:"id"`
	AccountID     types.String `tfsdk:"account_id"`
	URL           types.String `tfsdk:"url"`
	Events        types.Set    `tfsdk:"events"`
	Paused        types.Bool   `tfsdk:"paused"`
	SecretVersion types.Int64  `tfsdk:"secret_version"`
	Secret        types.String `tfsdk:"secret"`
}

func NewMailWebhookResource() resource.Resource {
	toState := func(item client.MailWebhook, state *mailWebhookModel) {
		state.ID, state.URL = types.StringValue(item.ID), types.StringValue(item.URL)
		state.Events, state.Paused = mailSet(item.Events), types.BoolValue(item.Status == "paused")
	}
	return &mailItem[mailWebhookModel]{
		typeName: "_mail_webhook", noun: "mail webhook",
		schema: func() schema.Schema {
			return schema.Schema{
				MarkdownDescription: "Tells an address of your application what happens to mail.",
				Attributes: map[string]schema.Attribute{
					"id":         computedID(),
					"account_id": immutableString(mailAccountID),
					"url": schema.StringAttribute{Required: true,
						MarkdownDescription: "Full `https://` address with a path, such as `https://app.example.com/mail-events`, without a user name.",
						// The API writes the host in small letters and adds a missing path.
						Validators: []validator.String{stringvalidator.LengthAtMost(1000), stringvalidator.RegexMatches(regexp.MustCompile(`^https://`+mailDomainPattern+`(:[0-9]+)?/[^\s#]*$`),
							"must be an https:// address with a host in small letters and a path, such as https://app.example.com/")}},
					"events": schema.SetAttribute{ElementType: types.StringType, Required: true,
						MarkdownDescription: "`message.delivered`, `message.delayed`, `message.failed`, `message.complained` and `message.received`.",
						Validators: []validator.Set{setvalidator.SizeAtLeast(1), setvalidator.ValueStringsAre(stringvalidator.OneOf("message.delivered", "message.delayed",
							"message.failed", "message.complained", "message.received"))}},
					"paused":         pausedAttribute("Send nothing without deleting the webhook."),
					"secret_version": secretVersion(),
					"secret":         onceShown("Secret with which your application checks that a call is real."),
				},
			}
		},
		key: func(m *mailWebhookModel) (*types.String, *types.String) { return &m.AccountID, &m.ID },
		create: func(ctx context.Context, c *client.Client, plan, _ *mailWebhookModel, saveID func(string), diagnostics *diag.Diagnostics) {
			accountID, paused := plan.AccountID.ValueString(), plan.Paused
			var created client.MailWebhookSecret
			payload := map[string]any{"url": plan.URL.ValueString(), "events": mailStrings(ctx, plan.Events, diagnostics)}
			if diagnostics.HasError() || !mailMutate(ctx, c, http.MethodPost, "/webhooks", accountID, "create mail webhook", payload, &created, diagnostics) {
				return
			}
			saveID(created.Webhook.ID)
			if paused.ValueBool() && !mailMutate(ctx, c, http.MethodPatch, "/webhooks/"+client.Escape(created.Webhook.ID), accountID, "pause mail webhook",
				map[string]any{"status": "paused"}, &created.Webhook, diagnostics) {
				return
			}
			toState(created.Webhook, plan)
			plan.Secret = types.StringValue(created.Secret)
		},
		read: func(ctx context.Context, c *client.Client, state *mailWebhookModel, _ *diag.Diagnostics) (bool, error) {
			item, found, err := mailListed(ctx, c, "/webhooks", state.AccountID.ValueString(), func(item client.MailWebhook) bool { return item.ID == state.ID.ValueString() })
			if found {
				toState(item, state)
			}
			return found, err
		},
		update: func(ctx context.Context, c *client.Client, plan, state, _ *mailWebhookModel, diagnostics *diag.Diagnostics) {
			route, accountID := "/webhooks/"+client.Escape(state.ID.ValueString()), state.AccountID.ValueString()
			payload := map[string]any{"url": plan.URL.ValueString(), "status": mailStatus(plan.Paused), "events": map[string]any{"items": mailStrings(ctx, plan.Events, diagnostics)}}
			var item client.MailWebhook
			if diagnostics.HasError() || !mailMutate(ctx, c, http.MethodPatch, route, accountID, "update mail webhook", payload, &item, diagnostics) {
				return
			}
			plan.Secret = state.Secret
			if !plan.SecretVersion.Equal(state.SecretVersion) {
				var rotated client.MailWebhookSecret
				if !mailMutate(ctx, c, http.MethodPost, route+"/secret/rotate", accountID, "change the secret of the mail webhook", map[string]any{}, &rotated, diagnostics) {
					return
				}
				plan.Secret = types.StringValue(rotated.Secret)
			}
			toState(item, plan)
		},
		remove: func(ctx context.Context, c *client.Client, state *mailWebhookModel, key string) error {
			return c.Do(ctx, http.MethodDelete, mailPath("/webhooks/"+client.Escape(state.ID.ValueString()), state.AccountID.ValueString()), nil, nil, key)
		},
	}
}
