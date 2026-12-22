package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

func policyEndpoint(t *testing.T, handler http.HandlerFunc) *providerData {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c, err := client.NewClientWithResponses(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &providerData{client: c, orgID: "org-1"}
}

const otherServer = "00000000-0000-4000-8000-000000000002"

func TestPolicyCollectionPages(t *testing.T) {
	key := policyKey{"bot-1", policyServer, "search"}
	next := new("more")
	first := mcpPage("b", next, mcpEntry(t, policyServer, 17, emptyPolicy()))
	sibling := mcpPage("b", next, mcpEntry(t, otherServer, 17, emptyPolicy()))
	row := mcpEntry(t, policyServer, 17, labeledPolicy(t))
	last := mcpPage("b", nil, row)
	broken := func(old, with string) string {
		if strings.Count(last, old) != 1 {
			t.Fatalf("%s does not occur once in %s", old, last)
		}
		return strings.Replace(last, old, with, 1)
	}
	for _, tc := range []struct {
		name, first, last string
		valid             bool
	}{
		{"same tool second server", sibling, last, true},
		{"duplicate across pages", first, last, false},
		{"cursor cycle", sibling, first, false},
		{"newer document in a sibling", strings.Replace(sibling, `"v":2`, `"v":3,"future":true`, 1), last, true},
		{"different bot", sibling, mcpPage("other", nil, row), false},
		{"missing cursor", sibling, broken(`"next_cursor":null,`, ""), false},
		{"unknown field", sibling, broken(`"v":2`, `"v":2,"future":true`), false},
		{"unknown version", sibling, broken(`"v":2`, `"v":3`), false},
		{"unknown test", sibling, broken(`"int"`, `"future"`), false},
		{"unknown test field", sibling, broken(`{"kind":"int"}`, `{"kind":"int","future":true}`), false},
		{"unknown condition field", sibling, broken(`"quant":null`, `"quant":null,"future":true`), false},
		{"missing nullable field", sibling, broken(`"quant":null,`, ""), false},
		{"null rules", sibling, broken(`"ask":[]`, `"ask":null`), false},
		{"fractional path step", sibling, broken(`["filter",0,"key"]`, `["filter",0.5,"key"]`), false},
		{"wrong flag type", sibling, broken(`"enabled":true`, `"enabled":0`), false},
		{"wrong server type", sibling, broken(`"`+policyServer+`"`, `7`), false},
		{"duplicate key", sibling, broken(`"next_cursor":null`, `"policies":[],"next_cursor":null`), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads atomic.Int32
			data := policyEndpoint(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != policyPrefix+"mcp-tool-policies" {
					t.Error("unexpected request")
				}
				switch reads.Add(1) {
				case 1:
					writeJSON(w, 200, tc.first)
				case 2:
					if r.URL.Query().Get("cursor") != "more" {
						t.Error("missing cursor")
					}
					writeJSON(w, 200, tc.last)
				default:
					t.Error("unbounded cursor")
					w.WriteHeader(400)
				}
			})
			var d diag.Diagnostics
			got := key.read(t.Context(), data, &d)
			if reads.Load() != 2 || d.HasError() == tc.valid || (got.row != nil) != tc.valid {
				t.Fatal("wrong pagination or absence result")
			}
		})
	}
}

func TestPolicyIgnoresInherited(t *testing.T) {
	doc := emptyPolicy()
	doc.Tool, doc.SendEmail = toolPolicySendEmail, &client.SendEmailControls{CheckedHeaders: []client.EmailHeader{client.EmailHeaderTo}}
	owned := builtinEntry(t, true, "ask", 1, doc)
	policy := client.OrgToolPolicyResponse{OrgToolPolicyId: "policy-2", Tool: owned.Tool, Revision: 1, Enabled: true, Fallback: owned.Fallback, CreatedAt: policySavedAt, UpdatedAt: policySavedAt}
	page := client.BotBuiltinPage{BotId: "b", Policies: []client.BotBuiltinEntry{}, Inherited: make([]client.BotBuiltinPage_Inherited_Item, 1), InheritedNextCursor: new("unrelated")}
	if json.Unmarshal(policyToken(owned.Document), &policy.Document) != nil || page.Inherited[0].FromInheritedOrgPolicy(client.InheritedOrgPolicy{Level: client.InheritedOrgPolicyLevelOrg, Name: "Example", OrgId: "org-1", Policy: policy}) != nil {
		t.Fatal("bad fixture")
	}
	data := policyEndpoint(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Query().Get("inherited_limit") != "1" {
			t.Error("unexpected inherited request")
		}
		writeJSON(w, 200, string(policyToken(page)))
	})
	var d diag.Diagnostics
	got := (policyKey{"bot-1", "", "send_email"}).read(t.Context(), data, &d)
	if d.HasError() || got.row != nil || got.bot != "b" {
		t.Fatal("inherited data is not owned state")
	}
}

func TestPolicyGuardedWrites(t *testing.T) {
	key := policyKey{"bot-1", policyServer, "search"}
	page := mcpPage("b", nil, mcpEntry(t, policyServer, 17, labeledPolicy(t)))
	for _, tc := range []struct {
		name           string
		revision       int64
		legacy, remove bool
		receipt        string
		writes         int32
	}{
		{"stale update", 16, false, false, "", 0},
		{"stale destroy", 16, false, true, "", 0},
		{"cannot drop label", 17, true, false, "", 0},
		{"wrong receipt key", 17, false, false, mcpSaved(t, "b", "other", 18), 1},
		{"wrong receipt bot", 17, false, false, mcpSaved(t, "other", "search", 18), 1},
		{"stale receipt", 17, false, false, mcpSaved(t, "b", "search", 17), 1},
		{"inconsistent read after save", 17, false, false, mcpSaved(t, "b", "search", 18), 1},
		{"wrong delete receipt", 17, false, true, mcpSaved(t, "b", "search", 18), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes atomic.Int32
			data := policyEndpoint(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					writeJSON(w, 200, page)
					return
				}
				writes.Add(1)
				// Updates and deletes both carry the revision in the same place.
				var req struct {
					Policies []struct {
						Expected int64 `json:"expected_revision"`
					} `json:"policies"`
				}
				if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Policies) != 1 || req.Policies[0].Expected != 17 {
					t.Error("wrong revision on write")
				}
				writeJSON(w, 200, tc.receipt)
			})
			var d diag.Diagnostics
			if tc.remove {
				key.remove(t.Context(), data, tc.revision, &d)
			} else if key.save(t.Context(), data, policyIntent{Document: emptyPolicy(), Fallback: "ask", Legacy: tc.legacy, Expected: &tc.revision}, &d) != nil {
				t.Fatal("unconfirmed write adopted")
			}
			if !d.HasError() || writes.Load() != tc.writes {
				t.Fatal("expected refusal without retries")
			}
		})
	}
}

func TestPolicyUpgradeDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		status        int
		code, summary string
	}{
		{422, "tool_policy_needs_newer_editor", "Full policy document required"},
		{422, "tool_policy_stale", "Invalid tool policy"},
		{409, "tool_policy_unreadable", "Unreadable policy"},
		{409, "tool_policy_stale", "MCP policy changed outside Terraform"},
		{404, "not_found", "Bot not found"},
	} {
		t.Run(fmt.Sprint(tc.status, tc.code), func(t *testing.T) {
			var d diag.Diagnostics
			addToolPolicyAPIError(&d, "save", "bot-1", policyServer+"/search", tc.status, []byte(problem(tc.status, tc.code, "PRIVATE_TEST_MARKER")), false)
			if len(d) != 1 || d[0].Summary() != tc.summary || strings.Contains(d[0].Detail(), "PRIVATE_TEST_MARKER") {
				t.Fatal("unexpected or unredacted diagnostic")
			}
		})
	}
}

func TestPolicySetProjection(t *testing.T) {
	git := []client.ConditionInput{testCondition(t, (*client.ConditionInput_Test).FromProgramTest, client.ProgramTest{Names: []string{"git"}}, "program")}
	doc := emptyPolicy()
	doc.Tool, doc.ProcessStart = toolPolicyProcessStart, &client.ProcessStartControls{Shells: client.ShellsControlBlock, EnvNames: []string{}}
	doc.Allow = []client.RuleInput{{Id: ruleOne, When: git}, {Id: ruleTwo, When: git}}
	if doc.validate(true) != nil {
		t.Fatal("bad fixture")
	}
	if _, err := doc.legacyView(); err == nil {
		t.Fatal("set cannot represent duplicate rules")
	}
	if _, err := doc.object(t.Context(), types.ObjectNull(nil)); err != nil {
		t.Fatal(err)
	}
	same := doc
	same.Allow = append([]client.RuleInput{}, doc.Allow...)
	same.Allow[0].Id, same.Allow[1].Id = "", ""
	if err := same.assignIDs(doc); err != nil || same.Allow[0].Id != doc.Allow[0].Id || same.Allow[1].Id != doc.Allow[1].Id {
		t.Fatal("unchanged duplicate group lost identity")
	}
}
