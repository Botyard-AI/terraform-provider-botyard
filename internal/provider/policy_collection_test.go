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

const typedMCPKey = `"mcp_server_id":"` + policyServer + `","tool_name":"search"`
const emptyPolicy = `{"v":2,"block":[],"ask":[],"allow":[]}`
const labeledPolicy = `{"v":2,"block":[{"id":"r_00000000000000000000000001","label":"match nested","when":[{"path":["filter",0,"key"],"test":{"kind":"int"}}]}],"ask":[],"allow":[]}`

func mcpPage(doc string) string {
	return `{"bot_id":"b","policies":[{` + typedMCPKey + `,"revision":17,"fallback":"block","enabled":true,"document":` + doc + `}],"next_cursor":null}`
}

func TestPolicyCollectionPages(t *testing.T) {
	key := policyKey{"bot-1", policyServer, "search"}
	first := strings.Replace(mcpPage(emptyPolicy), `"next_cursor":null`, `"next_cursor":"more"`, 1)
	sibling := strings.Replace(first, policyServer, "00000000-0000-4000-8000-000000000002", 1)
	last := mcpPage(labeledPolicy)
	for _, tc := range []struct {
		name, first, last string
		valid             bool
	}{
		{"same tool second server", sibling, last, true},
		{"duplicate across pages", first, last, false},
		{"cursor cycle", sibling, first, false},
		{"different bot", sibling, strings.Replace(last, `"b"`, `"other"`, 1), false},
		{"missing cursor", sibling, strings.Replace(last, `,"next_cursor":null`, "", 1), false},
		{"unknown field", sibling, strings.Replace(last, `"v":2`, `"v":2,"future":true`, 1), false},
		{"unknown version", sibling, strings.Replace(last, `"v":2`, `"v":3`, 1), false},
		{"unknown test", sibling, strings.Replace(last, `"int"`, `"future"`, 1), false},
		{"wrong flag type", sibling, strings.Replace(last, `"enabled":true`, `"enabled":0`, 1), false},
		{"duplicate key", sibling, strings.Replace(last, `"next_cursor":null`, `"policies":[],"next_cursor":null`, 1), false},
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
	data := policyEndpoint(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Query().Get("inherited_limit") != "1" {
			t.Error("unexpected inherited request")
		}
		writeJSON(w, 200, `{"bot_id":"b","policies":[],"inherited":[{"tool":"send_email","revision":1}],"inherited_next_cursor":"unrelated"}`)
	})
	var d diag.Diagnostics
	got := (policyKey{"bot-1", "", "send_email"}).read(t.Context(), data, &d)
	if d.HasError() || got.row != nil || got.bot != "b" {
		t.Fatal("inherited data is not owned state")
	}
}

func TestPolicyGuardedWrites(t *testing.T) {
	key := policyKey{"bot-1", policyServer, "search"}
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
		{"wrong receipt key", 17, false, false, strings.Replace(typedMCPKey, "search", "other", 1) + `,"outcome":"saved","revision":18`, 1},
		{"stale receipt", 17, false, false, typedMCPKey + `,"outcome":"saved","revision":17`, 1},
		{"inconsistent read after save", 17, false, false, typedMCPKey + `,"outcome":"saved","revision":18`, 1},
		{"wrong delete receipt", 17, false, true, typedMCPKey + `,"outcome":"saved","revision":18`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes atomic.Int32
			data := policyEndpoint(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					writeJSON(w, 200, mcpPage(labeledPolicy))
					return
				}
				writes.Add(1)
				var req struct {
					Policies []policyFields `json:"policies"`
				}
				if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Policies) != 1 || string(req.Policies[0]["expected_revision"]) != "17" {
					t.Error("wrong revision on write")
				}
				writeJSON(w, 200, `{"bot_id":"b","policies":[{`+tc.receipt+`}]}`)
			})
			var d diag.Diagnostics
			if tc.remove {
				key.remove(t.Context(), data, tc.revision, &d)
			} else {
				var desired policyDocument
				if json.Unmarshal([]byte(emptyPolicy), &desired) != nil {
					t.Fatal("bad input")
				}
				if key.save(t.Context(), data, policyIntent{Document: desired, Fallback: "ask", Legacy: tc.legacy, Expected: &tc.revision}, &d) != nil {
					t.Fatal("unconfirmed write adopted")
				}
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
	var doc policyDocument
	if json.Unmarshal([]byte(`{"v":2,"tool":"process_start","controls":{"shells":"block","env_names":[]},"block":[],"ask":[],"allow":[{"id":"r_00000000000000000000000001","when":[{"path":["program"],"test":{"kind":"program","names":["git"]}}]},{"id":"r_00000000000000000000000002","when":[{"path":["program"],"test":{"kind":"program","names":["git"]}}]}]}`), &doc) != nil || doc.validate("process_start", true) != nil {
		t.Fatal("bad fixture")
	}
	if _, err := doc.legacyView(); err == nil {
		t.Fatal("set cannot represent duplicate rules")
	}
	if _, err := doc.object(t.Context(), types.ObjectNull(nil)); err != nil {
		t.Fatal(err)
	}
	same := doc
	same.Allow = append([]policyRule{}, doc.Allow...)
	same.Allow[0].ID, same.Allow[1].ID = "", ""
	if err := same.assignIDs(doc); err != nil || same.Allow[0].ID != doc.Allow[0].ID || same.Allow[1].ID != doc.Allow[1].ID {
		t.Fatal("unchanged duplicate group lost identity")
	}
}
