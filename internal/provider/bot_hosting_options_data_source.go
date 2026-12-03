package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

var (
	_ datasource.DataSource              = (*BotHostingOptionsDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*BotHostingOptionsDataSource)(nil)
)

// BotHostingOptionsDataSource reads the (hosting_type, harness) combinations
// the organization may create bots with: the same allowlist bot creation
// enforces. A configuration can use it to fail at plan time, with a clear
// message, when a combination such as self_hosted + botyard_native is not
// permitted, instead of failing on apply.
type BotHostingOptionsDataSource struct {
	data *providerData
}

// NewBotHostingOptionsDataSource is the data source factory registered with the provider.
func NewBotHostingOptionsDataSource() datasource.DataSource {
	return &BotHostingOptionsDataSource{}
}

type botHostingOptionsDataSourceModel struct {
	Pairs   []hostingPairModel `tfsdk:"pairs"`
	Default *hostingPairModel  `tfsdk:"default"`
}

type hostingPairModel struct {
	HostingType types.String `tfsdk:"hosting_type"`
	Harness     types.String `tfsdk:"harness"`
}

func (d *BotHostingOptionsDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_bot_hosting_options"
}

func (d *BotHostingOptionsDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	pairAttrs := map[string]schema.Attribute{
		"hosting_type": schema.StringAttribute{
			Computed:            true,
			MarkdownDescription: "Who runs the bot's runtime: `hosted` (Botyard) or `self_hosted` (you).",
		},
		"harness": schema.StringAttribute{
			Computed:            true,
			MarkdownDescription: "Which agent software the bot runs, for example `botyard_native`.",
		},
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "Reads the `(hosting_type, harness)` combinations the organization may create bots with. " +
			"This is the same allowlist bot creation enforces, so a configuration can fail at plan time when a " +
			"combination it needs, such as `self_hosted` with `botyard_native`, is not permitted.",
		Attributes: map[string]schema.Attribute{
			"pairs": schema.ListNestedAttribute{
				Computed: true,
				MarkdownDescription: "Every permitted combination, in a stable order. Bot creation rejects a " +
					"combination that is not listed.",
				NestedObject: schema.NestedAttributeObject{Attributes: pairAttrs},
			},
			"default": schema.SingleNestedAttribute{
				Computed:            true,
				MarkdownDescription: "The combination bot creation uses when a request sets neither field.",
				Attributes:          pairAttrs,
			},
		},
	}
}

func (d *BotHostingOptionsDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	if data := configureDataSourceProviderData(req, resp); data != nil {
		d.data = data
	}
}

func (d *BotHostingOptionsDataSource) Read(ctx context.Context, _ datasource.ReadRequest, resp *datasource.ReadResponse) {
	out, err := d.data.client.GetBotHostingOptionsV1OrgsOrgIdBotsHostingOptionsGetWithResponse(ctx, d.data.orgID)
	if err != nil {
		resp.Diagnostics.AddError("Error reading bot hosting options", err.Error())
		return
	}
	if out.JSON200 == nil {
		resp.Diagnostics.AddError("Unexpected response reading bot hosting options",
			fmt.Sprintf("Hosting options returned HTTP %d: %s", out.StatusCode(), describeAPIError(out.Body)))
		return
	}
	m := botHostingOptionsDataSourceModel{Pairs: make([]hostingPairModel, 0, len(out.JSON200.Pairs))}
	for _, p := range out.JSON200.Pairs {
		m.Pairs = append(m.Pairs, hostingPairToModel(p))
	}
	def := hostingPairToModel(out.JSON200.Default)
	m.Default = &def
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func hostingPairToModel(p client.HostingPair) hostingPairModel {
	return hostingPairModel{
		HostingType: types.StringValue(string(p.HostingType)),
		Harness:     types.StringValue(string(p.Harness)),
	}
}
