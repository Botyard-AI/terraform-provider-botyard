package provider

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

func budgets(mode string, conv, target, ceil, user types.Int64) *botResourceBudgetsModel {
	return &botResourceBudgetsModel{
		Mode:                             types.StringValue(mode),
		ConversationMemoryPercent:        conv,
		ConversationMemoryTargetMib:      target,
		ConversationMemoryCeilingPercent: ceil,
		UserMemoryPercent:                user,
	}
}

var (
	i64  = types.Int64Value
	null = types.Int64Null()
)

func decodePatch(t *testing.T, raw json.RawMessage) map[string]json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return m
}

func TestResourceBudgetsPatchValue(t *testing.T) {
	cases := []struct {
		name            string
		declared, prior *botResourceBudgetsModel
		want            string // "" means not emitted
	}{
		{"undeclared, never managed", nil, nil, ""},
		{
			"balanced sends every knob, unset as null",
			budgets("balanced", i64(30), null, i64(80), null), nil,
			`{"conversation_memory_ceiling_percent":80,"conversation_memory_percent":30,"conversation_memory_target_mib":null,"mode":"balanced","user_memory_percent":null}`,
		},
		{
			"off nulls every knob, clearing stored ones in the same patch",
			budgets("off", null, null, null, null), budgets("balanced", i64(30), i64(2048), i64(80), i64(60)),
			`{"conversation_memory_ceiling_percent":null,"conversation_memory_percent":null,"conversation_memory_target_mib":null,"mode":"off","user_memory_percent":null}`,
		},
		{
			"removed block resets to balanced with fleet defaults",
			nil, budgets("off", null, null, null, null),
			`{"conversation_memory_ceiling_percent":null,"conversation_memory_percent":null,"conversation_memory_target_mib":null,"mode":null,"user_memory_percent":null}`,
		},
		{
			"unknown knob is omitted, not nulled",
			budgets("balanced", types.Int64Unknown(), null, null, null), nil,
			`{"conversation_memory_ceiling_percent":null,"conversation_memory_target_mib":null,"mode":"balanced","user_memory_percent":null}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := resourceBudgetsPatchValue(tc.declared, tc.prior)
			if tc.want == "" {
				if ok {
					t.Fatalf("emitted %s, want nothing", got)
				}
				return
			}
			if !ok || string(got) != tc.want {
				t.Fatalf("got %s (ok=%v), want %s", got, ok, tc.want)
			}
		})
	}
}

func TestBuildNativeConfigPatch_ResourceBudgets(t *testing.T) {
	declared := &botNativeConfigModel{ResourceBudgets: budgets("off", null, null, null, null)}
	m := decodePatch(t, buildNativeConfigPatchFrom(declared, nil))
	if _, ok := m["resource_budgets"]; !ok {
		t.Fatalf("declared resource_budgets not sent: %v", m)
	}

	// Kept native_config, dropped resource_budgets: reset.
	prior := &botNativeConfigModel{ResourceBudgets: budgets("off", null, null, null, null)}
	m = decodePatch(t, buildNativeConfigPatchFrom(&botNativeConfigModel{}, prior))
	rb := decodePatch(t, m["resource_budgets"])
	if string(rb["mode"]) != "null" {
		t.Fatalf("removed block must reset mode, got %s", m["resource_budgets"])
	}

	// Never managed: omitted, so the API leaves the stored value alone.
	m = decodePatch(t, buildNativeConfigPatchFrom(&botNativeConfigModel{}, &botNativeConfigModel{}))
	if _, ok := m["resource_budgets"]; ok {
		t.Fatalf("unmanaged resource_budgets sent: %s", m["resource_budgets"])
	}
}

func TestCreateNativeConfig_ResourceBudgets(t *testing.T) {
	cases := []struct {
		name string
		rb   *botResourceBudgetsModel
		want string
	}{
		{"undeclared", nil, ""},
		{
			"balanced",
			budgets("balanced", i64(30), i64(2048), null, null),
			`{"conversation_memory_ceiling_percent":null,"conversation_memory_percent":30,"conversation_memory_target_mib":2048,"mode":"balanced","user_memory_percent":null}`,
		},
		{
			"off",
			budgets("off", null, null, null, null),
			`{"conversation_memory_ceiling_percent":null,"conversation_memory_percent":null,"conversation_memory_target_mib":null,"mode":"off","user_memory_percent":null}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			patch := createNativeConfig(&botNativeConfigModel{ResourceBudgets: tc.rb})
			b, err := json.Marshal(patch)
			if err != nil {
				t.Fatal(err)
			}
			m := decodePatch(t, b)
			got, ok := m["resource_budgets"]
			if tc.want == "" {
				if ok {
					t.Fatalf("undeclared block sent: %s", got)
				}
				return
			}
			// Normalize key order.
			var norm map[string]json.RawMessage
			if err := json.Unmarshal(got, &norm); err != nil {
				t.Fatal(err)
			}
			if out, _ := json.Marshal(norm); string(out) != tc.want {
				t.Fatalf("got %s, want %s", out, tc.want)
			}
		})
	}
}

func serverBudgets(t *testing.T, raw string) *client.NativeBotConfig_ResourceBudgets {
	t.Helper()
	var rb client.NativeBotConfig_ResourceBudgets
	if err := rb.UnmarshalJSON([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	return &rb
}

func TestMapResourceBudgets(t *testing.T) {
	cases := []struct {
		name   string
		server *client.NativeBotConfig_ResourceBudgets
		want   *botResourceBudgetsModel
	}{
		{"absent reads as balanced with defaults", nil, budgets("balanced", null, null, null, null)},
		{
			"balanced with knobs",
			serverBudgets(t, `{"mode":"balanced","conversation_memory_percent":30,"conversation_memory_target_mib":2048,"conversation_memory_ceiling_percent":null,"user_memory_percent":60}`),
			budgets("balanced", i64(30), i64(2048), null, i64(60)),
		},
		{
			"missing mode reads as balanced",
			serverBudgets(t, `{"user_memory_percent":55}`),
			budgets("balanced", null, null, null, i64(55)),
		},
		{"off has no knobs", serverBudgets(t, `{"mode":"off"}`), budgets("off", null, null, null, null)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := &botResourceBudgetsModel{Mode: types.StringValue("stale"), UserMemoryPercent: i64(99)}
			mapResourceBudgets(tc.server, got)
			if *got != *tc.want {
				t.Fatalf("got %+v, want %+v", *got, *tc.want)
			}
		})
	}
}

func TestMapNativeBotConfig_UndeclaredResourceBudgetsNotPopulated(t *testing.T) {
	cfg := &botNativeConfigModel{}
	mapNativeBotConfig(&client.NativeBotConfig{ResourceBudgets: serverBudgets(t, `{"mode":"off"}`)}, cfg)
	if cfg.ResourceBudgets != nil {
		t.Fatalf("undeclared resource_budgets populated: %+v", cfg.ResourceBudgets)
	}
}

func TestValidateResourceBudgetsConfig(t *testing.T) {
	cases := []struct {
		name    string
		rb      *botResourceBudgetsModel
		wantErr string
	}{
		{"undeclared", nil, ""},
		{"balanced, no knobs", budgets("balanced", null, null, null, null), ""},
		{"off, no knobs", budgets("off", null, null, null, null), ""},
		{"off with a knob", budgets("off", null, null, null, i64(50)), "Not allowed while mode is off"},
		{"off with an unknown knob is left to apply", budgets("off", types.Int64Unknown(), null, null, null), ""},
		{"ceiling equal to percent", budgets("balanced", i64(50), null, i64(50), null), ""},
		{"ceiling below percent", budgets("balanced", i64(50), null, i64(30), null), "Ceiling below the conversation percent"},
		// The fleet defaults are the API's to apply: a lone ceiling is not
		// compared against a hardcoded default here.
		{"lone low ceiling is left to the API", budgets("balanced", null, null, i64(10), null), ""},
		{"unknown mode skips the off check", &botResourceBudgetsModel{
			Mode: types.StringUnknown(), ConversationMemoryPercent: i64(30),
			ConversationMemoryTargetMib: null, ConversationMemoryCeilingPercent: null, UserMemoryPercent: null,
		}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var diags diag.Diagnostics
			validateResourceBudgetsConfig(tc.rb, &diags)
			if tc.wantErr == "" {
				if diags.HasError() {
					t.Fatalf("unexpected error: %v", diags)
				}
				return
			}
			if !diags.HasError() || !strings.Contains(diags.Errors()[0].Summary(), tc.wantErr) {
				t.Fatalf("got %v, want error %q", diags, tc.wantErr)
			}
		})
	}
}

func TestWarnResourceBudgetsLeftInPlace(t *testing.T) {
	managed := BotResourceModel{NativeConfig: &botNativeConfigModel{ResourceBudgets: budgets("off", null, null, null, null)}}
	cases := []struct {
		name  string
		plan  BotResourceModel
		state *BotResourceModel
		warn  bool
	}{
		{"create", managed, nil, false},
		{"native_config dropped", BotResourceModel{}, &managed, true},
		{"only resource_budgets dropped resets instead", BotResourceModel{NativeConfig: &botNativeConfigModel{}}, &managed, false},
		{"never managed", BotResourceModel{}, &BotResourceModel{NativeConfig: &botNativeConfigModel{}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var diags diag.Diagnostics
			warnResourceBudgetsLeftInPlace(tc.plan, tc.state, &diags)
			if got := diags.WarningsCount() > 0; got != tc.warn {
				t.Fatalf("warned = %v, want %v (%v)", got, tc.warn, diags)
			}
		})
	}
}
