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
	"github.com/hashicorp/terraform-plugin-go/tftypes"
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

// deletionProtectionPath is deletion_protection as a tftypes path, for
// comparing raw plan and state values.
var deletionProtectionPath = tftypes.NewAttributePath().WithAttributeName(deletionProtectionAttr)

// onlyDeletionProtectionChanges reports whether a planned update changes
// nothing but deletion_protection. Every other difference from the saved
// state must be a value the provider computes: unknown in the plan, where the
// configuration (or an enclosing object of it) leaves it null. Anything else,
// including a configured value that is unknown, counts as a real change.
func onlyDeletionProtectionChanges(plan, state, config tftypes.Value) (bool, error) {
	diffs, err := plan.Diff(state)
	if err != nil {
		return false, err
	}
	for _, d := range diffs {
		if d.Path.Equal(deletionProtectionPath) {
			continue
		}
		if d.Value1 == nil || d.Value1.IsKnown() || !configLeavesNull(config, d.Path) {
			return false, nil
		}
	}
	return true, nil
}

// configLeavesNull reports whether the configuration sets nothing at p: the
// value there, or at any object or collection enclosing it, is null.
func configLeavesNull(config tftypes.Value, p *tftypes.AttributePath) bool {
	steps := p.Steps()
	for i := 0; i <= len(steps); i++ {
		got, _, err := tftypes.WalkAttributePath(config, tftypes.NewAttributePathWithSteps(steps[:i]))
		if err != nil {
			return false
		}
		v, ok := got.(tftypes.Value)
		if !ok {
			return false
		}
		if v.IsNull() {
			return true
		}
	}
	return false
}

// isolateDeletionProtectionChange keeps deletion_protection off the API path.
// A plan that changes only the flag becomes exactly the saved state with the
// new flag, which Update then saves without calling the API, so no failed,
// partial or unexpected API response can leave the bot unprotected. A plan
// that turns protection off (or may, when the value is unknown) together with
// any other change is refused: the opt-out has to be applied on its own.
// Runs last in ModifyPlan, on a planned update.
func isolateDeletionProtectionChange(ctx context.Context, state BotResourceModel, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	var planned types.Bool
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(deletionProtectionAttr), &planned)...)
	if resp.Diagnostics.HasError() || planned.Equal(state.DeletionProtection) {
		return
	}
	only, err := onlyDeletionProtectionChanges(resp.Plan.Raw, req.State.Raw, req.Config.Raw)
	if err != nil {
		resp.Diagnostics.AddError("Error comparing the planned bot with its saved state", err.Error())
		return
	}
	if only {
		resp.Plan.Raw = req.State.Raw.Copy()
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(deletionProtectionAttr), planned)...)
		return
	}
	if deletionProtected(state.DeletionProtection) && (!known(planned) || !planned.ValueBool()) {
		addMixedOptOutError(&resp.Diagnostics, botLabel(state))
	}
}

// deletionProtectionOnlyUpdate reports whether an Update's plan is the saved
// state with only deletion_protection changed (as isolateDeletionProtectionChange
// plans it), and returns that state to save without calling the API.
func deletionProtectionOnlyUpdate(ctx context.Context, req resource.UpdateRequest, planned types.Bool, diags *diag.Diagnostics) (tfsdk.State, bool) {
	next := tfsdk.State{Schema: req.State.Schema, Raw: req.State.Raw.Copy()}
	d := next.SetAttribute(ctx, path.Root(deletionProtectionAttr), planned)
	if d.HasError() {
		diags.Append(d...)
		return next, false
	}
	return next, next.Raw.Equal(req.Plan.Raw)
}

func addMixedOptOutError(diags *diag.Diagnostics, label string) {
	diags.AddAttributeError(path.Root(deletionProtectionAttr), "Turn off deletion protection on its own",
		fmt.Sprintf("This plan turns off deletion_protection for the bot %s and also changes other settings of it. "+
			"Turning protection off is saved without calling the Botyard API, so no failed or unexpected API "+
			"response can leave the bot unprotected, and it must therefore be applied on its own. Either apply "+
			"the other changes first with deletion_protection still on and turn it off afterwards, or first apply "+
			"deletion_protection = false with no other change to this bot and then apply the remaining changes.", label))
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
