package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// mailPollInterval is a variable so tests do not wait for real time.
var mailPollInterval = 5 * time.Second

const mailTimeout = 45 * time.Minute

type mailResource struct{ resourceBase }

type mailModel struct {
	ID                 types.String      `tfsdk:"id"`
	AccountID          types.String      `tfsdk:"account_id"`
	Hostname           types.String      `tfsdk:"hostname"`
	Profile            types.String      `tfsdk:"profile"`
	StorageGiB         types.Int64       `tfsdk:"storage_gib"`
	Servers            types.List        `tfsdk:"servers"`
	Webmail            types.Bool        `tfsdk:"webmail"`
	SpamLevel          types.String      `tfsdk:"spam_level"`
	SpamAction         types.String      `tfsdk:"spam_action"`
	AllowedSenders     types.Set         `tfsdk:"allowed_senders"`
	BlockedSenders     types.Set         `tfsdk:"blocked_senders"`
	DefaultQuotaMiB    types.Int64       `tfsdk:"default_quota_mib"`
	DefaultDailyLimit  types.Int64       `tfsdk:"default_daily_limit"`
	MaxMessageMiB      types.Int64       `tfsdk:"max_message_mib"`
	PasswordMinLength  types.Int64       `tfsdk:"password_min_length"`
	TrashDays          types.Int64       `tfsdk:"trash_days"`
	LogDays            types.Int64       `tfsdk:"log_days"`
	KeepDeletedDays    types.Int64       `tfsdk:"keep_deleted_days"`
	Relay              *mailRelayModel   `tfsdk:"relay"`
	DeletionProtection types.Bool        `tfsdk:"deletion_protection"`
	Status             types.String      `tfsdk:"status"`
	WebmailURL         types.String      `tfsdk:"webmail_url"`
	SendAPIURL         types.String      `tfsdk:"send_api_url"`
	HostnameRecords    types.List        `tfsdk:"hostname_records"`
	Timeouts           operationTimeouts `tfsdk:"timeouts"`
}

type mailRelayModel struct {
	Host              types.String `tfsdk:"host"`
	Port              types.Int64  `tfsdk:"port"`
	Security          types.String `tfsdk:"security"`
	Username          types.String `tfsdk:"username"`
	PasswordWO        types.String `tfsdk:"password_wo"`
	PasswordWOVersion types.Int64  `tfsdk:"password_wo_version"`
}

type mailServerModel struct {
	DeviceID types.String `tfsdk:"device_id"`
	VMMID    types.String `tfsdk:"vmm_id"`
}

var mailServerType = types.ObjectType{AttrTypes: map[string]attr.Type{"device_id": types.StringType, "vmm_id": types.StringType}}

func NewMailResource() resource.Resource { return &mailResource{} }

func (r *mailResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_mail"
}

func (r *mailResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	number := func(fallback, low, high int64, description string) schema.Int64Attribute {
		return schema.Int64Attribute{Optional: true, Computed: true, Default: int64default.StaticInt64(fallback),
			MarkdownDescription: fmt.Sprintf("%s, %d-%d. Defaults to `%d`.", description, low, high, fallback),
			Validators:          []validator.Int64{int64validator.Between(low, high)}}
	}
	choice := func(description string, options ...string) schema.StringAttribute {
		return schema.StringAttribute{Optional: true, Computed: true, Default: stringdefault.StaticString(options[0]), MarkdownDescription: description,
			Validators: []validator.String{stringvalidator.OneOf(options...)}}
	}
	senders := func(description string) schema.SetAttribute {
		return schema.SetAttribute{ElementType: types.StringType, Optional: true, Computed: true, Default: setdefault.StaticValue(mailSet(nil)),
			MarkdownDescription: description + " Addresses or whole domains in small letters, at most 200.",
			Validators:          mailSetValidators(0, 200, mailSenderRule, "must be an address or a domain in small letters")}
	}
	quota := number(10240, 100, 1<<20, "")
	quota.MarkdownDescription = "Space of a new inbox in MiB, 100-1048576. `0` means no limit. Defaults to `10240`."
	quota.Validators = []validator.Int64{int64validator.Any(int64validator.OneOf(0), int64validator.Between(100, 1<<20))}
	resp.Schema = schema.Schema{
		MarkdownDescription: "The mail service of an account: a complete mail server with inboxes, webmail and sending for applications, on the account's " +
			"own servers. An account has at most one. It keeps the mail in the account's object storage, which must be available, and the first " +
			"server also runs its database and cache.\n\n" +
			"Creating it does not wait for DNS. Publish `hostname_records` at your DNS provider afterwards. Then add a `vappcloud_mail_domain`.",
		Attributes: map[string]schema.Attribute{
			"id":         computedID(),
			"account_id": immutableString("Owning account ID. Changing it replaces the mail service."),
			"hostname": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Name of the mail server inside your domain, in small letters, such as `mail.example.com`. Changing it replaces the mail service.",
				Validators: []validator.String{stringvalidator.LengthAtMost(253), stringvalidator.RegexMatches(mailHostnameFormat,
					"must be a name inside your domain in small letters, such as mail.example.com")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"profile": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Size of each mail server: `mail-small` (1 CPU, 2 GiB), `mail-medium` (2 CPU, 4 GiB) or `mail-large` (4 CPU, 8 GiB). Changing it replaces the mail service.",
				Validators:          []validator.String{stringvalidator.OneOf("mail-small", "mail-medium", "mail-large")},
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"storage_gib": schema.Int64Attribute{
				Required:            true,
				MarkdownDescription: "Disk of the database in GiB, at least 20, in steps of 10. The messages themselves are in object storage. Changing it replaces the mail service.",
				Validators:          []validator.Int64{int64validator.Between(20, 2048), multipleOfTen{}},
				PlanModifiers:       []planmodifier.Int64{int64planmodifier.RequiresReplace()},
			},
			"servers": schema.ListNestedAttribute{
				Required: true,
				MarkdownDescription: "Servers that run the mail server, 1-4, each on a different device with a public address: mail arrives on port 25. " +
					"Servers can be added and removed, except the first one, which also runs the database; changing the first one replaces the mail service.",
				Validators: []validator.List{listvalidator.SizeBetween(1, 4)},
				PlanModifiers: []planmodifier.List{listplanmodifier.RequiresReplaceIf(firstServerChanged,
					"Changing the first server replaces the mail service.", "Changing the first server replaces the mail service.")},
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"device_id": schema.StringAttribute{Required: true, MarkdownDescription: "ID of the `vappcloud_device`."},
					"vmm_id":    schema.StringAttribute{Required: true, MarkdownDescription: "ID of a VMM on that device."},
				}},
			},
			"webmail": schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(true),
				MarkdownDescription: "Offer webmail at `webmail_url`. Defaults to `true`."},
			"spam_level":          choice("Spam filter: `standard` (the default), `relaxed` or `strict`.", "standard", "relaxed", "strict"),
			"spam_action":         choice("What happens to spam: `junk` (the default) puts it in the junk folder, `reject` refuses it.", "junk", "reject"),
			"allowed_senders":     senders("Senders that are never spam."),
			"blocked_senders":     senders("Senders that are always refused."),
			"default_quota_mib":   quota,
			"default_daily_limit": number(1000, 0, 1_000_000, "Recipients a day for a new inbox; `0` means no limit"),
			"max_message_mib":     number(25, 1, 100, "Largest message in MiB"),
			"password_min_length": number(10, 8, 64, "Shortest password of an inbox"),
			"trash_days":          number(30, 1, 365, "Days until mail in the trash is removed"),
			"log_days":            number(30, 1, 90, "Days the message log is kept"),
			"keep_deleted_days":   number(30, 0, 90, "Days that deleted mail and inboxes can come back; `0` removes them at once"),
			"relay": schema.SingleNestedAttribute{
				Optional: true,
				MarkdownDescription: "Send mail to other providers through this SMTP server, for example because your cloud blocks port 25. Without it the mail " +
					"server delivers directly.",
				Attributes: map[string]schema.Attribute{
					"host": schema.StringAttribute{Required: true, MarkdownDescription: "Name of the server in small letters.",
						Validators: []validator.String{stringvalidator.RegexMatches(mailDomainName, "must be a host name in small letters")}},
					"port": schema.Int64Attribute{Required: true, MarkdownDescription: "Port, usually `587` with `starttls` or `465` with `tls`.",
						Validators: []validator.Int64{int64validator.Between(1, 65535)}},
					"security": schema.StringAttribute{Required: true, MarkdownDescription: "`starttls` or `tls`.",
						Validators: []validator.String{stringvalidator.OneOf("starttls", "tls")}},
					"username": schema.StringAttribute{Optional: true, Computed: true, Default: stringdefault.StaticString(""),
						MarkdownDescription: "User name, if the server asks for one.", Validators: []validator.String{stringvalidator.UTF8LengthAtMost(255)}},
					"password_wo": schema.StringAttribute{Optional: true, WriteOnly: true, Sensitive: true,
						MarkdownDescription: "Password for `username`. Write-only: never stored in the state or in a plan. To change it, also change `password_wo_version`.",
						Validators:          []validator.String{stringvalidator.UTF8LengthBetween(1, 500)}},
					"password_wo_version": schema.Int64Attribute{Optional: true, MarkdownDescription: "Change this number to send a new `password_wo`.",
						Validators: []validator.Int64{int64validator.AtLeast(1)}},
				},
			},
			"deletion_protection": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(true),
				MarkdownDescription: "Refuse to destroy or replace the mail service while `true` (the default). Enforced by this provider only. To delete it " +
					"**with all inboxes and mail**, first apply `false`.",
			},
			"status":           computedString("Status: `creating`, `ready`, `updating`, `failed` or `deleting`."),
			"webmail_url":      computedString("Address of the webmail, empty without it."),
			"send_api_url":     computedString("Address where applications send mail over HTTPS, with the `api_key` of a `vappcloud_mail_app`."),
			"hostname_records": mailRecordsAttribute("DNS records the name of the mail server needs."),
			"timeouts":         timeoutAttributes(ctx, mailTimeout),
		},
	}
}

func firstServerChanged(ctx context.Context, req planmodifier.ListRequest, resp *listplanmodifier.RequiresReplaceIfFuncResponse) {
	if req.PlanValue.IsUnknown() || req.StateValue.IsNull() {
		return
	}
	before, after := mailServers(ctx, req.StateValue, &resp.Diagnostics), mailServers(ctx, req.PlanValue, &resp.Diagnostics)
	resp.RequiresReplace = len(before) > 0 && len(after) > 0 && !after[0].VMMID.IsUnknown() && !before[0].VMMID.Equal(after[0].VMMID)
}

func mailServers(ctx context.Context, value types.List, diagnostics *diag.Diagnostics) []mailServerModel {
	var servers []mailServerModel
	diagnostics.Append(value.ElementsAs(ctx, &servers, false)...)
	return servers
}

func (r *mailResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

func (r *mailResource) get(ctx context.Context, accountID string) (*client.MailService, error) {
	var view client.MailView
	err := r.client.Do(ctx, http.MethodGet, mailPath("", accountID), nil, &view, "")
	return view.Service, err
}

// wait polls until the last change is done, or the service is gone when deleting.
func (r *mailResource) wait(ctx context.Context, accountID, id string, deleting bool, timeout time.Duration) (*client.MailService, error) {
	ctx, cancel := context.WithTimeout(client.Waiting(ctx), timeout)
	defer cancel()
	status, reason := "", ""
	for {
		current, err := r.get(ctx, accountID)
		if err != nil && ctx.Err() == nil {
			return nil, err
		}
		if err == nil {
			if current == nil || current.ID != id {
				if deleting {
					return nil, nil
				}
				return nil, fmt.Errorf("the mail service was deleted meanwhile")
			}
			status, reason = current.Status, current.StatusReason
			if status == "ready" && !deleting {
				return current, nil
			}
			if status == "failed" {
				if len(current.Operations) > 0 && current.Operations[0].ErrorMessage != "" {
					reason = current.Operations[0].ErrorMessage
				}
				return nil, fmt.Errorf("the platform gave up: %s. After the cause is gone, the change can be retried in the Console", reason)
			}
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("it did not finish within %s (status %q): %s", timeout, status, reason)
		case <-time.After(mailPollInterval):
		}
	}
}

func (r *mailResource) workers(ctx context.Context, plan *mailModel, diagnostics *diag.Diagnostics) []map[string]any {
	account, err := accountNumber(ctx, r.client, plan.AccountID.ValueString())
	if err != nil {
		diagnostics.AddError("Unable to resolve account", err.Error())
		return nil
	}
	workers := []map[string]any{}
	for _, server := range mailServers(ctx, plan.Servers, diagnostics) {
		device, err := deviceNumber(ctx, r.client, account, server.DeviceID.ValueString())
		if err != nil {
			diagnostics.AddAttributeError(path.Root("servers"), "Unable to resolve device", err.Error())
			return nil
		}
		workers = append(workers, map[string]any{"device_id": device, "vmm_id": server.VMMID.ValueString()})
	}
	return workers
}

// saveSettings writes the settings and the relay when they differ.
func (r *mailResource) saveSettings(ctx context.Context, plan, state, config *mailModel, diagnostics *diag.Diagnostics) bool {
	accountID := plan.AccountID.ValueString()
	var current client.MailSettings
	if err := r.client.Do(ctx, http.MethodGet, mailPath("/settings", accountID), nil, &current, ""); err != nil {
		diagnostics.AddError("Unable to read the mail settings", err.Error())
		return false
	}
	stored := mailModel{AccountID: plan.AccountID}
	mailSettingsToState(current, &stored)
	unchanged := plan.Webmail.Equal(stored.Webmail) && plan.SpamLevel.Equal(stored.SpamLevel) && plan.SpamAction.Equal(stored.SpamAction) &&
		plan.AllowedSenders.Equal(stored.AllowedSenders) && plan.BlockedSenders.Equal(stored.BlockedSenders) && plan.DefaultQuotaMiB.Equal(stored.DefaultQuotaMiB) &&
		plan.DefaultDailyLimit.Equal(stored.DefaultDailyLimit) && plan.MaxMessageMiB.Equal(stored.MaxMessageMiB) && plan.PasswordMinLength.Equal(stored.PasswordMinLength) &&
		plan.TrashDays.Equal(stored.TrashDays) && plan.LogDays.Equal(stored.LogDays) && plan.KeepDeletedDays.Equal(stored.KeepDeletedDays)
	if !unchanged {
		wanted := client.MailSettings{Webmail: plan.Webmail.ValueBool(), SpamLevel: plan.SpamLevel.ValueString(), SpamAction: plan.SpamAction.ValueString(),
			AllowedSenders: mailStrings(ctx, plan.AllowedSenders, diagnostics), BlockedSenders: mailStrings(ctx, plan.BlockedSenders, diagnostics),
			DefaultQuotaBytes: client.Version(plan.DefaultQuotaMiB.ValueInt64() * mib), DefaultDailyLimit: plan.DefaultDailyLimit.ValueInt64(),
			MaxMessageBytes: client.Version(plan.MaxMessageMiB.ValueInt64() * mib), PasswordMinLength: plan.PasswordMinLength.ValueInt64(),
			TrashDays: plan.TrashDays.ValueInt64(), LogDays: plan.LogDays.ValueInt64(), KeepDeletedDays: plan.KeepDeletedDays.ValueInt64(), Revision: current.Revision}
		if diagnostics.HasError() || !mailMutate(ctx, r.client, http.MethodPut, "/settings", accountID, "save the mail settings", map[string]any{"settings": wanted}, nil, diagnostics) {
			return false
		}
	}
	relay := map[string]any{}
	switch {
	case plan.Relay == nil && stored.Relay == nil:
		return true
	case plan.Relay != nil:
		newPassword := stored.Relay == nil || state == nil || state.Relay == nil || !plan.Relay.PasswordWOVersion.Equal(state.Relay.PasswordWOVersion)
		if !newPassword && plan.Relay.Host.Equal(stored.Relay.Host) && plan.Relay.Port.Equal(stored.Relay.Port) &&
			plan.Relay.Security.Equal(stored.Relay.Security) && plan.Relay.Username.Equal(stored.Relay.Username) {
			return true
		}
		relay["relay"] = map[string]any{"host": plan.Relay.Host.ValueString(), "port": plan.Relay.Port.ValueInt64(),
			"security": plan.Relay.Security.ValueString(), "username": plan.Relay.Username.ValueString()}
		// Sent every time: the platform keeps a password only for the same server and user name.
		if config.Relay != nil && !config.Relay.PasswordWO.IsNull() {
			relay["password"] = config.Relay.PasswordWO.ValueString()
		}
	}
	return mailMutate(ctx, r.client, http.MethodPut, "/relay", accountID, "save the mail relay", relay, nil, diagnostics)
}

func (r *mailResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan, config mailModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	timeout := createTimeout(ctx, plan.Timeouts, mailTimeout, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	accountID := plan.AccountID.ValueString()
	existing, err := r.get(ctx, accountID)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read VAppCloud resource", err.Error())
		return
	}
	if existing != nil {
		resp.Diagnostics.AddError("The account already has a mail service", fmt.Sprintf("It is %s, with the status %q. To manage it here, import it: "+
			"`terraform import <address> %s/%s`.", existing.Hostname, existing.Status, accountID, existing.ID))
		return
	}
	workers := r.workers(ctx, &plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	var created client.MailMutation
	if !mailMutate(ctx, r.client, http.MethodPost, "", accountID, "create mail service", map[string]any{"hostname": plan.Hostname.ValueString(),
		"profile": plan.Profile.ValueString(), "storage_bytes": client.Version(plan.StorageGiB.ValueInt64() * gibibyte), "workers": workers,
		"webmail": plan.Webmail.ValueBool()}, &created, &resp.Diagnostics) {
		return
	}
	if created.Resource == nil || created.Resource.ID == "" {
		resp.Diagnostics.AddError("Unable to create VAppCloud resource", "The API accepted the mail service but returned no ID.")
		return
	}
	// Saved now, so a failed create stays in the state as tainted. It has no protection yet, so it can be replaced.
	id := created.Resource.ID
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("hostname"), plan.Hostname)...)
	setResourceIdentity(ctx, resp.Identity, id, accountID, &resp.Diagnostics)
	if !r.saveSettings(ctx, &plan, nil, &config, &resp.Diagnostics) {
		return
	}
	current, err := r.wait(ctx, accountID, id, false, timeout)
	if err != nil {
		resp.Diagnostics.AddError("The mail service did not become ready", err.Error())
		return
	}
	mailToState(current, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *mailResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state mailModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	accountID := state.AccountID.ValueString()
	setResourceIdentity(ctx, resp.Identity, state.ID.ValueString(), accountID, &resp.Diagnostics)
	current, err := r.get(ctx, accountID)
	if err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Unable to read VAppCloud resource", err.Error())
		return
	}
	if err != nil || current == nil || current.ID != state.ID.ValueString() {
		resp.State.RemoveResource(ctx)
		return
	}
	var settings client.MailSettings
	if err := r.client.Do(ctx, http.MethodGet, mailPath("/settings", accountID), nil, &settings, ""); err != nil {
		resp.Diagnostics.AddError("Unable to read the mail settings", err.Error())
		return
	}
	mailToState(current, &state)
	mailSettingsToState(settings, &state)
	r.serversToState(ctx, current, &state, &resp.Diagnostics)
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	}
}

// serversToState keeps the list as it was written while the same servers run.
func (r *mailResource) serversToState(ctx context.Context, current *client.MailService, state *mailModel, diagnostics *diag.Diagnostics) {
	known := map[string]bool{}
	if !state.Servers.IsNull() {
		for _, server := range mailServers(ctx, state.Servers, diagnostics) {
			known[server.VMMID.ValueString()] = true
		}
	}
	same := len(known) == len(current.Nodes)
	for _, node := range current.Nodes {
		same = same && known[node.VMMID]
	}
	if same && len(known) > 0 || diagnostics.HasError() {
		return
	}
	account, err := accountNumber(ctx, r.client, state.AccountID.ValueString())
	if err != nil {
		diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	servers := []attr.Value{}
	for _, node := range current.Nodes {
		device, err := devicePublicID(ctx, r.client, account, node.DeviceID)
		if err != nil {
			diagnostics.AddError("Unable to resolve device", err.Error())
			return
		}
		servers = append(servers, types.ObjectValueMust(mailServerType.AttrTypes, map[string]attr.Value{
			"device_id": types.StringValue(device), "vmm_id": types.StringValue(node.VMMID)}))
	}
	state.Servers = types.ListValueMust(mailServerType, servers)
}

func (r *mailResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state, config mailModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	timeout := updateTimeout(ctx, plan.Timeouts, mailTimeout, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	accountID, id := state.AccountID.ValueString(), state.ID.ValueString()
	setResourceIdentity(ctx, resp.Identity, id, accountID, &resp.Diagnostics)
	if !r.saveSettings(ctx, &plan, &state, &config, &resp.Diagnostics) {
		return
	}
	// Switching the webmail is a change of its own, and the platform does one at a time.
	current, err := r.wait(ctx, accountID, id, false, timeout)
	if err == nil && !plan.Servers.Equal(state.Servers) {
		workers := r.workers(ctx, &plan, &resp.Diagnostics)
		if resp.Diagnostics.HasError() || !mailMutate(ctx, r.client, http.MethodPost, "/resize", accountID, "change the servers of the mail service",
			map[string]any{"workers": workers}, nil, &resp.Diagnostics) {
			return
		}
		current, err = r.wait(ctx, accountID, id, false, timeout)
	}
	if err != nil {
		resp.Diagnostics.AddError("The mail service was not updated", err.Error())
		return
	}
	mailToState(current, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// ModifyPlan refuses at plan time to destroy or replace a protected mail service.
func (r *mailResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() {
		return
	}
	var state mailModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !state.DeletionProtection.ValueBool() {
		return
	}
	if !req.Plan.Raw.IsNull() && len(resp.RequiresReplace) == 0 {
		return
	}
	// Terraform before 1.12 plans the removal of a resource that it has just found gone.
	if r.client != nil {
		if current, err := r.get(ctx, state.AccountID.ValueString()); err == nil && (current == nil || current.ID != state.ID.ValueString()) {
			return
		}
	}
	refuseProtectedMail(&resp.Diagnostics)
}

func refuseProtectedMail(diagnostics *diag.Diagnostics) {
	diagnostics.AddAttributeError(path.Root("deletion_protection"), "Deletion protection is on",
		"This would delete the mail service with every inbox and all mail. To continue, set deletion_protection = false and apply that change first.")
}

func (r *mailResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state mailModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	timeout := deleteTimeout(ctx, state.Timeouts, mailTimeout, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_mail.delete")
	if resp.Diagnostics.HasError() {
		return
	}
	if state.DeletionProtection.ValueBool() {
		refuseProtectedMail(&resp.Diagnostics)
		return
	}
	accountID, id := state.AccountID.ValueString(), state.ID.ValueString()
	current, err := r.get(ctx, accountID)
	if err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Unable to read VAppCloud resource", err.Error())
		return
	}
	if err != nil || current == nil || current.ID != id {
		return
	}
	endpoint := "/v1/mail?" + url.Values{"account_id": {accountID}, "confirm_hostname": {state.Hostname.ValueString()}}.Encode()
	if err := r.client.Do(ctx, http.MethodDelete, endpoint, nil, nil, key); err != nil && !client.IsNotFound(err) {
		addMutationDiagnostic(&resp.Diagnostics, "delete mail service", err)
		return
	}
	if _, err := r.wait(ctx, accountID, id, true, timeout); err != nil {
		resp.Diagnostics.AddError("The mail service was not deleted", err.Error())
	}
}

func (r *mailResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("deletion_protection"), true)...)
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	accountID, id, ok := compositeImportID(req.ID, "mail service", &resp.Diagnostics)
	if !ok {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
	setResourceIdentity(ctx, resp.Identity, id, accountID, &resp.Diagnostics)
}

func mailToState(item *client.MailService, state *mailModel) {
	state.ID, state.Hostname, state.Profile = types.StringValue(item.ID), types.StringValue(item.Hostname), types.StringValue(item.Profile)
	state.StorageGiB = types.Int64Value(item.StorageBytes.Int64() / gibibyte)
	state.Status, state.WebmailURL, state.SendAPIURL = types.StringValue(item.Status), types.StringValue(item.WebmailURL), types.StringValue(item.SendAPIURL)
	state.HostnameRecords = mailRecords(item.HostnameRecords)
}

func mailSettingsToState(item client.MailSettings, state *mailModel) {
	state.Webmail, state.SpamLevel, state.SpamAction = types.BoolValue(item.Webmail), types.StringValue(item.SpamLevel), types.StringValue(item.SpamAction)
	state.AllowedSenders, state.BlockedSenders = mailSet(item.AllowedSenders), mailSet(item.BlockedSenders)
	state.DefaultQuotaMiB = types.Int64Value(item.DefaultQuotaBytes.Int64() / mib)
	state.MaxMessageMiB = types.Int64Value(item.MaxMessageBytes.Int64() / mib)
	state.DefaultDailyLimit, state.PasswordMinLength = types.Int64Value(item.DefaultDailyLimit), types.Int64Value(item.PasswordMinLength)
	state.TrashDays, state.LogDays, state.KeepDeletedDays = types.Int64Value(item.TrashDays), types.Int64Value(item.LogDays), types.Int64Value(item.KeepDeletedDays)
	if item.Relay == nil || item.Relay.Host == "" {
		state.Relay = nil
		return
	}
	version := types.Int64Null()
	if state.Relay != nil {
		version = state.Relay.PasswordWOVersion
	}
	state.Relay = &mailRelayModel{Host: types.StringValue(item.Relay.Host), Port: types.Int64Value(item.Relay.Port), Security: types.StringValue(item.Relay.Security),
		Username: types.StringValue(item.Relay.Username), PasswordWOVersion: version}
}

var (
	_ resource.Resource                = &mailResource{}
	_ resource.ResourceWithConfigure   = &mailResource{}
	_ resource.ResourceWithModifyPlan  = &mailResource{}
	_ resource.ResourceWithIdentity    = &mailResource{}
	_ resource.ResourceWithImportState = &mailResource{}
	_ resource.ResourceWithImportState = &mailItem[mailDomainModel]{}
)
