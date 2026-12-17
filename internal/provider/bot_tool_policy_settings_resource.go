package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

type botPolicyClient struct{ data *providerData }

func (r *botPolicyClient) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	data, ok := req.ProviderData.(*providerData)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data", fmt.Sprintf("Expected *providerData, got %T.", req.ProviderData))
		return
	}
	r.data = data
}

func checkPolicySlug(s string) string {
	if s == "" || s == "." || s == ".." || strings.ContainsAny(s, "/\\\x00") || strings.TrimSpace(s) != s {
		return "must be a single bot slug"
	}
	return ""
}

func policyIdentity(description string, check policyValueCheck) schema.StringAttribute {
	return schema.StringAttribute{Required: true, MarkdownDescription: description,
		Validators: []validator.String{check}, PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()}}
}

func policyBotSlug() schema.StringAttribute {
	return policyIdentity("Bot slug. Changing it replaces the resource.", policyValueCheck{"a bot slug", checkPolicySlug})
}

// Keep response text out of diagnostics: a validation error can echo policy values.
func policyRequestError(action string, status int) error {
	hint := "Check the API version and the bot's policy settings."
	switch status {
	case http.StatusForbidden:
		hint = "Check plan eligibility and bot ownership. A bot cannot edit its own policies."
	case http.StatusNotFound:
		hint = "Check the bot slug and the API key's access to this organization."
	case http.StatusConflict:
		hint = "Refresh and review the plan before retrying."
	case http.StatusUnprocessableEntity:
		hint = "Check the server's current tool listing, parameter matchers and API version."
	}
	return fmt.Errorf("could not %s (HTTP %d). %s", action, status, hint)
}

type botToolPolicySettingsResource struct{ botPolicyClient }
type toolPolicySettingsModel struct {
	ID      types.String `tfsdk:"id"`
	BotSlug types.String `tfsdk:"bot_slug"`
	Enabled types.Bool   `tfsdk:"policy_requests_enabled"`
}

func NewBotToolPolicySettingsResource() resource.Resource { return &botToolPolicySettingsResource{} }
func (r *botToolPolicySettingsResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_bot_tool_policy_settings"
}

func (r *botToolPolicySettingsResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages one bot's tool-policy settings. Enabling requests lets the bot propose parameter sets for " +
			"MCP tools; a person must still approve each request. This does not grant tool access. Use one " +
			"resource per bot. Writes replace the setting without a revision check.\n\n**Destroy and " +
			"replacement** forget the old settings without changing the bot. To turn requests off, set " +
			"`policy_requests_enabled = false` and apply **before** removing the resource or changing the slug.",
		Attributes: map[string]schema.Attribute{
			"id":                      schema.StringAttribute{Computed: true, MarkdownDescription: "The bot slug."},
			"bot_slug":                policyBotSlug(),
			"policy_requests_enabled": schema.BoolAttribute{Required: true, MarkdownDescription: "Whether the bot may request additions to its MCP tool policies."},
		}}
}

func (r *botToolPolicySettingsResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if checkPolicySlug(req.ID) != "" {
		resp.Diagnostics.AddError("Invalid settings import ID", "Expected a bot slug.")
		return
	}
	resource.ImportStatePassthroughID(ctx, path.Root("bot_slug"), req, resp)
}

// A missing boolean is not confirmation of a write of false.
func checkedSettings(body []byte, settings *client.ToolPolicySettingsResponse) (bool, error) {
	var fields map[string]json.RawMessage
	if settings == nil || json.Unmarshal(body, &fields) != nil {
		return false, fmt.Errorf("missing tool-policy settings in response")
	}
	switch string(fields["policy_requests_enabled"]) {
	case "true", "false":
		return settings.PolicyRequestsEnabled, nil
	}
	return false, fmt.Errorf("missing policy_requests_enabled in response")
}

func (r *botToolPolicySettingsResource) current(ctx context.Context, slug string) (bool, bool, error) {
	res, err := r.data.client.GetToolPolicySettingsV1OrgsOrgIdBotsBotSlugToolPolicySettingsGetWithResponse(ctx, r.data.orgID, slug)
	if err != nil {
		return false, false, err
	}
	if res.StatusCode() == http.StatusNotFound {
		return false, false, nil
	}
	if res.StatusCode() != http.StatusOK {
		return false, false, policyRequestError("read tool-policy settings", res.StatusCode())
	}
	value, err := checkedSettings(res.Body, res.JSON200)
	return value, true, err
}

func (r *botToolPolicySettingsResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m toolPolicySettingsModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	value, exists, err := r.current(ctx, m.BotSlug.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Cannot read tool-policy settings", err.Error())
		return
	}
	if !exists {
		resp.State.RemoveResource(ctx)
		return
	}
	m.ID = m.BotSlug
	m.Enabled = types.BoolValue(value)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *botToolPolicySettingsResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	r.save(ctx, req.Plan, &resp.State, &resp.Diagnostics)
}

func (r *botToolPolicySettingsResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	r.save(ctx, req.Plan, &resp.State, &resp.Diagnostics)
}

func (r *botToolPolicySettingsResource) save(ctx context.Context, plan tfsdk.Plan, state *tfsdk.State, d *diag.Diagnostics) {
	var m toolPolicySettingsModel
	d.Append(plan.Get(ctx, &m)...)
	if d.HasError() {
		return
	}
	res, err := r.data.client.UpdateToolPolicySettingsV1OrgsOrgIdBotsBotSlugToolPolicySettingsPutWithResponse(ctx, r.data.orgID, m.BotSlug.ValueString(), client.ToolPolicySettingsUpdate{PolicyRequestsEnabled: m.Enabled.ValueBool()})
	if err != nil {
		d.AddError("Cannot update tool-policy settings", err.Error())
		return
	}
	if res.StatusCode() != http.StatusOK {
		d.AddError("Cannot update tool-policy settings", policyRequestError("update tool-policy settings", res.StatusCode()).Error())
		return
	}
	got, err := checkedSettings(res.Body, res.JSON200)
	if err != nil || got != m.Enabled.ValueBool() {
		d.AddError("Tool-policy settings not confirmed", "The API did not return the requested policy_requests_enabled value. Refresh before retrying.")
		return
	}
	m.ID = m.BotSlug
	d.Append(state.Set(ctx, &m)...)
}

func (r *botToolPolicySettingsResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m toolPolicySettingsModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// Never reset by PUT. There is no revision guard, and a saved plan may be stale.
	slug := m.BotSlug.ValueString()
	value, exists, err := r.current(ctx, slug)
	detail := fmt.Sprintf("Bot %q keeps policy_requests_enabled = %t. Terraform no longer manages this setting.", slug, value)
	if err != nil || !exists {
		detail = fmt.Sprintf("The current value on bot %q could not be verified. Last recorded policy_requests_enabled = %t. Terraform forgot it without writing.", slug, m.Enabled.ValueBool())
	}
	resp.Diagnostics.AddWarning("Tool-policy settings left unchanged", detail)
	resp.State.RemoveResource(ctx)
}
