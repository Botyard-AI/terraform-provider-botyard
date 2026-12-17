package provider

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

type botMCPToolPolicyResource struct{ botPolicyClient }

func NewBotMCPToolPolicyResource() resource.Resource { return &botMCPToolPolicyResource{} }
func (r *botMCPToolPolicyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_bot_mcp_tool_policy"
}

type mcpToolPolicyModel struct {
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
func (m mcpToolPolicyModel) selectPolicy(list *client.McpToolPolicyListResponse) (*client.McpToolPolicyResponse, error) {
	if list == nil || list.Policies == nil {
		return nil, fmt.Errorf("missing policy collection")
	}
	var found *client.McpToolPolicyResponse
	for i := range list.Policies {
		p := &list.Policies[i]
		if p.McpServerId == "" || p.ToolName == "" {
			return nil, fmt.Errorf("policy missing its identity")
		}
		if p.McpServerId != m.ServerID.ValueString() || p.ToolName != m.ToolName.ValueString() {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("duplicate MCP policy for %s", m.id())
		}
		if p.Revision <= 0 || p.Rules.ParameterSets == nil || !oneOfStr(string(p.Fallback), "allow", "ask", "block") {
			return nil, fmt.Errorf("incomplete policy for %s", m.id())
		}
		found = p
	}
	return found, nil
}

func (r *botMCPToolPolicyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m mcpToolPolicyModel
	d := &resp.Diagnostics
	d.Append(req.State.Get(ctx, &m)...)
	if d.HasError() {
		return
	}
	res, err := r.data.client.ListMcpToolPoliciesV1OrgsOrgIdBotsBotSlugMcpToolPoliciesGetWithResponse(ctx, r.data.orgID, m.BotSlug.ValueString())
	if err != nil {
		d.AddError("Cannot read MCP policy", err.Error())
		return
	}
	switch res.StatusCode() {
	case http.StatusNotFound:
		resp.State.RemoveResource(ctx)
		return
	case http.StatusOK:
	default:
		d.AddError("Cannot read MCP policy", policyRequestError("read MCP policies", res.StatusCode()).Error())
		return
	}
	p, err := m.selectPolicy(res.JSON200)
	if err != nil {
		d.AddError("Cannot read MCP policy", err.Error())
		return
	}
	if p == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	m.store(ctx, p, &resp.State, d)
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
	var configured types.List
	d.Append(plan.Get(ctx, &m)...)
	d.Append(config.GetAttribute(ctx, path.Root("ask_rules"), &configured)...)
	if d.HasError() {
		return
	}
	// Only configuration distinguishes an unmanaged list from a planned copy of state.
	if configured.IsNull() {
		m.AskRules = configured
	}
	if configured.IsUnknown() || m.AskRules.IsUnknown() || m.ParameterSets.IsUnknown() {
		d.AddError("Unresolved policy rules", "Resolve all policy rules before applying.")
		return
	}
	validateMCPGroups(ctx, m, d)
	if d.HasError() {
		return
	}
	rules := m.encode(ctx, d)
	if d.HasError() {
		return
	}
	server, err := parseUUID(m.ServerID.ValueString())
	if err != nil {
		d.AddError("Invalid server ID", err.Error())
		return
	}
	fb := client.McpToolPolicyFallback(m.Fallback.ValueString())
	entry := client.McpToolPolicyUpsert{McpServerId: server, ToolName: m.ToolName.ValueString(), Enabled: m.Enabled.ValueBoolPointer(), Fallback: &fb, Rules: rules, ExpectedRevision: expected}
	res, err := r.data.client.UpsertMcpToolPoliciesV1OrgsOrgIdBotsBotSlugMcpToolPoliciesPutWithResponse(ctx, r.data.orgID, m.BotSlug.ValueString(), client.McpToolPolicyUpsertRequest{Policies: []client.McpToolPolicyUpsert{entry}})
	if err != nil {
		d.AddError("Cannot save MCP policy", err.Error())
		return
	}
	if res.StatusCode() != http.StatusOK {
		if res.StatusCode() == http.StatusConflict && res.ApplicationproblemJSONDefault != nil && res.ApplicationproblemJSONDefault.ErrorCode == toolPolicyErrorCodeStale {
			if expected == nil {
				d.AddError("MCP policy already exists", "Import this policy using ID "+m.id()+" rather than overwriting it.")
			} else {
				d.AddError("MCP policy changed outside Terraform", "Refresh and review the plan before retrying. The stale update was refused.")
			}
			return
		}
		d.AddError("Cannot save MCP policy", policyRequestError("save MCP policy", res.StatusCode()).Error())
		return
	}
	p, err := m.selectPolicy(res.JSON200)
	if err != nil {
		d.AddError("Cannot confirm saved MCP policy", err.Error())
		return
	}
	if p == nil || (expected != nil && p.Revision <= *expected) {
		d.AddError("MCP policy not confirmed", "The response did not contain the saved policy with a new revision. Refresh before retrying.")
		return
	}
	m.store(ctx, p, state, d)
}

func (r *botMCPToolPolicyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m mcpToolPolicyModel
	d := &resp.Diagnostics
	d.Append(req.State.Get(ctx, &m)...)
	if d.HasError() {
		return
	}
	server, err := parseUUID(m.ServerID.ValueString())
	if err != nil {
		d.AddError("Invalid server ID", err.Error())
		return
	}
	body := client.McpToolPolicyDeleteRequest{Policies: []client.McpToolPolicyKey{{McpServerId: server, ToolName: m.ToolName.ValueString()}}}
	res, err := r.data.client.DeleteMcpToolPoliciesV1OrgsOrgIdBotsBotSlugMcpToolPoliciesDeleteWithResponse(ctx, r.data.orgID, m.BotSlug.ValueString(), body)
	if err != nil {
		d.AddError("Cannot delete MCP policy", err.Error())
		return
	}
	if res.StatusCode() != http.StatusOK && res.StatusCode() != http.StatusNotFound {
		d.AddError("Cannot delete MCP policy", policyRequestError("delete MCP policy", res.StatusCode()).Error())
	}
}

func (r *botMCPToolPolicyResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	restoreUnmanagedAskPlan(ctx, req, resp, path.Root("ask_rules"), "fit")
}
