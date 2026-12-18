package provider

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/policyview"
)

type botMCPToolPolicyResource struct{ botPolicyClient }

func NewBotMCPToolPolicyResource() resource.Resource { return &botMCPToolPolicyResource{} }
func (r *botMCPToolPolicyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_bot_mcp_tool_policy"
}

type mcpToolPolicyModel struct {
	Document      types.Object `tfsdk:"document"`
	ID            types.String `tfsdk:"id"`
	BotSlug       types.String `tfsdk:"bot_slug"`
	ServerID      types.String `tfsdk:"mcp_server_id"`
	ToolName      types.String `tfsdk:"tool_name"`
	Enabled       types.Bool   `tfsdk:"enabled"`
	Fallback      types.String `tfsdk:"fallback"`
	ParameterSets types.List   `tfsdk:"parameter_sets"`
	AskRules      types.List   `tfsdk:"ask_rules"`
	Revision      types.Int64  `tfsdk:"revision"`
	Fit           types.String `tfsdk:"fit"`
}

func (m mcpToolPolicyModel) id() string {
	return m.BotSlug.ValueString() + "/" + m.ServerID.ValueString() + "/" + m.ToolName.ValueString()
}

func (r *botMCPToolPolicyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts := strings.SplitN(req.ID, "/", 3)
	if len(parts) != 3 || checkPolicySlug(parts[0]) != "" || checkServerID(parts[1]) != "" || checkMCPToolName(parts[2]) != "" {
		resp.Diagnostics.AddError("Invalid MCP policy import ID", "Expected <bot_slug>/<mcp_server_id>/<tool_name> with a canonical server UUID.")
		return
	}
	for i, k := range []string{"bot_slug", "mcp_server_id", "tool_name"} {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(k), parts[i])...)
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

// A collection response may contain the same tool on several servers.
// A malformed response must never be treated as an authoritative absence.
func (m mcpToolPolicyModel) key() policyKey {
	return policyKey{slug: m.BotSlug.ValueString(), server: m.ServerID.ValueString(), tool: m.ToolName.ValueString()}
}
func (r *botMCPToolPolicyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m mcpToolPolicyModel
	d := &resp.Diagnostics
	d.Append(req.State.Get(ctx, &m)...)
	if d.HasError() {
		return
	}
	snapshot := m.key().read(ctx, r.data, d)
	if d.HasError() {
		return
	}
	if snapshot.row == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	m.refresh(ctx, snapshot.row, &resp.State, d)
}
func (m *mcpToolPolicyModel) refresh(ctx context.Context, row *policyRow, state *tfsdk.State, d *diag.Diagnostics) {
	raw, err := row.Document.legacyView()
	if m.Document.IsNull() && err == nil {
		p := policyview.McpToolPolicyResponse{Enabled: *row.Enabled, Revision: row.Revision, Fallback: policyview.McpToolPolicyFallback(row.Fallback)}
		if json.Unmarshal(raw, &p.Rules) != nil {
			invalidPolicyResponse(d)
			return
		}
		m.store(ctx, &p, state, d)
		return
	}
	m.Document, err = row.Document.object(ctx, m.Document)
	if err != nil {
		d.AddError("Cannot decode typed policy", err.Error())
		return
	}
	m.ParameterSets = types.ListNull(mcpGroups(false).NestedObject.Type())
	m.AskRules = types.ListNull(mcpGroups(true).NestedObject.Type())
	m.ID = types.StringValue(m.id())
	m.Revision = types.Int64Value(row.Revision)
	m.Enabled = types.BoolValue(*row.Enabled)
	m.Fit = types.StringNull()
	m.Fallback = types.StringValue(row.Fallback)
	d.Append(state.Set(ctx, m)...)
}

func (r *botMCPToolPolicyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	r.save(ctx, req.Config, req.Plan, nil, &resp.State, &resp.Diagnostics)
}

func (r *botMCPToolPolicyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var revision types.Int64
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("revision"), &revision)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if revision.IsUnknown() || revision.IsNull() || revision.ValueInt64() <= 0 {
		resp.Diagnostics.AddError("Missing MCP policy revision", "Refresh before updating the policy.")
		return
	}
	r.save(ctx, req.Config, req.Plan, revision.ValueInt64Pointer(), &resp.State, &resp.Diagnostics)
}

func (r *botMCPToolPolicyResource) save(ctx context.Context, config tfsdk.Config, plan tfsdk.Plan, expected *int64, state *tfsdk.State, d *diag.Diagnostics) {
	var m mcpToolPolicyModel
	var raw mcpToolPolicyModel
	d.Append(plan.Get(ctx, &m)...)
	d.Append(config.Get(ctx, &raw)...)
	if d.HasError() {
		return
	}
	validateMCPGroups(ctx, raw, d)
	if d.HasError() {
		return
	}
	intent := policyIntent{Enabled: m.Enabled.ValueBool(), Fallback: m.Fallback.ValueString(), Expected: expected, Legacy: m.Document.IsNull()}
	var err error
	if intent.Legacy {
		if raw.AskRules.IsNull() {
			m.AskRules = raw.AskRules
			intent.KeepAsk = true
		}
		if raw.AskRules.IsUnknown() || m.AskRules.IsUnknown() || m.ParameterSets.IsUnknown() {
			d.AddError("Unresolved policy rules", "Resolve policy rules before applying.")
			return
		}
		rules := m.encode(ctx, d)
		if d.HasError() {
			return
		}
		intent.Document, err = fromPolicyView(policyToken(rules))
	} else {
		intent.Document, err = configuredDocument(m.Document, "")
	}
	if err != nil {
		d.AddError("Invalid policy document", err.Error())
		return
	}
	row := m.key().save(ctx, r.data, intent, d)
	if !d.HasError() {
		m.refresh(ctx, row, state, d)
	}
}
func (r *botMCPToolPolicyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m mcpToolPolicyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if !resp.Diagnostics.HasError() {
		m.key().remove(ctx, r.data, m.Revision.ValueInt64(), &resp.Diagnostics)
	}
}

func (r *botMCPToolPolicyResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	if planPolicyDocument(ctx, req, resp) {
		return
	}
	restoreUnmanagedAskPlan(ctx, req, resp, path.Root("ask_rules"), "fit")
}
