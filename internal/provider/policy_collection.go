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
	Enabled  bool
	Fallback string
	Revision int64
	Document policyDocument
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

// decodePolicyBody decodes a complete response into its generated type.
func decodePolicyBody[T any](body []byte) (T, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if !uniquePolicyJSON(dec, 0) {
		var none T
		return none, errInvalidDocument
	}
	return decodePolicy[T](body, true)
}

// policyEntry is one owned row of either collection. The document stays raw
// until the row turns out to be the managed one.
type policyEntry struct {
	server, tool string
	row          policyRow
	document     json.RawMessage
}

func (k policyKey) page(body []byte) (bot string, entries []policyEntry, next *string, err error) {
	if k.server == "" {
		page, err := decodePolicyBody[client.BotBuiltinPage](body)
		if err != nil {
			return "", nil, nil, err
		}
		for _, p := range page.Policies {
			document, err := p.Document.MarshalJSON()
			if err != nil || !oneOfStr(string(p.Tool), policedTools...) {
				return "", nil, nil, errInvalidDocument
			}
			entries = append(entries, policyEntry{tool: string(p.Tool), row: policyRow{Enabled: p.Enabled, Fallback: string(p.Fallback), Revision: p.Revision}, document: document})
		}
		return page.BotId, entries, nil, nil
	}
	page, err := decodePolicyBody[client.BotMcpPage](body)
	if err != nil {
		return "", nil, nil, err
	}
	// The generated MCP document is a plain struct, which would silently drop
	// a field this provider does not know. Keep its text for the strict check.
	var raw struct {
		Policies []struct {
			Document json.RawMessage `json:"document"`
		} `json:"policies"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return "", nil, nil, err
	}
	for i, p := range page.Policies {
		if checkMCPToolName(p.ToolName) != "" {
			return "", nil, nil, errInvalidDocument
		}
		entries = append(entries, policyEntry{server: p.McpServerId.String(), tool: p.ToolName, row: policyRow{Enabled: p.Enabled, Fallback: string(p.Fallback), Revision: p.Revision}, document: raw.Policies[i].Document})
	}
	return page.BotId, entries, page.NextCursor, nil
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
		bot, entries, next, err := k.page(body)
		if err != nil || bot == "" || snapshot.bot != "" && snapshot.bot != bot {
			invalidPolicyResponse(d)
			return policySnapshot{}
		}
		snapshot.bot = bot
		for _, entry := range entries {
			key := entry.server + "/" + entry.tool
			if seen[key] {
				invalidPolicyResponse(d)
				return policySnapshot{}
			}
			seen[key] = true
			if entry.server != k.server || entry.tool != k.tool {
				continue
			}
			row := entry.row
			row.Document, err = storedDocument(k.builtin(), entry.document)
			if err != nil || row.Revision <= 0 || !oneOfStr(row.Fallback, "allow", "ask", "block") {
				invalidPolicyResponse(d)
				return policySnapshot{}
			}
			snapshot.row = &row
		}
		if next == nil {
			return snapshot
		}
		if *next == "" || len(*next) > 3072 || visited[*next] || len(entries) == 0 {
			invalidPolicyResponse(d)
			return policySnapshot{}
		}
		visited[*next] = true
		cursor = next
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
		if intent.Legacy && oneOfStr(doc.tool(), toolPolicySendEmail, toolPolicyProcessStart) {
			doc.Allow = preserveSetOrder(doc.Allow, old.Allow)
		}
		if row.Enabled == intent.Enabled && row.Fallback == intent.Fallback && doc.equivalent(old) {
			return row
		}
	}
	if err := doc.assignIDs(old); err != nil {
		d.AddError("Cannot preserve policy rule identities", err.Error())
		return nil
	}
	if err := doc.validate(true); err != nil || doc.tool() != k.builtin() {
		d.AddError("Invalid policy", errInvalidDocument.Error())
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var res *http.Response
	var err error
	if k.server == "" {
		document, draftErr := doc.builtinDraft()
		if draftErr != nil {
			d.AddError("Invalid policy", errInvalidDocument.Error())
			return nil
		}
		entry := client.BotBuiltinDraft{Document: document, Enabled: intent.Enabled, Fallback: client.ToolPolicyFallback(intent.Fallback), ExpectedRevision: intent.Expected}
		res, err = data.client.PutBotBuiltinPoliciesV1OrgsOrgIdBotsBotSlugToolPoliciesPut(ctx, data.orgID, k.slug, client.BotBuiltinPutRequest{Policies: []client.BotBuiltinDraft{entry}})
	} else {
		server, parseErr := parseUUID(k.server)
		if parseErr != nil {
			d.AddError("Invalid policy", parseErr.Error())
			return nil
		}
		entry := client.BotMcpDraft{McpServerId: server, ToolName: k.tool, Document: doc.mcpDraft(), Enabled: intent.Enabled, Fallback: client.McpToolPolicyFallback(intent.Fallback), ExpectedRevision: intent.Expected}
		res, err = data.client.PutBotMcpPoliciesV1OrgsOrgIdBotsBotSlugMcpToolPoliciesPut(ctx, data.orgID, k.slug, client.BotMcpPutRequest{Policies: []client.BotMcpDraft{entry}})
	}
	body := k.response(res, err, "save", intent.Expected == nil, d)
	if d.HasError() {
		return nil
	}
	revision, ok := k.saved(body, before.bot)
	if !ok || row != nil && revision <= row.Revision {
		invalidPolicyResponse(d)
		return nil
	}
	after := k.read(ctx, data, d)
	if d.HasError() {
		return nil
	}
	if after.bot != before.bot || after.row == nil || after.row.Revision != revision || after.row.Enabled != intent.Enabled || after.row.Fallback != intent.Fallback || !doc.equivalent(after.row.Document) {
		d.AddError("Cannot confirm saved policy", fmt.Sprintf("The authorized read for %s does not match the saved receipt and policy. Refresh before retrying.", k.name()))
		return nil
	}
	return after.row
}

// saved returns the new revision if the receipt covers exactly this policy.
func (k policyKey) saved(body []byte, bot string) (int64, bool) {
	if k.server == "" {
		receipt, err := decodePolicyBody[client.BotBuiltinSaveReceipt](body)
		if err != nil || receipt.BotId != bot || len(receipt.Policies) != 1 {
			return 0, false
		}
		p := receipt.Policies[0]
		return p.Revision, string(p.Tool) == k.tool && p.Outcome == client.OrgToolPolicySavedOutcomeSaved && p.Revision > 0
	}
	receipt, err := decodePolicyBody[client.BotMcpSaveReceipt](body)
	if err != nil || receipt.BotId != bot || len(receipt.Policies) != 1 {
		return 0, false
	}
	p := receipt.Policies[0]
	return p.Revision, p.McpServerId.String() == k.server && p.ToolName == k.tool && p.Outcome == client.BotMcpSavedOutcomeSaved && p.Revision > 0
}

// deleted reports whether the receipt covers exactly this policy.
func (k policyKey) deleted(body []byte, bot string) bool {
	if k.server == "" {
		receipt, err := decodePolicyBody[client.BotBuiltinDeleteReceipt](body)
		if err != nil || receipt.BotId != bot || len(receipt.Policies) != 1 {
			return false
		}
		p := receipt.Policies[0]
		return string(p.Tool) == k.tool && (p.Outcome == client.OrgToolPolicyDeleteResultOutcomeDeleted || p.Outcome == client.OrgToolPolicyDeleteResultOutcomeNotFound)
	}
	receipt, err := decodePolicyBody[client.BotMcpDeleteReceipt](body)
	if err != nil || receipt.BotId != bot || len(receipt.Policies) != 1 {
		return false
	}
	p := receipt.Policies[0]
	return p.McpServerId.String() == k.server && p.ToolName == k.tool && (p.Outcome == client.BotMcpDeletedOutcomeDeleted || p.Outcome == client.BotMcpDeletedOutcomeNotFound)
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
			d.AddError("Invalid policy", parseErr.Error())
			return
		}
		entry := client.BotMcpDelete{McpServerId: server, ToolName: k.tool, ExpectedRevision: revision}
		res, err = data.client.DeleteBotMcpPoliciesV1OrgsOrgIdBotsBotSlugMcpToolPoliciesDelete(ctx, data.orgID, k.slug, client.BotMcpDeleteRequest{Policies: []client.BotMcpDelete{entry}})
	}
	body := k.response(res, err, "delete", false, d)
	if d.HasError() {
		return
	}
	if !k.deleted(body, before.bot) {
		invalidPolicyResponse(d)
	}
}
