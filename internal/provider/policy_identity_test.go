package provider

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

// liveRuleIDs applies the API's rule identity contract to a test double: a
// known ID keeps its identity in any list, an unknown one is a new rule that
// gets a new ID, and a missing one is a removed rule, all in one write.
type liveRuleIDs struct {
	doc  *policyDocument
	next int
}

func (s *liveRuleIDs) fresh() string {
	s.next++
	return fmt.Sprintf("r_%026d", s.next)
}

func (s *liveRuleIDs) put(doc policyDocument, creating bool) {
	known := map[string]bool{}
	if s.doc != nil && !creating {
		for _, rules := range s.doc.groups() {
			for _, r := range rules {
				known[r.Id] = true
			}
		}
	}
	for _, rules := range doc.groups() {
		for i := range rules {
			if !known[rules[i].Id] {
				rules[i].Id = s.fresh()
			}
		}
	}
	s.doc = &doc
}

// serve puts the stored IDs on a document rebuilt from the double's own
// representation. A rule changed outside Terraform gets a new ID.
func (s *liveRuleIDs) serve(doc policyDocument) {
	for group, rules := range doc.groups() {
		var stored []client.RuleInput
		if s.doc != nil {
			stored = append(stored, s.doc.groups()[group]...)
		}
		for i := range rules {
			rules[i].Id = ""
			for j, old := range stored {
				if old.Id != "" && ruleSignature(old, group) == ruleSignature(rules[i], group) {
					rules[i].Id, stored[j].Id = old.Id, ""
					break
				}
			}
			if rules[i].Id == "" {
				rules[i].Id = s.fresh()
			}
		}
	}
	s.doc = &doc
}

// The fixtures below build valid API traffic from the generated types, so a
// contract change breaks them at compile time. Only deliberately malformed
// cases edit the encoded text.

const ruleOne, ruleTwo = "r_00000000000000000000000001", "r_00000000000000000000000002"

func pathKey(t *testing.T, key string) client.ConditionInput_Path_Item {
	t.Helper()
	var step client.ConditionInput_Path_Item
	if err := step.FromConditionInputPath0(key); err != nil {
		t.Fatal(err)
	}
	return step
}

func pathIndex(t *testing.T, index int) client.ConditionInput_Path_Item {
	t.Helper()
	var step client.ConditionInput_Path_Item
	if err := step.FromConditionInputPath1(index); err != nil {
		t.Fatal(err)
	}
	return step
}

func testCondition[T any](t *testing.T, emit func(*client.ConditionInput_Test, T) error, test T, path ...client.ConditionInput_Path_Item) client.ConditionInput {
	t.Helper()
	c := client.ConditionInput{Path: path}
	if err := emit(&c.Test, test); err != nil {
		t.Fatal(err)
	}
	return c
}

func emptyPolicy() policyDocument {
	return policyDocument{Controls: mcpControls{}, Block: []client.RuleInput{}, Ask: []client.RuleInput{}, Allow: []client.RuleInput{}}
}

// labeledPolicy cannot be expressed by the legacy attributes.
func labeledPolicy(t *testing.T) policyDocument {
	doc := emptyPolicy()
	doc.Block = []client.RuleInput{{Id: ruleOne, Label: new("match nested"), When: []client.ConditionInput{
		testCondition(t, (*client.ConditionInput_Test).FromIntTest, client.IntTest{}, pathKey(t, "filter"), pathIndex(t, 0), pathKey(t, "key"))}}}
	return doc
}

// ruleOutputs converts rules to the response type, which has the same wire form.
func ruleOutputs(t *testing.T, rules []client.RuleInput) []client.RuleOutput {
	t.Helper()
	out := []client.RuleOutput{}
	if err := json.Unmarshal(policyToken(rules), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

var policySavedAt = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func mcpEntry(t *testing.T, server string, revision int64, doc policyDocument) client.BotMcpEntry {
	t.Helper()
	id, err := parseUUID(server)
	if err != nil {
		t.Fatal(err)
	}
	return client.BotMcpEntry{
		BotMcpToolPolicyId: "policy-1", McpServerId: id, ToolName: "search", Revision: revision, Enabled: true, Fallback: client.McpToolPolicyFallbackBlock,
		CreatedAt: policySavedAt, UpdatedAt: policySavedAt, LastChangedBy: &client.PolicyChangedBy{ActorId: "key-1", ActorType: client.ActorTypeApiKey},
		Document: client.McpPolicyDocumentOutput{V: client.McpPolicyDocumentOutputVN2, Block: ruleOutputs(t, doc.Block), Ask: ruleOutputs(t, doc.Ask), Allow: ruleOutputs(t, doc.Allow)},
	}
}

func mcpPage(bot string, next *string, entries ...client.BotMcpEntry) string {
	return string(policyToken(client.BotMcpPage{BotId: bot, NextCursor: next, Policies: append([]client.BotMcpEntry{}, entries...)}))
}

func mcpSaved(t *testing.T, bot, tool string, revision int64) string {
	t.Helper()
	id, err := parseUUID(policyServer)
	if err != nil {
		t.Fatal(err)
	}
	return string(policyToken(client.BotMcpSaveReceipt{BotId: bot, Policies: []client.BotMcpSaved{{McpServerId: id, ToolName: tool, Outcome: client.BotMcpSavedOutcomeSaved, Revision: revision}}}))
}

func mcpDeleted(t *testing.T, bot string) string {
	t.Helper()
	id, err := parseUUID(policyServer)
	if err != nil {
		t.Fatal(err)
	}
	return string(policyToken(client.BotMcpDeleteReceipt{BotId: bot, Policies: []client.BotMcpDeleted{{McpServerId: id, ToolName: "search", Outcome: client.BotMcpDeletedOutcomeDeleted}}}))
}

func builtinEntry(t *testing.T, enabled bool, fallback string, revision int64, doc policyDocument) client.BotBuiltinEntry {
	t.Helper()
	entry := client.BotBuiltinEntry{
		BotToolPolicyId: "policy-1", Tool: client.PolicedTool(doc.tool()), Revision: revision, Enabled: enabled, Fallback: client.ToolPolicyFallback(fallback),
		CreatedAt: policySavedAt, UpdatedAt: policySavedAt, LastChangedBy: &client.PolicyChangedBy{ActorId: "key-1", ActorType: client.ActorTypeApiKey},
	}
	block, ask, allow := ruleOutputs(t, doc.Block), ruleOutputs(t, doc.Ask), ruleOutputs(t, doc.Allow)
	var err error
	switch c := doc.Controls.(type) {
	case sendEmailControls:
		err = entry.Document.FromSendEmailPolicyDocumentOutput(client.SendEmailPolicyDocumentOutput{V: client.SendEmailPolicyDocumentOutputVN2, Controls: c.SendEmailControls, Block: block, Ask: ask, Allow: allow})
	case sudoExecControls:
		err = entry.Document.FromSudoExecPolicyDocumentOutput(client.SudoExecPolicyDocumentOutput{V: client.SudoExecPolicyDocumentOutputVN2, Controls: c.SudoExecControls, Block: block, Ask: ask, Allow: allow})
	case processStartControls:
		err = entry.Document.FromProcessStartPolicyDocumentOutput(client.ProcessStartPolicyDocumentOutput{V: client.ProcessStartPolicyDocumentOutputVN2, Controls: c.ProcessStartControls, Block: block, Ask: ask, Allow: allow})
	default:
		t.Fatalf("no built-in document for %T", c)
	}
	if err != nil {
		t.Fatal(err)
	}
	return entry
}

// sentBuiltin decodes the document of a PUT entry by its own discriminator.
func sentBuiltin(raw json.RawMessage) (policyDocument, error) {
	var union client.BotBuiltinDraft_Document
	if err := union.UnmarshalJSON(raw); err != nil {
		return policyDocument{}, err
	}
	tool, err := union.Discriminator()
	if err != nil || tool == "" {
		return policyDocument{}, errInvalidDocument
	}
	return storedDocument(tool, raw)
}
