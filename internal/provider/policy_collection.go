package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
	"github.com/hashicorp/terraform-plugin-framework/diag"
)

// A server always belongs to the MCP composite key. An absent server selects
// the built-in collection; never combine inherited entries with owned ones.
type policyKey struct{ slug, server, tool string }

func (k policyKey) name() string {
	if k.server != "" {
		return k.server + "/" + k.tool
	}
	return k.tool
}
func (k policyKey) builtin() string {
	if k.server != "" {
		return ""
	}
	return k.tool
}

type policyRow struct {
	Enabled  *bool          `json:"enabled"`
	Fallback string         `json:"fallback"`
	Revision int64          `json:"revision"`
	Document policyDocument `json:"document"`
}
type policySnapshot struct {
	bot string
	row *policyRow
}

func (k policyKey) response(res *http.Response, err error, action string, creating bool, d *diag.Diagnostics) []byte {
	if err != nil {
		d.AddError("Cannot reach Botyard tool policies", "Check the endpoint and network, then refresh before retrying. No request or response body is logged.")
		return nil
	}
	defer func() { _ = res.Body.Close() }()
	const maxPage = 64 << 20
	body, err := io.ReadAll(io.LimitReader(res.Body, maxPage+1))
	if err != nil || len(body) > maxPage {
		d.AddError("Incomplete policy response", "The response was unreadable or larger than 64 MiB. Refresh before retrying.")
		return nil
	}
	if res.StatusCode != http.StatusOK {
		addToolPolicyAPIError(d, action, k.slug, k.name(), res.StatusCode, body, creating)
		return nil
	}
	return body
}

func invalidPolicyResponse(d *diag.Diagnostics) {
	d.AddError("Cannot verify typed policy response", "The API did not return a complete, unambiguous typed policy result. Check that the Botyard API supports provider v2, then refresh before retrying. Do not remove state.")
}

// A second policies member, for example, could mask a real row as an
// authoritative absence. The standard struct decoder accepts duplicate keys.
func uniquePolicyJSON(dec *json.Decoder, depth int) bool {
	if depth > 256 {
		return false
	}
	first, err := dec.Token()
	if err != nil {
		return false
	}
	switch first {
	case json.Delim('{'):
		keys := map[string]bool{}
		for dec.More() {
			next, err := dec.Token()
			name, ok := next.(string)
			if err != nil || !ok || keys[name] || !uniquePolicyJSON(dec, depth+1) {
				return false
			}
			keys[name] = true
		}
	case json.Delim('['):
		for dec.More() {
			if !uniquePolicyJSON(dec, depth+1) {
				return false
			}
		}
	default:
		return true
	}
	_, err = dec.Token()
	return err == nil
}

func policyEnvelope(body []byte, keys ...string) (policyFields, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var fields policyFields
	if !uniquePolicyJSON(dec, 0) || json.Unmarshal(body, &fields) != nil || len(fields) != len(keys) {
		return nil, false
	}
	for _, key := range keys {
		if fields[key] == nil {
			return nil, false
		}
	}
	return fields, true
}

func (k policyKey) page(body []byte) (string, []policyFields, json.RawMessage, bool) {
	keys := []string{"bot_id", "policies"}
	if k.server != "" {
		keys = append(keys, "next_cursor")
	} else {
		keys = append(keys, "inherited", "inherited_next_cursor")
	}
	page, ok := policyEnvelope(body, keys...)
	var policies []policyFields
	var inherited []json.RawMessage
	bot := policyString(page["bot_id"])
	if !ok || bot == "" || json.Unmarshal(page["policies"], &policies) != nil || policies == nil {
		return "", nil, nil, false
	}
	if k.server == "" && (json.Unmarshal(page["inherited"], &inherited) != nil || inherited == nil) {
		return "", nil, nil, false
	}
	return bot, policies, page["next_cursor"], true
}

func (k policyKey) decodeRow(fields policyFields) (*policyRow, bool) {
	required := []string{"enabled", "fallback", "revision", "document"}
	if k.server != "" {
		required = append(required, "mcp_server_id", "tool_name")
	} else {
		required = append(required, "tool")
	}
	if !fields.matchKeys(required, "last_changed_by", "created_at", "updated_at", "bot_tool_policy_id", "bot_mcp_tool_policy_id") {
		return nil, false
	}
	var row policyRow
	decoder := json.NewDecoder(bytes.NewReader(fields["document"]))
	decoder.DisallowUnknownFields()
	if json.Unmarshal(fields["enabled"], &row.Enabled) != nil || row.Enabled == nil ||
		json.Unmarshal(fields["revision"], &row.Revision) != nil || row.Revision <= 0 ||
		json.Unmarshal(fields["fallback"], &row.Fallback) != nil || !oneOfStr(row.Fallback, "allow", "ask", "block") ||
		decoder.Decode(&row.Document) != nil || row.Document.validate(k.builtin(), true) != nil {
		return nil, false
	}
	return &row, true
}

func (k policyKey) read(ctx context.Context, data *providerData, d *diag.Diagnostics) policySnapshot {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var snapshot policySnapshot
	var cursor *string
	seen := map[string]bool{}
	visited := map[string]bool{}
	for {
		var res *http.Response
		var err error
		if k.server == "" {
			limit := 1
			res, err = data.client.ListBotBuiltinPoliciesV1OrgsOrgIdBotsBotSlugToolPoliciesGet(ctx, data.orgID, k.slug, &client.ListBotBuiltinPoliciesV1OrgsOrgIdBotsBotSlugToolPoliciesGetParams{InheritedLimit: &limit})
		} else {
			res, err = data.client.ListBotMcpPoliciesV1OrgsOrgIdBotsBotSlugMcpToolPoliciesGet(ctx, data.orgID, k.slug, &client.ListBotMcpPoliciesV1OrgsOrgIdBotsBotSlugMcpToolPoliciesGetParams{Cursor: cursor})
		}
		body := k.response(res, err, "read", false, d)
		if d.HasError() {
			return policySnapshot{}
		}
		bot, policies, nextRaw, ok := k.page(body)
		if !ok || snapshot.bot != "" && snapshot.bot != bot {
			invalidPolicyResponse(d)
			return policySnapshot{}
		}
		snapshot.bot = bot
		for _, fields := range policies {
			server, name := policyString(fields["mcp_server_id"]), policyString(fields["tool"])
			if k.server != "" {
				name = policyString(fields["tool_name"])
				if checkServerID(server) != "" || checkMCPToolName(name) != "" {
					invalidPolicyResponse(d)
					return policySnapshot{}
				}
			} else if server != "" || !oneOfStr(name, policedTools...) {
				invalidPolicyResponse(d)
				return policySnapshot{}
			}
			key := server + "/" + name
			if seen[key] || fields["document"] == nil {
				invalidPolicyResponse(d)
				return policySnapshot{}
			}
			seen[key] = true
			if server != k.server || name != k.tool {
				continue
			}
			row, ok := k.decodeRow(fields)
			if !ok {
				invalidPolicyResponse(d)
				return policySnapshot{}
			}
			snapshot.row = row
		}
		if k.server == "" || string(nextRaw) == "null" {
			return snapshot
		}
		next := policyString(nextRaw)
		if next == "" || len(next) > 3072 || visited[next] || len(policies) == 0 {
			invalidPolicyResponse(d)
			return policySnapshot{}
		}
		visited[next] = true
		cursor = &next
	}
}

type policyIntent struct {
	Enabled         bool
	Fallback        string
	Document        policyDocument
	Expected        *int64
	Legacy, KeepAsk bool
}

func (k policyKey) stale(d *diag.Diagnostics, creating bool) {
	addToolPolicyAPIError(d, "save", k.slug, k.name(), 409, []byte(`{"error_code":"tool_policy_stale"}`), creating)
}

// Read at the planned revision before replacing a whole document. Never
// promote a newer revision into a saved plan. A pure HCL view switch does not
// need a PUT, which would otherwise advance revision and create an audit.
func (k policyKey) save(ctx context.Context, data *providerData, intent policyIntent, d *diag.Diagnostics) *policyRow {
	before := k.read(ctx, data, d)
	if d.HasError() {
		return nil
	}
	row := before.row
	if (row == nil) != (intent.Expected == nil) || row != nil && row.Revision != *intent.Expected {
		k.stale(d, intent.Expected == nil)
		return nil
	}
	doc := intent.Document
	var old policyDocument
	if row != nil {
		old = row.Document
		if intent.Legacy {
			if _, err := old.legacyView(); err != nil {
				d.AddError("Full policy document required", errFullPolicy.Error())
				return nil
			}
		}
		if intent.KeepAsk {
			doc.Ask = slices.Clone(old.Ask)
		}
		if intent.Legacy && oneOfStr(doc.Tool, toolPolicySendEmail, toolPolicyProcessStart) {
			doc.Allow = preserveSetOrder(doc.Allow, old.Allow)
		}
		if *row.Enabled == intent.Enabled && row.Fallback == intent.Fallback && doc.equivalent(old) {
			return row
		}
	}
	// Legacy allow lists for recipients and processes are Terraform sets:
	// removing an address/program and adding another has no edit identity.
	// Retain exact matches, dropping removed members from the matching pool.
	if intent.Legacy && oneOfStr(doc.Tool, toolPolicySendEmail, toolPolicyProcessStart) {
		present := map[string]bool{}
		for _, r := range doc.Allow {
			present[r.signature(2)] = true
		}
		retained := []policyRule{}
		for _, r := range old.Allow {
			if present[r.signature(2)] {
				retained = append(retained, r)
			}
		}
		old.Allow = retained
	}
	if err := doc.assignIDs(old); err != nil {
		d.AddError("Cannot preserve policy rule identities", err.Error())
		return nil
	}
	if err := doc.validate(k.builtin(), true); err != nil {
		d.AddError("Invalid policy", err.Error())
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var res *http.Response
	var err error
	// Unmarshal the checked document into the generated union without first
	// converting its polymorphic numeric leaves to floating point.
	if k.server == "" {
		entry := client.BotBuiltinDraft{Enabled: intent.Enabled, Fallback: client.ToolPolicyFallback(intent.Fallback), ExpectedRevision: intent.Expected}
		if json.Unmarshal(policyToken(doc), &entry.Document) != nil {
			invalidPolicyResponse(d)
			return nil
		}
		res, err = data.client.PutBotBuiltinPoliciesV1OrgsOrgIdBotsBotSlugToolPoliciesPut(ctx, data.orgID, k.slug, client.BotBuiltinPutRequest{Policies: []client.BotBuiltinDraft{entry}})
	} else {
		server, parseErr := parseUUID(k.server)
		if parseErr != nil {
			invalidPolicyResponse(d)
			return nil
		}
		entry := client.BotMcpDraft{McpServerId: server, ToolName: k.tool, Enabled: intent.Enabled, Fallback: client.McpToolPolicyFallback(intent.Fallback), ExpectedRevision: intent.Expected}
		if json.Unmarshal(policyToken(doc), &entry.Document) != nil {
			invalidPolicyResponse(d)
			return nil
		}
		res, err = data.client.PutBotMcpPoliciesV1OrgsOrgIdBotsBotSlugMcpToolPoliciesPut(ctx, data.orgID, k.slug, client.BotMcpPutRequest{Policies: []client.BotMcpDraft{entry}})
	}
	body := k.response(res, err, "save", intent.Expected == nil, d)
	if d.HasError() {
		return nil
	}
	revision, ok := k.receipt(body, before.bot, false)
	if !ok || row != nil && revision <= row.Revision {
		invalidPolicyResponse(d)
		return nil
	}
	after := k.read(ctx, data, d)
	if d.HasError() {
		return nil
	}
	if after.bot != before.bot || after.row == nil || after.row.Revision != revision || *after.row.Enabled != intent.Enabled || after.row.Fallback != intent.Fallback || !doc.equivalent(after.row.Document) {
		d.AddError("Cannot confirm saved policy", fmt.Sprintf("The authorized read for %s does not match the saved receipt and policy. Refresh before retrying.", k.name()))
		return nil
	}
	return after.row
}
func (k policyKey) receipt(body []byte, bot string, deleting bool) (int64, bool) {
	receipt, ok := policyEnvelope(body, "bot_id", "policies")
	var policies []policyFields
	if !ok || policyString(receipt["bot_id"]) != bot || json.Unmarshal(receipt["policies"], &policies) != nil || len(policies) != 1 {
		return 0, false
	}
	f := policies[0]
	required := []string{"outcome"}
	if !deleting {
		required = append(required, "revision")
	}
	if k.server != "" {
		required = append(required, "mcp_server_id")
	}
	key := "tool"
	if k.server != "" {
		key = "tool_name"
	}
	if !f.matchKeys(append(required, key)) || policyString(f[key]) != k.tool || policyString(f["mcp_server_id"]) != k.server {
		return 0, false
	}
	if deleting {
		return 0, oneOfStr(policyString(f["outcome"]), "deleted", "not_found")
	}
	var revision int64
	if policyString(f["outcome"]) != "saved" || json.Unmarshal(f["revision"], &revision) != nil || revision <= 0 {
		return 0, false
	}
	return revision, true
}
func (k policyKey) remove(ctx context.Context, data *providerData, revision int64, d *diag.Diagnostics) {
	if revision <= 0 {
		d.AddError("Missing policy revision", "Refresh before deleting this policy.")
		return
	}
	before := k.read(ctx, data, d)
	if d.HasError() || before.row == nil {
		return
	}
	if before.row.Revision != revision {
		k.stale(d, false)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var res *http.Response
	var err error
	if k.server == "" {
		entry := client.BotBuiltinDelete{Tool: client.PolicedTool(k.tool), ExpectedRevision: revision}
		res, err = data.client.DeleteBotBuiltinPoliciesV1OrgsOrgIdBotsBotSlugToolPoliciesDelete(ctx, data.orgID, k.slug, client.BotBuiltinDeleteRequest{Policies: []client.BotBuiltinDelete{entry}})
	} else {
		server, parseErr := parseUUID(k.server)
		if parseErr != nil {
			invalidPolicyResponse(d)
			return
		}
		entry := client.BotMcpDelete{McpServerId: server, ToolName: k.tool, ExpectedRevision: revision}
		res, err = data.client.DeleteBotMcpPoliciesV1OrgsOrgIdBotsBotSlugMcpToolPoliciesDelete(ctx, data.orgID, k.slug, client.BotMcpDeleteRequest{Policies: []client.BotMcpDelete{entry}})
	}
	body := k.response(res, err, "delete", false, d)
	if d.HasError() {
		return
	}
	if _, ok := k.receipt(body, before.bot, true); !ok {
		invalidPolicyResponse(d)
	}
}
