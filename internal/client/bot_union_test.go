package client

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

// botJSON builds a bot response body with the shared fields filled and the
// given harness / desired_config (desired_config omitted when empty).
func botJSON(harness, desiredConfig string) []byte {
	var b strings.Builder
	b.WriteString(`{"id":"b-1","slug":"helper","name":"Helper","org_id":"org-1",` +
		`"hosting_type":"hosted","desired_state":"running","observed_state":"running",` +
		`"auto_suspend_enabled":true,"runtime_privilege_mode":"standard",` +
		`"resources":{"items":[]},"suggestions_opt_out":true,"config_generation":3,` +
		`"created_at":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:05Z",` +
		`"last_human_activity_at":"2026-01-02T03:04:05Z"`)
	if harness != "" {
		b.WriteString(`,"harness":"` + harness + `"`)
	}
	if desiredConfig != "" {
		b.WriteString(`,"desired_config":` + desiredConfig)
	}
	b.WriteString(`}`)
	return []byte(b.String())
}

func assertCommon(t *testing.T, b *Bot) {
	t.Helper()
	if b.Id != "b-1" || b.Slug != "helper" || b.Name != "Helper" || b.OrgId != "org-1" {
		t.Errorf("identity fields: id=%q slug=%q name=%q org=%q", b.Id, b.Slug, b.Name, b.OrgId)
	}
	if b.HostingType != BotHostingTypeHosted || b.DesiredState != DesiredStateRunning {
		t.Errorf("hosting=%q desired_state=%q", b.HostingType, b.DesiredState)
	}
	if !b.AutoSuspendEnabled || b.ConfigGeneration != 3 || b.Resources == nil {
		t.Errorf("auto_suspend=%v generation=%d resources=%v", b.AutoSuspendEnabled, b.ConfigGeneration, b.Resources)
	}
	if b.SuggestionsOptOut == nil || !*b.SuggestionsOptOut {
		t.Errorf("suggestions_opt_out = %v", b.SuggestionsOptOut)
	}
}

func TestDecodeBot_OpenClaw(t *testing.T) {
	b, err := DecodeBot(botJSON("openclaw", `{"thinking_default":"high"}`))
	if err != nil {
		t.Fatal(err)
	}
	assertCommon(t, b)
	if b.Harness != BotHarnessOpenclaw {
		t.Fatalf("harness = %q", b.Harness)
	}
	oc, err := b.OpenClawDesiredConfig()
	if err != nil {
		t.Fatal(err)
	}
	if oc.ThinkingDefault == nil || string(*oc.ThinkingDefault) != "high" {
		t.Errorf("thinking_default = %v", oc.ThinkingDefault)
	}
	if _, err := b.NativeDesiredConfig(); !errors.Is(err, ErrBotVariantField) {
		t.Errorf("native config of an OpenClaw bot: err = %v, want ErrBotVariantField", err)
	}
}

func TestDecodeBot_Native(t *testing.T) {
	b, err := DecodeBot(botJSON("botyard_native", `{"model":{"model":"gpt-5.4"}}`))
	if err != nil {
		t.Fatal(err)
	}
	assertCommon(t, b)
	if b.Harness != BotHarnessBotyardNative {
		t.Fatalf("harness = %q", b.Harness)
	}
	nc, err := b.NativeDesiredConfig()
	if err != nil {
		t.Fatal(err)
	}
	if nc.Model.Model != "gpt-5.4" {
		t.Errorf("model = %+v", nc.Model)
	}
	if _, err := b.OpenClawDesiredConfig(); !errors.Is(err, ErrBotVariantField) {
		t.Errorf("OpenClaw config of a native bot: err = %v, want ErrBotVariantField", err)
	}
}

func TestDecodeBot_ClaudeCode(t *testing.T) {
	b, err := DecodeBot(botJSON("claude_code", ""))
	if err != nil {
		t.Fatal(err)
	}
	assertCommon(t, b)
	if b.Harness != BotHarnessClaudeCode {
		t.Fatalf("harness = %q", b.Harness)
	}
	for name, read := range map[string]func() error{
		"openclaw": func() error { _, err := b.OpenClawDesiredConfig(); return err },
		"native":   func() error { _, err := b.NativeDesiredConfig(); return err },
	} {
		err := read()
		var vf *BotVariantFieldError
		if !errors.As(err, &vf) || vf.Harness != BotHarnessClaudeCode || vf.Field != "desired_config" {
			t.Errorf("%s desired_config of a Claude Code bot: err = %v", name, err)
		}
	}
}

// A harness the API added after this provider shipped must not break reads of
// the fields every bot shares: that is what keeps a 1.0.x provider working in an
// org where one bot runs a newer harness.
func TestDecodeBot_UnknownHarnessReadsCommonFields(t *testing.T) {
	b, err := DecodeBot(botJSON("some_future_harness", `{"anything":{"new":1}}`))
	if err != nil {
		t.Fatalf("an unknown harness must decode: %v", err)
	}
	assertCommon(t, b)
	if b.Harness != "some_future_harness" {
		t.Errorf("raw harness not kept: %q", b.Harness)
	}
	if b.Harness.Known() {
		t.Error("Known() = true for an unknown harness")
	}
}

// Only a path that needs a variant-specific field fails on an unknown harness,
// and it fails with a clear, matchable error rather than a decode error.
func TestDecodeBot_UnknownHarnessVariantFieldErrors(t *testing.T) {
	b, err := DecodeBot(botJSON("some_future_harness", `{"thinking_default":"high"}`))
	if err != nil {
		t.Fatal(err)
	}
	for name, read := range map[string]func() error{
		"openclaw": func() error { _, err := b.OpenClawDesiredConfig(); return err },
		"native":   func() error { _, err := b.NativeDesiredConfig(); return err },
	} {
		err := read()
		var vf *BotVariantFieldError
		if !errors.As(err, &vf) {
			t.Fatalf("%s: err = %v, want *BotVariantFieldError", name, err)
		}
		if vf.Harness != "some_future_harness" || !errors.Is(err, ErrBotVariantField) {
			t.Errorf("%s: %+v", name, vf)
		}
		if msg := err.Error(); !strings.Contains(msg, `"some_future_harness"`) || !strings.Contains(msg, "desired_config") {
			t.Errorf("%s: message does not name the harness and field: %q", name, msg)
		}
	}
}

// A 2xx body that is not a bot must fail rather than decode to a zero Bot,
// whose empty id/slug a refresh would otherwise write over saved identity.
func TestDecodeBot_RejectsMalformedSuccessBody(t *testing.T) {
	for name, body := range map[string]string{
		"array":        `[1,2]`,
		"null":         `null`,
		"empty body":   ``,
		"empty object": `{}`,
		"problem":      `{"type":"about:blank","title":"Internal Server Error","status":500,"detail":"boom"}`,
		"slug, no id":  `{"slug":"helper","harness":"openclaw"}`,
		"id, no slug":  `{"id":"b-1","harness":"openclaw"}`,
	} {
		if b, err := DecodeBot([]byte(body)); err == nil {
			t.Errorf("%s: decoded %+v, want an error", name, b)
		}
	}
}

// A body without `harness` is tolerated like an unknown harness, as the
// generated BotResponse did before: shared fields decode, variant fields error.
func TestDecodeBot_MissingHarnessReadsCommonFields(t *testing.T) {
	b, err := DecodeBot(botJSON("", `{"thinking_default":"high"}`))
	if err != nil {
		t.Fatalf("a body without harness must decode its shared fields: %v", err)
	}
	assertCommon(t, b)
	_, err = b.OpenClawDesiredConfig()
	if !errors.Is(err, ErrBotVariantField) || !strings.Contains(err.Error(), "no harness") {
		t.Errorf("err = %v, want a variant-field error saying the response has no harness", err)
	}
}

// A known harness whose response lacks desired_config (or sends null) reports
// that, rather than silently mapping an empty config.
func TestDecodeBot_KnownHarnessWithoutDesiredConfig(t *testing.T) {
	for _, dc := range []string{"", "null"} {
		b, err := DecodeBot(botJSON("openclaw", dc))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := b.OpenClawDesiredConfig(); err == nil || errors.Is(err, ErrBotVariantField) {
			t.Errorf("desired_config %q: err = %v, want a missing-config error", dc, err)
		}
	}
}

// The generated from-pack named union round-trips through DecodeBotFromPack.
func TestDecodeBotFromPack(t *testing.T) {
	var u BotFromPack_Bot
	if err := json.Unmarshal(botJSON("botyard_native", `{"model":{"model":"m"}}`), &u); err != nil {
		t.Fatal(err)
	}
	b, err := DecodeBotFromPack(u)
	if err != nil {
		t.Fatal(err)
	}
	assertCommon(t, b)
	if _, err := b.NativeDesiredConfig(); err != nil {
		t.Errorf("native desired_config through DecodeBotFromPack: %v", err)
	}
}

// The typed JSON200 on a bot response is an anonymous struct with only an
// unexported field, so it can never carry data. This pins why callers decode
// Body; if a regeneration makes JSON200 readable again, revisit DecodeBot.
func TestGetBotResponse_TypedBodyIsOpaque(t *testing.T) {
	typ := reflect.TypeOf(GetBotV1OrgsOrgIdBotsBotSlugGetResponse{}.JSON200).Elem()
	for i := 0; i < typ.NumField(); i++ {
		if typ.Field(i).IsExported() {
			t.Fatalf("JSON200 now has an exported field %q: callers may no longer need DecodeBot", typ.Field(i).Name)
		}
	}
}

// BotCommon reuses ClaudeCodeBotResponse as "the fields every variant shares".
// Pin that: every BotCommon field except harness exists with the same type and
// JSON tag on the OpenClaw and native variants, and those variants add nothing
// beyond desired_config.
func TestBotCommonMatchesEveryVariant(t *testing.T) {
	common := jsonFields(reflect.TypeOf(BotCommon{}))
	delete(common, "harness")
	for _, vt := range []reflect.Type{reflect.TypeOf(OpenClawBotResponse{}), reflect.TypeOf(NativeBotResponse{})} {
		fields := jsonFields(vt)
		delete(fields, "harness")
		if _, ok := fields["desired_config"]; !ok {
			t.Errorf("%s has no desired_config", vt.Name())
		}
		delete(fields, "desired_config")
		for tag, typ := range common {
			got, ok := fields[tag]
			if !ok {
				t.Errorf("%s lacks shared field %q", vt.Name(), tag)
				continue
			}
			if got != typ {
				t.Errorf("%s.%s is %v, BotCommon has %v", vt.Name(), tag, got, typ)
			}
		}
		for tag := range fields {
			if _, ok := common[tag]; !ok {
				t.Errorf("%s has field %q that BotCommon lacks: the variants are no longer common+desired_config", vt.Name(), tag)
			}
		}
	}
}

func jsonFields(t reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := strings.Split(f.Tag.Get("json"), ",")[0]
		if tag == "" || tag == "-" {
			continue
		}
		out[tag] = f.Type
	}
	return out
}
