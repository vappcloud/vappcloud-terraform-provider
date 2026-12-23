package provider

import (
	"context"
	"net/http"
	"strconv"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vappcloud/vappcloud-terraform-provider/internal/client"
)

// zonesDataSource lists an account's placement zones (GET /zones). Zone IDs are
// assigned by the platform (a cloud zone appears with the first device in its
// region) and change when a region's zone is removed and re-created, so
// configurations look them up instead of hard-coding them.
type zonesDataSource struct{ dataSourceBase }

type zonesModel struct {
	AccountID types.String  `tfsdk:"account_id"`
	Kind      types.String  `tfsdk:"kind"`
	Region    types.String  `tfsdk:"region"`
	Zones     []zoneModel   `tfsdk:"zones"`
	IDs       []types.Int64 `tfsdk:"ids"`
}

type zoneModel struct {
	ID     types.Int64  `tfsdk:"id"`
	Name   types.String `tfsdk:"name"`
	Kind   types.String `tfsdk:"kind"`
	Region types.String `tfsdk:"region"`
}

func NewZonesDataSource() datasource.DataSource { return &zonesDataSource{} }

func (d *zonesDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_zones"
}

func (d *zonesDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "An account's placement zones, optionally filtered by `kind` and `region`. Use it for " +
			"`vappcloud_node_pool.zones` instead of hard-coding IDs: the platform assigns them and a region's zone gets " +
			"a new ID when it is removed and re-created.",
		Attributes: map[string]schema.Attribute{
			"account_id": schema.StringAttribute{Required: true, MarkdownDescription: "Account ID (for example `acc_...`)."},
			"kind": schema.StringAttribute{
				Optional: true, MarkdownDescription: "`cloud` (provider-backed) or `onprem` (self-hosted).",
				Validators: []validator.String{stringvalidator.OneOf("cloud", "onprem")},
			},
			"region": schema.StringAttribute{Optional: true, MarkdownDescription: "Region, for example `ams3`."},
			"ids": schema.ListAttribute{
				Computed: true, ElementType: types.Int64Type,
				MarkdownDescription: "IDs of the matching zones, ready for `vappcloud_node_pool.zones`.",
			},
			"zones": schema.ListNestedAttribute{
				Computed: true, MarkdownDescription: "Matching zones.",
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"id":     schema.Int64Attribute{Computed: true},
					"name":   schema.StringAttribute{Computed: true},
					"kind":   schema.StringAttribute{Computed: true},
					"region": schema.StringAttribute{Computed: true},
				}},
			},
		},
	}
}

func (d *zonesDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var config zonesModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	account, err := accountNumber(ctx, d.client, config.AccountID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Unable to resolve account", err.Error())
		return
	}
	var out client.ZoneList
	if err := d.client.Do(ctx, http.MethodGet, "/zones?account_id="+strconv.FormatInt(account, 10), nil, &out, ""); err != nil {
		resp.Diagnostics.AddError("Unable to list zones", err.Error())
		return
	}
	config.Zones, config.IDs = []zoneModel{}, []types.Int64{}
	for _, zone := range out.Zones {
		if (!config.Kind.IsNull() && zone.Kind != config.Kind.ValueString()) ||
			(!config.Region.IsNull() && zone.Region != config.Region.ValueString()) {
			continue
		}
		config.Zones = append(config.Zones, zoneModel{
			ID: types.Int64Value(zone.ID.Int64()), Name: types.StringValue(zone.Name),
			Kind: types.StringValue(zone.Kind), Region: types.StringValue(zone.Region),
		})
		config.IDs = append(config.IDs, types.Int64Value(zone.ID.Int64()))
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &config)...)
}

var _ datasource.DataSourceWithConfigure = &zonesDataSource{}
