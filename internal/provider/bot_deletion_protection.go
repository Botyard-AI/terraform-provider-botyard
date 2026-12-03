package provider

import (
	"context"
	"fmt"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// deletionProtectionAttr is the provider-only guard against destroying or
// replacing a bot. It is never sent to the API.
const deletionProtectionAttr = "deletion_protection"

// deletionProtectedPrivateKey records, in the resource's private state, why the
// saved bot may not be replaced: deletionMarkerProtected when it is protected,
// deletionMarkerUnclassified when it is unprotected but its saved runtime is not
// classified, and no key when it may be replaced. Terraform core replans a
// replacement with a null prior state (lifecycle replace_triggered_by,
// -replace), so ModifyPlan can only see the saved state through private data
// then. For a tainted resource core hides the private data too; Delete is the
// backstop there. Create, Read and Update keep it equal to the state they save
// (syncDeletionMarker), and the ModifyPlan of a planned change copies it from
// the prior state.
const deletionProtectedPrivateKey = "botyard_deletion_protected"

// Values of deletionProtectedPrivateKey, which the framework requires to be
// JSON. Any other non-empty value fails closed as protected.
const (
	deletionMarkerProtected    = `true`
	deletionMarkerUnclassified = `"unclassified"`
)

// botReplacementAttrs are the attributes whose change forces replacement
// (RequiresReplace in the schema). Covered by
// TestBotSchema_ReplacementAttrsAreGuarded.
var botReplacementAttrs = []string{"name", "hosting_type", "harness"}

// deletionProtected reports whether a saved deletion_protection value protects
// the bot. Only a known false turns protection off: null (state written by a
// 0.x provider, or not yet refreshed after import) and unknown fail closed.
func deletionProtected(v types.Bool) bool {
	return v.IsNull() || v.IsUnknown() || v.ValueBool()
}

// normalizeDeletionProtection fills a missing saved value with the schema
// default, so upgraded and imported state reads as protected and plans clean.
func normalizeDeletionProtection(m *BotResourceModel) {
	if m.DeletionProtection.IsNull() || m.DeletionProtection.IsUnknown() {
		m.DeletionProtection = types.BoolValue(true)
	}
}

// privateSetter is the SetKey half of the framework's private state, shared
// by the Create, Read, Update and ModifyPlan responses.
type privateSetter interface {
	SetKey(ctx context.Context, key string, value []byte) diag.Diagnostics
}

// privateGetter is the GetKey half, read by a null-prior-state replan.
type privateGetter interface {
	GetKey(ctx context.Context, key string) ([]byte, diag.Diagnostics)
}

// deletionMarker is the private record for a saved bot: why it may not be
// replaced, or "" when it may be.
func deletionMarker(saved BotResourceModel) string {
	if deletionProtected(saved.DeletionProtection) {
		return deletionMarkerProtected
	}
	if !botHarnessClassified(saved.Harness) {
		return deletionMarkerUnclassified
	}
	return ""
}

// setDeletionMarker records deletionMarker(saved) in private state. An empty
// marker removes the key.
func setDeletionMarker(ctx context.Context, p privateSetter, saved BotResourceModel, diags *diag.Diagnostics) {
	diags.Append(p.SetKey(ctx, deletionProtectedPrivateKey, []byte(deletionMarker(saved)))...)
}

// syncDeletionMarker makes the private record match the state a Create, Read
// or Update response is about to return, whatever path it returns by. It runs
// after every state write, so a failed update that kept the protected
// checkpoint also keeps the protected record. A removed resource clears it.
func syncDeletionMarker(ctx context.Context, state tfsdk.State, p privateSetter, diags *diag.Diagnostics) {
	if p == nil {
		return
	}
	if state.Raw.IsNull() {
		diags.Append(p.SetKey(ctx, deletionProtectedPrivateKey, nil)...)
		return
	}
	var saved BotResourceModel
	d := state.Get(ctx, &saved)
	if d.HasError() {
		// Without a readable state the record stays as it was: fail closed.
		diags.Append(d...)
		return
	}
	setDeletionMarker(ctx, p, saved, diags)
}

// allowBotDeletion is the deletion guard, run on a destroy plan and again in
// Delete. It reads only the saved (prior) state: setting
// deletion_protection = false in the same run as the destroy is not enough.
func allowBotDeletion(state BotResourceModel, diags *diag.Diagnostics) bool {
	if !deletionProtected(state.DeletionProtection) {
		return requireClassifiedHarness(state, diags)
	}
	diags.AddError("Bot is protected from deletion",
		fmt.Sprintf("The bot %s has deletion_protection enabled (the default), so Terraform will not delete it. "+
			"To delete it intentionally, first set deletion_protection = false and apply that change on its own, "+
			"then destroy it or remove it from the configuration. If the resource is tainted, run "+
			"terraform untaint on it before applying that change. To stop managing the bot without deleting "+
			"it, use a removed block with destroy = false, or terraform state rm.",
			botLabel(state)))
	return false
}

// botHarnessClassified reports whether a saved harness names a runtime this
// provider recognizes. It is false for null and unknown values, which
// includes state written before the provider recorded the harness.
func botHarnessClassified(h types.String) bool {
	switch client.BotHarness(h.ValueString()) {
	case client.BotHarnessBotyardNative, client.BotHarnessClaudeCode, client.BotHarnessOpenclaw:
		return true
	}
	return false
}

// requireClassifiedHarness keeps the 0.9 rule that a bot is deleted only
// when its saved runtime is known: deletion_protection = false opts out of
// protection, not out of runtime classification.
func requireClassifiedHarness(state BotResourceModel, diags *diag.Diagnostics) bool {
	if botHarnessClassified(state.Harness) {
		return true
	}
	addUnclassifiedRuntimeError(diags, botLabel(state))
	return false
}

func addUnclassifiedRuntimeError(diags *diag.Diagnostics, label string) {
	diags.AddError("Bot runtime must be classified before deletion",
		fmt.Sprintf("The saved harness of the bot %s is absent, unknown, or unsupported, so Terraform will not "+
			"delete or replace it, even with deletion_protection = false. Refresh the bot with a provider that "+
			"recognizes its runtime (terraform apply -refresh-only, without -refresh=false) and review the "+
			"saved harness before retrying.", label))
}

// guardBotReplacement refuses a plan that would destroy and recreate a
// protected bot, or an unprotected one whose saved runtime is not classified.
// With a prior state it compares the replacement attributes, treating an
// unknown value as a change because RequiresReplace does too, and records the
// saved state's marker for a later null-state replan. Without one it reads
// that record. The check uses the saved value only, so turning protection
// off in the same plan as the replacement still fails.
func guardBotReplacement(ctx context.Context, plan BotResourceModel, state *BotResourceModel, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if state != nil {
		protected := deletionProtected(state.DeletionProtection)
		if resp.Private != nil {
			setDeletionMarker(ctx, resp.Private, *state, &resp.Diagnostics)
		}
		planned := map[string]types.String{"name": plan.Name, "hosting_type": plan.HostingType, "harness": plan.Harness}
		saved := map[string]types.String{"name": state.Name, "hosting_type": state.HostingType, "harness": state.Harness}
		for _, attr := range botReplacementAttrs {
			if planned[attr].Equal(saved[attr]) {
				continue
			}
			if !protected {
				// An unprotected bot may be replaced only when its runtime is
				// known; one diagnostic covers every changed attribute.
				requireClassifiedHarness(*state, &resp.Diagnostics)
				return
			}
			resp.Diagnostics.AddAttributeError(path.Root(attr), "Bot is protected from replacement",
				fmt.Sprintf("Changing %s forces Terraform to destroy and recreate the bot %s, which loses its "+
					"conversations and memory, and the bot has deletion_protection enabled (the default). "+
					"Revert %s to its current value (it must also be known at plan time). To replace the bot "+
					"intentionally, first set deletion_protection = false and apply that change on its own, "+
					"then apply the change to %s.", attr, botLabel(*state), attr, attr))
		}
		return
	}
	if req.Private == nil {
		return
	}
	refuseMarkedReplacement(ctx, req.Private, plan, &resp.Diagnostics)
}

// refuseMarkedReplacement is the null-prior-state half of guardBotReplacement:
// core is replanning a replacement it decided on itself (-replace,
// replace_triggered_by), and the private record is all that remains of the
// saved state.
func refuseMarkedReplacement(ctx context.Context, p privateGetter, plan BotResourceModel, diags *diag.Diagnostics) {
	marker, d := p.GetKey(ctx, deletionProtectedPrivateKey)
	diags.Append(d...)
	switch string(marker) {
	case "":
		return
	case deletionMarkerUnclassified:
		addUnclassifiedRuntimeError(diags, botLabel(plan))
	default:
		diags.AddError("Bot is protected from replacement",
			"Terraform requested replacement of a bot that has deletion_protection enabled (the default): "+
				"a -replace option or a replace_triggered_by lifecycle rule. Replacing the bot destroys it, "+
				"losing its conversations and memory. To replace it intentionally, first set "+
				"deletion_protection = false and apply that change on its own, then request the replacement again.")
	}
}

// botLabel names a bot in diagnostics by its slug, falling back to its name.
func botLabel(m BotResourceModel) string {
	if s := m.Slug.ValueString(); s != "" {
		return fmt.Sprintf("%q", s)
	}
	if n := m.Name.ValueString(); n != "" {
		return fmt.Sprintf("%q", n)
	}
	return "in this resource"
}
