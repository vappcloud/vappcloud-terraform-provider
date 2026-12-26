package provider

import (
	"context"
	"net/http"
	"sort"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/setplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

type iamRoleResource struct{ resourceBase }

type iamRoleResourceModel struct {
	ID                 types.String             `tfsdk:"id"`
	AccountID          types.String             `tfsdk:"account_id"`
	Name               types.String             `tfsdk:"name"`
	RoleName           types.String             `tfsdk:"role_name"`
	Description        types.String             `tfsdk:"description"`
	TrustStatements    []iamTrustStatementModel `tfsdk:"trust_statement"`
	AssignmentScope    types.String             `tfsdk:"assignment_scope"`
	MaxSessionDuration types.Int64              `tfsdk:"max_session_duration"`
	PolicyIDs          types.Set                `tfsdk:"policy_ids"`
	ARN                types.String             `tfsdk:"arn"`
}

func NewIAMRoleResource() resource.Resource { return &iamRoleResource{} }

func (r *iamRoleResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_iam_role"
}

func (r *iamRoleResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version: 0,
		MarkdownDescription: "An account-scoped IAM role. Roles can be assumed by users, attached to VMMs, " +
			"or assumed by CI workloads through OIDC web identity (`sts:AssumeRoleWithWebIdentity`).\n\n" +
			"Role administration requires a human principal: apply this resource with Access Portal or " +
			"`vappctl` credentials, not with a web-identity (CI) session.",
		Attributes: map[string]schema.Attribute{
			"id":         computedID(),
			"account_id": immutableString("Owning account ID (for example `acc_...`). Changing it replaces the role."),
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Display name, unique within the account.",
				Validators:          []validator.String{stringvalidator.LengthBetween(1, 64)},
			},
			"role_name": immutableComputedString("Immutable role identifier used in the ARN."),
			"description": schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Role description (up to 255 characters).",
				Validators:          []validator.String{stringvalidator.LengthAtMost(255)},
			},
			"assignment_scope": schema.StringAttribute{
				Optional: true, Computed: true,
				MarkdownDescription: "Who can use the role: `users` (people and web-identity workloads), `vmms`, " +
					"or `both`. Web-identity assumption requires `users` or `both`.",
				Validators:    []validator.String{stringvalidator.OneOf("users", "vmms", "both")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"max_session_duration": schema.Int64Attribute{
				Optional: true, Computed: true,
				MarkdownDescription: "Maximum session duration in seconds (900-43200).",
				Validators:          []validator.Int64{int64validator.Between(900, 43200)},
				PlanModifiers:       []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
			"policy_ids": schema.SetAttribute{
				Optional: true, Computed: true, ElementType: types.StringType,
				MarkdownDescription: "Complete set of IAM policy IDs attached to the role. When set, Terraform " +
					"manages the full set. When omitted, attachments made elsewhere are preserved.",
				PlanModifiers: []planmodifier.Set{setplanmodifier.UseStateForUnknown()},
			},
			"arn": immutableComputedString("Role ARN, used as `role_arn` / `VAPPCLOUD_ROLE_ARN`."),
		},
		Blocks: map[string]schema.Block{
			"trust_statement": iamStatementBlock(iamTrustDocument,
				"Trust policy statement: who may assume the role. At least one is required. A web-identity "+
					"`Allow` must name an exact `oidc-provider` principal and pin the workload with a `StringEquals` "+
					"condition on `vapp:WebIdentityClaim/repository_id`, `vapp:WebIdentityClaim/repository_owner_id` "+
					"or `vapp:WebIdentitySubject` (or a `StringLike` subject `repo:<owner>/...`). Changing the trust "+
					"revokes the role's live web-identity sessions.", nil),
		},
	}
}

func (r *iamRoleResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config iamRoleResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	statements := trustStatementsFromModel(ctx, config.TrustStatements, &resp.Diagnostics)
	validateIAMStatements(iamTrustDocument, "trust_statement", statements, &resp.Diagnostics)
}

func (r *iamRoleResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

func (r *iamRoleResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan iamRoleResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	trust, err := renderIAMDocument(iamTrustDocument, trustStatementsFromModel(ctx, plan.TrustStatements, &resp.Diagnostics))
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("trust_statement"), "Invalid trust policy", err.Error())
		return
	}
	policyIDs := []string{}
	if !plan.PolicyIDs.IsNull() && !plan.PolicyIDs.IsUnknown() {
		policyIDs = roleStringSet(ctx, plan.PolicyIDs, &resp.Diagnostics)
	}
	if resp.Diagnostics.HasError() {
		return
	}
	payload := map[string]any{
		"account_id":              plan.AccountID.ValueString(),
		"display_name":            plan.Name.ValueString(),
		"description":             plan.Description.ValueString(),
		"assume_role_policy_json": trust,
		"policy_ids":              policyIDs,
	}
	if knownString(plan.AssignmentScope) {
		payload["assignment_scope"] = plan.AssignmentScope.ValueString()
	}
	if !plan.MaxSessionDuration.IsNull() && !plan.MaxSessionDuration.IsUnknown() {
		payload["max_session_duration"] = plan.MaxSessionDuration.ValueInt64()
	}
	key := createMutationKey(&resp.Diagnostics, "vappcloud_iam_role.create")
	if resp.Diagnostics.HasError() {
		return
	}
	var role client.IAMRole
	if err := r.client.Do(ctx, http.MethodPost, "/v1/iam/roles", payload, &role, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "create IAM role", err)
		return
	}
	if !manageableRole(role, &resp.Diagnostics) {
		return
	}
	iamRoleToState(ctx, role, &plan, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, role.ID, plan.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *iamRoleResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state iamRoleResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	setResourceIdentity(ctx, resp.Identity, state.ID.ValueString(), state.AccountID.ValueString(), &resp.Diagnostics)
	var role client.IAMRole
	if !readResource(ctx, r.client, "/v1/iam/roles/"+client.Escape(state.ID.ValueString()), &role, &resp.State, &resp.Diagnostics) {
		return
	}
	if !manageableRole(role, &resp.Diagnostics) {
		return
	}
	iamRoleToState(ctx, role, &state, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	setResourceIdentity(ctx, resp.Identity, role.ID, state.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *iamRoleResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state, config iamRoleResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	trust, err := renderIAMDocument(iamTrustDocument, trustStatementsFromModel(ctx, plan.TrustStatements, &resp.Diagnostics))
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("trust_statement"), "Invalid trust policy", err.Error())
		return
	}
	id := state.ID.ValueString()
	// The API replaces the role's full policy set and checks an optimistic
	// resource_version, so always start from the current server copy.
	var current client.IAMRole
	if err := r.client.Do(ctx, http.MethodGet, "/v1/iam/roles/"+client.Escape(id), nil, &current, ""); err != nil {
		resp.Diagnostics.AddError("Unable to read IAM role before update", err.Error())
		return
	}
	policyIDs := append([]string{}, current.PolicyIDs...)
	if !config.PolicyIDs.IsNull() && !plan.PolicyIDs.IsUnknown() {
		policyIDs = roleStringSet(ctx, plan.PolicyIDs, &resp.Diagnostics)
	}
	if resp.Diagnostics.HasError() {
		return
	}
	sort.Strings(policyIDs)
	payload := map[string]any{
		"id":                      id,
		"resource_version":        current.ResourceVersion,
		"display_name":            plan.Name.ValueString(),
		"description":             plan.Description.ValueString(),
		"assume_role_policy_json": trust,
		"policy_ids":              policyIDs,
	}
	if knownString(plan.AssignmentScope) {
		payload["assignment_scope"] = plan.AssignmentScope.ValueString()
	}
	if !plan.MaxSessionDuration.IsNull() && !plan.MaxSessionDuration.IsUnknown() {
		payload["max_session_duration"] = plan.MaxSessionDuration.ValueInt64()
	}
	key := iamMutationKey(&resp.Diagnostics, "vappcloud_iam_role.update", id, payload)
	if resp.Diagnostics.HasError() {
		return
	}
	var role client.IAMRole
	if err := r.client.Do(ctx, http.MethodPatch, "/v1/iam/roles/"+client.Escape(id), payload, &role, key); err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "update IAM role", err)
		return
	}
	iamRoleToState(ctx, role, &plan, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, role.ID, plan.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *iamRoleResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state iamRoleResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	key := iamMutationKey(&resp.Diagnostics, "vappcloud_iam_role.delete", id, nil)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.client.Do(ctx, http.MethodDelete, "/v1/iam/roles/"+client.Escape(id), nil, nil, key)
	if client.IsNotFound(err) {
		return
	}
	if err != nil {
		addMutationDiagnostic(&resp.Diagnostics, "delete IAM role", err)
	}
}

func (r *iamRoleResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	accountID, roleID, ok := compositeImportID(req.ID, "IAM role", &resp.Diagnostics)
	if !ok {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), roleID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
	setResourceIdentity(ctx, resp.Identity, roleID, accountID, &resp.Diagnostics)
}

func manageableRole(role client.IAMRole, diagnostics *diag.Diagnostics) bool {
	if role.Protected || role.Origin == "account_access" {
		diagnostics.AddError(
			"Protected IAM role cannot be managed",
			"Role "+role.ID+" is platform-generated. Reference its ARN instead of managing it as a resource.",
		)
		return false
	}
	return true
}

func iamRoleToState(ctx context.Context, role client.IAMRole, state *iamRoleResourceModel, diagnostics *diag.Diagnostics) {
	state.ID = types.StringValue(role.ID)
	name := role.DisplayName
	if name == "" {
		name = role.Name
	}
	state.Name = types.StringValue(name)
	state.RoleName = types.StringValue(role.Name)
	if state.Description.IsNull() && role.Description == "" {
		state.Description = types.StringNull()
	} else {
		state.Description = types.StringValue(role.Description)
	}
	statements, err := parseIAMDocument(iamTrustDocument, role.AssumeRolePolicyJSON)
	if err != nil {
		diagnostics.AddError("Unable to read IAM role trust policy", err.Error())
	} else {
		state.TrustStatements = trustStatementModels(ctx, statements, diagnostics)
	}
	state.AssignmentScope = types.StringValue(role.AssignmentScope)
	state.MaxSessionDuration = types.Int64Value(role.MaxSessionDuration)
	policyIDs := append([]string{}, role.PolicyIDs...)
	sort.Strings(policyIDs)
	state.PolicyIDs = stringSet(ctx, policyIDs, diagnostics)
	state.ARN = types.StringValue(role.ARN)
}

func roleStringSet(ctx context.Context, value types.Set, diagnostics *diag.Diagnostics) []string {
	var values []string
	diagnostics.Append(value.ElementsAs(ctx, &values, false)...)
	sort.Strings(values)
	return values
}

func knownString(value types.String) bool {
	return !value.IsNull() && !value.IsUnknown() && value.ValueString() != ""
}

var (
	_ resource.Resource                = &iamRoleResource{}
	_ resource.ResourceWithConfigure   = &iamRoleResource{}
	_ resource.ResourceWithIdentity    = &iamRoleResource{}
	_ resource.ResourceWithImportState = &iamRoleResource{}
)
