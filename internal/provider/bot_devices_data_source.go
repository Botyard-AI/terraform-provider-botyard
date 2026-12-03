package provider

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

var (
	_ datasource.DataSource              = (*BotDevicesDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*BotDevicesDataSource)(nil)
)

// BotDevicesDataSource reads a self-hosted bot's enrolled machines, whether its
// machine is connected right now, and the host policy each machine last
// reported enforcing. It is read-only: enrolling runs through workload identity
// (PlatDev #6338) and revoking a device stays an operator action, so this
// provider neither mints enrollment tokens nor revokes devices.
type BotDevicesDataSource struct {
	data *providerData
}

// NewBotDevicesDataSource is the data source factory registered with the provider.
func NewBotDevicesDataSource() datasource.DataSource {
	return &BotDevicesDataSource{}
}

type botDevicesDataSourceModel struct {
	BotSlug            types.String     `tfsdk:"bot_slug"`
	Presence           types.String     `tfsdk:"presence"`
	PresenceLastSeenAt types.String     `tfsdk:"presence_last_seen_at"`
	Devices            []botDeviceModel `tfsdk:"devices"`
}

type botDeviceModel struct {
	DeviceID                types.String                  `tfsdk:"device_id"`
	Label                   types.String                  `tfsdk:"label"`
	Status                  types.String                  `tfsdk:"status"`
	CustodyTier             types.String                  `tfsdk:"custody_tier"`
	EffectCoverage          types.String                  `tfsdk:"effect_coverage"`
	PublicKey               types.String                  `tfsdk:"public_key"`
	EnrolledAt              types.String                  `tfsdk:"enrolled_at"`
	LastSeenAt              types.String                  `tfsdk:"last_seen_at"`
	RevokedAt               types.String                  `tfsdk:"revoked_at"`
	ReportedLocalHostPolicy *reportedLocalHostPolicyModel `tfsdk:"reported_local_host_policy"`
}

// reportedLocalHostPolicyModel is the host policy a device's runtime reported
// enforcing on its own machine. It is typed rather than a JSON string so a
// check or precondition can test it directly (contains(...enabled_operations,
// "exec")) and each field carries its own documented caveat. The API's shape is
// closed and bounded; a field the API adds later is ignored by the client
// until the provider models it.
type reportedLocalHostPolicyModel struct {
	ServiceOwner      types.String   `tfsdk:"service_owner"`
	EnabledOperations []types.String `tfsdk:"enabled_operations"`
	FileRoot          types.String   `tfsdk:"file_root"`
	AllowSudo         types.Bool     `tfsdk:"allow_sudo"`
	SudoExecutables   []types.String `tfsdk:"sudo_executables"`
	BrowserConfigured types.Bool     `tfsdk:"browser_configured"`
	Truncated         types.Bool     `tfsdk:"truncated"`
	ReportedAt        types.String   `tfsdk:"reported_at"`
}

func (d *BotDevicesDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_bot_devices"
}

func (d *BotDevicesDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	str := func(desc string) schema.StringAttribute {
		return schema.StringAttribute{Computed: true, MarkdownDescription: desc}
	}
	boolean := func(desc string) schema.BoolAttribute {
		return schema.BoolAttribute{Computed: true, MarkdownDescription: desc}
	}
	strList := func(desc string) schema.ListAttribute {
		return schema.ListAttribute{Computed: true, ElementType: types.StringType, MarkdownDescription: desc}
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "Reads a self-hosted bot's enrolled machines (devices), whether its machine is connected " +
			"right now, and the local host policy each machine last reported enforcing.\n\n" +
			"Use it in a `check` block or a `precondition` to warn when a self-hosted bot's machine is not connected, " +
			"or when no active device reports the host operations a configuration depends on, such as `exec`.\n\n" +
			"`presence` and `devices` are two independent observations, read one after the other. `presence` is " +
			"about whichever machine holds the bot's connection when it is read; each device's policy is that " +
			"device's last report. They need not describe the same machine: a device replaced between the two reads " +
			"can make both look healthy. Neither proves which machine runs the bot's turns.\n\n" +
			"Everything a device reports about itself is **reported, never verified**: `custody_tier` is what the device " +
			"claims about where it keeps its key, and `reported_local_host_policy` is the policy the daemon says it " +
			"enforces on its own machine. Botyard cannot change either, and neither is an input to any authorization " +
			"decision. Treat them as inventory and operator feedback, not as security guarantees.\n\n" +
			"Read-only: this provider does not mint enrollment tokens or revoke devices.",
		Attributes: map[string]schema.Attribute{
			"bot_slug": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Slug of the bot whose devices to read.",
			},
			"presence": str("Whether the bot's machine is connected to Botyard right now, as the API reports it: " +
				"`connected` (it holds a live connection and takes turns), `held` (its connection dropped moments ago and " +
				"is waiting to resume), `offline` (no machine is connected: none enrolled, never connected, or not " +
				"connected now) or `unknown` (presence could not be read just now; this is not evidence that the machine " +
				"is offline). Null when presence does not apply to the bot (the API answers `not_applicable`): only a " +
				"self-hosted `botyard_native` bot has its turns gated on a connected machine, so a bot that runs on " +
				"Botyard and a self-hosted bot on another harness, such as Claude Code, both read null. A message to a " +
				"self-hosted native bot is delivered only while its machine is connected."),
			"presence_last_seen_at": str("When the bot's machine was last seen (RFC 3339), from the same presence " +
				"reading. Null if it has no machine or never connected, or when presence does not apply to the bot " +
				"(see `presence`)."),
			"devices": schema.ListNestedAttribute{
				Computed: true,
				MarkdownDescription: "Every device ever enrolled to the bot, newest first. Revoked devices are " +
					"included, so the list answers which machines could act as this bot and when that stopped.",
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"device_id": str("Unique device identifier (UUID)."),
					"label":     str("Machine label the device reported at enrollment. Null when it reported none."),
					"status":    str("`active` or `revoked`. A device is active from the moment it enrolls."),
					"custody_tier": str("Where the device **reports** it keeps its private key: `hardware`, " +
						"`os_keystore` or `file`. Self-declared and never verified; never use it as a security control."),
					"effect_coverage": str("How much of this runtime's activity Botyard mediates, as declared by the device."),
					"public_key":      str("Base64url-encoded SPKI of the device's P-256 public key. Not a secret."),
					"enrolled_at":     str("When the device enrolled (RFC 3339)."),
					"last_seen_at": str("When this device was last observed (RFC 3339). Liveness only; it never " +
						"gates validity. Null if it was never seen after enrolling."),
					"revoked_at": str("When the device was revoked (RFC 3339). Null while it is usable."),
					"reported_local_host_policy": schema.SingleNestedAttribute{
						Computed: true,
						MarkdownDescription: "The host policy this device's runtime last reported enforcing on its " +
							"own machine (the operator's `BOTYARD_HOST_POLICY`, as the daemon parsed it). **Reported by " +
							"the runtime, never verified, and read-only**: nothing in Botyard can change it. Null when " +
							"the device has reported nothing.",
						Attributes: map[string]schema.Attribute{
							"service_owner": str("`native` when the daemon owns a native service namespace on its " +
								"machine; `disabled` means service operations are never admitted."),
							"enabled_operations": strList("Host operations the daemon's own policy admits right now, " +
								"for example `read`, `write`, `exec`, `sudo_exec` or `service_start`. Effective rather " +
								"than as configured: `sudo_exec` is listed only with `allow_sudo`, nothing is listed " +
								"without a file root, and service operations only with `service_owner = \"native\"`. " +
								"A call still needs the tool assigned in Botyard."),
							"file_root": str("The daemon's file API root. Null when none is configured, which admits " +
								"nothing; when `truncated` is true, null may instead mean the root was too long to report."),
							"allow_sudo": boolean("The operator's sudo opt-in on this machine."),
							"sudo_executables": strList("Absolute executables `sudo_exec` may run. Empty means " +
								"unrestricted, unless `truncated` is true. Only meaningful with `allow_sudo`."),
							"browser_configured": boolean("Whether the operator configured the daemon-owned browser."),
							"truncated": boolean("The daemon left something out to fit the report's bounds: the file " +
								"root, the sudo executables, or both. When set, neither a null `file_root` nor an empty " +
								"or short `sudo_executables` is complete."),
							"reported_at": str("When the daemon reported this policy (RFC 3339)."),
						},
					},
				}},
			},
		},
	}
}

func (d *BotDevicesDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	if data := configureDataSourceProviderData(req, resp); data != nil {
		d.data = data
	}
}

// Read lists the bot's devices, then reads its presence. Both calls are scoped
// to this one bot; presence goes through the batch endpoint with one slug.
func (d *BotDevicesDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var m botDevicesDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	slug := m.BotSlug.ValueString()

	out, err := d.data.client.ListBotDevicesV1OrgsOrgIdBotsBotSlugDevicesGetWithResponse(ctx, d.data.orgID, slug)
	if err != nil {
		resp.Diagnostics.AddError("Error listing bot devices", err.Error())
		return
	}
	if out.JSON200 == nil {
		summary := "Unexpected response listing bot devices"
		if out.StatusCode() == http.StatusNotFound {
			summary = fmt.Sprintf("Bot %q not found", slug)
		}
		resp.Diagnostics.AddError(summary, fmt.Sprintf("List returned HTTP %d: %s", out.StatusCode(), describeAPIError(out.Body)))
		return
	}
	m.Devices = make([]botDeviceModel, 0, len(*out.JSON200))
	for _, dev := range *out.JSON200 {
		m.Devices = append(m.Devices, botDeviceToModel(dev))
	}

	presence, lastSeen, diags := d.readPresence(ctx, slug)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	m.Presence = presence
	m.PresenceLastSeenAt = lastSeen
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

// readPresence asks the presence batch endpoint about one bot. A bot whose
// turns are not gated on a connected machine (anything but a self-hosted
// botyard_native bot, including self-hosted Claude Code) answers
// not_applicable, which maps to null presence: the API has no machine status
// for it, and the provider does not invent one.
func (d *BotDevicesDataSource) readPresence(ctx context.Context, slug string) (types.String, types.String, diag.Diagnostics) {
	var diags diag.Diagnostics
	null := types.StringNull()
	out, err := d.data.client.GetBotsDevicePresenceV1OrgsOrgIdBotsDevicePresenceBatchPostWithResponse(
		ctx, d.data.orgID, client.BotDevicePresenceBatchRequest{BotSlugs: []string{slug}},
	)
	if err != nil {
		diags.AddError("Error reading bot device presence", err.Error())
		return null, null, diags
	}
	if out.JSON200 == nil {
		diags.AddError("Unexpected response reading bot device presence",
			fmt.Sprintf("Presence returned HTTP %d: %s", out.StatusCode(), describeAPIError(out.Body)))
		return null, null, diags
	}
	if n := len(out.JSON200.Results); n != 1 {
		diags.AddError("Unexpected response reading bot device presence",
			fmt.Sprintf("Expected one result for bot %q, got %d.", slug, n))
		return null, null, diags
	}
	result, err := out.JSON200.Results[0].ValueByDiscriminator()
	if err != nil {
		diags.AddError("Error reading bot device presence", fmt.Sprintf("Bot %q: %s", slug, err))
		return null, null, diags
	}
	switch r := result.(type) {
	case client.BotDevicePresenceRead:
		return types.StringValue(string(r.Presence)), timeValue(r.LastSeenAt), diags
	case client.BotDevicePresenceNotApplicable:
		return null, null, diags
	case client.BotDevicePresenceNotFound:
		// The device list just succeeded, so the bot was deleted or hidden in
		// between. Report it rather than claim the bot has no presence.
		diags.AddError(fmt.Sprintf("Bot %q not found", slug),
			"The device presence read did not find the bot; it may have been deleted or made restricted while it was being read.")
		return null, null, diags
	default:
		diags.AddError("Error reading bot device presence",
			fmt.Sprintf("Unhandled presence result %T. This is a bug in the provider.", result))
		return null, null, diags
	}
}

func botDeviceToModel(dev client.BotDeviceResponse) botDeviceModel {
	out := botDeviceModel{
		DeviceID:       types.StringValue(dev.DeviceId),
		Label:          types.StringPointerValue(dev.Label),
		Status:         types.StringValue(string(dev.Status)),
		CustodyTier:    types.StringValue(string(dev.CustodyTier)),
		EffectCoverage: types.StringValue(string(dev.EffectCoverage)),
		PublicKey:      types.StringValue(dev.PublicKey),
		EnrolledAt:     types.StringValue(dev.EnrolledAt.Format(time.RFC3339Nano)),
		LastSeenAt:     timeValue(dev.LastSeenAt),
		RevokedAt:      timeValue(dev.RevokedAt),
	}
	if p := dev.ReportedLocalHostPolicy; p != nil {
		ops := make([]types.String, 0, len(p.EnabledOperations))
		for _, op := range p.EnabledOperations {
			ops = append(ops, types.StringValue(string(op)))
		}
		sudo := make([]types.String, 0, len(p.SudoExecutables))
		for _, exe := range p.SudoExecutables {
			sudo = append(sudo, types.StringValue(exe))
		}
		out.ReportedLocalHostPolicy = &reportedLocalHostPolicyModel{
			ServiceOwner:      types.StringValue(string(p.ServiceOwner)),
			EnabledOperations: ops,
			FileRoot:          types.StringPointerValue(p.FileRoot),
			AllowSudo:         types.BoolValue(p.AllowSudo),
			SudoExecutables:   sudo,
			BrowserConfigured: types.BoolValue(p.BrowserConfigured),
			Truncated:         types.BoolValue(p.Truncated),
			ReportedAt:        types.StringValue(p.ReportedAt.Format(time.RFC3339Nano)),
		}
	}
	return out
}
