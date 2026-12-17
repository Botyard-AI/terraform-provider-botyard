package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

func TestToolPolicySettingsDestroyWarning(t *testing.T) {
	// The bot changed after the plan was saved. Warn with the live value,
	// not the old value in state, and never write to the settings endpoint.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != policyPrefix+"tool-policy-settings" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		writeJSON(w, http.StatusOK, `{"policy_requests_enabled":true}`)
	}))
	defer srv.Close()
	c, err := client.NewClientWithResponses(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	r := &botToolPolicySettingsResource{botPolicyClient{data: &providerData{client: c, orgID: "org-1"}}}
	var schema resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &schema)
	state := tfsdk.State{Schema: schema.Schema}
	if d := state.Set(ctx, toolPolicySettingsModel{ID: types.StringValue("bot-1"), BotSlug: types.StringValue("bot-1"), Enabled: types.BoolValue(false)}); d.HasError() {
		t.Fatal(d)
	}
	resp := resource.DeleteResponse{State: state}
	r.Delete(ctx, resource.DeleteRequest{State: state}, &resp)
	if !resp.State.Raw.IsNull() || resp.Diagnostics.HasError() || resp.Diagnostics.WarningsCount() != 1 || !strings.Contains(resp.Diagnostics[0].Detail(), "policy_requests_enabled = true") {
		t.Fatalf("expected state removal with live-value warning: %v", resp.Diagnostics)
	}
}

func TestToolPolicySettingsMissingFalse(t *testing.T) {
	for _, body := range []string{`{}`, `{"policy_requests_enabled":null}`} {
		if _, err := checkedSettings([]byte(body), &client.ToolPolicySettingsResponse{}); err == nil {
			t.Error("accepted missing setting as false")
		}
	}
}

func TestMCPPolicyMalformedResponses(t *testing.T) {
	m := mcpToolPolicyModel{ServerID: types.StringValue(policyServer), ToolName: types.StringValue("search")}
	p := client.McpToolPolicyResponse{McpServerId: policyServer, ToolName: "search", Revision: 1, Fallback: client.McpToolPolicyFallbackBlock, Rules: client.McpToolParameterRulesOutput{ParameterSets: []client.McpParameterSetOutput{}}}
	for _, list := range []*client.McpToolPolicyListResponse{nil, {}, {Policies: []client.McpToolPolicyResponse{{}}}, {Policies: []client.McpToolPolicyResponse{p, p}}} {
		if _, err := m.selectPolicy(list); err == nil {
			t.Error("accepted malformed or ambiguous collection")
		}
	}
	if got, err := m.selectPolicy(&client.McpToolPolicyListResponse{Policies: []client.McpToolPolicyResponse{}}); got != nil || err != nil {
		t.Error("empty list should indicate absence")
	}
}
