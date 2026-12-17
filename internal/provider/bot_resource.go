package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

var (
	_ resource.Resource                   = (*BotResource)(nil)
	_ resource.ResourceWithConfigure      = (*BotResource)(nil)
	_ resource.ResourceWithImportState    = (*BotResource)(nil)
	_ resource.ResourceWithValidateConfig = (*BotResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*BotResource)(nil)
)

// BotResource manages a Botyard bot's desired-state record.
//
// Phase A covers the bot's lifecycle and core identity: create (POST /bots),
// read, metadata update (description/avatar_url via PATCH), delete, and import.
// Phase B adds the bot's OpenClaw config as an optional nested `config` block,
// applied via the create POST and PATCH /config (see bot_config.go). The bot's
// skill/tool/credential assignments remain managed by later phases / dedicated
// resources, not here.
type BotResource struct {
	data *providerData
}

// BotResourceModel maps the botyard_bot resource schema.
//
// Deliberately omitted per the epic-59 decision (task #825): `tier` (deprecated
// platform-wide) and `cluster_id` (internal provisioner placement). Also omitted
// from this resource: files/skills/tools/access — those belong to dedicated
// resources or later phases. The nested `config` block is added in Phase B (see botConfigModel).
type BotResourceModel struct {
	// Writable identity.
	Name        types.String `tfsdk:"name"`
	Description types.String `tfsdk:"description"`
	AvatarURL   types.String `tfsdk:"avatar_url"`

	// Hosting pair. Optional+Computed: the API defaults these to
	// (hosted, botyard_native) for new bots, and both are immutable server-side, so a change forces
	// replacement. They must form a permitted pair — the API enforces that
	// against the allowlist behind GET /bots/hosting-options.
	HostingType types.String `tfsdk:"hosting_type"`
	Harness     types.String `tfsdk:"harness"`

	// Provider-only guard against destroying or replacing the bot (see
	// bot_deletion_protection.go). Never sent to the API.
	DeletionProtection types.Bool `tfsdk:"deletion_protection"`

	// Config overrides, one block per member of the API's BotConfig union. At
	// most one may be declared (enforced at plan time in ValidateConfig); both
	// are nil when the practitioner manages identity only. Managed via the
	// create POST and PATCH /config.
	Config       *botConfigModel       `tfsdk:"config"`
	NativeConfig *botNativeConfigModel `tfsdk:"native_config"`

	// The Bot Pack the bot was created from; nil without one (see bot_pack.go).
	Pack *botPackModel `tfsdk:"pack"`

	// Suggestions opt-out (Optional+Computed). Read from BotResponse, written
	// through the bot's suggestions endpoint (see bot_suggestions.go).
	SuggestionsOptOut types.Bool `tfsdk:"suggestions_opt_out"`

	// Who can message this bot (Optional+Computed). Read from BotResponse,
	// written through PUT /bots/{slug}/inbound-bot-messaging (see
	// bot_inbound_messaging.go).
	InboundBotMessaging types.String `tfsdk:"inbound_bot_messaging"`

	// Runtime settings (see bot_runtime_settings.go), written through PATCH
	// /bots/{slug} and sent only when the plan moves them.
	AutoSuspendEnabled types.Bool               `tfsdk:"auto_suspend_enabled"`
	Resources          *mcpServerResourcesModel `tfsdk:"resources"`

	// Server-owned identity (computed).
	ID    types.String `tfsdk:"id"`
	Slug  types.String `tfsdk:"slug"`
	OrgID types.String `tfsdk:"org_id"`

	// Runtime placement. runtime_class is platform-owned (computed);
	// runtime_privilege_mode is Optional+Computed and written through PATCH
	// /bots/{slug} (see bot_runtime_settings.go). The API's namespace,
	// storage_class and durable_root_owns_home are internal hosting details and
	// deliberately not modeled (removed before 1.0).
	RuntimeClass         types.String `tfsdk:"runtime_class"`
	RuntimePrivilegeMode types.String `tfsdk:"runtime_privilege_mode"`

	// Control-plane telemetry (computed).
	Access           types.String `tfsdk:"access"`
	DesiredState     types.String `tfsdk:"desired_state"`
	HealthStatus     types.String `tfsdk:"health_status"`
	OnboardingState  types.String `tfsdk:"onboarding_state"`
	ConfigGeneration types.Int64  `tfsdk:"config_generation"`
	CreatedAt        types.String `tfsdk:"created_at"`
	UpdatedAt        types.String `tfsdk:"updated_at"`
}

// NewBotResource is the resource factory registered with the provider.
func NewBotResource() resource.Resource {
	return &BotResource{}
}

// Metadata sets the resource type name.
func (r *BotResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_bot"
}

// Schema defines the botyard_bot resource schema.
func (r *BotResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	// stableComputedString marks an immutable, server-owned string that never
	// changes after create — UseStateForUnknown keeps no-op plans clean.
	stableComputedString := func(desc string) schema.StringAttribute {
		return schema.StringAttribute{
			Computed:            true,
			MarkdownDescription: desc,
			PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
		}
	}
	// liveComputedString marks a server-owned string that can change over the
	// bot's life (telemetry) — it must refresh on every read, so no
	// UseStateForUnknown.
	liveComputedString := func(desc string) schema.StringAttribute {
		return schema.StringAttribute{Computed: true, MarkdownDescription: desc}
	}

	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages a Botyard bot's desired-state record within the configured organization. " +
			"Creating the resource persists the bot and triggers provisioner reconciliation best-effort. " +
			"New hosted bots use the Botyard native runtime; OpenClaw is supported for existing bots only. " +
			"It manages the bot's core identity (name, description, avatar), its `native_config` (or legacy `config`) " +
			"overrides and its runtime settings (`auto_suspend_enabled`, `runtime_privilege_mode`, " +
			"`resources`), and exposes runtime placement and control-plane state as read-only attributes; " +
			"the bot's skill/tool/credential assignments are managed separately.\n\n" +
			"**Bot ownership.** An API key owns only the bots it created, even when its organization role is " +
			"owner. For a bot created in the Botyard app or with another key, import, refresh and planning are " +
			"supported, but updates and deletion require the API key that created the bot, and fail with a " +
			"\"Not the bot's owner\" error.\n\n" +
			"On such a bot `suggestions_opt_out` and `inbound_bot_messaging` are read normally, but changing them fails with a " +
			"\"Not the bot's owner\" error.\n\n" +
			"See [Getting started](https://docs.botyard.io/docs/getting-started) in the Botyard docs.",
		Attributes: map[string]schema.Attribute{
			"name": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Bot display name (1–255 chars). Immutable — changing it forces replacement, " +
					"as the API derives the bot's slug from the name at creation and does not support renaming.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"description": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Short human-facing description / role for the bot (max 500 chars). Display " +
					"metadata only — not injected into the bot's system prompt. Omit to leave unset.",
			},
			"avatar_url": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Avatar image URL (a DiceBear data URI or a custom URL). Optional — the API " +
					"stores no avatar when omitted. Removing it from the config clears the stored value (sends JSON null).",
			},

			deletionProtectionAttr: schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(true),
				MarkdownDescription: "Protects the bot from deletion and replacement. Defaults to `true`: while the saved value " +
					"is `true`, any plan that would destroy the bot fails, including `terraform destroy`, removing the " +
					"resource from the configuration, and changes that force replacement (`name`, `hosting_type`, `harness`, " +
					"`-replace`, `replace_triggered_by`). A tainted bot is refused at apply time instead, because Terraform " +
					"hides tainted state from the provider while planning. To delete or replace the bot intentionally, " +
					"set `false` and apply that change on its own first: the check reads the saved state, so turning it off " +
					"in the same plan as the destroy or replacement still fails. A change to this attribute alone is saved " +
					"to state without calling the Botyard API, and turning it off together with any other change to the " +
					"bot is refused at plan time. A bot whose saved `harness` is missing or unrecognized is never deleted or replaced, even with `false`. " +
					"Imported bots and state from earlier provider versions are protected. Provider-only: never sent to the API.",
			},
			"hosting_type": schema.StringAttribute{
				Optional: true,
				Computed: true,
				MarkdownDescription: "Who runs this bot's runtime: `hosted` (default) or `self_hosted`. Immutable — " +
					"changing it forces replacement. Must form a permitted pair with `harness`; the API " +
					"enforces the allowlist behind `GET /orgs/{org_id}/bots/hosting-options`.",
				// ORDER IS LOAD-BEARING — see the note on `harness` below.
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
					stringplanmodifier.RequiresReplace(),
				},
			},
			"harness": schema.StringAttribute{
				Optional: true,
				Computed: true,
				MarkdownDescription: "Which agent software this bot runs: `botyard_native` (default for new hosted bots), " +
					"or `claude_code` for external bots. `openclaw` is supported for existing bots only and cannot " +
					"be selected for new creation. Immutable: a configured change forces replacement, which " +
					"loses bot history. Upgrading preserves existing/imported runtime state when omitted. " +
					"Use `native_config` for native bots; existing OpenClaw bots may keep `config`.",
				// ORDER IS LOAD-BEARING: UseStateForUnknown MUST precede
				// RequiresReplace on an Optional+Computed attribute.
				//
				// The framework chains modifiers in slice order, feeding each one the
				// previous one's PlanValue, and RequiresReplace has NO unknown guard:
				// it replaces whenever the plan value differs from state. For a
				// practitioner who never wrote `harness` (every bot predating this
				// attribute), the plan value arrives unknown, which differs from the
				// refreshed state value "openclaw" — so RequiresReplace first would
				// destroy and recreate EVERY EXISTING BOT on the next plan, taking its
				// conversations and durable storage with it. Running
				// UseStateForUnknown first resolves the unknown to the state value, so
				// RequiresReplace then sees plan == state and correctly does nothing.
				// Once RequiresReplace fires, no later modifier can unset it.
				//
				// Covered by TestBotSchema_ImmutableAttrsDoNotReplaceWhenUnconfigured.
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
					stringplanmodifier.RequiresReplace(),
				},
			},

			"config":        botConfigSchemaAttribute(),
			"native_config": botNativeConfigSchemaAttribute(),
			"pack":          botPackSchemaAttribute(),

			suggestionsOptOutAttr:    suggestionsOptOutSchemaAttribute(),
			inboundBotMessagingAttr:  inboundBotMessagingSchemaAttribute(),
			autoSuspendEnabledAttr:   autoSuspendEnabledSchemaAttribute(),
			runtimePrivilegeModeAttr: runtimePrivilegeModeSchemaAttribute(),
			botResourcesAttr:         botResourcesSchemaAttribute(),

			"id":     stableComputedString("Unique bot identifier (UUID)."),
			"slug":   stableComputedString("URL-friendly bot identifier, derived from the name at creation. Used as the import ID."),
			"org_id": stableComputedString("Organization ID that owns the bot."),

			"runtime_class": stableComputedString("Container runtime class for the bot pod (e.g. `kata_qemu`, `runc`, or a cluster default). Set by the platform; not user-configurable. Switching `runtime_privilege_mode` to `privileged` can change it."),

			"access":            liveComputedString("Bot visibility within its organization (`open` or `restricted`)."),
			"desired_state":     liveComputedString("Control-plane desired lifecycle state."),
			"health_status":     liveComputedString("Bot health monitoring status."),
			"onboarding_state":  liveComputedString("Guided-setup lifecycle state of the bot."),
			"config_generation": schema.Int64Attribute{Computed: true, MarkdownDescription: "Monotonic config generation counter."},
			"created_at":        stableComputedString("Creation timestamp (RFC 3339)."),
			"updated_at":        liveComputedString("Last-update timestamp (RFC 3339)."),
		},
	}
}

// ValidateConfig rejects harness/config-block combinations at PLAN time.
//
// The point is where the failure happens. Without this, declaring
// `native_config` on a bot the API will create as OpenClaw is a 201 with the
// config silently dropped (the patch union has no discriminator — see
// buildNativeConfigPatch), and declaring both blocks is a mid-apply 422 after
// the bot already exists. Neither is a failure a practitioner can act on. A
// plan-time diagnostic naming the offending attribute is.
//
// Unknown values (a harness fed from another resource's computed output) are
// skipped rather than guessed: the checks below only fire on what the
// practitioner literally wrote.
func (r *BotResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg BotResourceModel
	readPlanningInputs(ctx, req.Config, &cfg, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	validatePackConfig(cfg.Pack, &resp.Diagnostics)
	resp.Diagnostics.Append(validateMcpServerResources(cfg.Resources)...)

	if cfg.Config != nil && cfg.NativeConfig != nil {
		resp.Diagnostics.AddAttributeError(path.Root("native_config"),
			"Conflicting config blocks",
			"Only one of `config` and `native_config` may be declared: they model the two mutually "+
				"exclusive shapes of a bot's config. Use `config` for `harness = \"openclaw\"` and "+
				"`native_config` for `harness = \"botyard_native\"`.")
		return
	}

	validateHostPolicyHosting(cfg, &resp.Diagnostics)
	validateHostPolicyConfig(declaredHostPolicy(cfg), &resp.Diagnostics)
	validateResourceBudgetsConfig(declaredResourceBudgets(cfg), &resp.Diagnostics)

	// Validation cannot distinguish a new bot from an existing/imported one.
	// Resolve omitted runtimes only in ModifyPlan, where state is available.
	if cfg.Harness.IsNull() || cfg.Harness.IsUnknown() {
		return
	}
	validateBotRuntimeConfig(cfg, &resp.Diagnostics)
}

// Configure receives the shared provider data.
func (r *BotResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	data, ok := req.ProviderData.(*providerData)
	if !ok {
		resp.Diagnostics.AddError("Unexpected Resource Configure Type",
			fmt.Sprintf("Expected *providerData, got: %T. This is a bug in the provider.", req.ProviderData))
		return
	}
	r.data = data
}

func (r *BotResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan BotResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	validateConcreteBotCreationRuntime(plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	normalizeDeletionProtection(&plan)
	// Whatever state this saves, including a partial create that core then
	// taints, the private record matches it.
	defer func() { syncDeletionMarker(ctx, resp.State, resp.Private, &resp.Diagnostics) }()

	if plan.Pack != nil {
		r.createFromPack(ctx, plan, resp)
		return
	}

	want := plannedRuntimeSettings(plan)
	wantInbound := plan.InboundBotMessaging
	body, diags := buildBotCreateRequest(plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	apiResp, err := r.data.client.CreateBotV1OrgsOrgIdBotsPostWithResponse(
		ctx, r.data.orgID, *body)
	if err != nil {
		resp.Diagnostics.AddError("Error creating bot", err.Error())
		return
	}
	if apiResp.JSON201 == nil {
		resp.Diagnostics.AddError("Unexpected response creating bot",
			fmt.Sprintf("Create returned HTTP %d: %s", apiResp.StatusCode(), describeAPIError(apiResp.Body)))
		return
	}
	created, ok := decodeBotResponse(apiResp.Body, "Create", &resp.Diagnostics)
	if !ok {
		return
	}
	mapBotResource(created, &plan)
	// The create POST embeds the config, so the 201 already reflects the merged
	// desired_config — refresh the declared config leaves from it.
	mapBotDesiredConfig(created, plan.Config, plan.NativeConfig, &resp.Diagnostics)
	// The bot exists from here on, so state is set even if a follow-up call
	// fails: Terraform then taints the bot rather than orphaning it. The POST
	// carried `resources`; the PATCH settles what it cannot carry.
	settled, ok := r.applyRuntimeSettingsAfterCreate(ctx, want, created, false, &resp.Diagnostics)
	mapBotResource(settled, &plan)
	mapBotResources(settled, plan.Resources)
	if !ok {
		plan.SuggestionsOptOut = types.BoolNull()
		nullUnknownResources(plan.Resources)
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		return
	}
	// Who can message the bot is not part of the create body: write it now if
	// the declared value is not the one the new bot holds.
	settled, ok = r.applyInboundBotMessaging(ctx, wantInbound, settled, &resp.Diagnostics)
	mapBotResource(settled, &plan)
	if !ok {
		plan.SuggestionsOptOut = types.BoolNull()
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		return
	}
	plan.SuggestionsOptOut = r.applySuggestionsOptOutOnCreate(ctx, plan.Slug.ValueString(), plan.SuggestionsOptOut, settled, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *BotResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state BotResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	apiResp, err := r.data.client.GetBotV1OrgsOrgIdBotsBotSlugGetWithResponse(ctx, r.data.orgID, state.Slug.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Error reading bot", err.Error())
		return
	}
	var bot *client.Bot
	if apiResp.JSON200 != nil {
		var ok bool
		if bot, ok = decodeBotResponse(apiResp.Body, "Read", &resp.Diagnostics); !ok {
			return
		}
	}
	switch botReadDisposition(apiResp.StatusCode(), bot) {
	case botReadGone:
		// A bot deletion is a soft-delete (desired_state=deleted) that the
		// reconciler later purges — treat both "gone" (404) and "tombstoned"
		// (still readable but desired_state=deleted) as removed from state.
		resp.State.RemoveResource(ctx)
	case botReadUnexpected:
		resp.Diagnostics.AddError("Unexpected response reading bot",
			fmt.Sprintf("Read returned HTTP %d: %s", apiResp.StatusCode(), describeAPIError(apiResp.Body)))
	case botReadOK:
		// Import starts from a slug alone: no id has been read yet.
		importing := state.ID.IsNull() || state.ID.IsUnknown()
		if importing {
			setHostPolicyObserved(ctx, resp.Private, adoptImportedHostPolicy(bot, &state), &resp.Diagnostics)
		}
		declaredAvatar := state.AvatarURL
		mapBotResource(bot, &state)
		mapBotResources(bot, state.Resources)
		mapBotDesiredConfig(bot, state.Config, state.NativeConfig, &resp.Diagnostics)
		if importing {
			var selector string
			raw, d := req.Private.GetKey(ctx, packImportSelectorKey)
			resp.Diagnostics.Append(d...)
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &selector); err != nil {
					resp.Diagnostics.AddError("Error reading import selector", err.Error())
				}
			}
			if resp.Diagnostics.HasError() || !r.importPack(ctx, &state, selector, &resp.Diagnostics) {
				return
			}
			resp.Diagnostics.Append(resp.Private.SetKey(ctx, packImportSelectorKey, nil)...)
		} else if !r.refreshPack(ctx, &state, &resp.Diagnostics) {
			return
		}
		keepPackAvatar(&state, declaredAvatar)
		state.SuggestionsOptOut = r.refreshSuggestionsOptOut(ctx, bot, state.SuggestionsOptOut, &resp.Diagnostics)
		// Imported bots and state saved by an earlier provider have no value:
		// both are protected, so persist the default instead of planning it.
		normalizeDeletionProtection(&state)
		if declaredHostPolicy(state) == nil {
			// Nothing observed is left in state to protect from clearing.
			setHostPolicyObserved(ctx, resp.Private, false, &resp.Diagnostics)
		}
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		// A refresh that finds the runtime unclassified records that too, so a
		// later -replace or replace_triggered_by is refused.
		syncDeletionMarker(ctx, resp.State, resp.Private, &resp.Diagnostics)
	}
}

func (r *BotResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state BotResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// deletion_protection is provider-only. A change to it alone (planned by
	// isolateDeletionProtectionChange as the saved state plus the new flag) is
	// saved without calling the API, so no API failure or unexpected response
	// can turn protection off. Turning it off together with other changes is
	// refused at plan time; refusing it here too keeps the prior, protected
	// state whatever planned it.
	if next, only := deletionProtectionOnlyUpdate(ctx, req, plan.DeletionProtection, &resp.Diagnostics); only {
		resp.State = next
		syncDeletionMarker(ctx, resp.State, resp.Private, &resp.Diagnostics)
		return
	}
	if resp.Diagnostics.HasError() {
		return
	}
	if deletionProtected(state.DeletionProtection) && !deletionProtected(plan.DeletionProtection) {
		addMixedOptOutError(&resp.Diagnostics, botLabel(state))
		return
	}

	// The suggestions opt-out goes first, before any other write. Its endpoint
	// is the only one with an owner-specific diagnostic, so on a bot this key
	// does not own (D6 #4379) the practitioner sees "Not the bot's owner" for
	// the setting they changed, not a generic 403 from the metadata PATCH,
	// which is sent on every update.
	//
	// The framework seeds resp.State with the PRIOR state (fwserver
	// server_updateresource.go: "Require explicit provider updates for
	// tracking successful updates"), so every early return below records only
	// what has been explicitly set. If the opt-out fails, nothing has been
	// written and the prior state is right as it is. If it succeeds, checkpoint
	// it at once: prior state plus the applied flag, and nothing from the plan
	// that has not been written yet. A later failure then keeps the flag
	// instead of reverting it to a value the server no longer holds.
	optOut, ok := r.applySuggestionsOptOutOnUpdate(ctx, state.Slug.ValueString(), plan.SuggestionsOptOut, state.SuggestionsOptOut, &resp.Diagnostics)
	if !ok {
		return
	}
	checkpoint := state
	checkpoint.SuggestionsOptOut = optOut
	// Turning deletion_protection on alongside other changes only adds
	// protection, so that is recorded at once and survives a later failure.
	// (Turning it off never reaches this point; see above.) Any value other
	// than the checkpoint is recorded only when the whole update succeeds with
	// no error at all (the final State.Set below). The private record is
	// written last, from whatever state this returns.
	defer func() { syncDeletionMarker(ctx, resp.State, resp.Private, &resp.Diagnostics) }()
	normalizeDeletionProtection(&plan)
	normalizeDeletionProtection(&checkpoint)
	if deletionProtected(plan.DeletionProtection) {
		checkpoint.DeletionProtection = plan.DeletionProtection
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &checkpoint)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Who can message the bot is owner-gated like the opt-out, so it is also
	// written before the metadata PATCH, and checkpointed once applied.
	inbound, ok := r.applyInboundBotMessagingOnUpdate(ctx, state.Slug.ValueString(), plan.InboundBotMessaging, state.InboundBotMessaging, &resp.Diagnostics)
	if !ok {
		return
	}
	if !inbound.Equal(checkpoint.InboundBotMessaging) {
		checkpoint.InboundBotMessaging = inbound
		resp.Diagnostics.Append(resp.State.Set(ctx, &checkpoint)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	// Removing the `pack` block uninstalls the pack and keeps the bot.
	if plan.Pack == nil && state.Pack != nil {
		if !r.uninstallPack(ctx, state.Pack.BotPackInstallID.ValueString(), &resp.Diagnostics) {
			return
		}
	}

	// A `resources` block declared for the first time (typically after an
	// import) is compared with the bot's live resources, so restating the
	// current size sends nothing and does not restart the bot.
	baseline := state
	if plan.Resources != nil && state.Resources == nil {
		cur, ok := r.liveResources(ctx, state.Slug.ValueString(), &resp.Diagnostics)
		if !ok {
			return
		}
		baseline.Resources = cur
	}
	body, err := buildBotUpdateBody(plan, baseline)
	if err != nil {
		resp.Diagnostics.AddError("Error encoding bot update", err.Error())
		return
	}

	patched, ok := r.patchBot(ctx, state.Slug.ValueString(), body, &resp.Diagnostics)
	if !ok {
		return
	}
	// Checkpoint the runtime settings the PATCH applied before the config
	// PATCH can fail (see checkpointRuntimeSettings).
	checkpoint = checkpointRuntimeSettings(checkpoint, plan, patched)
	resp.Diagnostics.Append(resp.State.Set(ctx, &checkpoint)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// The bot's config lives behind a dedicated PATCH /config endpoint (BotUpdate
	// carries no config), so apply it separately when a config block is declared.
	// The config PATCH returns the full, freshly-merged bot, so prefer its
	// response for the final state mapping.
	final := patched
	if plan.Config != nil || plan.NativeConfig != nil {
		// An import-observed policy is not Terraform's to clear: leaving it
		// undeclared omits it from the write (see hostPolicyObservedKey).
		observed := hostPolicyObserved(ctx, req.Private, &resp.Diagnostics)
		prior := ownedPrior(state.NativeConfig, observed)
		cfgResp, ok := r.updateBotConfigFrom(ctx, state.Slug.ValueString(), plan, prior, &resp.Diagnostics)
		if !ok {
			return
		}
		final = cfgResp
		if observed && declaredHostPolicy(plan) != nil {
			// Terraform has now written the policy: it owns it from here,
			// even if a later step of this update fails.
			setHostPolicyObserved(ctx, resp.Private, false, &resp.Diagnostics)
		}
	}

	declaredAvatar := plan.AvatarURL
	mapBotResource(final, &plan)
	mapBotResources(final, plan.Resources)
	mapBotDesiredConfig(final, plan.Config, plan.NativeConfig, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		// The response could not be mapped: keep the checkpoint, which
		// still holds the saved protection.
		return
	}
	if plan.Pack != nil {
		// Carry the install ids over from state, then refresh the live parts.
		if state.Pack != nil {
			plan.Pack.BotPackInstallID = state.Pack.BotPackInstallID
		}
		if !r.refreshPack(ctx, &plan, &resp.Diagnostics) {
			return
		}
	}
	keepPackAvatar(&plan, declaredAvatar)
	plan.SuggestionsOptOut = optOut
	// The checkpointed value is the PUT's confirmed one or, with no PUT, the
	// saved one; a final response without the field does not override it.
	plan.InboundBotMessaging = keepConfirmedInbound(final, inbound)
	if resp.Diagnostics.HasError() {
		return
	}
	// Every write and every mapping succeeded: only now may an opt-out of
	// deletion protection reach state, and then the private record. The
	// planned policy is now either written (owned) or undeclared and gone
	// from state, so nothing observed remains.
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	setHostPolicyObserved(ctx, resp.Private, false, &resp.Diagnostics)
}

// updateBotConfig applies the declared config via PATCH /config. The body wraps
// the sparse config patch — OpenClaw or native, whichever block is declared —
// in a BotConfigUpdate ({"config": {...}}). Returns the merged bot on success;
// on failure it records a diagnostic and returns ok=false so the caller aborts
// without setting state.
func (r *BotResource) updateBotConfig(ctx context.Context, slug string, plan BotResourceModel, diags *diag.Diagnostics) (*client.Bot, bool) {
	return r.updateBotConfigFrom(ctx, slug, plan, nil, diags)
}

// updateBotConfigFrom is updateBotConfig for an update of an existing bot:
// `prior` is the state's native_config, which decides whether an undeclared
// host_policy is cleared (see hostPolicyPatchValue).
func (r *BotResource) updateBotConfigFrom(ctx context.Context, slug string, plan BotResourceModel, prior *botNativeConfigModel, diags *diag.Diagnostics) (*client.Bot, bool) {
	body, err := json.Marshal(map[string]json.RawMessage{"config": buildDeclaredConfigUpdatePatchFrom(plan, prior)})
	if err != nil {
		diags.AddError("Error encoding bot config", err.Error())
		return nil, false
	}
	cfgResp, err := r.data.client.UpdateBotConfigV1OrgsOrgIdBotsBotSlugConfigPatchWithBodyWithResponse(
		ctx, r.data.orgID, slug, "application/json", bytes.NewReader(body))
	if err != nil {
		diags.AddError("Error updating bot config", err.Error())
		return nil, false
	}
	if cfgResp.JSON200 == nil {
		if isBotOwnerForbidden(cfgResp.StatusCode(), cfgResp.Body) {
			addBotOwnerWriteForbiddenError(diags, "update the config of", slug, cfgResp.Body)
			return nil, false
		}
		diags.AddError("Unexpected response updating bot config",
			fmt.Sprintf("Config update returned HTTP %d: %s", cfgResp.StatusCode(), describeAPIError(cfgResp.Body)))
		return nil, false
	}
	return decodeBotResponse(cfgResp.Body, "Config update", diags)
}

func (r *BotResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state BotResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// Backstop for the plan-time guard; Delete always receives the saved
	// state, even when Core hid a tainted state while planning.
	if !allowBotDeletion(state, &resp.Diagnostics) {
		return
	}
	apiResp, err := r.data.client.DeleteBotV1OrgsOrgIdBotsBotSlugDeleteWithResponse(ctx, r.data.orgID, state.Slug.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Error deleting bot", err.Error())
		return
	}
	if isBotOwnerForbidden(apiResp.StatusCode(), apiResp.Body) {
		addBotOwnerWriteForbiddenError(&resp.Diagnostics, "delete", state.Slug.ValueString(), apiResp.Body)
		return
	}
	if !botDeleteStatusAccepted(apiResp.StatusCode()) {
		resp.Diagnostics.AddError("Unexpected response deleting bot",
			fmt.Sprintf("Delete returned HTTP %d: %s", apiResp.StatusCode(), describeAPIError(apiResp.Body)))
	}
}

// ImportState imports an existing bot by its slug (the API's URL identifier).
// `<slug>:<install_id|pack_slug>` names which pack install the `pack` block
// manages; it is required when the bot has several (see selectImportInstall).
func (r *BotResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	slug, selector, err := splitBotImportID(req.ID)
	if err != nil {
		resp.Diagnostics.AddError("Invalid import id", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("slug"), slug)...)
	if selector != "" {
		raw, err := json.Marshal(selector)
		if err != nil {
			resp.Diagnostics.AddError("Error encoding import selector", err.Error())
			return
		}
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, packImportSelectorKey, raw)...)
	}
}

// buildBotCreateRequest uses the generated BotCreate envelope and config union.
// The existing sparse Terraform config projection supplies only declared fields;
// an empty config lets the API merge native defaults without clearing anything.
// Preserve metadata nulls, but omit unconfigured credentials/resources so create
// does not claim ownership of fields the provider has not declared.
func buildBotCreateRequest(plan BotResourceModel) (*client.BotCreate, diag.Diagnostics) {
	var diags diag.Diagnostics
	validateConcreteBotCreationRuntime(plan, &diags)
	if diags.HasError() {
		return nil, diags
	}
	hosting, harness := client.BotHostingType("hosted"), client.BotHarness(harnessNative)
	if !plan.HostingType.IsNull() {
		hosting = client.BotHostingType(plan.HostingType.ValueString())
	}
	if !plan.Harness.IsNull() {
		harness = client.BotHarness(plan.Harness.ValueString())
	}
	request := &client.BotCreate{
		Name:        plan.Name.ValueString(),
		HostingType: &hosting,
		Harness:     &harness,
		Resources:   resourcesCreateBody(plan.Resources),
	}
	if !plan.Description.IsNull() && !plan.Description.IsUnknown() {
		value := plan.Description.ValueString()
		request.Description = &value
	}
	if !plan.AvatarURL.IsNull() && !plan.AvatarURL.IsUnknown() {
		value := plan.AvatarURL.ValueString()
		request.AvatarUrl = &value
	}
	config, err := buildTypedCreateConfig(plan, harness)
	if err != nil {
		diags.AddError("Error encoding bot config", err.Error())
		return nil, diags
	}
	request.Config = &config
	return request, diags
}

// Harness values this resource reasons about. The generated client exposes
// these as typed constants (client.BotHarnessOpenclaw etc.); these plain
// strings are what the Terraform-side attribute holds.
const (
	harnessOpenClaw = "openclaw"
	harnessNative   = "botyard_native"
)

// buildDeclaredConfigUpdatePatchFrom selects the existing sparse PATCH
// serializer. `prior` is the state's native_config (nil when there is none),
// which decides whether an undeclared host_policy is cleared. Creation does not
// call this helper; it projects generated variant fields.
func buildDeclaredConfigUpdatePatchFrom(plan BotResourceModel, prior *botNativeConfigModel) json.RawMessage {
	if plan.NativeConfig != nil {
		return buildNativeConfigPatchFrom(plan.NativeConfig, prior)
	}
	return buildBotConfigPatch(plan.Config)
}

// buildBotUpdateBody builds the PATCH /bots/{slug} body as a sparse
// map[string]json.RawMessage. The bot's config is updated via a separate
// endpoint, and `tier` is not modelled. The metadata fields are sent every
// update (a value sets it; JSON null clears it); the runtime settings only
// when the plan moves them, since they restart the bot.
func buildBotUpdateBody(plan, state BotResourceModel) ([]byte, error) {
	priorAvatar := state.AvatarURL
	body := map[string]json.RawMessage{
		"description": rawString(plan.Description),
		"avatar_url":  rawString(plan.AvatarURL),
	}
	// With a pack, an avatar_url that was never set means "the pack's
	// avatar": leave it alone. Removing one that was set still clears it,
	// as on any bot, so a custom avatar is never left behind unseen.
	if plan.Pack != nil && plan.AvatarURL.IsNull() && priorAvatar.IsNull() {
		delete(body, "avatar_url")
	}
	putRuntimeSettingsUpdate(body, plan, state)
	return json.Marshal(body)
}

// botReadResult classifies how Read should react to a GET /bots/{slug} response.
type botReadResult int

const (
	// botReadOK — the bot exists and is live; map it into state.
	botReadOK botReadResult = iota
	// botReadGone — the bot is absent (404) or soft-deleted
	// (desired_state=deleted); remove it from state.
	botReadGone
	// botReadUnexpected — a non-404 response with no parseable body; surface an
	// error.
	botReadUnexpected
)

// botReadDisposition is the pure, unit-testable Read decision. Delete is a
// soft-delete that leaves a readable tombstone until the reconciler purges the
// row, so a 200 with desired_state=deleted is treated the same as a 404.
func botReadDisposition(status int, b *client.Bot) botReadResult {
	if status == 404 {
		return botReadGone
	}
	if b == nil {
		return botReadUnexpected
	}
	if b.DesiredState == client.DesiredStateDeleted {
		return botReadGone
	}
	return botReadOK
}

// botDeleteStatusAccepted reports whether a DELETE /bots/{slug} status means the
// bot is gone or on its way out (soft-deleted, accepted, no-content, or already
// absent). Any other status is an error.
func botDeleteStatusAccepted(code int) bool {
	switch code {
	case 200, 202, 204, 404:
		return true
	default:
		return false
	}
}

// mapBotResource writes a decoded bot response into the resource model. It never
// touches `tier` or `cluster_id` (deliberately not modeled) and reads back
// `description`/`avatar_url` so server-applied defaults land in state.
func mapBotResource(b *client.Bot, m *BotResourceModel) {
	m.Name = types.StringValue(b.Name)
	m.Description = strPtrToStr(b.Description)
	m.AvatarURL = strPtrToStr(b.AvatarUrl)

	m.ID = types.StringValue(b.Id)
	m.Slug = types.StringValue(b.Slug)
	m.OrgID = types.StringValue(b.OrgId)

	m.RuntimeClass = types.StringValue(string(b.RuntimeClass))
	m.RuntimePrivilegeMode = types.StringValue(string(b.RuntimePrivilegeMode))
	m.AutoSuspendEnabled = types.BoolValue(b.AutoSuspendEnabled)

	m.HostingType = types.StringValue(string(b.HostingType))
	m.Harness = types.StringValue(string(b.Harness))

	m.Access = types.StringValue(string(b.Access))
	m.InboundBotMessaging = inboundBotMessagingFromBot(b)
	m.DesiredState = types.StringValue(string(b.DesiredState))
	m.HealthStatus = types.StringValue(string(b.HealthStatus))
	m.OnboardingState = types.StringValue(string(b.OnboardingState))
	m.ConfigGeneration = types.Int64Value(int64(b.ConfigGeneration))
	m.CreatedAt = types.StringValue(b.CreatedAt.Format(time.RFC3339))
	m.UpdatedAt = types.StringValue(b.UpdatedAt.Format(time.RFC3339))
}
