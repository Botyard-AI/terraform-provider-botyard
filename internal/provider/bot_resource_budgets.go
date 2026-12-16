package provider

import (
	"encoding/json"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/oapi-codegen/nullable"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

// `native_config.resource_budgets` models the API's ResourceBudgetConfig: how a
// native bot's daemon caps memory per conversation and per person. It is a
// union on `mode`:
//
//   - balanced (the default): the fleet rule, which scales with the machine,
//     optionally tuned by four knobs. A null knob means the fleet default.
//   - off: no per-person or per-conversation cap. It has no knobs, and the API
//     refuses a knob sent with it rather than dropping it.
//
// The knob names are public API and part of this provider's contract (see the
// API's resource_budgets_config.py). The setting applies from the bot's next
// message, without a restart.
//
// Leaf semantics follow tool_images: once the block is declared it owns all
// four knobs, and a knob left out is sent as null, which resets it to the fleet
// default. `mode` defaults to "balanced" so it always reads back as declared.
//
// Unlike tool_images, removing the block (while keeping native_config) resets
// the budgets to balanced with fleet defaults. The API treats an omitted
// `resource_budgets` as "no change", so without that reset a bot set to `off`
// would silently stay off after the configuration stopped saying so. That is
// the one setting here where a leftover value removes a safety cap, so the
// prior state is used to clear it, as for host_policy.

const (
	resourceBudgetModeBalanced = string(client.ResourceBudgetModeBalanced)
	resourceBudgetModeOff      = string(client.ResourceBudgetModeOff)

	// Bounds of the API's per-field rules (MIN_/MAX_MEMORY_BUDGET_MIB).
	resourceBudgetMinTargetMib = 1024
	resourceBudgetMaxTargetMib = 1048576
)

var resourceBudgetsPath = path.Root("native_config").AtName("resource_budgets")

// botResourceBudgetsModel mirrors ResourceBudgetConfigPatch.
type botResourceBudgetsModel struct {
	Mode                             types.String `tfsdk:"mode"`
	ConversationMemoryPercent        types.Int64  `tfsdk:"conversation_memory_percent"`
	ConversationMemoryTargetMib      types.Int64  `tfsdk:"conversation_memory_target_mib"`
	ConversationMemoryCeilingPercent types.Int64  `tfsdk:"conversation_memory_ceiling_percent"`
	UserMemoryPercent                types.Int64  `tfsdk:"user_memory_percent"`
}

// knobs lists the four knobs with their attribute names, in documented order.
func (m *botResourceBudgetsModel) knobs() []struct {
	name  string
	value types.Int64
} {
	return []struct {
		name  string
		value types.Int64
	}{
		{"conversation_memory_percent", m.ConversationMemoryPercent},
		{"conversation_memory_target_mib", m.ConversationMemoryTargetMib},
		{"conversation_memory_ceiling_percent", m.ConversationMemoryCeilingPercent},
		{"user_memory_percent", m.UserMemoryPercent},
	}
}

func resourceBudgetsSchemaAttribute() schema.SingleNestedAttribute {
	percent := func(desc string) schema.Int64Attribute {
		return schema.Int64Attribute{
			Optional:            true,
			MarkdownDescription: desc,
			Validators:          []validator.Int64{int64validator.Between(1, 100)},
		}
	}
	return schema.SingleNestedAttribute{
		Optional: true,
		MarkdownDescription: "Memory budgets for the bot's conversations and people: `balanced` (the fleet rule, " +
			"optionally tuned by the knobs below) or `off`. Applies from the bot's next message, without a " +
			"restart. Only the bot's owner can change it; a bot cannot change its own. Once this block is " +
			"declared it owns every knob: a knob you leave out is sent as null, which resets it to the fleet " +
			"default. Removing the block while keeping `native_config` resets the bot to `balanced` with the " +
			"fleet defaults. Removing the whole `native_config` block leaves the last applied budgets in place.",
		Attributes: map[string]schema.Attribute{
			"mode": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Default:  stringdefault.StaticString(resourceBudgetModeBalanced),
				MarkdownDescription: "`balanced` (the default) caps each conversation and each person with the " +
					"fleet rule, which scales with the machine. `off` removes the per-person and per-conversation " +
					"caps, so one conversation can use all of the bot's session memory; the bot's session limit " +
					"and the daemon's reserve still apply. `off` has no knobs: setting any knob with it is an error.",
				Validators: []validator.String{stringvalidator.OneOf(client.ResourceBudgetConfigPatchModeValues...)},
			},
			"conversation_memory_percent": percent("Share of the bot's session memory one conversation gets, " +
				"in whole percent (1-100). No more than `conversation_memory_ceiling_percent`. Unset means the " +
				"fleet default."),
			"conversation_memory_target_mib": schema.Int64Attribute{
				Optional: true,
				MarkdownDescription: "Memory one conversation gets at least, in MiB, even on a small machine: 1024 " +
					"or more, and no more than the bot's pod memory (checked by the API at apply time). The " +
					"ceiling percent still applies. Unset means the fleet default.",
				Validators: []validator.Int64{int64validator.Between(resourceBudgetMinTargetMib, resourceBudgetMaxTargetMib)},
			},
			"conversation_memory_ceiling_percent": percent("Most of the bot's session memory one conversation " +
				"may use, in whole percent (1-100); it caps the target too. No less than " +
				"`conversation_memory_percent`. Unset means the fleet default."),
			"user_memory_percent": percent("Share of the bot's session memory one person's conversations get " +
				"together, in whole percent (1-100). Never less than one conversation's cap. Unset means the " +
				"fleet default."),
		},
	}
}

// validateResourceBudgetsConfig checks, at plan time, the API rules that need
// only what the configuration says. Unknown values are skipped.
//
// Not checked here, so they are an apply-time 422 instead:
//   - the ceiling against the conversation percent when either is unset,
//     because that compares against a fleet default the provider must not
//     hardcode (the platform may retune it);
//   - the target against the bot's pod memory, which the provider does not see.
func validateResourceBudgetsConfig(rb *botResourceBudgetsModel, diags *diag.Diagnostics) {
	if rb == nil {
		return
	}
	if !rb.Mode.IsUnknown() && rb.Mode.ValueString() == resourceBudgetModeOff {
		for _, k := range rb.knobs() {
			if k.value.IsNull() || k.value.IsUnknown() {
				continue
			}
			diags.AddAttributeError(resourceBudgetsPath.AtName(k.name), "Not allowed while mode is off",
				"`mode = \"off\"` has no knobs: the API refuses `"+k.name+"` with it rather than ignore it. "+
					"Remove the knob, or set `mode = \"balanced\"`.")
		}
		return
	}
	conv, ceil := rb.ConversationMemoryPercent, rb.ConversationMemoryCeilingPercent
	if conv.IsNull() || conv.IsUnknown() || ceil.IsNull() || ceil.IsUnknown() {
		return
	}
	if ceil.ValueInt64() < conv.ValueInt64() {
		diags.AddAttributeError(resourceBudgetsPath.AtName("conversation_memory_ceiling_percent"),
			"Ceiling below the conversation percent",
			"`conversation_memory_ceiling_percent` must be at least `conversation_memory_percent`: a lower "+
				"ceiling would overrule the percent you set. Raise the ceiling or lower the percent.")
	}
}

func declaredResourceBudgets(m BotResourceModel) *botResourceBudgetsModel {
	if m.NativeConfig == nil {
		return nil
	}
	return m.NativeConfig.ResourceBudgets
}

// warnResourceBudgetsLeftInPlace explains a plan that drops the whole
// native_config block while Terraform manages the budgets: nothing is written
// then, so the last applied budgets (possibly `off`) stay on the bot.
func warnResourceBudgetsLeftInPlace(plan BotResourceModel, state *BotResourceModel, diags *diag.Diagnostics) {
	if state == nil || declaredResourceBudgets(*state) == nil || plan.NativeConfig != nil {
		return
	}
	diags.AddAttributeWarning(path.Root("native_config"), "resource_budgets is left in place",
		"Removing the `native_config` block stops managing the bot's memory budgets but does not reset them: "+
			"the last applied budgets stay on the bot. To reset them, keep `native_config` and remove "+
			"`resource_budgets` and apply that first.")
}

// resourceBudgetsPatchValue renders the `resource_budgets` value of an update
// patch. A declared block is sent whole: `mode` and all four knobs, an unset
// knob as null (the fleet default). With `off` every knob is null, which also
// clears knobs stored by an earlier balanced value in the same patch, as the
// API requires. A block that was in the prior state and is no longer declared
// is reset: a null mode and null knobs read as balanced with fleet defaults.
// Neither is omitted.
func resourceBudgetsPatchValue(declared, prior *botResourceBudgetsModel) (json.RawMessage, bool) {
	inner := map[string]json.RawMessage{}
	switch {
	case declared != nil:
		putStrOrNull(inner, "mode", declared.Mode)
		off := declared.Mode.ValueString() == resourceBudgetModeOff
		for _, k := range declared.knobs() {
			if off {
				inner[k.name] = json.RawMessage("null")
				continue
			}
			putInt64OrNull(inner, k.name, k.value)
		}
	case prior != nil:
		inner["mode"] = json.RawMessage("null")
		for _, k := range prior.knobs() {
			inner[k.name] = json.RawMessage("null")
		}
	default:
		return nil, false
	}
	return marshalObj(inner), true
}

// createResourceBudgets projects a declared block into the create request,
// with the same values an update would send.
func createResourceBudgets(rb *botResourceBudgetsModel) nullable.Nullable[client.ResourceBudgetConfigPatch] {
	var result nullable.Nullable[client.ResourceBudgetConfigPatch]
	if rb == nil {
		return result
	}
	off := rb.Mode.ValueString() == resourceBudgetModeOff
	knob := func(v types.Int64) nullable.Nullable[int] {
		n := createConfigInt(v)
		if off || v.IsNull() {
			n.SetNull()
		}
		return n
	}
	value := client.ResourceBudgetConfigPatch{
		Mode:                             createConfigString[client.SparseResourceBudgetConfigPatchMode](rb.Mode),
		ConversationMemoryPercent:        knob(rb.ConversationMemoryPercent),
		ConversationMemoryTargetMib:      knob(rb.ConversationMemoryTargetMib),
		ConversationMemoryCeilingPercent: knob(rb.ConversationMemoryCeilingPercent),
		UserMemoryPercent:                knob(rb.UserMemoryPercent),
	}
	result.Set(value)
	return result
}

// mapResourceBudgets reads the API's budgets into a declared block. A response
// without them, or with a null or missing mode, is balanced with fleet
// defaults. Off carries no knobs, so they read back as null.
func mapResourceBudgets(rb *client.NativeBotConfig_ResourceBudgets, m *botResourceBudgetsModel) {
	m.Mode = types.StringValue(resourceBudgetModeBalanced)
	m.ConversationMemoryPercent = types.Int64Null()
	m.ConversationMemoryTargetMib = types.Int64Null()
	m.ConversationMemoryCeilingPercent = types.Int64Null()
	m.UserMemoryPercent = types.Int64Null()
	if rb == nil {
		return
	}
	raw, err := rb.MarshalJSON()
	if err != nil {
		return
	}
	var tag struct {
		Mode *string `json:"mode"`
	}
	if json.Unmarshal(raw, &tag) != nil {
		return
	}
	if tag.Mode != nil && *tag.Mode != resourceBudgetModeBalanced {
		// off, or a mode this provider does not know yet: no knobs.
		m.Mode = types.StringValue(*tag.Mode)
		return
	}
	b, err := rb.AsBalancedResourceBudgets()
	if err != nil {
		return
	}
	m.ConversationMemoryPercent = intPtrToInt64(b.ConversationMemoryPercent)
	m.ConversationMemoryTargetMib = intPtrToInt64(b.ConversationMemoryTargetMib)
	m.ConversationMemoryCeilingPercent = intPtrToInt64(b.ConversationMemoryCeilingPercent)
	m.UserMemoryPercent = intPtrToInt64(b.UserMemoryPercent)
}
