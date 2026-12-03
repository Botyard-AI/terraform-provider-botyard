package client

// Hand-written decoding for the bot response union. This file is NOT generated.
//
// Every bot endpoint (GET, PATCH, PATCH /config, create, from-pack) answers with
// a union discriminated on `harness`: OpenClawBotResponse | NativeBotResponse |
// ClaudeCodeBotResponse. oapi-codegen renders the inline response schema as an
// anonymous struct with only an unexported field, so the typed JSON200/JSON201
// on those responses carry nothing a caller can read. Decode the raw `Body`
// with DecodeBot instead (or DecodeBotFromPack for the from-pack named union).
//
// Unknown harnesses are deliberately NOT an error here. The provider contract
// freezes at 1.0, and the API can add a harness at any time: if decoding failed
// on an unknown discriminator, one new-harness bot in an org would break every
// user still on an older provider. So the shared fields always decode, the raw
// harness string is kept as is, and only a caller that needs a variant-specific
// field (desired_config) gets an error, from the accessor for that field.

import (
	"bytes"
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
//
// A success status does not make the body a bot: `null`, `{}` or a problem
// object would otherwise decode to a zero Bot and let a refresh overwrite the
// saved identity with empty strings. So the body must be an object carrying
// the shared identity (`id`, `slug`); `harness` is deliberately not required.
func DecodeBot(body []byte) (*Bot, error) {
	if trimmed := bytes.TrimSpace(body); len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("decoding bot response: the body is not a JSON object")
	}
	var b Bot
	if err := json.Unmarshal(body, &b); err != nil {
		return nil, fmt.Errorf("decoding bot response: %w", err)
	}
	if b.Id == "" || b.Slug == "" {
		return nil, errors.New("decoding bot response: the body has no bot `id` and `slug`, so it is not a bot")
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

// DecodeBotFromPack decodes the bot of a from-pack creation result, a generated
// named union, through its JSON form.
func DecodeBotFromPack(u BotFromPack_Bot) (*Bot, error) {
	raw, err := u.MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("encoding bot union: %w", err)
	}
	return DecodeBot(raw)
}

// OpenClawDesiredConfig returns the desired_config of an OpenClaw bot. Any
// other harness, known or not, returns a *BotVariantFieldError.
func (b *Bot) OpenClawDesiredConfig() (OpenClawBotConfig, error) {
	raw, err := b.variantDesiredConfig(BotHarnessOpenclaw)
	if err != nil {
		return OpenClawBotConfig{}, err
	}
	var out OpenClawBotConfig
	if err := json.Unmarshal(raw, &out); err != nil {
		return OpenClawBotConfig{}, fmt.Errorf("decoding %s desired_config: %w", BotHarnessOpenclaw, err)
	}
	return out, nil
}

// NativeDesiredConfig returns the desired_config of a Botyard-native bot. Any
// other harness, known or not, returns a *BotVariantFieldError.
func (b *Bot) NativeDesiredConfig() (NativeBotConfig, error) {
	raw, err := b.variantDesiredConfig(BotHarnessBotyardNative)
	if err != nil {
		return NativeBotConfig{}, err
	}
	var out NativeBotConfig
	if err := json.Unmarshal(raw, &out); err != nil {
		return NativeBotConfig{}, fmt.Errorf("decoding %s desired_config: %w", BotHarnessBotyardNative, err)
	}
	return out, nil
}

// variantDesiredConfig is the guard shared by the accessors: it returns the raw
// desired_config only when the bot is the wanted harness and carries one.
func (b *Bot) variantDesiredConfig(want BotHarness) (json.RawMessage, error) {
	if b.Harness != want {
		return nil, &BotVariantFieldError{Harness: b.Harness, Field: "desired_config", Want: want}
	}
	if b.desiredConfig == nil {
		return nil, fmt.Errorf("the %s bot response has no desired_config", want)
	}
	return b.desiredConfig, nil
}
