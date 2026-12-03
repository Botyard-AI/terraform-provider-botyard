package provider

import (
	"encoding/json"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

// Phase B models the bot's OpenClaw config (`PATCH /config`, and embedded in the
// create POST) as an optional nested `config` block on botyard_bot.
//
// Scope: the patchable OpenClawConfigPatch surface, modeled incrementally — the
// high-value scalars plus the identity/heartbeat/compaction/session objects.
//
// There is deliberately NO `model` block. The API dropped `model` from
// OpenClawConfigPatch and made `ModelConfig.primary` a read-only projection of
// the authoritative model `chain`, which is written through the bot's LLM
// credential links (manage those with botyard_bot_credential_assignment). The
// old `config.model.primary` block was inert against that API and was removed
// in v0.7.0; stored state that still carries it is dropped on
// upgrade (see TestBotState_LegacyModelBlockIsDroppedOnUpgrade).
//
// Deliberately DEFERRED (documented so the omission is intentional, not
// an oversight):
//   - `addons`: a list of typed addon objects carrying a free-form config map;
//     needs careful list/dynamic modeling and its own round-trip validation.
//   - `bot_type`: retired by Botyard (PlatDev #3898). The bot's `harness` decides
//     its config shape; this block models the OpenClaw shape and
//     `native_config` the native one, and a block declared against the wrong
//     harness is refused loudly on read (see mapBotDesiredConfig).
//
// Attribute semantics: the `config` container is Optional (NOT Computed) so
// Terraform only manages config when the block is declared — a bot with
// dashboard-set config the practitioner never declared is left untouched. The
// nested objects are Optional (not Computed) too: their PRESENCE is driven by
// config, and Read only refreshes an object's leaves when the block is declared.
// Individual leaves are Optional+Computed with UseStateForUnknown so the
// server-merged OpenClaw defaults land in state and a re-apply is a clean no-op
// (mirroring Phase A's stableComputedString and the mcp_server pattern). This
// keeps nested objects free of framework "unknown value" hazards (a *struct
// cannot hold unknown) while still absorbing server defaults per-leaf.

// botConfigModel maps the `config` block. Nested objects are pointers so an
// undeclared block is a nil pointer (never an unknown object value).
type botConfigModel struct {
	SystemPromptMode types.String        `tfsdk:"system_prompt_mode"`
	ThinkingDefault  types.String        `tfsdk:"thinking_default"`
	ReasoningDefault types.String        `tfsdk:"reasoning_default"`
	Identity         *botIdentityModel   `tfsdk:"identity"`
	Heartbeat        *botHeartbeatModel  `tfsdk:"heartbeat"`
	Compaction       *botCompactionModel `tfsdk:"compaction"`
	Session          *botSessionModel    `tfsdk:"session"`
	ToolSearch       *botToolSearchModel `tfsdk:"tool_search"`
}

// botIdentityModel mirrors the patchable IdentityConfig fields.
type botIdentityModel struct {
	Emoji types.String `tfsdk:"emoji"`
	Theme types.String `tfsdk:"theme"`
}

// botHeartbeatModel mirrors HeartbeatConfigPatch.
type botHeartbeatModel struct {
	Every            types.String         `tfsdk:"every"`
	AckMaxChars      types.Int64          `tfsdk:"ack_max_chars"`
	IncludeReasoning types.Bool           `tfsdk:"include_reasoning"`
	IsolatedSession  types.Bool           `tfsdk:"isolated_session"`
	LightContext     types.Bool           `tfsdk:"light_context"`
	Model            types.String         `tfsdk:"model"`
	Prompt           types.String         `tfsdk:"prompt"`
	ActiveHours      *botActiveHoursModel `tfsdk:"active_hours"`
}

// botActiveHoursModel mirrors ActiveHoursConfigPatch. All three fields are
// Required when the block is declared (the response models them as required).
type botActiveHoursModel struct {
	FromTime types.String `tfsdk:"from_time"`
	ToTime   types.String `tfsdk:"to_time"`
	Timezone types.String `tfsdk:"timezone"`
}

// botCompactionModel mirrors CompactionConfigPatch.
type botCompactionModel struct {
	MaxActiveTranscriptBytes types.Int64 `tfsdk:"max_active_transcript_bytes"`
	MidTurnPrecheck          types.Bool  `tfsdk:"mid_turn_precheck"`
	ReserveTokens            types.Int64 `tfsdk:"reserve_tokens"`
	ReserveTokensFloor       types.Int64 `tfsdk:"reserve_tokens_floor"`
	TimeoutSeconds           types.Int64 `tfsdk:"timeout_seconds"`
	TruncateAfterCompaction  types.Bool  `tfsdk:"truncate_after_compaction"`
}

// botSessionModel mirrors SessionConfigPatch.
type botSessionModel struct {
	WriteLockMaxHoldMs types.Int64 `tfsdk:"write_lock_max_hold_ms"`
}

// botConfigDeprecationMessage is shown when a configuration sets the OpenClaw
// `config` block. The block keeps working until it is removed in 2.0.
const botConfigDeprecationMessage = "The OpenClaw `config` block is deprecated and will be removed in provider 2.0. " +
	"It still manages existing and imported OpenClaw bots as before. New bots run on the Botyard native " +
	"runtime and are configured with `native_config`."

// botConfigSchemaAttribute builds the `config` nested attribute. Leaves are
// Optional+Computed with UseStateForUnknown; nested objects are Optional-only.
func botConfigSchemaAttribute() schema.SingleNestedAttribute {
	optCompStr := func(desc string) schema.StringAttribute {
		return schema.StringAttribute{
			Optional:            true,
			Computed:            true,
			MarkdownDescription: desc,
			PlanModifiers:       []planmodifier.String{nestedUseStateForUnknownString()},
		}
	}
	optCompInt := func(desc string) schema.Int64Attribute {
		return schema.Int64Attribute{
			Optional:            true,
			Computed:            true,
			MarkdownDescription: desc,
			PlanModifiers:       []planmodifier.Int64{nestedUseStateForUnknownInt64()},
		}
	}
	optCompBool := func(desc string) schema.BoolAttribute {
		return schema.BoolAttribute{
			Optional:            true,
			Computed:            true,
			MarkdownDescription: desc,
			PlanModifiers:       []planmodifier.Bool{nestedUseStateForUnknownBool()},
		}
	}
	reqStr := func(desc string) schema.StringAttribute {
		return schema.StringAttribute{Required: true, MarkdownDescription: desc}
	}

	return schema.SingleNestedAttribute{
		Optional:           true,
		DeprecationMessage: botConfigDeprecationMessage,
		MarkdownDescription: "**Deprecated:** removed in provider 2.0. New bots use `native_config`; this block " +
			"still manages existing and imported OpenClaw bots. " +
			"OpenClaw configuration overrides for the bot, applied via `PATCH /config` on update. " +
			"Only the fields you " +
			"set are applied over OpenClaw's defaults; omitted fields keep their server default. This block " +
			"models the patchable config surface incrementally — `addons` and `bot_type` are not yet modeled. " +
			"The model a bot runs on is not set here: it is derived from the bot's LLM credential links, " +
			"managed with `botyard_bot_credential_assignment` (`scope = \"llm\"`, ordered by `ordinal`, " +
			"with an optional `default_model`).",
		Attributes: map[string]schema.Attribute{
			"system_prompt_mode": optCompStr("System prompt source: `botyard` (lean, default) or `openclaw`."),
			"thinking_default":   optCompStr("Default thinking budget: one of `off`, `minimal`, `low`, `medium`, `high`, `xhigh`, `adaptive`."),
			"reasoning_default":  optCompStr("Default reasoning mode: `off`, `on`, or `stream`."),
			"identity": schema.SingleNestedAttribute{
				Optional:            true,
				MarkdownDescription: "Bot identity overrides.",
				Attributes: map[string]schema.Attribute{
					"emoji": optCompStr("Bot identity emoji."),
					"theme": optCompStr("Bot identity theme."),
				},
			},
			"heartbeat": schema.SingleNestedAttribute{
				Optional:            true,
				MarkdownDescription: "Heartbeat scheduling and behavior.",
				Attributes: map[string]schema.Attribute{
					"every":             optCompStr("Heartbeat interval: one of `0m` (disabled), `5m`, `15m`, `30m`, `1h`, `2h`, `6h`, `12h`, `24h`, `168h`."),
					"ack_max_chars":     optCompInt("Max characters after `HEARTBEAT_OK` before delivery."),
					"include_reasoning": optCompBool("Include reasoning traces in heartbeat responses."),
					"isolated_session":  optCompBool("Run each heartbeat in a fresh session with no history."),
					"light_context":     optCompBool("Use minimal context (only HEARTBEAT.md) to reduce token cost."),
					"model":             optCompStr("LLM model override for heartbeat runs."),
					"prompt":            optCompStr("Custom prompt replacing the default HEARTBEAT.md reader."),
					"active_hours": schema.SingleNestedAttribute{
						Optional:            true,
						MarkdownDescription: "Time window when heartbeats are active.",
						Attributes: map[string]schema.Attribute{
							"from_time": reqStr("Start time in `HH:MM` format (e.g. `09:00`)."),
							"to_time":   reqStr("End time in `HH:MM` format (e.g. `17:00`)."),
							"timezone":  reqStr("IANA timezone (e.g. `America/New_York`)."),
						},
					},
				},
			},
			"compaction": schema.SingleNestedAttribute{
				Optional:            true,
				MarkdownDescription: "Context-compaction safeguards.",
				Attributes: map[string]schema.Attribute{
					"max_active_transcript_bytes": optCompInt("Byte size that triggers proactive local compaction."),
					"mid_turn_precheck":           optCompBool("Run a tool-loop context precheck before the next model call."),
					"reserve_tokens":              optCompInt("Reply/tool headroom tokens reserved after compaction."),
					"reserve_tokens_floor":        optCompInt("Floor enforced for `reserve_tokens` (0 disables)."),
					"timeout_seconds":             optCompInt("Maximum seconds allowed for one compaction operation."),
					"truncate_after_compaction":   optCompBool("Rotate the active transcript to a compacted successor."),
				},
			},
			"session": schema.SingleNestedAttribute{
				Optional:            true,
				MarkdownDescription: "Session-reliability settings.",
				Attributes: map[string]schema.Attribute{
					"write_lock_max_hold_ms": optCompInt("Watchdog force-release threshold for the session write-lock (ms)."),
				},
			},
			"tool_search": toolSearchSchemaAttribute(),
		},
	}
}

// buildBotConfigPatch renders the sparse OpenClaw PATCH /config object. New
// creation directly projects generated variants in bot_create_config.go. Only
// leaves that are known and non-null are emitted, so omitted fields are left
// untouched by the server's `patch_model` (unset != explicit null). A nil block
// yields an empty object `{}` — the Phase A behavior that merges nothing over
// OpenClaw defaults. Unmodeled keys (addons, bot_type) are never emitted.
func buildBotConfigPatch(cfg *botConfigModel) json.RawMessage {
	if cfg == nil {
		return json.RawMessage("{}")
	}
	m := map[string]json.RawMessage{}
	putStr(m, "system_prompt_mode", cfg.SystemPromptMode)
	putStr(m, "thinking_default", cfg.ThinkingDefault)
	putStr(m, "reasoning_default", cfg.ReasoningDefault)
	if v, ok := buildIdentityPatch(cfg.Identity); ok {
		m["identity"] = v
	}
	if v, ok := buildHeartbeatPatch(cfg.Heartbeat); ok {
		m["heartbeat"] = v
	}
	if v, ok := buildCompactionPatch(cfg.Compaction); ok {
		m["compaction"] = v
	}
	if v, ok := buildSessionPatch(cfg.Session); ok {
		m["session"] = v
	}
	if v, ok := buildToolSearchPatch(cfg.ToolSearch); ok {
		m["tool_search"] = v
	}
	return marshalObj(m)
}

func buildIdentityPatch(id *botIdentityModel) (json.RawMessage, bool) {
	if id == nil {
		return nil, false
	}
	inner := map[string]json.RawMessage{}
	putStr(inner, "emoji", id.Emoji)
	putStr(inner, "theme", id.Theme)
	if len(inner) == 0 {
		return nil, false
	}
	return marshalObj(inner), true
}

func buildHeartbeatPatch(h *botHeartbeatModel) (json.RawMessage, bool) {
	if h == nil {
		return nil, false
	}
	inner := map[string]json.RawMessage{}
	putStr(inner, "every", h.Every)
	putInt64(inner, "ack_max_chars", h.AckMaxChars)
	putBool(inner, "include_reasoning", h.IncludeReasoning)
	putBool(inner, "isolated_session", h.IsolatedSession)
	putBool(inner, "light_context", h.LightContext)
	putStr(inner, "model", h.Model)
	putStr(inner, "prompt", h.Prompt)
	if v, ok := buildActiveHoursPatch(h.ActiveHours); ok {
		inner["active_hours"] = v
	}
	if len(inner) == 0 {
		return nil, false
	}
	return marshalObj(inner), true
}

func buildActiveHoursPatch(a *botActiveHoursModel) (json.RawMessage, bool) {
	if a == nil {
		return nil, false
	}
	inner := map[string]json.RawMessage{}
	putStr(inner, "from_time", a.FromTime)
	putStr(inner, "to_time", a.ToTime)
	putStr(inner, "timezone", a.Timezone)
	if len(inner) == 0 {
		return nil, false
	}
	return marshalObj(inner), true
}

func buildCompactionPatch(c *botCompactionModel) (json.RawMessage, bool) {
	if c == nil {
		return nil, false
	}
	inner := map[string]json.RawMessage{}
	putInt64(inner, "max_active_transcript_bytes", c.MaxActiveTranscriptBytes)
	putBool(inner, "mid_turn_precheck", c.MidTurnPrecheck)
	putInt64(inner, "reserve_tokens", c.ReserveTokens)
	putInt64(inner, "reserve_tokens_floor", c.ReserveTokensFloor)
	putInt64(inner, "timeout_seconds", c.TimeoutSeconds)
	putBool(inner, "truncate_after_compaction", c.TruncateAfterCompaction)
	if len(inner) == 0 {
		return nil, false
	}
	return marshalObj(inner), true
}

func buildSessionPatch(s *botSessionModel) (json.RawMessage, bool) {
	if s == nil {
		return nil, false
	}
	inner := map[string]json.RawMessage{}
	putInt64(inner, "write_lock_max_hold_ms", s.WriteLockMaxHoldMs)
	if len(inner) == 0 {
		return nil, false
	}
	return marshalObj(inner), true
}

// The `bot_type` values the provider still SENDS on a native config patch (see
// buildNativeConfigPatch), so an API that predates profile-driven configs
// still selects the native shape. It is never read back: Botyard removed it
// from every response (PlatDev #3898), and the bot's harness decides the shape.
const (
	botTypeNative = "native"
)

// mapBotDesiredConfig refreshes the modeled config from a bot response's
// `desired_config`, routing on the bot's `harness` to whichever block the
// practitioner declared.
//
// It routes on `harness`, not on a `bot_type` key inside the config: Botyard
// removed that key from every response (PlatDev #3898), and the harness has
// always been on the response, so this works against an API from before and
// after that change. A self-hosted Claude Code bot has no platform config at
// all, and newer APIs send no `desired_config` for it.
//
// The no-block case is handled FIRST and is a no-op, on purpose: this resource
// can legitimately manage a bot's name, description and avatar — of any
// harness — without touching its config.
//
// A block declared against the WRONG harness is a loud failure rather than a
// silent no-op that would plan a diff forever. In practice ValidateConfig
// catches that at plan time; this is the backstop for the case it cannot see —
// a bot whose harness changed underneath Terraform, or an import of the wrong
// shape. Same reasoning as botyard_skill refusing a non-`custom` provider in
// Read.
func mapBotDesiredConfig(
	b *client.Bot,
	cfg *botConfigModel,
	native *botNativeConfigModel,
	diags *diag.Diagnostics,
) {
	if cfg == nil && native == nil {
		return
	}

	switch b.Harness {
	case client.BotHarnessOpenclaw:
		if cfg == nil {
			diags.AddError("Bot config type does not match the declared block",
				"This is an OpenClaw bot, but a `native_config` block is declared. "+
					"Use the `config` block for an OpenClaw bot, or remove the block to manage this bot's "+
					"identity without its config.")
			return
		}
		oc, err := b.OpenClawDesiredConfig()
		if err != nil {
			diags.AddError("Unreadable bot config",
				"The API returned an OpenClaw desired_config that could not be decoded: "+err.Error())
			return
		}
		mapBotConfig(&oc, cfg)
	case client.BotHarnessBotyardNative:
		if native == nil {
			diags.AddError("Bot config type does not match the declared block",
				"This is a Botyard-native bot, but a `config` block is declared, which models "+
					"the OpenClaw shape only. Use the `native_config` block for a native bot, or remove the "+
					"block to manage this bot's identity without its config.")
			return
		}
		nc, err := b.NativeDesiredConfig()
		if err != nil {
			diags.AddError("Unreadable bot config",
				"The API returned a native desired_config that could not be decoded: "+err.Error())
			return
		}
		mapNativeBotConfig(&nc, native)
	case client.BotHarnessClaudeCode:
		diags.AddError("This bot has no config",
			"A self-hosted Claude Code bot runs on its owner's machine and has no platform config. "+
				"Remove the `config` / `native_config` block to manage this bot's identity.")
	default:
		diags.AddError("Unsupported bot harness",
			fmt.Sprintf("This bot's harness is %q, which this provider version does not model. "+
				"Remove the `config` / `native_config` block to manage this bot's identity without its "+
				"config, or upgrade the provider.", b.Harness))
	}
}

// mapBotConfig refreshes the modeled config leaves from the server's merged
// desired_config. The top-level scalars are Optional+Computed, so they are always
// refreshed. Nested objects are refreshed only when the practitioner declared the
// block (the pointer is non-nil), so an undeclared block is never populated from
// server defaults (which would manifest as a phantom diff). A nil cfg (config not
// managed) is a no-op.
func mapBotConfig(dc *client.OpenClawBotConfig, cfg *botConfigModel) {
	if cfg == nil {
		return
	}
	cfg.SystemPromptMode = enumPtrToStr(dc.SystemPromptMode)
	cfg.ThinkingDefault = enumPtrToStr(dc.ThinkingDefault)
	cfg.ReasoningDefault = enumPtrToStr(dc.ReasoningDefault)

	if cfg.Identity != nil {
		cfg.Identity.Emoji = strPtrToStr(dc.Identity.Emoji)
		cfg.Identity.Theme = strPtrToStr(dc.Identity.Theme)
	}
	if cfg.Heartbeat != nil && dc.Heartbeat != nil {
		h, s := cfg.Heartbeat, dc.Heartbeat
		h.Every = enumPtrToStr(s.Every)
		h.AckMaxChars = intPtrToInt64(s.AckMaxChars)
		h.IncludeReasoning = boolPtrToBool(s.IncludeReasoning)
		h.IsolatedSession = boolPtrToBool(s.IsolatedSession)
		h.LightContext = boolPtrToBool(s.LightContext)
		h.Model = strPtrToStr(s.Model)
		h.Prompt = strPtrToStr(s.Prompt)
		if h.ActiveHours != nil && s.ActiveHours != nil {
			h.ActiveHours.FromTime = types.StringValue(s.ActiveHours.FromTime)
			h.ActiveHours.ToTime = types.StringValue(s.ActiveHours.ToTime)
			h.ActiveHours.Timezone = types.StringValue(s.ActiveHours.Timezone)
		}
	}
	if cfg.Compaction != nil && dc.Compaction != nil {
		c, s := cfg.Compaction, dc.Compaction
		c.MaxActiveTranscriptBytes = intPtrToInt64(s.MaxActiveTranscriptBytes)
		c.MidTurnPrecheck = boolPtrToBool(s.MidTurnPrecheck)
		c.ReserveTokens = intPtrToInt64(s.ReserveTokens)
		c.ReserveTokensFloor = intPtrToInt64(s.ReserveTokensFloor)
		c.TimeoutSeconds = intPtrToInt64(s.TimeoutSeconds)
		c.TruncateAfterCompaction = boolPtrToBool(s.TruncateAfterCompaction)
	}
	if cfg.Session != nil && dc.Session != nil {
		cfg.Session.WriteLockMaxHoldMs = intPtrToInt64(dc.Session.WriteLockMaxHoldMs)
	}
	mapToolSearch(dc.ToolSearch, cfg.ToolSearch)
}

// --- small JSON + conversion helpers (config-specific) ---

// putStr / putInt64 / putBool add a key to a sparse patch map only when the
// attribute is known and non-null, so unset leaves are omitted (not sent as
// null) and left untouched by the server merge.
func putStr(m map[string]json.RawMessage, key string, v types.String) {
	if v.IsNull() || v.IsUnknown() {
		return
	}
	if b, err := json.Marshal(v.ValueString()); err == nil {
		m[key] = b
	}
}

func putInt64(m map[string]json.RawMessage, key string, v types.Int64) {
	if v.IsNull() || v.IsUnknown() {
		return
	}
	if b, err := json.Marshal(v.ValueInt64()); err == nil {
		m[key] = b
	}
}

func putBool(m map[string]json.RawMessage, key string, v types.Bool) {
	if v.IsNull() || v.IsUnknown() {
		return
	}
	if b, err := json.Marshal(v.ValueBool()); err == nil {
		m[key] = b
	}
}

// marshalObj marshals a sparse map of pre-validated RawMessages; the inputs are
// always valid JSON, so an error is not expected — fall back to `{}` defensively.
func marshalObj(m map[string]json.RawMessage) json.RawMessage {
	b, err := json.Marshal(m)
	if err != nil {
		return json.RawMessage("{}")
	}
	return b
}

// enumPtrToStr converts a generated string-enum pointer to a Terraform string
// (null when the pointer is nil).
func enumPtrToStr[T ~string](p *T) types.String {
	if p == nil {
		return types.StringNull()
	}
	return types.StringValue(string(*p))
}

// boolPtrToBool converts an optional bool to a Terraform bool (null when nil).
func boolPtrToBool(p *bool) types.Bool {
	if p == nil {
		return types.BoolNull()
	}
	return types.BoolValue(*p)
}
