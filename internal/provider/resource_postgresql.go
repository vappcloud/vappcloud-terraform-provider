package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// postgresqlPollInterval is a variable so tests do not wait for real time.
var postgresqlPollInterval = 5 * time.Second

const postgresqlTimeout = 40 * time.Minute

type postgresqlResource struct{ resourceBase }

type postgresqlResourceModel struct {
	ID                 types.String      `tfsdk:"id"`
	AccountID          types.String      `tfsdk:"account_id"`
	Name               types.String      `tfsdk:"name"`
	NodePoolID         types.String      `tfsdk:"node_pool_id"`
	EngineVersion      types.String      `tfsdk:"engine_version"`
	Profile            types.String      `tfsdk:"profile"`
	StorageGiB         types.Int64       `tfsdk:"storage_gib"`
	Parameters         types.Map         `tfsdk:"parameters"`
	PasswordWO         types.String      `tfsdk:"password_wo"`
	PasswordWOVersion  types.Int64       `tfsdk:"password_wo_version"`
	DeletionProtection types.Bool        `tfsdk:"deletion_protection"`
	MemberCount        types.Int64       `tfsdk:"member_count"`
	Status             types.String      `tfsdk:"status"`
	Host               types.String      `tfsdk:"host"`
	Port               types.Int64       `tfsdk:"port"`
	Database           types.String      `tfsdk:"database"`
	Username           types.String      `tfsdk:"username"`
	CreatedAt          types.String      `tfsdk:"created_at"`
	Timeouts           operationTimeouts `tfsdk:"timeouts"`
}

func NewPostgreSQLResource() resource.Resource { return &postgresqlResource{} }

func (r *postgresqlResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_postgresql"
}

func (r *postgresqlResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A managed, highly available PostgreSQL database on a node pool (`vappcloud_node_pool`): three " +
			"copies on three different workers, with automatic failover. The pool needs three ready workers (`min_members = 3` for " +
			"your own servers) and `vappcloud_rendezvous`, which connects them. Clients connect " +
			"from the account's private network.",
		Attributes: map[string]schema.Attribute{
			"id":         computedID(),
			"account_id": immutableString("Owning account ID. Changing it replaces the database and deletes its data."),
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Database name in VAppCloud. Changing it replaces the database and deletes its data.",
				Validators: []validator.String{stringvalidator.RegexMatches(regexp.MustCompile(`^[a-z][a-z0-9-]{2,39}$`),
					"use 3-40 lowercase letters, numbers or hyphens, starting with a letter")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"node_pool_id": immutableString("ID of the node pool that runs the database. Changing it replaces the database and deletes its data."),
			"engine_version": schema.StringAttribute{
				Optional: true, Computed: true, Default: stringdefault.StaticString("17"),
				MarkdownDescription: "PostgreSQL major version; defaults to `17`. Changing it replaces the database and deletes its data.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"profile": immutableString("Size of each copy from the platform catalog: `vapp.g.small` (1 vCPU, 1 GiB), `vapp.g.medium` " +
				"(2 vCPU, 2 GiB) or `vapp.g.large` (4 vCPU, 4 GiB). The platform cannot change it yet: a change replaces the database " +
				"and deletes its data."),
			"storage_gib": schema.Int64Attribute{
				Required: true,
				MarkdownDescription: "Disk size of each copy in GiB, 20-2048 in steps of 10. The platform cannot grow it yet: a change " +
					"replaces the database and deletes its data.",
				Validators:    []validator.Int64{int64validator.Between(20, 2048), multipleOfTen{}},
				PlanModifiers: []planmodifier.Int64{int64planmodifier.RequiresReplace()},
			},
			"parameters": schema.MapAttribute{
				Optional: true, ElementType: types.StringType,
				MarkdownDescription: "PostgreSQL settings: `max_connections`, `shared_buffers`, `work_mem`, `maintenance_work_mem` and " +
					"`log_min_duration_statement`, with memory written like `64MB`. A change is applied in place and can restart the copies.",
			},
			"password_wo": schema.StringAttribute{
				Required: true, WriteOnly: true, Sensitive: true,
				MarkdownDescription: "Password of the `username` login, 12-128 characters. Write-only: never stored in the state or in " +
					"a plan. To change it, also change `password_wo_version`.",
				Validators: []validator.String{stringvalidator.UTF8LengthBetween(12, 128)},
			},
			"password_wo_version": schema.Int64Attribute{
				Optional:            true,
				MarkdownDescription: "Change this number to send a new `password_wo`.",
				Validators:          []validator.Int64{int64validator.AtLeast(1)},
			},
			"deletion_protection": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(true),
				MarkdownDescription: "Refuse to destroy or replace the database while `true` (the default). Enforced by this provider " +
					"only. To delete the database, first apply `false`.",
			},
			"member_count": schema.Int64Attribute{
				Computed: true, MarkdownDescription: "Number of copies.",
				PlanModifiers: []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
			"status": computedString("Database status, such as `available` or `modifying`."),
			"host": computedString("Private DNS name to connect to; it always leads to the copy that accepts writes. An older " +
				"database can list several names separated by commas: connect with `target_session_attrs=read-write`."),
			"port": schema.Int64Attribute{
				Computed: true, MarkdownDescription: "TCP port.",
				PlanModifiers: []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
			"database":   immutableComputedString("Name of the database to connect to."),
			"username":   immutableComputedString("Login name."),
			"created_at": immutableComputedString("Creation timestamp in RFC3339 format."),
			"timeouts":   timeoutAttributes(ctx, postgresqlTimeout),
		},
	}
}

type multipleOfTen struct{}

func (multipleOfTen) Description(context.Context) string {
	return "value must be a multiple of 10"
}
func (v multipleOfTen) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }
func (v multipleOfTen) ValidateInt64(ctx context.Context, req validator.Int64Request, resp *validator.Int64Response) {
	if !req.ConfigValue.IsNull() && !req.ConfigValue.IsUnknown() && req.ConfigValue.ValueInt64()%10 != 0 {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid storage size", v.Description(ctx))
	}
}

func (r *postgresqlResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

// ModifyPlan refuses the loss of a protected database when planning, before
// anything else in the configuration has changed. A database that never became
// ready has no address, holds no data and is not protected.
func (r *postgresqlResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() {
		return
	}
	var state postgresqlResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || state.Host.IsNull() || !state.DeletionProtection.ValueBool() {
		return
	}
	if !req.Plan.Raw.IsNull() {
		var plan postgresqlResourceModel
		resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
		if resp.Diagnostics.HasError() || plan.AccountID.Equal(state.AccountID) && plan.Name.Equal(state.Name) &&
			plan.NodePoolID.Equal(state.NodePoolID) && plan.EngineVersion.Equal(state.EngineVersion) &&
			plan.Profile.Equal(state.Profile) && plan.StorageGiB.Equal(state.StorageGiB) {
			return
		}
	}
	// Terraform before 1.12 plans the removal of a database that it has just found gone.
	if r.client != nil {
		if _, gone, _ := r.find(ctx, state.AccountID.ValueString(), state.ID.ValueString()); gone {
			return
		}
	}
	refuseProtectedDatabase(state.DeletionProtection, &resp.Diagnostics)
}

func refuseProtectedDatabase(protection types.Bool, diagnostics *diag.Diagnostics) bool {
	if !protection.ValueBool() {
		return false
	}
	diagnostics.AddAttributeError(path.Root("deletion_protection"), "Deletion protection is on",
		"This would delete the database and all its data. To continue, set deletion_protection = false and apply that change first. "+
			"If the database is only marked as tainted, `terraform untaint` keeps it.")
	return true
}

func postgresqlPath(id, action, accountID string) string {
	return "/v1/postgresql/" + client.Escape(id) + action + "?" + url.Values{"account_id": {accountID}}.Encode()
}

// find reads the database. The API also answers 404 to credentials that may not
// see the account; only a list they may read proves the database is gone.
func (r *postgresqlResource) find(ctx context.Context, accountID, id string) (current client.Postgres, gone bool, err error) {
	err = r.client.Do(ctx, http.MethodGet, postgresqlPath(id, "", accountID), nil, &current, "")
	if client.IsNotFound(err) {
		var list struct {
			Items []client.Postgres `json:"items"`
		}
		gone = r.client.Do(ctx, http.MethodGet, "/v1/postgresql?"+url.Values{"account_id": {accountID}}.Encode(), nil, &list, "") == nil
	}
	return current, gone, err
}

// wait polls the database until the operation ends. The database is the only
// place its operations can be read.
func (r *postgresqlResource) wait(ctx context.Context, accountID, id, operationID string, timeout time.Duration) (client.Postgres, error) {
	ctx, cancel := context.WithTimeout(client.Waiting(ctx), timeout)
	defer cancel()
	var last client.Postgres
	for {
		var current client.Postgres
		if err := r.client.Do(ctx, http.MethodGet, postgresqlPath(id, "", accountID), nil, &current, ""); err != nil {
			if ctx.Err() == nil || last.ID == "" {
				return last, err
			}
		} else {
			last = current
		}
		if operationID == "" {
			return last, nil
		}
		for _, operation := range last.Operations {
			if operation.ID != operationID {
				continue
			}
			switch operation.State {
			case "succeeded":
				return last, nil
			case "failed", "cancelled":
				return last, fmt.Errorf("%s %s: %s %s", operation.Kind, operation.State, operation.ErrorCode, operation.ErrorMessage)
			}
		}
		select {
		case <-ctx.Done():
			return last, fmt.Errorf("the database did not finish within %s (status %q): %s", timeout, last.Status, last.StatusReason)
		case <-time.After(postgresqlPollInterval):
		}
	}
}

func (r *postgresqlResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan, config postgresqlResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	timeout := createTimeout(ctx, plan.Timeouts, postgresqlTimeout, &resp.Diagnostics)
	parameters := postgresqlParameters(ctx, plan.Parameters, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_postgresql.create")
	if resp.Diagnostics.HasError() {
		return
	}
	account := plan.AccountID.ValueString()
	payload := map[string]any{
		"account_id":     account,
		"name":           plan.Name.ValueString(),
		"engine_version": plan.EngineVersion.ValueString(),
		"profile":        plan.Profile.ValueString(),
		"storage_bytes":  client.Version(plan.StorageGiB.ValueInt64() * gibibyte),
		"node_pool_id":   plan.NodePoolID.ValueString(),
		"parameters":     parameters,
		"password":       config.PasswordWO.ValueString(),
	}
	var created client.PostgresMutation
	if err := r.client.Do(ctx, http.MethodPost, "/v1/postgresql", payload, &created, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "create PostgreSQL", err)
		return
	}
	id := created.Resource.ID
	if id == "" {
		resp.Diagnostics.AddError("Unable to create VAppCloud resource", "The API accepted the database but returned no ID.")
		return
	}
	// Saved now, so a failed or interrupted create stays in state as tainted.
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), account)...)
	setResourceIdentity(ctx, resp.Identity, id, account, &resp.Diagnostics)
	current, err := r.wait(ctx, account, id, created.OperationID, timeout)
	if err != nil {
		resp.Diagnostics.AddError("The PostgreSQL database was not created", err.Error())
		return
	}
	postgresqlToState(ctx, current, &plan, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *postgresqlResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state postgresqlResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	account, id := state.AccountID.ValueString(), state.ID.ValueString()
	setResourceIdentity(ctx, resp.Identity, id, account, &resp.Diagnostics)
	current, gone, err := r.find(ctx, account, id)
	if gone {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to read VAppCloud resource", err.Error())
		return
	}
	postgresqlToState(ctx, current, &state, &resp.Diagnostics)
	if state.DeletionProtection.IsNull() {
		state.DeletionProtection = types.BoolValue(true)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update changes the parameters, then the password; everything else replaces the database.
func (r *postgresqlResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state, config postgresqlResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	timeout := updateTimeout(ctx, plan.Timeouts, postgresqlTimeout, &resp.Diagnostics)
	parameters := postgresqlParameters(ctx, plan.Parameters, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	account, id := state.AccountID.ValueString(), state.ID.ValueString()
	setResourceIdentity(ctx, resp.Identity, id, account, &resp.Diagnostics)
	change := func(method, action, what string, payload map[string]any) bool {
		key := createMutationKey(&resp.Diagnostics, "vappcloud_postgresql."+action)
		if resp.Diagnostics.HasError() {
			return false
		}
		payload["account_id"] = account
		var changed client.PostgresMutation
		if err := r.client.Do(ctx, method, "/v1/postgresql/"+client.Escape(id)+"/"+action, payload, &changed, key); err != nil {
			addMutationDiagnostic(&resp.Diagnostics, "change the "+what+" of PostgreSQL", err)
			return false
		}
		if _, err := r.wait(ctx, account, id, changed.OperationID, timeout); err != nil {
			resp.Diagnostics.AddError("The PostgreSQL "+what+" was not changed", err.Error())
			return false
		}
		return true
	}
	if !plan.Parameters.Equal(state.Parameters) {
		if !change(http.MethodPut, "configuration", "configuration", map[string]any{"parameters": parameters, "parameters_set": true}) {
			return
		}
		// Saved now, so a password change that fails afterwards does not hide the new parameters.
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("parameters"), plan.Parameters)...)
	}
	// Removing password_wo_version changes nothing.
	if !plan.PasswordWOVersion.IsNull() && !plan.PasswordWOVersion.Equal(state.PasswordWOVersion) &&
		!change(http.MethodPost, "credentials/rotate", "password", map[string]any{"password": config.PasswordWO.ValueString()}) {
		return
	}
	var current client.Postgres
	if err := r.client.Do(ctx, http.MethodGet, postgresqlPath(id, "", account), nil, &current, ""); err != nil {
		resp.Diagnostics.AddError("Unable to read VAppCloud resource", err.Error())
		return
	}
	postgresqlToState(ctx, current, &plan, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *postgresqlResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state postgresqlResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	timeout := deleteTimeout(ctx, state.Timeouts, postgresqlTimeout, &resp.Diagnostics)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_postgresql.delete")
	if resp.Diagnostics.HasError() || !state.Host.IsNull() && refuseProtectedDatabase(state.DeletionProtection, &resp.Diagnostics) {
		return
	}
	account, id := state.AccountID.ValueString(), state.ID.ValueString()
	var deleted client.PostgresMutation
	err := r.client.Do(ctx, http.MethodDelete, postgresqlPath(id, "", account), nil, &deleted, key)
	if client.IsNotFound(err) {
		return
	}
	if err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "delete PostgreSQL", err)
		return
	}
	if _, err := r.wait(ctx, account, id, deleted.OperationID, timeout); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("The PostgreSQL database was not deleted", err.Error())
	}
}

func (r *postgresqlResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	accountID, id, ok := compositeImportID(req.ID, "PostgreSQL", &resp.Diagnostics)
	if !ok {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
	setResourceIdentity(ctx, resp.Identity, id, accountID, &resp.Diagnostics)
}

func postgresqlParameters(ctx context.Context, value types.Map, diagnostics *diag.Diagnostics) map[string]string {
	parameters := map[string]string{}
	if !value.IsNull() && !value.IsUnknown() {
		diagnostics.Append(value.ElementsAs(ctx, &parameters, false)...)
	}
	return parameters
}

func postgresqlToState(ctx context.Context, item client.Postgres, state *postgresqlResourceModel, diagnostics *diag.Diagnostics) {
	state.ID = types.StringValue(item.ID)
	state.Name = types.StringValue(item.Name)
	// Empty for a single database on one server, which this resource can import but not create.
	state.NodePoolID = types.StringValue(item.NodePoolID)
	state.EngineVersion = types.StringValue(item.EngineVersion)
	state.Profile = types.StringValue(item.Profile)
	state.StorageGiB = types.Int64Value(item.StorageBytes.Int64() / gibibyte)
	// No parameters and an empty map are the same to the platform: keep what the configuration says.
	if len(item.Parameters) > 0 || !state.Parameters.IsNull() {
		parameters, diags := types.MapValueFrom(ctx, types.StringType, item.Parameters)
		if item.Parameters == nil {
			parameters, diags = types.MapValueFrom(ctx, types.StringType, map[string]string{})
		}
		diagnostics.Append(diags...)
		state.Parameters = parameters
	}
	state.PasswordWO = types.StringNull()
	state.MemberCount = types.Int64Value(max(item.MemberCount, 1))
	state.Status = types.StringValue(item.Status)
	state.CreatedAt = types.StringValue(item.CreatedAt)
	state.Host, state.Port, state.Database, state.Username = types.StringNull(), types.Int64Null(), types.StringNull(), types.StringNull()
	if item.Connection != nil {
		state.Host = types.StringValue(item.Connection.Host)
		state.Port = types.Int64Value(item.Connection.Port)
		state.Database = types.StringValue(item.Connection.Database)
		state.Username = types.StringValue(item.Connection.User)
	}
}

var (
	_ resource.Resource                = &postgresqlResource{}
	_ resource.ResourceWithConfigure   = &postgresqlResource{}
	_ resource.ResourceWithIdentity    = &postgresqlResource{}
	_ resource.ResourceWithImportState = &postgresqlResource{}
	_ resource.ResourceWithModifyPlan  = &postgresqlResource{}
)
