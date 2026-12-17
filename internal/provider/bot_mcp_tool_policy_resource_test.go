package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

const (
	policyServer = "00000000-0000-4000-8000-000000000001"
	mcpAddr      = "botyard_bot_mcp_tool_policy.example"
	settingsAddr = "botyard_bot_tool_policy_settings.example"
	policyPrefix = "/v1/orgs/org-1/bots/bot-1/"
)

type testMCPRules struct {
	Sets json.RawMessage `json:"parameter_sets"`
	Asks json.RawMessage `json:"ask_rules,omitempty"`
}

type testMCPEntry struct {
	Server   string          `json:"mcp_server_id"`
	Tool     string          `json:"tool_name"`
	Enabled  bool            `json:"enabled"`
	Fallback string          `json:"fallback"`
	Rules    testMCPRules    `json:"rules"`
	Revision int64           `json:"revision,omitempty"`
	Expected json.RawMessage `json:"expected_revision,omitempty"`
	Fit      json.RawMessage `json:"fit,omitempty"`
}

type testMCPList struct {
	Policies []testMCPEntry `json:"policies"`
}

type testPolicyAPI struct {
	mu               sync.Mutex
	stored           *testMCPEntry
	puts             []testMCPEntry
	deletes          int
	settingsWrites   int
	setting          bool
	refuse, conflict bool
}

func policyAPI(t *testing.T) (*testPolicyAPI, string) {
	t.Helper()
	a := &testPolicyAPI{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer byk_test" {
			t.Error("missing provider authentication")
		}
		if a.refuse && r.Method != "GET" {
			writeJSON(w, 403, problem(403, "forbidden", "Not allowed"))
			return
		}
		switch r.URL.Path {
		case policyPrefix + "tool-policy-settings":
			switch r.Method {
			case "GET":
			case "PUT":
				var body struct {
					Enabled *bool `json:"policy_requests_enabled"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Enabled == nil {
					t.Error("invalid settings request")
					w.WriteHeader(400)
					return
				}
				a.setting = *body.Enabled
				a.settingsWrites++
			default:
				t.Errorf("unexpected settings method %s", r.Method)
				w.WriteHeader(405)
				return
			}
			writeJSON(w, 200, fmt.Sprintf(`{"policy_requests_enabled":%t}`, a.setting))
		case policyPrefix + "mcp-tool-policies":
			if r.Method != "GET" {
				var body testMCPList
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Policies) != 1 {
					t.Error("expected one policy")
					w.WriteHeader(400)
					return
				}
				entry := body.Policies[0]
				if entry.Tool != "search" || entry.Server != policyServer {
					t.Error("wrong tool or server")
					w.WriteHeader(400)
					return
				}
				switch r.Method {
				case "PUT":
					a.puts = append(a.puts, entry)
					rev := int64(1 << 40)
					expected := "null"
					if a.stored != nil {
						rev = a.stored.Revision + 1
						expected = fmt.Sprint(a.stored.Revision)
					}
					if string(entry.Expected) != expected {
						t.Errorf("expected_revision=%s want %s", entry.Expected, expected)
					}
					if a.conflict {
						w.Header().Set("Content-Type", "application/problem+json")
						w.WriteHeader(409)
						_, _ = fmt.Fprint(w, problem(409, "tool_policy_stale", "Conflict"))
						return
					}
					if entry.Rules.Asks == nil && a.stored != nil {
						entry.Rules.Asks = a.stored.Rules.Asks
					}
					entry.Expected = nil
					entry.Revision = rev
					entry.Fit = json.RawMessage(`{"kind":"fits"}`)
					a.stored = &entry
				case "DELETE":
					a.stored = nil
					a.deletes++
				default:
					t.Error("unexpected policy method")
					w.WriteHeader(405)
					return
				}
			}
			// An identically named tool on a different server must never be selected.
			list := testMCPList{Policies: []testMCPEntry{{Server: "00000000-0000-4000-8000-000000000002", Tool: "search", Revision: 1, Fit: json.RawMessage(`{"kind":"tool_missing"}`), Fallback: "ask", Rules: testMCPRules{Sets: json.RawMessage(`[]`)}}}}
			if a.stored != nil {
				list.Policies = append(list.Policies, *a.stored)
			}
			b, err := json.Marshal(list)
			if err != nil {
				t.Error(err)
			}
			writeJSON(w, 200, string(b))
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return a, srv.URL
}

func policyProviderConfig(url string) string {
	return fmt.Sprintf(`
provider "botyard" {
 endpoint=%q
 api_key="byk_test"
 org_id="org-1"
}
`, url)
}

func mcpPolicyConfig(url, sets, extra string) string {
	return policyProviderConfig(url) + fmt.Sprintf(`
resource "botyard_bot_mcp_tool_policy" "example" {
 bot_slug="bot-1"
 mcp_server_id=%q
 tool_name="search"
 parameter_sets=%s
 %s
}
`, policyServer, sets, extra)
}

const matcherSets = `[{parameters=[
 {name="query",match={kind="any"}},
 {name="limit",required=false,match={kind="int"}},
 {name="options",match={kind="exact",value_json="{\"a\":9007199254740993,\"z\":[true,null,1.0]}"}},
 {name="type",match={kind="enum",values_json=["true","1","1.0","\"1\""]}},
 {name="category",match={kind="string_allow_list",values=["alpha","beta"],ignore_case=true}},
 {name="offset",match={kind="number_range",minimum=-2.25,maximum=1234567890123,integer_only=true}}
]}]`
const asksHCL = `ask_rules=[{when=[{name="query",when_absent=true,match={kind="exact",value_json="\"urgent\""}}]}]`

func TestBotMCPToolPolicyLifecycle(t *testing.T) {
	api, url := policyAPI(t)
	cfg := mcpPolicyConfig(url, matcherSets, asksHCL)
	omitted := mcpPolicyConfig(url, matcherSets, "")
	check := func(count int, asks string) resource.TestCheckFunc {
		return func(_ *terraform.State) error {
			api.mu.Lock()
			defer api.mu.Unlock()
			if len(api.puts) != count {
				return fmt.Errorf("got %d PUTs; want %d", len(api.puts), count)
			}
			entry := api.puts[count-1]
			if got := string(entry.Rules.Asks); got != asks && (asks == "" || !jsonEqual([]byte(got), []byte(asks))) {
				return fmt.Errorf("unexpected ask wire: %s", got)
			}
			for _, part := range []string{`9007199254740993`, `[true,null,1.0]`, `[true,1,1.0,"1"]`, `"minimum":-2.25`, `"maximum":1234567890123`, `"ignore_case":true`, `"required":false`} {
				if !strings.Contains(string(entry.Rules.Sets), part) {
					return fmt.Errorf("missing wire fragment %s in %s", part, entry.Rules.Sets)
				}
			}
			return nil
		}
	}
	resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(_ *terraform.State) error {
			api.mu.Lock()
			defer api.mu.Unlock()
			if api.stored != nil || api.deletes != 1 {
				return fmt.Errorf("policy not removed exactly once")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{Config: cfg, Check: resource.ComposeAggregateTestCheckFunc(check(1, `[{"when":[{"name":"query","when_absent":true,"match":{"kind":"exact","value":"urgent"}}]}]`), resource.TestCheckResourceAttr(mcpAddr, "id", "bot-1/"+policyServer+"/search"), resource.TestCheckResourceAttr(mcpAddr, "fit", "fits"), resource.TestCheckResourceAttr(mcpAddr, "fallback", "block"), resource.TestCheckResourceAttr(mcpAddr, "revision", "1099511627776"))},
			{ResourceName: mcpAddr, ImportState: true, ImportStateVerify: true},
			{Config: omitted, PlanOnly: true},
			{Config: mcpPolicyConfig(url, matcherSets, `fallback="allow"`), Check: resource.ComposeAggregateTestCheckFunc(check(2, ""), resource.TestCheckResourceAttr(mcpAddr, "ask_rules.#", "1"))},
			{Config: mcpPolicyConfig(url, matcherSets, `ask_rules=[]`), Check: check(3, "[]")},
			{Config: cfg, Check: resource.TestCheckResourceAttr(mcpAddr, "ask_rules.#", "1")},
			{Config: cfg, PlanOnly: true},
			{PreConfig: func() { api.mu.Lock(); defer api.mu.Unlock(); api.conflict = true }, Config: mcpPolicyConfig(url, matcherSets, `enabled=false`), ExpectError: regexp.MustCompile("MCP policy changed outside Terraform")},
		}})
}

func TestBotToolPolicySettingsLifecycle(t *testing.T) {
	api, url := policyAPI(t)
	cfg := func(v bool) string {
		return policyProviderConfig(url) + fmt.Sprintf(`
resource "botyard_bot_tool_policy_settings" "example" {
 bot_slug="bot-1"
 policy_requests_enabled=%t
}`, v)
	}
	resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(_ *terraform.State) error {
			api.mu.Lock()
			defer api.mu.Unlock()
			if !api.setting || api.settingsWrites != 2 {
				return fmt.Errorf("destroy changed setting or issued a write: value %t, writes %d", api.setting, api.settingsWrites)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{Config: cfg(true), Check: resource.TestCheckResourceAttr(settingsAddr, "policy_requests_enabled", "true")},
			{ResourceName: settingsAddr, ImportState: true, ImportStateVerify: true},
			{Config: cfg(false), Check: resource.TestCheckResourceAttr(settingsAddr, "policy_requests_enabled", "false")},
			{Config: cfg(false), PlanOnly: true},
			{PreConfig: func() { api.mu.Lock(); defer api.mu.Unlock(); api.setting = true }, Config: cfg(false), Destroy: true},
		}})
}

func TestBotMCPToolPolicyValidation(t *testing.T) {
	api, url := policyAPI(t)
	for _, tc := range []struct{ name, sets, extra, want string }{
		{"missing exact", `[{parameters=[{name="x",match={kind="exact"}}]}]`, "", "Invalid parameter matcher"},
		{"inverted range", `[{parameters=[{name="x",match={kind="number_range",minimum=5,maximum=1}}]}]`, "", "minimum must not exceed"},
		{"foreign field", `[{parameters=[{name="x",match={kind="any",values=["x"]}}]}]`, "", "Invalid parameter matcher"},
		{"duplicate name", "[]", `ask_rules=[{when=[{name="x",match={kind="any"}},{name="x",match={kind="int"}}]}]`, "Duplicate parameter name"},
		{"null exact", "[]", `ask_rules=[{when=[{name="x",match={kind="exact",value_json="null"}}]}]`, "Invalid tool policy value"},
		{"semantic duplicate", `[{parameters=[{name="x",match={kind="enum",values_json=["1.0","1e0"]}}]}]`, "", "Duplicate enum value"},
		{"enum object", `[{parameters=[{name="x",match={kind="enum",values_json=["{}"]}}]}]`, "", "Invalid tool policy value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories, Steps: []resource.TestStep{{Config: mcpPolicyConfig(url, tc.sets, tc.extra), PlanOnly: true, ExpectError: regexp.MustCompile(tc.want)}}})
		})
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.puts) != 0 {
		t.Fatal("invalid policy was written")
	}
}

func TestBotMCPToolPolicyForbidden(t *testing.T) {
	api, url := policyAPI(t)
	api.mu.Lock()
	api.refuse = true
	api.mu.Unlock()
	resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories, Steps: []resource.TestStep{{Config: mcpPolicyConfig(url, "[]", ""), ExpectError: regexp.MustCompile("HTTP 403")}}})
}

func TestMCPPolicyJSON(t *testing.T) {
	prior := types.StringValue(`{"z": [true, null, 1.0], "a":9007199254740993}`)
	got, err := preserveJSON(json.RawMessage(`{"a":9007199254740993,"z":[true,null,1.0]}`), prior)
	if err != nil || !prior.Equal(got) {
		t.Fatalf("equivalent JSON did not retain configuration: %s, %v", got, err)
	}
	for _, v := range []string{`{"z":[true,null,1],"a":9007199254740993}`, `{"z":[true,null,1.0],"a":9007199254740992}`} {
		got, err = preserveJSON(json.RawMessage(v), prior)
		if err != nil || prior.Equal(got) {
			t.Errorf("masked real drift %s: %v", v, err)
		}
	}
	for _, v := range []string{`null`, `{"x":1,"x":2}`, `[] true`, `1e1000`} {
		if checkMatchJSON(v, false) == "" {
			t.Errorf("accepted %s", v)
		}
	}
}

// Import has no configuration, but normal reads must tolerate equivalent
// reordered JSON and still surface a change to the value's type.
func TestBotMCPToolPolicyRefresh(t *testing.T) {
	api, url := policyAPI(t)
	cfg := mcpPolicyConfig(url, `[{parameters=[{name="data",match={kind="exact",value_json="{\"z\": 1.0, \"a\": null}"}}]}]`, "")
	replaceValue := func(value string) func() {
		return func() {
			api.mu.Lock()
			defer api.mu.Unlock()
			api.stored.Revision++
			api.stored.Rules.Sets = json.RawMessage(`[{"parameters":[{"name":"data","match":{"kind":"exact","value":{"a":null,"z":` + value + `}}}]}]`)
		}
	}
	resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories, Steps: []resource.TestStep{
		{Config: cfg},
		{PreConfig: replaceValue("1.0"), Config: cfg, PlanOnly: true},
		{PreConfig: replaceValue("1"), Config: cfg, PlanOnly: true, ExpectNonEmptyPlan: true},
		{Config: cfg},
		{Config: mcpPolicyConfig(url, `[{parameters=[]}]`, asksHCL)},
		{Config: mcpPolicyConfig(url, `[]`, asksHCL)},
		{Config: mcpPolicyConfig(url, `[]`, asksHCL), PlanOnly: true},
	}})
}
