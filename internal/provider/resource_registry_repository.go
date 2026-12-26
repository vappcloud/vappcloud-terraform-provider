package provider

import (
	"context"
	"net/http"
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// The name rule mirrors apps/clouds managed-registry-rules.ts.
var registryRepositoryName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

type registryRepositoryResource struct{ resourceBase }

type registryRepositoryResourceModel struct {
	ID                 types.String `tfsdk:"id"`
	AccountID          types.String `tfsdk:"account_id"`
	Name               types.String `tfsdk:"name"`
	Format             types.String `tfsdk:"format"`
	KeepVersions       types.Int64  `tfsdk:"keep_versions"`
	DeletionProtection types.Bool   `tfsdk:"deletion_protection"`
	URL                types.String `tfsdk:"url"`
}

func NewRegistryRepositoryResource() resource.Resource { return &registryRepositoryResource{} }

func (r *registryRepositoryResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_registry_repository"
}

func (r *registryRepositoryResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A repository for the account's own packages in its `vappcloud_registry`. A new registry already has " +
			"`npm-private`, `nuget-private` and `cargo-private`; import those to manage them.\n\n" +
			"Repositories live in the running registry, so the registry has to be online for a plan or an apply.",
		Attributes: map[string]schema.Attribute{
			"id": immutableComputedString("The repository's name; it is unique in the account."),
			"account_id": immutableString("Owning account ID (for example `acc_...`). Reference `vappcloud_registry.<name>.account_id` so " +
				"that the registry is created first. Changing it replaces the repository."),
			"name": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Name, unique in the registry: 1-63 lowercase letters, digits and dashes. Changing it replaces the " +
					"repository: **its packages do not move along**.",
				Validators: []validator.String{
					stringvalidator.RegexMatches(registryRepositoryName,
						"must be 1-63 lowercase letters, digits and dashes, and start and end with a letter or digit"),
					stringvalidator.NoneOf("docker"),
				},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"format": schema.StringAttribute{
				Required: true, MarkdownDescription: "`npm`, `nuget` or `cargo`. Changing it replaces the repository.",
				Validators:    []validator.String{registryFormat},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"keep_versions": schema.Int64Attribute{
				Optional: true, Computed: true, Default: int64default.StaticInt64(0),
				MarkdownDescription: "Newest versions to keep per package, up to 1000; older ones are deleted. `0` (the default) keeps all.",
				Validators:          []validator.Int64{int64validator.Between(0, 1000)},
			},
			"deletion_protection": registryDeletionProtection("repository"),
			"url":                 immutableComputedString("Address for the package tool."),
		},
	}
}

func (r *registryRepositoryResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identitySchema(true)
}

// ModifyPlan refuses the loss of a protected repository when planning.
func (r *registryRepositoryResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() {
		return
	}
	var state registryRepositoryResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !req.Plan.Raw.IsNull() {
		var plan registryRepositoryResourceModel
		resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
		if resp.Diagnostics.HasError() || plan.AccountID.Equal(state.AccountID) && plan.Name.Equal(state.Name) && plan.Format.Equal(state.Format) {
			return
		}
	}
	if r.client != nil && r.gone(ctx, state) {
		return
	}
	refuseProtected(state.DeletionProtection, "repository", &resp.Diagnostics)
}

// gone reports that the repository does not exist any more. An answer that
// does not come, for example from a registry that is offline, is not proof.
func (r *registryRepositoryResource) gone(ctx context.Context, state registryRepositoryResourceModel) bool {
	_, found, err := findRegistryRepository(ctx, r.client, state.AccountID.ValueString(), state.ID.ValueString())
	return client.IsNotFound(err) || err == nil && !found
}

func (m registryRepositoryResourceModel) payload() map[string]any {
	return map[string]any{
		"account_id": m.AccountID.ValueString(), "name": m.Name.ValueString(), "format": m.Format.ValueString(),
		"keep_versions": m.KeepVersions.ValueInt64(),
	}
}

func (r *registryRepositoryResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan registryRepositoryResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	key := createMutationKey(&resp.Diagnostics, "vappcloud_registry_repository.create")
	if resp.Diagnostics.HasError() {
		return
	}
	var created client.RegistryRepository
	if err := r.client.Do(ctx, http.MethodPost, registryRepositoriesPath, plan.payload(), &created, key); err != nil {
		if refusedByState(err) {
			accountID, name := plan.AccountID.ValueString(), plan.Name.ValueString()
			if _, exists, readErr := findRegistryRepository(ctx, r.client, accountID, name); readErr == nil && exists {
				resp.Diagnostics.AddError("The repository already exists", err.Error()+"\n\nTo manage it, import it: "+
					"terraform import vappcloud_registry_repository.<name> "+accountID+"/"+name)
				return
			}
		}
		addMutationDiagnostic(&resp.Diagnostics, "create repository", err)
		return
	}
	registryRepositoryToState(created, &plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, plan.Name.ValueString(), plan.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *registryRepositoryResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state registryRepositoryResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// Also for a repository that is gone, see registryResource.Read.
	setResourceIdentity(ctx, resp.Identity, state.ID.ValueString(), state.AccountID.ValueString(), &resp.Diagnostics)
	// The API answers 404 when the account has no registry any more.
	current, found, err := findRegistryRepository(ctx, r.client, state.AccountID.ValueString(), state.ID.ValueString())
	if client.IsNotFound(err) || err == nil && !found {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to read repository", err.Error())
		return
	}
	registryRepositoryToState(current, &state)
	if state.DeletionProtection.IsNull() {
		state.DeletionProtection = types.BoolValue(true)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	setResourceIdentity(ctx, resp.Identity, state.Name.ValueString(), state.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *registryRepositoryResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state registryRepositoryResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !plan.KeepVersions.Equal(state.KeepVersions) {
		key := createMutationKey(&resp.Diagnostics, "vappcloud_registry_repository.update")
		if resp.Diagnostics.HasError() {
			return
		}
		var updated client.RegistryRepository
		endpoint := registryRepositoriesPath + "/" + client.Escape(plan.Name.ValueString())
		if err := r.client.Do(ctx, http.MethodPut, endpoint, plan.payload(), &updated, key); err != nil {
			addMutationDiagnostic(&resp.Diagnostics, "update repository", err)
			return
		}
		registryRepositoryToState(updated, &plan)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setResourceIdentity(ctx, resp.Identity, plan.Name.ValueString(), plan.AccountID.ValueString(), &resp.Diagnostics)
}

func (r *registryRepositoryResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state registryRepositoryResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || r.gone(ctx, state) || refuseProtected(state.DeletionProtection, "repository", &resp.Diagnostics) {
		return
	}
	key := createMutationKey(&resp.Diagnostics, "vappcloud_registry_repository.delete")
	if resp.Diagnostics.HasError() {
		return
	}
	endpoint := registryAccountPath(registryRepositoriesPath+"/"+client.Escape(state.Name.ValueString()), state.AccountID.ValueString())
	if err := r.client.Do(ctx, http.MethodDelete, endpoint, nil, nil, key); err != nil && !client.IsNotFound(err) {
		addMutationDiagnostic(&resp.Diagnostics, "delete repository", err)
	}
}

func (r *registryRepositoryResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if req.ID == "" {
		importCompositeIdentity(ctx, req, resp)
		return
	}
	accountID, name, ok := compositeImportID(req.ID, "repository", &resp.Diagnostics)
	if !ok {
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), name)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("account_id"), accountID)...)
}

func registryRepositoryToState(item client.RegistryRepository, state *registryRepositoryResourceModel) {
	state.ID = types.StringValue(item.Name)
	state.Name = types.StringValue(item.Name)
	state.Format = types.StringValue(item.Format)
	state.KeepVersions = types.Int64Value(item.KeepVersions)
	state.URL = types.StringValue(item.URL)
}

var (
	_ resource.Resource                = &registryRepositoryResource{}
	_ resource.ResourceWithConfigure   = &registryRepositoryResource{}
	_ resource.ResourceWithIdentity    = &registryRepositoryResource{}
	_ resource.ResourceWithImportState = &registryRepositoryResource{}
	_ resource.ResourceWithModifyPlan  = &registryRepositoryResource{}
)
