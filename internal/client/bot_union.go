package client

// Hand-written decoding for the bot response union. This file is NOT generated.
//
// Every bot endpoint (GET, PATCH, PATCH /config, create, from-pack) answers with
// a union discriminated on `harness`: OpenClawBotResponse | NativeBotResponse |
// ClaudeCodeBotResponse. oapi-codegen renders the inline response schema as an
// anonymous struct with only an unexported field, so the typed JSON200/JSON201
// on those responses carry nothing a caller can read. Decode the raw `Body`
// with DecodeBot instead (or BotFromUnion for a named union value such as
// BotFromPack_Bot).
//
// Unknown harnesses are deliberately NOT an error here. The provider contract
// freezes at 1.0, and the API can add a harness at any time: if decoding failed
// on an unknown discriminator, one new-harness bot in an org would break every
// user still on an older provider. So the shared fields always decode, the raw
// harness string is kept as is, and only a caller that needs a variant-specific
// field (desired_config) gets an error, from the accessor for that field.

import (
	"encoding/json"
	"errors"
	"fmt"
)

// BotCommon is the generated shape of the fields every harness variant shares.
//
// ClaudeCodeBotResponse is reused because it is exactly that set: the OpenClaw
// and native variants are it plus `desired_config`, and `harness` is the only
// shared field whose schema differs (a per-variant const). That equivalence is
// pinned by TestBotCommonMatchesEveryVariant, so a regeneration that gives the
// Claude Code variant a field of its own fails the test instead of silently
// leaking a variant-only field into the common view.
//
// Do not read BotCommon.Harness: it is shadowed by Bot.Harness and never set.
type BotCommon = ClaudeCodeBotResponse

// Bot is a decoded bot response of any harness.
type Bot struct {
	BotCommon

	// Harness is the raw discriminator. It may be a value this client has no
	// constant for (a harness added to the API after this provider shipped);
	// compare it against the BotHarness* constants, never assume it is one.
	Harness BotHarness `json:"harness"`

	// desiredConfig is the raw `desired_config`, or nil when the response has
	// none (Claude Code bots, and any harness this client does not model).
	desiredConfig json.RawMessage
}

// BotVariantFieldError reports that a caller asked for a field the bot's
// harness variant does not carry, or that this client does not model for it.
type BotVariantFieldError struct {
	Harness BotHarness
	Field   string
	Want    BotHarness
}

func (e *BotVariantFieldError) Error() string {
	if e.Harness == "" {
		return fmt.Sprintf("the bot response has no harness, so its %s cannot be read; "+
			"only the fields every bot shares are available", e.Field)
	}
	if e.Harness.Known() {
		return fmt.Sprintf("a %s bot has no %s %s; it is only read for %s bots",
			e.Harness, e.Want, e.Field, e.Want)
	}
	return fmt.Sprintf("bot harness %q is not one this provider version models, so its %s cannot be read; "+
		"only the fields every bot shares are available", e.Harness, e.Field)
}

// ErrBotVariantField matches every BotVariantFieldError with errors.Is.
var ErrBotVariantField = errors.New("bot variant field unavailable")

// Is lets errors.Is(err, ErrBotVariantField) match.
func (e *BotVariantFieldError) Is(target error) bool { return target == ErrBotVariantField }

// Known reports whether h is a harness this client has a variant for.
func (h BotHarness) Known() bool {
	switch h {
	case BotHarnessOpenclaw, BotHarnessBotyardNative, BotHarnessClaudeCode:
		return true
	default:
		return false
	}
}

// DecodeBot decodes a bot response body of any harness. It fails only when the
// body is not a JSON object of the shared shape. An unknown harness, or none at
// all (the API always sends one; the generated type never required it), decodes
// its shared fields and leaves Harness as found.
func DecodeBot(body []byte) (*Bot, error) {
	var b Bot
	if err := json.Unmarshal(body, &b); err != nil {
		return nil, fmt.Errorf("decoding bot response: %w", err)
	}
	var dc struct {
		DesiredConfig json.RawMessage `json:"desired_config"`
	}
	if err := json.Unmarshal(body, &dc); err != nil {
		return nil, fmt.Errorf("decoding bot response: %w", err)
	}
	if len(dc.DesiredConfig) > 0 && string(dc.DesiredConfig) != "null" {
		b.desiredConfig = dc.DesiredConfig
	}
	return &b, nil
}

// BotFromUnion decodes a generated named bot union (for example
// BotFromPack_Bot or BotCopyResponse_Bot) through its JSON form.
func BotFromUnion(u json.Marshaler) (*Bot, error) {
	raw, err := u.MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("encoding bot union: %w", err)
	}
	return DecodeBot(raw)
}

// OpenClawDesiredConfig returns the desired_config of an OpenClaw bot. Any
// other harness, known or not, returns a *BotVariantFieldError.
func (b *Bot) OpenClawDesiredConfig() (OpenClawBotConfig, error) {
	var out OpenClawBotConfig
	if err := b.variantDesiredConfig(BotHarnessOpenclaw, &out); err != nil {
		return OpenClawBotConfig{}, err
	}
	return out, nil
}

// NativeDesiredConfig returns the desired_config of a Botyard-native bot. Any
// other harness, known or not, returns a *BotVariantFieldError.
func (b *Bot) NativeDesiredConfig() (NativeBotConfig, error) {
	var out NativeBotConfig
	if err := b.variantDesiredConfig(BotHarnessBotyardNative, &out); err != nil {
		return NativeBotConfig{}, err
	}
	return out, nil
}

func (b *Bot) variantDesiredConfig(want BotHarness, out any) error {
	if b.Harness != want {
		return &BotVariantFieldError{Harness: b.Harness, Field: "desired_config", Want: want}
	}
	if b.desiredConfig == nil {
		return fmt.Errorf("the %s bot response has no desired_config", want)
	}
	if err := json.Unmarshal(b.desiredConfig, out); err != nil {
		return fmt.Errorf("decoding %s desired_config: %w", want, err)
	}
	return nil
}
