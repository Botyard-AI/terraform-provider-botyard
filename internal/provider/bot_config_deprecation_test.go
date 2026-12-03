package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
)

// The OpenClaw `config` block on botyard_bot is deprecated ahead of its removal
// in 2.0 (Task 6353). Only the deprecation is new: the block keeps managing
// existing and imported OpenClaw bots exactly as before.

func TestBotSchema_ConfigBlockDeprecated(t *testing.T) {
	attrs := botSchema(t).Attributes

	cfg, ok := attrs["config"].(schema.SingleNestedAttribute)
	if !ok {
		t.Fatalf("botyard_bot.config is %T, want schema.SingleNestedAttribute", attrs["config"])
	}
	msg := cfg.GetDeprecationMessage()
	for _, want := range []string{"deprecated", "2.0", "native_config"} {
		if !strings.Contains(msg, want) {
			t.Errorf("config deprecation message %q must mention %q", msg, want)
		}
	}

	// native_config is the replacement and must not carry a deprecation.
	if m := attrs["native_config"].GetDeprecationMessage(); m != "" {
		t.Errorf("native_config must not be deprecated, got %q", m)
	}
}

// validateBotConfigWarnings runs ValidateResourceConfig through the real
// protocol server, the way Terraform core does on every plan, and returns the
// warnings it reports.
func validateBotConfigWarnings(t *testing.T, raw string) []*tfprotov6.Diagnostic {
	t.Helper()
	typ := botObjectType(t)
	resp, err := botProtoServer(t).ValidateResourceConfig(context.Background(), &tfprotov6.ValidateResourceConfigRequest{
		TypeName: botTypeName,
		Config:   dynamicValue(t, typ, objectFromJSON(t, typ, raw)),
	})
	if err != nil {
		t.Fatalf("ValidateResourceConfig: %v", err)
	}
	var warnings []*tfprotov6.Diagnostic
	for _, d := range resp.Diagnostics {
		if d.Severity == tfprotov6.DiagnosticSeverityWarning {
			warnings = append(warnings, d)
		}
	}
	return warnings
}

func TestBotConfig_DeclaredConfigBlockWarns(t *testing.T) {
	warnings := validateBotConfigWarnings(t, `{
		"name": "legacy",
		"config": {"system_prompt_mode": "botyard"}
	}`)
	if len(warnings) != 1 {
		t.Fatalf("want exactly one deprecation warning, got %d: %+v", len(warnings), warnings)
	}
	if !strings.Contains(warnings[0].Detail, botConfigDeprecationMessage) {
		t.Errorf("warning detail %q does not carry the deprecation message", warnings[0].Detail)
	}
}

func TestBotConfig_NoConfigBlockNoWarning(t *testing.T) {
	warnings := validateBotConfigWarnings(t, `{
		"name": "native",
		"native_config": {"model_provider": "botyard", "model_name": "m"}
	}`)
	if len(warnings) != 0 {
		t.Fatalf("a bot without `config` must not warn, got: %+v", warnings)
	}
}
