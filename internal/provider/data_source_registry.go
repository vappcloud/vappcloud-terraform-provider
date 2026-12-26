package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type registryDataSource struct{ dataSourceBase }

type registryDataSourceModel struct {
	AccountID     types.String                      `tfsdk:"account_id"`
	ID            types.String                      `tfsdk:"id"`
	VMMID         types.String                      `tfsdk:"vmm_id"`
	StorageGiB    types.Int64                       `tfsdk:"storage_gib"`
	URL           types.String                      `tfsdk:"url"`
	Status        types.String                      `tfsdk:"status"`
	EngineVersion types.String                      `tfsdk:"engine_version"`
	Repositories  map[string]registryRepositoryView `tfsdk:"repositories"`
}

type registryRepositoryView struct {
	Format       types.String `tfsdk:"format"`
	URL          types.String `tfsdk:"url"`
	KeepVersions types.Int64  `tfsdk:"keep_versions"`
}

func NewRegistryDataSource() datasource.DataSource { return &registryDataSource{} }

func (d *registryDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_registry"
}

func (d *registryDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The account's private package registry and the addresses of its repositories, including the ones a new " +
			"registry starts with. Fails when the account has no registry or it is not ready.",
		Attributes: map[string]schema.Attribute{
			"account_id":     schema.StringAttribute{Required: true, MarkdownDescription: "Account ID (for example `acc_...`)."},
			"id":             schema.StringAttribute{Computed: true, MarkdownDescription: "Registry ID."},
			"vmm_id":         schema.StringAttribute{Computed: true, MarkdownDescription: "VMM the registry runs on."},
			"storage_gib":    schema.Int64Attribute{Computed: true, MarkdownDescription: "Disk size in GiB."},
			"url":            schema.StringAttribute{Computed: true, MarkdownDescription: "Private address; also the Docker Hub mirror."},
			"status":         schema.StringAttribute{Computed: true, MarkdownDescription: "Always `ready` here."},
			"engine_version": schema.StringAttribute{Computed: true, MarkdownDescription: "Version of the registry software."},
			"repositories": schema.MapNestedAttribute{
				Computed: true, MarkdownDescription: "Repositories by name.",
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"format":        schema.StringAttribute{Computed: true, MarkdownDescription: "`npm`, `nuget` or `cargo`."},
					"url":           schema.StringAttribute{Computed: true, MarkdownDescription: "Address for the package tool."},
					"keep_versions": schema.Int64Attribute{Computed: true, MarkdownDescription: "Newest versions kept per package; `0` keeps all."},
				}},
			},
		},
	}
}

func (d *registryDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var state registryDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	accountID := state.AccountID.ValueString()
	registry, err := getRegistry(ctx, d.client, accountID)
	if err != nil {
		resp.Diagnostics.AddError("Unable to read registry", err.Error())
		return
	}
	if registry == nil {
		resp.Diagnostics.AddError("The account has no registry", "Create one with vappcloud_registry or in the Console.")
		return
	}
	if registry.Status != registryReady {
		resp.Diagnostics.AddError("The registry is not ready", "Its status is "+registry.Status+". "+registry.StatusReason)
		return
	}
	repositories, err := listRegistryRepositories(ctx, d.client, accountID)
	if err != nil {
		resp.Diagnostics.AddError("Unable to list the registry's repositories", err.Error())
		return
	}
	state.ID = types.StringValue(registry.ID)
	state.VMMID = types.StringValue(registry.VMMID)
	state.StorageGiB = types.Int64Value(registry.StorageBytes.Int64() / gibibyte)
	state.URL = types.StringValue(registry.URL)
	state.Status = types.StringValue(registry.Status)
	state.EngineVersion = types.StringValue(registry.EngineVersion)
	state.Repositories = map[string]registryRepositoryView{}
	for _, item := range repositories {
		state.Repositories[item.Name] = registryRepositoryView{
			Format: types.StringValue(item.Format), URL: types.StringValue(item.URL), KeepVersions: types.Int64Value(item.KeepVersions),
		}
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

var _ datasource.DataSourceWithConfigure = &registryDataSource{}
