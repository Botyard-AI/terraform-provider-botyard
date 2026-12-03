package provider

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// protectionValues is every saved deletion_protection value. Only a known
// false lets a bot be deleted or replaced.
var protectionValues = []struct {
	name      string
	value     types.Bool
	protected bool
}{
	{"omitted", types.BoolNull(), true},
	{"unknown", types.BoolUnknown(), true},
	{"true", types.BoolValue(true), true},
	{"false", types.BoolValue(false), false},
}

// Protection applies to every harness. On top of it, 0.9's rule stays: a bot
// whose saved runtime is unclassified is never deleted, even unprotected.
var protectionHarnesses = []struct {
	name       string
	value      types.String
	classified bool
}{
	{"openclaw", types.StringValue(harnessOpenClaw), true},
	{"native", types.StringValue(harnessNative), true},
	{"external", types.StringValue("claude_code"), true},
	{"null", types.StringNull(), false},
	{"unknown", types.StringUnknown(), false},
	{"unsupported", types.StringValue("future_harness"), false},
}

func TestDeletionProtection_AllowBotDeletionMatrix(t *testing.T) {
	for _, harness := range protectionHarnesses {
		for _, protection := range protectionValues {
			t.Run(harness.name+"/"+protection.name, func(t *testing.T) {
				state := botResourceModel()
				state.Harness = harness.value
				state.DeletionProtection = protection.value
				var diags diag.Diagnostics
				allowed := allowBotDeletion(state, &diags)
				want := !protection.protected && harness.classified
				if allowed != want || diags.HasError() == want {
					t.Fatalf("allowed=%v want=%v diagnostics=%v", allowed, want, diags)
				}
				if !protection.protected && !harness.classified &&
					diags.Errors()[0].Summary() != "Bot runtime must be classified before deletion" {
					t.Fatalf("unclassified bot refused for the wrong reason: %v", diags)
				}
			})
		}
	}
}

func TestDeletionProtection_DeleteFailsBeforeClientCall(t *testing.T) {
	for _, harness := range protectionHarnesses {
		for _, protection := range protectionValues {
			if !protection.protected && harness.classified {
				continue // allowed: covered by the real-Terraform tests
			}
			t.Run(harness.name+"/"+protection.name, func(t *testing.T) {
				ctx := context.Background()
				r := &BotResource{} // No API client: a DELETE attempt would panic.
				schemaResp := &resource.SchemaResponse{}
				r.Schema(ctx, resource.SchemaRequest{}, schemaResp)
				state := botResourceModel()
				state.Slug = types.StringValue("my-bot")
				state.Harness = harness.value
				state.DeletionProtection = protection.value
				raw, d := tfsdkValueFrom(t, schemaResp.Schema, state)
				if d.HasError() {
					t.Fatal(d)
				}
				resp := &resource.DeleteResponse{}
				r.Delete(ctx, resource.DeleteRequest{State: tfsdk.State{Raw: raw, Schema: schemaResp.Schema}}, resp)
				if !resp.Diagnostics.HasError() {
					t.Fatal("bot was not refused")
				}
				got := resp.Diagnostics.Errors()[0]
				if !protection.protected {
					if got.Summary() != "Bot runtime must be classified before deletion" ||
						!strings.Contains(got.Detail(), `"my-bot"`) {
						t.Fatalf("unclassified bot refused for the wrong reason: %s: %s", got.Summary(), got.Detail())
					}
					return
				}
				if got.Summary() != "Bot is protected from deletion" ||
					!strings.Contains(got.Detail(), `"my-bot"`) ||
					!strings.Contains(got.Detail(), "set deletion_protection = false and apply that change on its own") {
					t.Fatalf("diagnostic does not say how to proceed: %s: %s", got.Summary(), got.Detail())
				}
			})
		}
	}
}

func TestDeletionProtection_ModifyPlanDestroy(t *testing.T) {
	for _, protection := range protectionValues {
		t.Run(protection.name, func(t *testing.T) {
			ctx := context.Background()
			r := &BotResource{}
			schemaResp := &resource.SchemaResponse{}
			r.Schema(ctx, resource.SchemaRequest{}, schemaResp)
			state := botResourceModel()
			state.Harness = types.StringValue(harnessNative)
			state.DeletionProtection = protection.value
			raw, d := tfsdkValueFrom(t, schemaResp.Schema, state)
			if d.HasError() {
				t.Fatal(d)
			}
			null := tftypes.NewValue(schemaResp.Schema.Type().TerraformType(ctx), nil)
			req := resource.ModifyPlanRequest{
				Config: tfsdk.Config{Raw: null, Schema: schemaResp.Schema},
				Plan:   tfsdk.Plan{Raw: null, Schema: schemaResp.Schema},
				State:  tfsdk.State{Raw: raw, Schema: schemaResp.Schema},
			}
			resp := &resource.ModifyPlanResponse{Plan: req.Plan}
			r.ModifyPlan(ctx, req, resp)
			if resp.Diagnostics.HasError() != protection.protected {
				t.Fatalf("protected=%v diagnostics=%v", protection.protected, resp.Diagnostics)
			}
		})
	}
}

// Every attribute that forces replacement is refused while the saved state is
// protected, whatever the plan says about deletion_protection: turning it off
// in the same plan as the replacement is not enough.
func TestDeletionProtection_ModifyPlanReplacement(t *testing.T) {
	changes := []struct {
		attr  string
		apply func(*BotResourceModel)
	}{
		{"name", func(m *BotResourceModel) { m.Name = types.StringValue("Renamed bot") }},
		{"name", func(m *BotResourceModel) { m.Name = types.StringUnknown() }},
		{"hosting_type", func(m *BotResourceModel) { m.HostingType = types.StringValue("self_hosted") }},
		{"hosting_type", func(m *BotResourceModel) { m.HostingType = types.StringUnknown() }},
		{"harness", func(m *BotResourceModel) { m.Harness = types.StringValue("claude_code") }},
		{"harness", func(m *BotResourceModel) { m.Harness = types.StringUnknown() }},
		{"", func(*BotResourceModel) {}}, // an in-place update
	}
	planned := []types.Bool{types.BoolValue(true), types.BoolValue(false)}
	for _, change := range changes {
		for _, prior := range protectionValues {
			if prior.value.IsUnknown() {
				continue // a saved state is never unknown
			}
			for _, next := range planned {
				name := change.attr
				if name == "" {
					name = "none"
				}
				t.Run(name+"/prior_"+prior.name+"/plan_"+next.String(), func(t *testing.T) {
					ctx := context.Background()
					r := &BotResource{}
					schemaResp := &resource.SchemaResponse{}
					r.Schema(ctx, resource.SchemaRequest{}, schemaResp)
					state := botResourceModel()
					state.Slug = types.StringValue("my-bot")
					state.HostingType = types.StringValue("hosted")
					state.Harness = types.StringValue(harnessNative)
					state.DeletionProtection = prior.value
					cfg := state
					cfg.Slug = types.StringNull()
					cfg.DeletionProtection = next
					change.apply(&cfg)
					plan := cfg
					plan.Slug = state.Slug
					raw := func(m BotResourceModel) tftypes.Value {
						v, d := tfsdkValueFrom(t, schemaResp.Schema, m)
						if d.HasError() {
							t.Fatal(d)
						}
						return v
					}
					req := resource.ModifyPlanRequest{
						Config: tfsdk.Config{Raw: raw(cfg), Schema: schemaResp.Schema},
						Plan:   tfsdk.Plan{Raw: raw(plan), Schema: schemaResp.Schema},
						State:  tfsdk.State{Raw: raw(state), Schema: schemaResp.Schema},
					}
					resp := &resource.ModifyPlanResponse{Plan: req.Plan}
					r.ModifyPlan(ctx, req, resp)
					wantError := change.attr != "" && prior.protected
					if resp.Diagnostics.HasError() != wantError {
						t.Fatalf("wantError=%v diagnostics=%v", wantError, resp.Diagnostics)
					}
					if !wantError {
						return
					}
					got := resp.Diagnostics.Errors()
					if len(got) != 1 {
						t.Fatalf("want one error naming %s, got %v", change.attr, got)
					}
					withPath, ok := got[0].(diag.DiagnosticWithPath)
					if !ok || !withPath.Path().Equal(path.Root(change.attr)) {
						t.Fatalf("error is not attached to %s: %v", change.attr, got[0])
					}
					if got[0].Summary() != "Bot is protected from replacement" ||
						!strings.Contains(got[0].Detail(), "Changing "+change.attr+" forces") ||
						!strings.Contains(got[0].Detail(), "set deletion_protection = false and apply that change on its own") {
						t.Fatalf("diagnostic does not name the attribute and how to proceed: %s", got[0].Detail())
					}
				})
			}
		}
	}
}

// An unprotected bot is replaced only when its saved runtime is classified,
// as 0.9 required before any deletion. An in-place update is unaffected.
func TestDeletionProtection_ModifyPlanReplacementUnclassified(t *testing.T) {
	for _, harness := range protectionHarnesses {
		if harness.value.IsUnknown() {
			continue // a saved state is never unknown
		}
		for _, rename := range []bool{true, false} {
			t.Run(harness.name+"/rename_"+map[bool]string{true: "yes", false: "no"}[rename], func(t *testing.T) {
				ctx := context.Background()
				r := &BotResource{}
				schemaResp := &resource.SchemaResponse{}
				r.Schema(ctx, resource.SchemaRequest{}, schemaResp)
				state := botResourceModel()
				state.Slug = types.StringValue("my-bot")
				state.HostingType = types.StringValue("hosted")
				state.Harness = harness.value
				state.DeletionProtection = types.BoolValue(false)
				plan := state
				if rename {
					plan.Name = types.StringValue("Renamed bot")
				}
				raw := func(m BotResourceModel) tftypes.Value {
					v, d := tfsdkValueFrom(t, schemaResp.Schema, m)
					if d.HasError() {
						t.Fatal(d)
					}
					return v
				}
				req := resource.ModifyPlanRequest{
					Config: tfsdk.Config{Raw: raw(plan), Schema: schemaResp.Schema},
					Plan:   tfsdk.Plan{Raw: raw(plan), Schema: schemaResp.Schema},
					State:  tfsdk.State{Raw: raw(state), Schema: schemaResp.Schema},
				}
				resp := &resource.ModifyPlanResponse{Plan: req.Plan}
				guardBotReplacement(ctx, plan, &state, req, resp)
				wantError := rename && !harness.classified
				if resp.Diagnostics.HasError() != wantError {
					t.Fatalf("wantError=%v diagnostics=%v", wantError, resp.Diagnostics)
				}
				if wantError && resp.Diagnostics.Errors()[0].Summary() != "Bot runtime must be classified before deletion" {
					t.Fatalf("wrong refusal: %v", resp.Diagnostics)
				}
			})
		}
	}
}

// The attributes the replacement guard compares must be exactly the ones whose
// plan modifiers force replacement. A new RequiresReplace attribute without a
// matching guard would let a protected bot be destroyed.
func TestBotSchema_ReplacementAttrsAreGuarded(t *testing.T) {
	ctx := context.Background()
	schemaResp := &resource.SchemaResponse{}
	(&BotResource{}).Schema(ctx, resource.SchemaRequest{}, schemaResp)
	var replacing []string
	for name, attr := range schemaResp.Schema.Attributes {
		if forcesReplacement(ctx, attr) {
			replacing = append(replacing, name)
		}
	}
	want := map[string]bool{}
	for _, attr := range botReplacementAttrs {
		want[attr] = true
	}
	if len(replacing) != len(want) {
		t.Fatalf("attributes forcing replacement = %v, guarded = %v", replacing, botReplacementAttrs)
	}
	for _, name := range replacing {
		if !want[name] {
			t.Fatalf("attribute %q forces replacement but is not in botReplacementAttrs", name)
		}
	}
}

// forcesReplacement reports whether an attribute, or any attribute nested in
// it, carries a plan modifier that forces replacement.
func forcesReplacement(ctx context.Context, attr schema.Attribute) bool {
	var descriptions []string
	describe := func(d interface{ Description(context.Context) string }) {
		descriptions = append(descriptions, d.Description(ctx))
	}
	switch a := attr.(type) {
	case schema.StringAttribute:
		for _, m := range a.PlanModifiers {
			describe(m)
		}
	case schema.BoolAttribute:
		for _, m := range a.PlanModifiers {
			describe(m)
		}
	case schema.Int64Attribute:
		for _, m := range a.PlanModifiers {
			describe(m)
		}
	case schema.ListAttribute:
		for _, m := range a.PlanModifiers {
			describe(m)
		}
	case schema.MapAttribute:
		for _, m := range a.PlanModifiers {
			describe(m)
		}
	case schema.SingleNestedAttribute:
		for _, m := range a.PlanModifiers {
			describe(m)
		}
		for _, nested := range a.Attributes {
			if forcesReplacement(ctx, nested) {
				return true
			}
		}
	case schema.ListNestedAttribute:
		for _, m := range a.PlanModifiers {
			describe(m)
		}
		for _, nested := range a.NestedObject.Attributes {
			if forcesReplacement(ctx, nested) {
				return true
			}
		}
	}
	for _, d := range descriptions {
		if strings.Contains(d, "destroy and recreate") {
			return true
		}
	}
	return false
}

// Untaint only the single state inside this test's private TF_ACC_TEMP_DIR.
// This is a real Terraform state operation, not a provider/test bypass.
func untaintLegacyTestBot(t *testing.T, root string) {
	t.Helper()
	var states []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && entry.Name() == "terraform.tfstate" {
			states = append(states, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 1 {
		t.Fatalf("expected one isolated test state, got %v", states)
	}
	// Use the Terraform executable selected by the test process's PATH, as
	// the local lifecycle preflight and CI do; no executable comes from state.
	cmd := exec.Command("terraform", "untaint", "-no-color", "botyard_bot.native")
	cmd.Dir = filepath.Dir(states[0])
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("untaint isolated fake bot: %v: %s", err, out)
	}
}

// The private record says why a saved bot may not be replaced: protection
// first, then an unclassified runtime. Only an unprotected, classified bot has
// no record.
func TestDeletionProtection_MarkerMatrix(t *testing.T) {
	for _, harness := range protectionHarnesses {
		for _, protection := range protectionValues {
			t.Run(harness.name+"/"+protection.name, func(t *testing.T) {
				saved := botResourceModel()
				saved.Harness = harness.value
				saved.DeletionProtection = protection.value
				want := ""
				switch {
				case protection.protected:
					want = deletionMarkerProtected
				case !harness.classified:
					want = deletionMarkerUnclassified
				}
				if got := deletionMarker(saved); got != want {
					t.Fatalf("deletionMarker = %q, want %q", got, want)
				}
			})
		}
	}
}

type fakePrivate map[string][]byte

func (p fakePrivate) GetKey(_ context.Context, key string) ([]byte, diag.Diagnostics) {
	return p[key], nil
}

func (p fakePrivate) SetKey(_ context.Context, key string, value []byte) diag.Diagnostics {
	if len(value) == 0 {
		delete(p, key)
	} else {
		p[key] = value
	}
	return nil
}

// A null-prior-state replan (-replace, replace_triggered_by) refuses by the
// record alone. An unrecognized record fails closed as protected.
func TestDeletionProtection_RefuseMarkedReplacement(t *testing.T) {
	cases := []struct {
		marker, want string
	}{
		{"", ""},
		{deletionMarkerProtected, "Bot is protected from replacement"},
		{deletionMarkerUnclassified, "Bot runtime must be classified before deletion"},
		{`"something-else"`, "Bot is protected from replacement"},
	}
	for _, tc := range cases {
		t.Run("marker_"+tc.marker, func(t *testing.T) {
			p := fakePrivate{}
			p.SetKey(context.Background(), deletionProtectedPrivateKey, []byte(tc.marker))
			plan := botResourceModel()
			plan.Name = types.StringValue("my-bot")
			var diags diag.Diagnostics
			refuseMarkedReplacement(context.Background(), p, plan, &diags)
			if tc.want == "" {
				if diags.HasError() {
					t.Fatalf("unmarked replacement refused: %v", diags)
				}
				return
			}
			if !diags.HasError() || diags.Errors()[0].Summary() != tc.want {
				t.Fatalf("want %q, got %v", tc.want, diags)
			}
		})
	}
}

// A saved state's record, read back by a null-state replan, refuses exactly
// what allowBotDeletion refuses: a protected bot, and an unprotected one
// whose runtime is unclassified.
func TestDeletionProtection_MarkerRoundTrip(t *testing.T) {
	for _, harness := range protectionHarnesses {
		for _, protection := range protectionValues {
			if harness.value.IsUnknown() || protection.value.IsUnknown() {
				continue // a saved state is never unknown
			}
			t.Run(harness.name+"/"+protection.name, func(t *testing.T) {
				state := botResourceModel()
				state.Slug = types.StringValue("my-bot")
				state.Harness = harness.value
				state.DeletionProtection = protection.value
				p := fakePrivate{}
				var diags diag.Diagnostics
				setDeletionMarker(context.Background(), p, state, &diags)
				if diags.HasError() {
					t.Fatal(diags)
				}
				refuseMarkedReplacement(context.Background(), p, state, &diags)
				if wantRefused := protection.protected || !harness.classified; diags.HasError() != wantRefused {
					t.Fatalf("refused=%v want %v: %v", diags.HasError(), wantRefused, diags)
				}
			})
		}
	}
}

// Only deletion_protection and provider-computed values (unknown in the plan,
// null in the configuration or an object enclosing it) may differ for a plan
// to count as a flag-only change.
func TestDeletionProtection_OnlyFlagChanges(t *testing.T) {
	nestedType := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"a": tftypes.String, "c": tftypes.String}}
	objType := tftypes.Object{AttributeTypes: map[string]tftypes.Type{
		"deletion_protection": tftypes.Bool, "name": tftypes.String, "updated_at": tftypes.String, "nested": nestedType,
	}}
	str := func(s string) tftypes.Value { return tftypes.NewValue(tftypes.String, s) }
	unknownStr := tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	nullStr := tftypes.NewValue(tftypes.String, nil)
	nested := func(a, c tftypes.Value) tftypes.Value {
		return tftypes.NewValue(nestedType, map[string]tftypes.Value{"a": a, "c": c})
	}
	nullNested := tftypes.NewValue(nestedType, nil)
	obj := func(protected bool, name, updated, n tftypes.Value) tftypes.Value {
		return tftypes.NewValue(objType, map[string]tftypes.Value{
			"deletion_protection": tftypes.NewValue(tftypes.Bool, protected),
			"name":                name,
			"updated_at":          updated,
			"nested":              n,
		})
	}
	state := obj(true, str("a"), str("t0"), nested(str("x"), str("1")))
	cases := []struct {
		name         string
		plan, config tftypes.Value
		want         bool
	}{
		{"flag only", obj(false, str("a"), str("t0"), nested(str("x"), str("1"))), obj(false, str("a"), nullStr, nested(str("x"), nullStr)), true},
		{"computed top-level unknown", obj(false, str("a"), unknownStr, nested(str("x"), str("1"))), obj(false, str("a"), nullStr, nested(str("x"), nullStr)), true},
		{"computed nested unknown", obj(false, str("a"), str("t0"), nested(str("x"), unknownStr)), obj(false, str("a"), nullStr, nested(str("x"), nullStr)), true},
		{"computed under null config object", obj(false, str("a"), str("t0"), nested(str("x"), unknownStr)), obj(false, str("a"), nullStr, nullNested), true},
		{"configured unknown", obj(false, unknownStr, str("t0"), nested(str("x"), str("1"))), obj(false, unknownStr, nullStr, nested(str("x"), nullStr)), false},
		{"configured nested unknown", obj(false, str("a"), str("t0"), nested(str("x"), unknownStr)), obj(false, str("a"), nullStr, nested(str("x"), unknownStr)), false},
		{"known change", obj(false, str("b"), str("t0"), nested(str("x"), str("1"))), obj(false, str("b"), nullStr, nested(str("x"), nullStr)), false},
		{"known nested change", obj(false, str("a"), str("t0"), nested(str("y"), str("1"))), obj(false, str("a"), nullStr, nested(str("y"), nullStr)), false},
		{"object removed", obj(false, str("a"), str("t0"), nullNested), obj(false, str("a"), nullStr, nullNested), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := onlyDeletionProtectionChanges(tc.plan, state, tc.config)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("onlyDeletionProtectionChanges = %v, want %v", got, tc.want)
			}
		})
	}
}

// A plan that changes only deletion_protection becomes the saved state plus
// the new flag, so Update saves it without calling the API. Turning
// protection off, or possibly off, together with any other change is refused.
func TestDeletionProtection_ModifyPlanIsolatesFlagChange(t *testing.T) {
	describe := func(m *BotResourceModel) { m.Description = types.StringValue("changed") }
	describeUnknown := func(m *BotResourceModel) { m.Description = types.StringUnknown() }
	cases := []struct {
		name      string
		prior     types.Bool
		next      types.Bool
		change    func(*BotResourceModel)
		isolated  bool // the plan becomes the saved state plus the flag
		wantError bool
	}{
		{"opt_out_alone", types.BoolValue(true), types.BoolValue(false), nil, true, false},
		{"opt_out_alone_from_null", types.BoolNull(), types.BoolValue(false), nil, true, false},
		{"protect_alone", types.BoolValue(false), types.BoolValue(true), nil, true, false},
		{"record_default", types.BoolNull(), types.BoolValue(true), nil, true, false},
		{"opt_out_with_change", types.BoolValue(true), types.BoolValue(false), describe, false, true},
		{"opt_out_from_null_with_change", types.BoolNull(), types.BoolValue(false), describe, false, true},
		{"unknown_flag_with_change", types.BoolValue(true), types.BoolUnknown(), describe, false, true},
		{"opt_out_with_configured_unknown", types.BoolValue(true), types.BoolValue(false), describeUnknown, false, true},
		{"protect_with_change", types.BoolValue(false), types.BoolValue(true), describe, false, false},
		{"unprotected_change", types.BoolValue(false), types.BoolValue(false), describe, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			r := &BotResource{}
			schemaResp := &resource.SchemaResponse{}
			r.Schema(ctx, resource.SchemaRequest{}, schemaResp)
			raw := func(m BotResourceModel) tftypes.Value {
				v, d := tfsdkValueFrom(t, schemaResp.Schema, m)
				if d.HasError() {
					t.Fatal(d)
				}
				return v
			}
			state := botResourceModel()
			state.Slug = types.StringValue("my-bot")
			state.HostingType = types.StringValue("hosted")
			state.Harness = types.StringValue(harnessNative)
			state.UpdatedAt = types.StringValue("2026-12-03T00:00:00Z")
			state.DeletionProtection = tc.prior
			cfg := state
			cfg.Slug = types.StringNull()
			cfg.UpdatedAt = types.StringNull()
			cfg.DeletionProtection = tc.next
			if tc.change != nil {
				tc.change(&cfg)
			}
			plan := cfg
			plan.Slug = state.Slug
			plan.UpdatedAt = types.StringUnknown() // computed churn of any update
			req := resource.ModifyPlanRequest{
				Config: tfsdk.Config{Raw: raw(cfg), Schema: schemaResp.Schema},
				Plan:   tfsdk.Plan{Raw: raw(plan), Schema: schemaResp.Schema},
				State:  tfsdk.State{Raw: raw(state), Schema: schemaResp.Schema},
			}
			resp := &resource.ModifyPlanResponse{Plan: req.Plan}
			r.ModifyPlan(ctx, req, resp)
			if resp.Diagnostics.HasError() != tc.wantError {
				t.Fatalf("wantError=%v diagnostics=%v", tc.wantError, resp.Diagnostics)
			}
			if tc.wantError {
				got := resp.Diagnostics.Errors()
				withPath, ok := got[0].(diag.DiagnosticWithPath)
				if len(got) != 1 || !ok || !withPath.Path().Equal(path.Root(deletionProtectionAttr)) ||
					got[0].Summary() != "Turn off deletion protection on its own" {
					t.Fatalf("want one deletion_protection error asking for an apply on its own, got %v", got)
				}
				return
			}
			want := state
			want.DeletionProtection = tc.next
			if isolated := resp.Plan.Raw.Equal(raw(want)); isolated != tc.isolated {
				t.Fatalf("plan is saved state plus flag = %v, want %v; plan %s", isolated, tc.isolated, resp.Plan.Raw)
			}
		})
	}
}

// Update refuses an opt-out combined with other changes before any API call
// (the resource has no client here), whatever planned it, and keeps the prior
// state.
func TestDeletionProtection_UpdateRefusesMixedOptOut(t *testing.T) {
	for _, prior := range []types.Bool{types.BoolValue(true), types.BoolNull()} {
		t.Run("prior_"+prior.String(), func(t *testing.T) {
			ctx := context.Background()
			r := &BotResource{}
			schemaResp := &resource.SchemaResponse{}
			r.Schema(ctx, resource.SchemaRequest{}, schemaResp)
			state := botResourceModel()
			state.Slug = types.StringValue("my-bot")
			state.HostingType = types.StringValue("hosted")
			state.Harness = types.StringValue(harnessNative)
			state.DeletionProtection = prior
			plan := state
			plan.DeletionProtection = types.BoolValue(false)
			plan.Description = types.StringValue("changed")
			stateRaw, d := tfsdkValueFrom(t, schemaResp.Schema, state)
			planRaw, d2 := tfsdkValueFrom(t, schemaResp.Schema, plan)
			if d.HasError() || d2.HasError() {
				t.Fatal(d, d2)
			}
			req := resource.UpdateRequest{
				Plan:  tfsdk.Plan{Raw: planRaw, Schema: schemaResp.Schema},
				State: tfsdk.State{Raw: stateRaw, Schema: schemaResp.Schema},
			}
			resp := &resource.UpdateResponse{State: req.State}
			r.Update(ctx, req, resp)
			got := resp.Diagnostics.Errors()
			if len(got) != 1 || got[0].Summary() != "Turn off deletion protection on its own" {
				t.Fatalf("want the opt-out refusal, got %v", resp.Diagnostics)
			}
			if !resp.State.Raw.Equal(stateRaw) {
				t.Fatalf("Update changed the saved state: %s", resp.State.Raw)
			}
		})
	}
}
