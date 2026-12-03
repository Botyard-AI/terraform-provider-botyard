package provider

import (
	"encoding/json"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

func minimalHostPolicyModel() *botHostPolicyModel {
	return &botHostPolicyModel{
		ServiceOwner:     types.StringValue("native"),
		Enabled:          stringsToSet([]string{"read", "exec"}),
		Root:             types.StringNull(),
		AllowSudo:        types.BoolValue(false),
		SudoExecutables:  emptyStringSet(),
		ChildOomScoreAdj: types.Int64Null(),
	}
}

// The whole object goes on the wire, unset nullable scalars as explicit null.
// An unset browser is omitted, never sent as `browser: null`.
func TestHostPolicyWire_WholeObject(t *testing.T) {
	w := hostPolicyWire(minimalHostPolicyModel())
	raw, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"root":                "null",
		"child_oom_score_adj": "null",
		"service_owner":       `"native"`,
		"allow_sudo":          "false",
		"sudo_executables":    "[]",
	}
	for k, v := range want {
		if string(got[k]) != v {
			t.Errorf("%s = %s, want %s (body %s)", k, got[k], v, raw)
		}
	}
	if _, ok := got["enabled"]; !ok {
		t.Errorf("enabled missing from %s", raw)
	}
	if b, ok := got["browser"]; ok {
		t.Errorf("unset browser must be omitted, got browser = %s (body %s)", b, raw)
	}
}

func TestHostPolicyWire_Browser(t *testing.T) {
	m := minimalHostPolicyModel()
	m.Browser = &botHostBrowserModel{
		Executable:       types.StringValue("/opt/chrome/chrome"),
		MmapShim:         types.StringNull(),
		LibraryPath:      emptyStringList(),
		CacheDir:         types.StringNull(),
		Display:          types.StringNull(),
		AllowUnsandboxed: types.BoolNull(),
		View: &botHostBrowserViewModel{
			Xvfb: types.StringValue("/x"), X11vnc: types.StringValue("/v"),
			Websockify: types.StringValue("/w"), Novnc: types.StringValue("/n"),
			Display: types.StringNull(), VncPort: types.Int64Value(5901), WebPort: types.Int64Null(),
		},
	}
	raw, err := json.Marshal(hostPolicyWire(m))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Browser map[string]json.RawMessage `json:"browser"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if string(got.Browser["library_path"]) != "[]" {
		t.Errorf("browser.library_path = %s, want [] (body %s)", got.Browser["library_path"], raw)
	}
	for _, k := range []string{"helper", "allow_unsandboxed"} {
		if v, ok := got.Browser[k]; ok {
			t.Errorf("unset browser.%s must be omitted, got %s (body %s)", k, v, raw)
		}
	}
	var view map[string]json.RawMessage
	if err := json.Unmarshal(got.Browser["view"], &view); err != nil {
		t.Fatal(err)
	}
	if string(view["vnc_port"]) != "5901" || string(view["web_port"]) != "null" {
		t.Errorf("view = %s", got.Browser["view"])
	}
}

func TestHostPolicyPatchValue(t *testing.T) {
	declared := minimalHostPolicyModel()
	if v, ok := hostPolicyPatchValue(declared, nil); !ok || v.IsNull() || !v.IsSpecified() {
		t.Errorf("declared: ok=%v null=%v", ok, v.IsNull())
	}
	if v, ok := hostPolicyPatchValue(nil, declared); !ok || !v.IsNull() {
		t.Errorf("removed: ok=%v null=%v, want explicit null", ok, v.IsNull())
	}
	if _, ok := hostPolicyPatchValue(nil, nil); ok {
		t.Error("never managed: sent, want omitted")
	}
}

func TestMapHostPolicy(t *testing.T) {
	if mapHostPolicy(nil) != nil {
		t.Fatal("nil policy must map to nil")
	}
	// A sparse server policy: defaults the API may leave out read back as
	// the schema defaults, and duplicate members collapse into the set.
	var hp client.HostPolicy
	if err := json.Unmarshal([]byte(`{"enabled":["read","read","exec"]}`), &hp); err != nil {
		t.Fatal(err)
	}
	m := mapHostPolicy(&hp)
	if !m.ServiceOwner.IsNull() || !m.Root.IsNull() || !m.ChildOomScoreAdj.IsNull() || m.Browser != nil {
		t.Errorf("unset fields not null: %+v", m)
	}
	if m.AllowSudo.ValueBool() || len(m.SudoExecutables.Elements()) != 0 {
		t.Errorf("defaults: allow_sudo=%v sudo_executables=%v", m.AllowSudo, m.SudoExecutables)
	}
	if len(m.Enabled.Elements()) != 2 {
		t.Errorf("enabled = %v, want 2 members", m.Enabled)
	}
	// Round trip: model -> wire -> model is stable.
	back := mapHostPolicy(ptr(hostPolicyWire(m)))
	if !back.Enabled.Equal(m.Enabled) || !back.SudoExecutables.Equal(m.SudoExecutables) || back.Browser != nil {
		t.Errorf("round trip changed the policy: %+v -> %+v", m, back)
	}
}

func TestValidateHostPolicyHosting(t *testing.T) {
	withPolicy := func(hosting types.String) BotResourceModel {
		return BotResourceModel{HostingType: hosting, NativeConfig: &botNativeConfigModel{HostPolicy: minimalHostPolicyModel()}}
	}
	for name, tc := range map[string]struct {
		m       BotResourceModel
		wantErr bool
	}{
		"hosted":      {withPolicy(types.StringValue("hosted")), true},
		"self_hosted": {withPolicy(types.StringValue("self_hosted")), false},
		"unknown":     {withPolicy(types.StringUnknown()), false},
		"no policy":   {BotResourceModel{HostingType: types.StringValue("hosted")}, false},
	} {
		var diags diag.Diagnostics
		validateHostPolicyHosting(tc.m, &diags)
		if diags.HasError() != tc.wantErr {
			t.Errorf("%s: error = %v, want %v (%v)", name, diags.HasError(), tc.wantErr, diags)
		}
	}
}

func TestWarnHostPolicyLeftInPlace(t *testing.T) {
	state := &BotResourceModel{NativeConfig: &botNativeConfigModel{HostPolicy: minimalHostPolicyModel()}}
	var diags diag.Diagnostics
	warnHostPolicyLeftInPlace(BotResourceModel{}, state, &diags)
	if diags.WarningsCount() != 1 {
		t.Errorf("native_config removed: %d warnings, want 1", diags.WarningsCount())
	}
	diags = nil
	warnHostPolicyLeftInPlace(BotResourceModel{NativeConfig: &botNativeConfigModel{}}, state, &diags)
	if len(diags) != 0 {
		t.Errorf("host_policy removed inside native_config: %v, want nothing (it is cleared)", diags)
	}
}

func ptr[T any](v T) *T { return &v }
