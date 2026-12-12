package provider

import (
	"context"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

// `inbound_bot_messaging` on botyard_bot: "Who can message this bot"
// (platform-development #6545, epic #6543; the API side is #4413).
//
// `any_bot` (the default) lets every bot in the organization message the bot;
// `member_bots` admits only the bots on its member list (owners and members),
// plus a bot answering, once, a message this bot sent it with reply_to. It
// governs bots only: which people may use the bot is `access`.
//
// Every BotResponse carries the value, so refresh reads it from the bot GET
// with no extra request. It is written with `PUT /bots/{slug}/inbound-bot-
// messaging {"inbound_bot_messaging": ...}`, which answers with the full bot
// and, like the suggestions opt-out, is gated by require_bot_owner: an API key
// passes only on bots it created.
//
// Optional+Computed with UseStateForUnknown, like suggestions_opt_out: when
// omitted Terraform reads the value and leaves it alone; when declared, drift
// made in the app is planned back. The PUT is sent only when the declared value
// differs from what the server holds, so restating the current value (including
// `any_bot` on a new bot) costs nothing.
//
// An API older than the setting sends no `inbound_bot_messaging` (the
// generated field then decodes to ""). It is read as `any_bot`, which is
// exactly how such an API behaves: every bot may message every bot. Reading it
// as null instead would leave an omitted attribute planning "(known after
// apply)" forever, since UseStateForUnknown does not copy a null. Declaring
// `member_bots` against such an API fails with the PUT's 404, whose diagnostic
// says the API may predate the setting.

const inboundBotMessagingAttr = "inbound_bot_messaging"

func inboundBotMessagingSchemaAttribute() schema.StringAttribute {
	return schema.StringAttribute{
		Optional: true,
		Computed: true,
		MarkdownDescription: "Which other bots may message this bot (\"Who can message this bot\" in the Botyard app). " +
			"`any_bot` (the default for new bots) lets every bot in the organization message it; `member_bots` admits " +
			"only the bots on its member list (owners and members), plus a bot answering, once and in the same " +
			"conversation, a message this bot sent it with `reply_to`. It governs bots only: which people may use the " +
			"bot is `access`. When omitted, Terraform reads the current value and leaves it alone.\n\n" +
			"Changing it requires bot ownership, and an API key owns only the bots it created. On a bot created in " +
			"the Botyard app or with another key, Terraform reads the setting but changing it fails with a " +
			"\"Not the bot's owner\" error.",
		Validators:    []validator.String{stringvalidator.OneOf(client.BotInboundMessagingUpdateInboundBotMessagingValues...)},
		PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
	}
}

// keepConfirmedInbound returns the value to record after a write whose
// response is b: the response's own value when it carries one, otherwise
// confirmed. Mid-rollout, a PATCH can be answered by an API older than the
// setting; its silence says nothing about a value the PUT already confirmed,
// and reading it as any_bot would make Terraform reject the apply as an
// inconsistent result after both writes had happened.
func keepConfirmedInbound(b *client.Bot, confirmed types.String) types.String {
	if b != nil && b.InboundBotMessaging != "" {
		return types.StringValue(string(b.InboundBotMessaging))
	}
	if known(confirmed) {
		return confirmed
	}
	return inboundBotMessagingFromBot(b)
}

// inboundBotMessagingFromBot returns the setting a bot response carries. A
// response without it (an API older than the setting) reads as `any_bot`.
func inboundBotMessagingFromBot(b *client.Bot) types.String {
	if b == nil || b.InboundBotMessaging == "" {
		return types.StringValue(string(client.BotInboundMessagingAnyBot))
	}
	return types.StringValue(string(b.InboundBotMessaging))
}

// writeInboundBotMessaging PUTs the setting and returns the bot the API
// answers with. A 403 from the owner gate gets the "Not the bot's owner"
// diagnostic; any other failure adds an error and returns ok=false.
//
// A 200 is a success only when the bot it returns holds the requested value.
// The route exists only on APIs that carry the field, so a response without
// it, or with another value, is not a confirmation: reading it as any_bot
// (as a read of an older API does) would record a write nobody confirmed.
func (r *BotResource) writeInboundBotMessaging(ctx context.Context, slug, value string, diags *diag.Diagnostics) (*client.Bot, bool) {
	attr := path.Root(inboundBotMessagingAttr)
	apiResp, err := r.data.client.SetBotInboundBotMessagingV1OrgsOrgIdBotsBotSlugInboundBotMessagingPutWithResponse(
		ctx, r.data.orgID, slug, client.BotInboundMessagingUpdate{InboundBotMessaging: client.BotInboundMessaging(value)})
	if err != nil {
		diags.AddAttributeError(attr, "Error setting who can message the bot", err.Error())
		return nil, false
	}
	if apiResp.JSON200 != nil {
		updated, ok := decodeBotResponse(apiResp.Body, "Inbound bot messaging update", diags)
		if !ok {
			return nil, false
		}
		if got := string(updated.InboundBotMessaging); got != value {
			held := fmt.Sprintf("holds %q", got)
			if got == "" {
				held = "carries no inbound_bot_messaging field"
			}
			diags.AddAttributeError(attr, "Unconfirmed change to who can message the bot",
				fmt.Sprintf("PUT inbound-bot-messaging on bot %q answered HTTP %d, but the bot it returned %s instead of %q. "+
					"No later step of this apply ran, and the saved value is kept, so the next plan tries again.",
					slug, apiResp.StatusCode(), held, value))
			return nil, false
		}
		return updated, true
	}
	switch apiResp.StatusCode() {
	case http.StatusForbidden:
		addBotOwnerForbiddenError(diags, attr, slug, apiResp.Body)
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		diags.AddAttributeError(attr, "Unexpected response setting who can message the bot",
			fmt.Sprintf("PUT inbound-bot-messaging returned HTTP %d: %s\n\nIf the bot %q exists, the Botyard API may "+
				"be older than this setting; it needs the release that added PUT /bots/{bot_slug}/inbound-bot-messaging.",
				apiResp.StatusCode(), describeAPIError(apiResp.Body), slug))
	default:
		diags.AddAttributeError(attr, "Unexpected response setting who can message the bot",
			fmt.Sprintf("PUT inbound-bot-messaging returned HTTP %d: %s", apiResp.StatusCode(), describeAPIError(apiResp.Body)))
	}
	return nil, false
}

// applyInboundBotMessaging writes a declared setting the server does not hold
// yet and returns the bot to map state from: the PUT's response, or current
// when nothing was sent. An omitted (unknown) or unchanged value sends
// nothing. On failure it returns current and ok=false, so a create still
// records the bot as the server holds it.
func (r *BotResource) applyInboundBotMessaging(ctx context.Context, planned types.String, current *client.Bot, diags *diag.Diagnostics) (*client.Bot, bool) {
	if !known(planned) {
		return current, true
	}
	if inboundBotMessagingFromBot(current).Equal(planned) {
		return current, true
	}
	updated, ok := r.writeInboundBotMessaging(ctx, current.Slug, planned.ValueString(), diags)
	if !ok {
		return current, false
	}
	return updated, true
}

// applyInboundBotMessagingOnUpdate writes the setting only when the plan
// changes it from the saved state, and returns the value to checkpoint.
func (r *BotResource) applyInboundBotMessagingOnUpdate(ctx context.Context, slug string, planned, prior types.String, diags *diag.Diagnostics) (types.String, bool) {
	if !known(planned) || planned.Equal(prior) {
		return prior, true
	}
	updated, ok := r.writeInboundBotMessaging(ctx, slug, planned.ValueString(), diags)
	if !ok {
		return prior, false
	}
	return inboundBotMessagingFromBot(updated), true
}
