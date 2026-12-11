package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

var (
	_ resource.Resource                = (*BotWorkloadIdentityResource)(nil)
	_ resource.ResourceWithConfigure   = (*BotWorkloadIdentityResource)(nil)
	_ resource.ResourceWithImportState = (*BotWorkloadIdentityResource)(nil)
)

// Problem codes the workload-identity create endpoint refuses with. They are
// the API's stable `error_code` values (monorepo PlatDev #6356).
const (
	workloadIdentityErrBotHasDevice  = "bot_has_enrolled_device"
	workloadIdentityErrAlreadyActive = "workload_identity_already_active"
	workloadIdentityErrLimitReached  = "workload_identity_limit_reached"
	workloadIdentityErrDuplicate     = "workload_identity_duplicate_in_request"

	// workloadIdentityDefaultAudience is the audience the API assumes when a
	// create omits one. The provider sends it explicitly so the plan shows it.
	workloadIdentityDefaultAudience = "botyard"
	// workloadIdentityMaxActivePerBot is the API's per-bot cap, quoted in the
	// limit-reached diagnostic.
	workloadIdentityMaxActivePerBot = 4
)

// workloadIdentityPrintableASCII mirrors the API's rule for issuer, subject
// and audience: visible ASCII only (0x21-0x7E), because these values are
// compared byte for byte against token claims.
var workloadIdentityPrintableASCII = regexp.MustCompile(`^[\x21-\x7E]+$`)

// BotWorkloadIdentityResource registers one OIDC workload identity for a bot:
// an exact (issuer, subject, audience) tuple whose tokens the bot's runtime can
// exchange for a session instead of enrolling a device. The API has no update,
// so every argument forces replacement, and destroy revokes the identity.
type BotWorkloadIdentityResource struct{ data *providerData }

type BotWorkloadIdentityResourceModel struct {
	ID        types.String `tfsdk:"id"`
	BotSlug   types.String `tfsdk:"bot_slug"`
	BotID     types.String `tfsdk:"bot_id"`
	Issuer    types.String `tfsdk:"issuer"`
	Subject   types.String `tfsdk:"subject"`
	Audience  types.String `tfsdk:"audience"`
	CreatedAt types.String `tfsdk:"created_at"`
}

func NewBotWorkloadIdentityResource() resource.Resource { return &BotWorkloadIdentityResource{} }

func (r *BotWorkloadIdentityResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_bot_workload_identity"
}

func (r *BotWorkloadIdentityResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	printable := stringvalidator.RegexMatches(workloadIdentityPrintableASCII,
		"must contain only visible ASCII characters (no spaces, control characters or Unicode)")
	resp.Schema = schema.Schema{
		MarkdownDescription: "Registers an OIDC workload identity for a self-hosted bot: an exact `issuer`, `subject` and `audience` " +
			"that the bot's runtime can present a token for, instead of enrolling a device. " +
			"On Kubernetes this is the cluster's service-account token issuer and the runtime's service account, " +
			"so a runtime deployed with the Botyard Helm chart authenticates as the bot with no enrollment token to mint, copy or rotate.\n\n" +
			"Each resource is one identity. A bot may hold at most 4 active identities. " +
			"A bot authenticates either with an enrolled device or with workload identities, never both: " +
			"creating an identity for a bot that has an enrolled device fails until that device is revoked.\n\n" +
			"The API has no update, so changing any argument replaces the identity. " +
			"Destroying the resource revokes the identity, which ends the bot's live runtime sessions if it was the bot's last active identity. " +
			"By default Terraform revokes the old identity before registering the new one, so a replacement of a bot's only identity interrupts its runtime; " +
			"set `lifecycle { create_before_destroy = true }` to register the new identity first (the bot then briefly holds both, which counts toward the limit of 4). " +
			"An identity revoked outside Terraform is removed from state on refresh and registered again on the next apply.\n\n" +
			"**Requirements:**\n\n" +
			"- The organization must be on Botyard's self-hosted allowlist.\n" +
			"- The bot must be a self-hosted Botyard-native bot (`hosting_type = \"self_hosted\"`, `harness = \"botyard_native\"`).\n" +
			"- The provider's API key needs the **Owner** role (`bot:bot.create`) to create and revoke identities. Reading needs `bot:bot.read`.\n" +
			"- The API key must belong to a user, such as an owner's API key. Botyard refuses bot principals here: " +
			"a bot's own credentials cannot create or revoke workload identities, so Terraform must not run with a bot's key.\n" +
			"- The API key must be able to use the bot. An Owner key, which sees every bot, is recommended: Botyard lists only identities of bots " +
			"the key can use, so with a narrower key a live identity drops from state on refresh, and the next apply is refused as already registered " +
			"until you import it.\n\n" +
			"No secret is involved: the identity names a public issuer and claim values, and nothing secret is stored in state.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The workload identity ID (UUID). Use it to import the resource.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"bot_slug": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Slug of the bot the identity authenticates as. The bot must be a self-hosted Botyard-native bot (`hosting_type = \"self_hosted\"`, `harness = \"botyard_native\"`). Changing it forces replacement.",
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"bot_id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "ID of the bot the identity authenticates as, for example for the Helm chart's `workloadIdentity.botId`.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"issuer": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "OIDC issuer URL, compared exactly against the token's `iss` claim, so it is stored verbatim: " +
					"a trailing slash or a different case is a different issuer. Must be `https` with a host, an optional port from 1 to 65535, " +
					"and no query, fragment or credentials. " +
					"At most 512 characters. On EKS use `aws_eks_cluster.<name>.identity[0].oidc[0].issuer`. Changing it forces replacement.",
				Validators: []validator.String{
					stringvalidator.LengthBetween(1, 512),
					printable,
					workloadIdentityIssuerValidator{},
				},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"subject": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Expected `sub` claim, compared exactly. For a Kubernetes service account: " +
					"`system:serviceaccount:<namespace>:<name>`. At most 255 characters. Changing it forces replacement.",
				Validators:    []validator.String{stringvalidator.LengthBetween(1, 255), printable},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"audience": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Default:  stringdefault.StaticString(workloadIdentityDefaultAudience),
				MarkdownDescription: "Expected `aud` claim, compared exactly. Defaults to `botyard`, which is the audience the Botyard Helm chart " +
					"requests for its projected token. At most 255 characters. Changing it forces replacement.",
				Validators:    []validator.String{stringvalidator.LengthBetween(1, 255), printable},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"created_at": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "When the identity was registered (RFC 3339).",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

func (r *BotWorkloadIdentityResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	data, ok := req.ProviderData.(*providerData)
	if !ok {
		resp.Diagnostics.AddError("Unexpected Resource Configure Type", fmt.Sprintf("Expected *providerData, got %T.", req.ProviderData))
		return
	}
	r.data = data
}

func (r *BotWorkloadIdentityResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan BotWorkloadIdentityResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	slug := plan.BotSlug.ValueString()
	bot, found := r.getBot(ctx, slug, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if !found {
		resp.Diagnostics.AddAttributeError(path.Root("bot_slug"), "Bot not found",
			fmt.Sprintf("Botyard has no bot %q that this API key can see.", slug))
		return
	}

	audience := plan.Audience.ValueString()
	created, status, body, err := r.data.client.CreateBotWorkloadIdentities(ctx, r.data.orgID,
		[]client.WorkloadIdentityInput{{
			BotId:    bot.Id,
			Issuer:   plan.Issuer.ValueString(),
			Subject:  plan.Subject.ValueString(),
			Audience: &audience,
		}})
	if err != nil && status == 0 {
		resp.Diagnostics.AddError("Error registering bot workload identity",
			fmt.Sprintf("Registering the workload identity for bot %q failed: %s. Refresh before retrying; the identity may have been registered.", slug, err))
		return
	}
	if status != http.StatusCreated {
		addWorkloadIdentityCreateError(&resp.Diagnostics, bot, status, body)
		return
	}
	if err != nil || len(created) != 1 {
		reason := fmt.Sprintf("returned %d identities instead of one", len(created))
		if err != nil {
			reason = err.Error()
		}
		resp.Diagnostics.AddError("Unexpected response registering bot workload identity",
			fmt.Sprintf("Botyard accepted the workload identity for bot %q, but its response could not be read (%s). "+
				"Refresh before retrying; the identity may have been registered.", slug, reason))
		return
	}
	setWorkloadIdentityModel(&plan, &created[0])
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *BotWorkloadIdentityResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state BotWorkloadIdentityResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	identity := r.getIdentity(ctx, state.ID.ValueString(), &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if identity == nil {
		// Revoked (or never existed): a revoked identity never comes back, so
		// drop it and let the next apply register a new one.
		resp.State.RemoveResource(ctx)
		return
	}
	// After an import only the id is known. The bot path accepts a bot id as
	// well as a slug, so the identity's bot id recovers the slug.
	if state.BotSlug.IsNull() || state.BotSlug.ValueString() == "" || state.BotID.ValueString() != identity.BotID {
		bot, found := r.getBot(ctx, identity.BotID, &resp.Diagnostics)
		if resp.Diagnostics.HasError() {
			return
		}
		if !found {
			resp.Diagnostics.AddError("Bot not found",
				fmt.Sprintf("Workload identity %s belongs to bot %s, which this API key cannot see.", identity.WorkloadIdentityID, identity.BotID))
			return
		}
		state.BotSlug = types.StringValue(bot.Slug)
	}
	setWorkloadIdentityModel(&state, identity)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update is never called with a change: every argument forces replacement.
// It only carries the plan through, as the framework requires.
func (r *BotWorkloadIdentityResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan BotWorkloadIdentityResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *BotWorkloadIdentityResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state BotWorkloadIdentityResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	status, body, err := r.data.client.RevokeBotWorkloadIdentities(ctx, r.data.orgID, []string{id})
	if err != nil {
		resp.Diagnostics.AddError("Error revoking bot workload identity", fmt.Sprintf("Revoking workload identity %s failed: %s", id, err))
		return
	}
	switch status {
	case http.StatusOK, http.StatusNotFound:
		// Revoked now, already revoked (a no-op 200), or gone.
	case http.StatusForbidden:
		resp.Diagnostics.AddError("Not allowed to revoke bot workload identity",
			fmt.Sprintf("Botyard refused to revoke workload identity %s (HTTP 403: %s).\n\n%s",
				id, describeAPIError(body), workloadIdentityPrincipalHint))
	default:
		resp.Diagnostics.AddError("Unexpected response revoking bot workload identity",
			fmt.Sprintf("Revoke returned HTTP %d for workload identity %s: %s", status, id, describeAPIError(body)))
	}
}

func (r *BotWorkloadIdentityResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	id := strings.TrimSpace(req.ID)
	if _, err := parseUUID(id); err != nil {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Import a bot workload identity by its workload_identity_id (a UUID), got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
}

// getBot reads a bot by slug or id. found is false on 404.
func (r *BotWorkloadIdentityResource) getBot(ctx context.Context, slugOrID string, diags *diag.Diagnostics) (*client.Bot, bool) {
	out, err := r.data.client.GetBotV1OrgsOrgIdBotsBotSlugGetWithResponse(ctx, r.data.orgID, slugOrID)
	if err != nil {
		diags.AddError("Error reading bot", fmt.Sprintf("Reading bot %q failed: %s", slugOrID, err))
		return nil, false
	}
	if out.StatusCode() == http.StatusNotFound {
		return nil, false
	}
	if out.StatusCode() != http.StatusOK {
		diags.AddError("Error reading bot",
			fmt.Sprintf("Reading bot %q returned HTTP %d: %s", slugOrID, out.StatusCode(), describeAPIError(out.Body)))
		return nil, false
	}
	bot, err := client.DecodeBot(out.Body)
	if err != nil {
		diags.AddError("Error reading bot", fmt.Sprintf("Decoding bot %q failed: %s", slugOrID, err))
		return nil, false
	}
	return bot, true
}

// getIdentity reads one identity by id. nil means revoked or unknown: the list
// leaves revoked identities out, and a revoked one that comes back anyway is
// treated the same. An identity in a status this provider version does not
// model stays in state, with a warning: its shared fields are all the
// resource needs, and dropping it would make the next apply register a
// duplicate of an identity that may still be live.
func (r *BotWorkloadIdentityResource) getIdentity(ctx context.Context, id string, diags *diag.Diagnostics) *client.DecodedWorkloadIdentity {
	items, status, body, err := r.data.client.ListBotWorkloadIdentitiesByID(ctx, r.data.orgID, []string{id}, false)
	if err != nil && status == 0 {
		diags.AddError("Error reading bot workload identity", fmt.Sprintf("Reading workload identity %s failed: %s", id, err))
		return nil
	}
	if status == http.StatusNotFound {
		return nil
	}
	if status != http.StatusOK {
		diags.AddError("Error reading bot workload identity",
			fmt.Sprintf("Reading workload identity %s returned HTTP %d: %s", id, status, describeAPIError(body)))
		return nil
	}
	if err != nil {
		diags.AddError("Error reading bot workload identity", fmt.Sprintf("Decoding workload identity %s failed: %s", id, err))
		return nil
	}
	for i := range items {
		item := &items[i]
		if !strings.EqualFold(item.WorkloadIdentityID, id) {
			continue
		}
		switch item.Status {
		case client.WorkloadIdentityStatusActive:
			return item
		case client.WorkloadIdentityStatusRevoked:
			return nil
		default:
			diags.AddWarning("Unrecognized workload identity status",
				fmt.Sprintf("Workload identity %s has status %q, which this provider version does not recognize. "+
					"It is kept in state unchanged; upgrade the provider to manage it fully.", id, item.Status))
			return item
		}
	}
	return nil
}

func setWorkloadIdentityModel(m *BotWorkloadIdentityResourceModel, wi *client.DecodedWorkloadIdentity) {
	created := wi.CreatedAt
	m.ID = types.StringValue(wi.WorkloadIdentityID)
	m.BotID = types.StringValue(wi.BotID)
	m.Issuer = types.StringValue(wi.Issuer)
	m.Subject = types.StringValue(wi.Subject)
	m.Audience = types.StringValue(wi.Audience)
	m.CreatedAt = timeValue(&created)
}

// workloadIdentityPrincipalHint says who may create and revoke identities.
const workloadIdentityPrincipalHint = "Creating and revoking workload identities needs an API key with the Owner role, " +
	"in an organization on Botyard's self-hosted allowlist. Botyard refuses bot principals here " +
	"(a bot's own credentials cannot mint identities for bots), so the provider must use a user or owner API key."

// workloadIdentityProfileHint explains, for a bot that is not a self-hosted
// Botyard-native bot, why the API refuses identities for it. It returns "" for
// a bot that already has that profile.
func workloadIdentityProfileHint(bot *client.Bot) string {
	if bot == nil {
		return ""
	}
	if bot.HostingType == client.BotHostingTypeSelfHosted && bot.Harness == client.BotHarnessBotyardNative {
		return ""
	}
	return fmt.Sprintf("Workload identities are only for self-hosted Botyard-native bots "+
		"(hosting_type = \"self_hosted\", harness = \"botyard_native\"). Bot %q has hosting_type = %q and harness = %q.",
		bot.Slug, bot.HostingType, bot.Harness)
}

// addWorkloadIdentityCreateError turns a refused create into a diagnostic that
// says what to do next. Problem bodies carry the issuer and subject, which are
// not secret, so the API's detail is quoted. A refusal that is not one of the
// known conflicts leads with the bot's profile when the bot is not a
// self-hosted Botyard-native bot, because that is the usual cause.
func addWorkloadIdentityCreateError(diags *diag.Diagnostics, bot *client.Bot, status int, body []byte) {
	slug := bot.Slug
	var pd client.ProblemDetails
	_ = json.Unmarshal(body, &pd)
	detail := describeAPIError(body)
	profile := workloadIdentityProfileHint(bot)
	switch {
	case status == http.StatusConflict && pd.ErrorCode == workloadIdentityErrBotHasDevice:
		diags.AddAttributeError(path.Root("bot_slug"), "Bot already has an enrolled device",
			fmt.Sprintf("Bot %q already has an enrolled device, so Botyard refused to register a workload identity for it (HTTP 409: %s).\n\n"+
				"A bot authenticates either with an enrolled device or with workload identities, never both. "+
				"Revoke the bot's device first (data.botyard_bot_devices lists it), then apply again.", slug, detail))
	case status == http.StatusConflict && pd.ErrorCode == workloadIdentityErrAlreadyActive:
		diags.AddError("Workload identity already registered",
			fmt.Sprintf("Bot %q already has an active workload identity with this issuer, subject and audience (HTTP 409: %s).\n\n"+
				"Import it to manage it with Terraform:\n\n  terraform import <resource address> <workload_identity_id>", slug, detail))
	case status == http.StatusConflict && pd.ErrorCode == workloadIdentityErrLimitReached:
		diags.AddError("Too many workload identities",
			fmt.Sprintf("Bot %q already has %d active workload identities, the most a bot may hold (HTTP 409: %s). Revoke one first.",
				slug, workloadIdentityMaxActivePerBot, detail))
	case status == http.StatusForbidden:
		msg := fmt.Sprintf("Botyard refused to register a workload identity for bot %q (HTTP 403: %s).\n\n%s", slug, detail, workloadIdentityPrincipalHint)
		if profile != "" {
			msg += "\n\n" + profile
		}
		diags.AddError("Not allowed to register a workload identity", msg)
	case status == http.StatusNotFound:
		diags.AddAttributeError(path.Root("bot_slug"), "Bot not found",
			fmt.Sprintf("Botyard has no live bot %q that this API key can see (HTTP 404: %s).", slug, detail))
	case status >= 400 && status < 500 && profile != "" && pd.ErrorCode != workloadIdentityErrDuplicate:
		diags.AddAttributeError(path.Root("bot_slug"), "Bot cannot use workload identities",
			fmt.Sprintf("%s\n\nBotyard refused the workload identity (HTTP %d: %s).", profile, status, detail))
	case status == http.StatusUnprocessableEntity && pd.ErrorCode != workloadIdentityErrDuplicate:
		diags.AddError("Workload identity refused",
			fmt.Sprintf("Botyard refused the workload identity for bot %q (HTTP 422: %s).\n\n"+
				"The issuer must be an https URL with a host, an optional numeric port (1-65535), and no query, fragment or credentials. "+
				"The issuer, subject and audience must be visible ASCII.", slug, detail))
	default:
		diags.AddError("Unexpected response registering bot workload identity",
			fmt.Sprintf("Botyard returned HTTP %d registering a workload identity for bot %q: %s", status, slug, detail))
	}
}

// workloadIdentityIssuerValidator mirrors the API's issuer rule: an https URL
// with a host, an optional valid port, and no query, fragment or credentials. The API stays the
// authority; this only moves the common mistakes to plan time.
type workloadIdentityIssuerValidator struct{}

func (workloadIdentityIssuerValidator) Description(context.Context) string {
	return "must be an https URL with a host, an optional port from 1 to 65535, and no query, fragment or credentials"
}

func (v workloadIdentityIssuerValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (workloadIdentityIssuerValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if msg := workloadIdentityIssuerProblem(req.ConfigValue.ValueString()); msg != "" {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid workload identity issuer", msg)
	}
}

// workloadIdentityIssuerProblem returns why issuer is refused, or "".
func workloadIdentityIssuerProblem(issuer string) string {
	u, err := url.Parse(issuer)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" {
		return fmt.Sprintf("The issuer must be an https URL with a host, got %q.", issuer)
	}
	if strings.ContainsAny(issuer, "?#") {
		return fmt.Sprintf("The issuer must not have a query or fragment, got %q.", issuer)
	}
	if u.User != nil {
		return "The issuer must not carry credentials."
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return fmt.Sprintf("The issuer's port must be a number from 1 to 65535, got %q.", port)
		}
	}
	return ""
}
