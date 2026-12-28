package provider

import (
	"context"
	"net/http"
	"net/url"
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

const mib = 1 << 20

// The rules mirror apps/clouds managed-mail-catalog.ts. The API changes names to
// small letters, so only those are accepted here and a plan never differs.
const mailDomainPattern = `([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?`

var (
	mailDomainName     = regexp.MustCompile(`^` + mailDomainPattern + `$`)
	mailOwnAddress     = regexp.MustCompile(`^[a-z0-9_]([a-z0-9._-]{0,62}[a-z0-9_-])?@` + mailDomainPattern + `$`)
	mailAnyAddress     = regexp.MustCompile("^[a-z0-9!#$%&'*+/=?^_`{|}~.-]{1,64}@" + mailDomainPattern + `$`)
	mailSenderRule     = regexp.MustCompile("^([a-z0-9!#$%&'*+/=?^_`{|}~.-]{1,64}@)?" + mailDomainPattern + `$`)
	mailAppSender      = regexp.MustCompile(`^(\*|[a-z0-9_]([a-z0-9._-]{0,62}[a-z0-9_-])?)@` + mailDomainPattern + `$`)
	mailHostnameFormat = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.){2,}[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

const (
	mailAddressRule = "must be an address in small letters, such as anna@example.com"
	mailAccountID   = "Owning account ID. Take it from the `vappcloud_mail` resource, so that one is created first and deleted last."
)

func mailPath(route, accountID string) string {
	return "/v1/mail" + route + "?" + url.Values{"account_id": {accountID}}.Encode()
}

// mailItem is one thing inside the mail service: a domain, an inbox and so on.
// They all behave alike, so each only says what is its own.
type mailItem[M any] struct {
	resourceBase
	typeName string
	noun     string
	schema   func() schema.Schema
	// key returns the fields that name the item.
	key    func(*M) (accountID, id *types.String)
	create func(ctx context.Context, c *client.Client, plan, config *M, saveID func(string), diagnostics *diag.Diagnostics)
	// read fills the state and reports false when the item is gone.
	read   func(ctx context.Context, c *client.Client, state *M, diagnostics *diag.Diagnostics) (bool, error)
	update func(ctx context.Context, c *client.Client, plan, state, config *M, diagnostics *diag.Diagnostics)
	remove func(ctx context.Context, c *client.Client, state *M, key string) error
}

func (r *mailItem[M]) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + r.typeName
}

func (r *mailItem[M]) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = r.schema()
}

func (r *mailItem[M]) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

func (r *mailItem[M]) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan, config M
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	accountID, _ := r.key(&plan)
	account := accountID.ValueString()
	// Saved as soon as the item exists, so a create that fails later stays in the state as tainted.
	r.create(ctx, r.client, &plan, &config, func(id string) {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), account)...)
		setResourceIdentity(ctx, resp.Identity, id, account, &resp.Diagnostics)
	}, &resp.Diagnostics)
	if !resp.Diagnostics.HasError() {
		_, id := r.key(&plan)
		setResourceIdentity(ctx, resp.Identity, id.ValueString(), account, &resp.Diagnostics)
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	}
}

func (r *mailItem[M]) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state M
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	accountID, id := r.key(&state)
	setResourceIdentity(ctx, resp.Identity, id.ValueString(), accountID.ValueString(), &resp.Diagnostics)
	found, err := r.read(ctx, r.client, &state, &resp.Diagnostics)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read VAppCloud resource", err.Error())
	}
	if resp.Diagnostics.HasError() {
		return
	}
	if !found {
		resp.State.RemoveResource(ctx)
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *mailItem[M]) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state, config M
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	accountID, id := r.key(&state)
	setResourceIdentity(ctx, resp.Identity, id.ValueString(), accountID.ValueString(), &resp.Diagnostics)
	r.update(ctx, r.client, &plan, &state, &config, &resp.Diagnostics)
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	}
}

func (r *mailItem[M]) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state M
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	key := createMutationKey(&resp.Diagnostics, "vappcloud"+r.typeName+".delete")
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.remove(ctx, r.client, &state, key); err != nil && !client.IsNotFound(err) {
		addMutationDiagnostic(&resp.Diagnostics, "delete "+r.noun, err)
	}
}

func (r *mailItem[M]) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	accountID, id, ok := compositeImportID(req.ID, r.noun, &resp.Diagnostics)
	if !ok {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
	setResourceIdentity(ctx, resp.Identity, id, accountID, &resp.Diagnostics)
}

// mailMutate sends a change with a key of its own and adds what went wrong.
func mailMutate(ctx context.Context, c *client.Client, method, route, accountID, action string, payload map[string]any, out any, diagnostics *diag.Diagnostics) bool {
	key := createMutationKey(diagnostics, "vappcloud_mail"+route)
	if diagnostics.HasError() {
		return false
	}
	payload["account_id"] = accountID
	if err := c.Do(ctx, method, "/v1/mail"+route, payload, out, key); err != nil {
		addMutationDiagnostic(diagnostics, action, err)
		return false
	}
	return true
}

// mailFound reads one item. The API answers 404 for a missing item, a missing
// mail service and credentials that may not see the account alike; only a mail
// service these credentials can ask for proves that the item is gone.
func mailFound(ctx context.Context, c *client.Client, route, accountID string, out any) (bool, error) {
	err := c.Do(ctx, http.MethodGet, mailPath(route, accountID), nil, out, "")
	if client.IsNotFound(err) {
		if other := c.Do(ctx, http.MethodGet, mailPath("", accountID), nil, &client.MailView{}, ""); other != nil && !client.IsNotFound(other) {
			return false, other
		}
		return false, nil
	}
	return err == nil, err
}

// mailListed finds an item of a kind that the API only lists.
func mailListed[T any](ctx context.Context, c *client.Client, route, accountID string, match func(T) bool) (item T, found bool, err error) {
	var list client.MailList[T]
	if found, err = mailFound(ctx, c, route, accountID, &list); !found {
		return item, false, err
	}
	for _, entry := range list.Items {
		if match(entry) {
			return entry, true, nil
		}
	}
	return item, false, nil
}

func mailStrings(ctx context.Context, value types.Set, diagnostics *diag.Diagnostics) []string {
	items := []string{}
	if !value.IsNull() && !value.IsUnknown() {
		diagnostics.Append(value.ElementsAs(ctx, &items, false)...)
	}
	return items
}

func mailSet(items []string) types.Set {
	values := make([]attr.Value, 0, len(items))
	for _, item := range items {
		values = append(values, types.StringValue(item))
	}
	return types.SetValueMust(types.StringType, values)
}

func mailSetValidators(least, most int, format *regexp.Regexp, rule string) []validator.Set {
	return []validator.Set{setvalidator.SizeBetween(least, most), setvalidator.ValueStringsAre(stringvalidator.RegexMatches(format, rule))}
}

var mailRecordType = types.ObjectType{AttrTypes: map[string]attr.Type{
	"purpose": types.StringType, "type": types.StringType, "name": types.StringType, "value": types.StringType, "priority": types.Int64Type,
}}

func mailRecordsAttribute(description string) schema.ListNestedAttribute {
	return schema.ListNestedAttribute{
		Computed: true, MarkdownDescription: description,
		NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
			"purpose":  computedString("What it is for: `mail_server`, `receiving`, `spf`, `signing` or `policy`."),
			"type":     computedString("Record type: `A`, `MX` or `TXT`."),
			"name":     computedString("Full name of the record."),
			"value":    computedString("Value to publish."),
			"priority": schema.Int64Attribute{Computed: true, MarkdownDescription: "Priority of an `MX` record, otherwise `0`."},
		}},
	}
}

func mailRecords(records []client.MailDNSRecord) types.List {
	values := make([]attr.Value, 0, len(records))
	for _, record := range records {
		values = append(values, types.ObjectValueMust(mailRecordType.AttrTypes, map[string]attr.Value{
			"purpose": types.StringValue(record.Purpose), "type": types.StringValue(record.Type), "name": types.StringValue(record.Name),
			"value": types.StringValue(record.Value), "priority": types.Int64Value(record.Priority),
		}))
	}
	return types.ListValueMust(mailRecordType, values)
}

// keepSecret keeps a secret that the platform shows once, until the number
// that asks for a new one changes.
type keepSecret struct{}

func (keepSecret) Description(context.Context) string {
	return "Known until secret_version changes."
}
func (m keepSecret) MarkdownDescription(ctx context.Context) string { return m.Description(ctx) }
func (keepSecret) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if req.State.Raw.IsNull() || !req.PlanValue.IsUnknown() {
		return
	}
	var before, after types.Int64
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("secret_version"), &before)...)
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("secret_version"), &after)...)
	if before.Equal(after) {
		resp.PlanValue = req.StateValue
	}
}

func onceShown(description string) schema.StringAttribute {
	return schema.StringAttribute{Computed: true, Sensitive: true, PlanModifiers: []planmodifier.String{keepSecret{}},
		MarkdownDescription: description + " The platform shows it once, so it is kept in the state, and it is empty after an import: " +
			"set or change `secret_version` to get a new one."}
}
