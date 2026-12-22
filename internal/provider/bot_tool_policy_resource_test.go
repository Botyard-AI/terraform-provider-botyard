package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
	"github.com/Botyard-AI/terraform-provider-botyard/internal/policyview"
)

const toolPolicyPath = "/v1/orgs/org-1/bots/bot-1/tool-policies"

// fakeToolPolicyAPI is a stateful fake of /bots/{slug}/tool-policies that
// enforces the API's optimistic concurrency (expected_revision) and answers
// in the API’s canonical shape: ordered rules with server-assigned IDs
// and every defaulted field present, as pydantic dumps it.
type fakeToolPolicyAPI struct {
	mu       sync.Mutex
	policies map[string]*fakeToolPolicy
	assigned map[string]bool
	rev      int64
	ids      map[string]*liveRuleIDs

	puts    []map[string]json.RawMessage // each PUT's single policy entry, as sent
	deletes [][]string

	upgrade      bool // every route: 403 upgrade_required
	forbidWrites bool // PUT/DELETE: 403 forbidden (not the bot's owner)
	raceNextPut  bool // someone else saves just before the next PUT lands
	legacy       bool // isolated pre-6819 API for the published-provider seed step only
}

type fakeToolPolicy struct {
	enabled  bool
	fallback string
	rules    map[string]any
	revision int64
}

func newFakeToolPolicyAPI(t *testing.T) (*fakeToolPolicyAPI, *httptest.Server) {
	t.Helper()
	a := &fakeToolPolicyAPI{
		policies: map[string]*fakeToolPolicy{},
		ids:      map[string]*liveRuleIDs{toolPolicySendEmail: {}, toolPolicySudoExec: {}, toolPolicyProcessStart: {}},
		assigned: map[string]bool{toolPolicySendEmail: true, toolPolicySudoExec: true},
	}
	srv := httptest.NewServer(http.HandlerFunc(a.handle(t)))
	t.Cleanup(srv.Close)
	return a, srv
}

func problem(status int, code, title string) string {
	return fmt.Sprintf(`{"type":"https://docs.botyard.io/problems/%s","title":%q,"status":%d,"detail":%q,"instance":%q,"error_code":%q}`,
		code, title, status, title+".", toolPolicyPath, code)
}

func (a *fakeToolPolicyAPI) handle(t *testing.T) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if got := r.Header.Get("Authorization"); got != "Bearer byk_test" {
			t.Errorf("Authorization = %q", got)
		}
		if r.URL.Path != toolPolicyPath {
			writeJSON(w, http.StatusNotFound, problem(404, "not_found", "Bot not found"))
			return
		}
		if a.upgrade {
			writeJSON(w, http.StatusForbidden, problem(403, "upgrade_required", "Tool policies require the enterprise plan"))
			return
		}
		if a.forbidWrites && r.Method != http.MethodGet {
			writeJSON(w, http.StatusForbidden, problem(403, "forbidden", "Only the bot's owner can change it"))
			return
		}
		switch r.Method {
		case http.MethodGet:
		case http.MethodPut:
			var req struct {
				Policies []map[string]json.RawMessage `json:"policies"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Policies) != 1 {
				t.Errorf("PUT body: %v (%d policies)", err, len(req.Policies))
				writeJSON(w, http.StatusUnprocessableEntity, problem(422, "validation_error", "Bad body"))
				return
			}
			entry := req.Policies[0]
			if !a.legacy {
				var doc policyDocument
				if entry["rules"] != nil || json.Unmarshal(entry["document"], &doc) != nil || doc.validate(doc.Tool, true) != nil {
					t.Error("expected a typed policy")
					w.WriteHeader(422)
					return
				}
				rules, err := doc.legacyView()
				if err != nil {
					t.Error(err)
					w.WriteHeader(422)
					return
				}
				entry["rules"] = rules // retain the legacy projection for HCL regression assertions
			}
			a.puts = append(a.puts, entry)
			if _, ok := entry["expected_revision"]; !ok {
				t.Errorf("PUT entry has no expected_revision key: %v", entry)
			}
			var p struct {
				Enabled          bool           `json:"enabled"`
				Fallback         string         `json:"fallback"`
				Rules            map[string]any `json:"rules"`
				ExpectedRevision *int64         `json:"expected_revision"`
			}
			raw, _ := json.Marshal(entry)
			_ = json.Unmarshal(raw, &p)
			tool, _ := p.Rules["tool"].(string)
			if a.raceNextPut {
				a.raceNextPut = false
				if cur := a.policies[tool]; cur != nil {
					a.rev++
					cur.revision = a.rev
				}
			}
			cur := a.policies[tool]
			if (p.ExpectedRevision == nil) != (cur == nil) || (cur != nil && *p.ExpectedRevision != cur.revision) {
				writeJSON(w, http.StatusConflict, problem(409, "tool_policy_stale", "Tool policy changed since it was read"))
				return
			}
			if !a.legacy {
				var doc policyDocument
				if json.Unmarshal(entry["document"], &doc) != nil || !a.ids[tool].put(doc, cur == nil) {
					t.Error("the API refuses a write that adds and removes rule IDs")
					writeJSON(w, 422, problem(422, "validation_error", "Ambiguous rule identity"))
					return
				}
			}
			// Mirror keep_unsent_ask_rules, including a stored empty list on create.
			key := map[string]string{"send_email": "ask_rules", "sudo_exec": "ask_commands", "process_start": "ask_programs"}[tool]
			if _, ok := p.Rules[key]; !ok {
				p.Rules[key] = json.RawMessage(`[]`)
				if cur != nil && cur.rules[key] != nil {
					p.Rules[key] = cur.rules[key]
				}
			}
			a.rev++
			a.policies[tool] = &fakeToolPolicy{
				enabled: p.Enabled, fallback: p.Fallback, rules: canonicalRules(p.Rules), revision: a.rev,
			}
			if !a.legacy {
				writeJSON(w, 200, fmt.Sprintf(`{"bot_id":"bot-id","policies":[{"tool":%q,"outcome":"saved","revision":%d}]}`, tool, a.rev))
				return
			}
		case http.MethodDelete:
			var req client.BotBuiltinDeleteRequest
			if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Policies) != 1 {
				t.Error("invalid delete")
				w.WriteHeader(400)
				return
			}
			item := req.Policies[0]
			tool := string(item.Tool)
			if old := a.policies[tool]; old == nil || item.ExpectedRevision != old.revision {
				t.Error("unguarded delete")
				w.WriteHeader(409)
				return
			}
			a.deletes = append(a.deletes, []string{tool})
			delete(a.policies, tool)
			writeJSON(w, 200, fmt.Sprintf(`{"bot_id":"bot-id","policies":[{"tool":%q,"outcome":"deleted"}]}`, tool))
			return
		default:
			t.Errorf("unexpected method %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, a.listBody())
	}
}

// canonicalRules mimics the API's stored form: defaulted fields present, preserving order.
func canonicalRules(rules map[string]any) map[string]any {
	switch rules["tool"] {
	case toolPolicySendEmail:
		if _, ok := rules["max_recipients"]; !ok {
			rules["max_recipients"] = nil
		}
	case toolPolicySudoExec:
		cmds, _ := rules["commands"].([]any)
		for _, c := range cmds {
			cmd := c.(map[string]any)
			for k, v := range map[string]any{"forbidden_flags": []any{}, "max_args": nil} {
				if _, ok := cmd[k]; !ok {
					cmd[k] = v
				}
			}
			args := cmd["args"].(map[string]any)
			if _, ok := args["then_glob"]; !ok && args["kind"] == sudoArgsSubcommand {
				args["then_glob"] = nil
			}
		}
	}
	return rules
}

func (a *fakeToolPolicyAPI) listBody() string {
	tools := make([]string, 0, len(a.policies))
	for tool := range a.policies {
		tools = append(tools, tool)
	}
	sort.Strings(tools)
	policies := []map[string]any{}
	for _, tool := range tools {
		p := a.policies[tool]
		status := "enabled"
		switch {
		case !p.enabled:
			status = "off"
		case !a.assigned[tool]:
			status = "paused"
		}
		rules := p.rules
		if !a.legacy {
			doc, err := fromPolicyView(policyToken(rules))
			if err != nil {
				panic(err)
			}
			a.ids[tool].serve(doc)
			policies = append(policies, map[string]any{"tool": tool, "enabled": p.enabled, "fallback": p.fallback, "document": doc, "revision": p.revision})
			continue
		}
		policies = append(policies, map[string]any{
			"tool": tool, "status": status, "enabled": p.enabled, "fallback": p.fallback, "rules": rules,
			"revision": p.revision, "updated_by_actor_type": "api_key", "updated_by_actor_id": "key-1",
			"created_at": "2026-12-01T00:00:00Z", "updated_at": "2026-12-01T00:00:00Z", "recent_decisions": nil,
		})
	}
	if !a.legacy {
		return string(policyToken(map[string]any{"bot_id": "bot-id", "policies": policies, "inherited": []any{}, "inherited_next_cursor": nil}))
	}
	states := []map[string]any{}
	for _, tool := range policedTools {
		fb := "block"
		if tool == toolPolicySendEmail {
			fb = "ask"
		}
		states = append(states, map[string]any{"tool": tool, "assigned": a.assigned[tool], "default_fallback": fb})
	}
	b, _ := json.Marshal(map[string]any{"policies": policies, "tools": states})
	return string(b)
}

// mutate changes a stored policy outside Terraform, as "Always allow" on an
// approval card does, and bumps its revision.
func (a *fakeToolPolicyAPI) mutate(tool string, f func(p *fakeToolPolicy)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rev++
	p := a.policies[tool]
	f(p)
	p.revision = a.rev
}

func (a *fakeToolPolicyAPI) set(f func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f()
}

// wantLastPut checks the last PUT's expected_revision (JSON text, "null" for
// none) and its rules: the same JSON value, whatever the key order.
func (a *fakeToolPolicyAPI) wantLastPut(n int, expectedRevision, rules string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		a.mu.Lock()
		defer a.mu.Unlock()
		if len(a.puts) != n {
			return fmt.Errorf("PUT count = %d, want %d", len(a.puts), n)
		}
		last := a.puts[n-1]
		if got := string(last["expected_revision"]); got != expectedRevision {
			return fmt.Errorf("expected_revision = %s, want %s", got, expectedRevision)
		}
		if rules != "" {
			var actual policyDocument
			expected, err := fromPolicyView(json.RawMessage(rules))
			if err != nil || json.Unmarshal(last["document"], &actual) != nil || actual.validate(actual.Tool, true) != nil || !actual.equivalent(expected) {
				return fmt.Errorf("rules =\n  %s\nwant\n  %s", last["document"], rules)
			}
		}
		return nil
	}
}

func jsonEqual(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

func toolPolicyConfig(endpoint, body string) string {
	return fmt.Sprintf(`
provider "botyard" {
  endpoint = %q
  api_key  = "byk_test"
  org_id   = "org-1"
}

resource "botyard_bot_tool_policy" "p" {
  bot_slug = "bot-1"
%s
}
`, endpoint, body)
}

const toolPolicyAddr = "botyard_bot_tool_policy.p"

func noPolicyLeft(a *fakeToolPolicyAPI) resource.TestCheckFunc {
	return func(*terraform.State) error {
		a.mu.Lock()
		defer a.mu.Unlock()
		if len(a.policies) != 0 {
			return fmt.Errorf("policies left after destroy: %v", a.policies)
		}
		return nil
	}
}

// TestBotToolPolicy_SendEmailLifecycle covers create (expected_revision null),
// order-insensitive reads, drift from an approval-grown rule, the update that
// removes it (sending the refreshed revision), import and destroy. The
// framework checks for an empty plan after every applying step.
func TestBotToolPolicy_SendEmailLifecycle(t *testing.T) {
	api, srv := newFakeToolPolicyAPI(t)
	base := `
  tool     = "send_email"
  fallback = "ask"
  send_email = {
    allowed_addresses = ["zed@partner.io", "jane@acme.com"]
    allowed_domains   = ["acme.com"]
  }`
	cfg := toolPolicyConfig(srv.URL, base)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             noPolicyLeft(api),
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(toolPolicyAddr, "id", "bot-1/send_email"),
					resource.TestCheckResourceAttr(toolPolicyAddr, "enabled", "true"),
					resource.TestCheckNoResourceAttr(toolPolicyAddr, "status"),
					resource.TestCheckResourceAttr(toolPolicyAddr, "revision", "1"),
					resource.TestCheckResourceAttr(toolPolicyAddr, "send_email.checked_headers.#", "3"),
					resource.TestCheckResourceAttr(toolPolicyAddr, "send_email.allow_org_members", "false"),
					resource.TestCheckNoResourceAttr(toolPolicyAddr, "send_email.max_recipients"),
					resource.TestCheckResourceAttr(toolPolicyAddr, "send_email.allowed_addresses.#", "2"),
					resource.TestCheckTypeSetElemAttr(toolPolicyAddr, "send_email.allowed_addresses.*", "jane@acme.com"),
					resource.TestCheckResourceAttr(toolPolicyAddr, "send_email.allowed_domains_and_subdomains.#", "0"),
					api.wantLastPut(1, "null", `{"tool":"send_email","rules":[`+
						`{"kind":"address","address":"jane@acme.com"},{"kind":"address","address":"zed@partner.io"},`+
						`{"kind":"domain","domain":"acme.com"}],"checked_headers":["to","cc","bcc"],"max_recipients":null}`),
				),
			},
			{
				// "Always allow" on an approval card grew the stored rules.
				PreConfig: func() {
					api.mutate(toolPolicySendEmail, func(p *fakeToolPolicy) {
						p.rules["rules"] = append(p.rules["rules"].([]any),
							map[string]any{"kind": "address", "address": "ops@acme.com"})
					})
				},
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				// Applying configuration removes it, against the refreshed revision.
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(toolPolicyAddr, "send_email.allowed_addresses.#", "2"),
					resource.TestCheckResourceAttr(toolPolicyAddr, "revision", "3"),
					api.wantLastPut(2, "2", ""),
				),
			},
			{
				// The API refuses to add and remove rules in one write. Refuse
				// it first, then accept the same change as two applies.
				Config: toolPolicyConfig(srv.URL, `
  tool     = "send_email"
  fallback = "ask"
  send_email = {
    allow_org_members              = true
    allowed_domains_and_subdomains = ["acme.com"]
  }`),
				ExpectError: regexp.MustCompile(`Cannot preserve policy rule identities`),
			},
			{
				Config: toolPolicyConfig(srv.URL, `
  tool     = "send_email"
  fallback = "ask"
  send_email = {
    allowed_addresses              = ["zed@partner.io", "jane@acme.com"]
    allowed_domains                = ["acme.com"]
    allow_org_members              = true
    allowed_domains_and_subdomains = ["acme.com"]
  }`),
				Check: api.wantLastPut(3, "3", ""),
			},
			{
				Config: toolPolicyConfig(srv.URL, `
  tool     = "send_email"
  fallback = "block"
  send_email = {
    checked_headers                = ["to"]
    max_recipients                 = 5
    allow_org_members              = true
    allowed_domains_and_subdomains = ["acme.com"]
  }`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(toolPolicyAddr, "fallback", "block"),
					resource.TestCheckResourceAttr(toolPolicyAddr, "send_email.max_recipients", "5"),
					resource.TestCheckResourceAttr(toolPolicyAddr, "send_email.allow_org_members", "true"),
					resource.TestCheckResourceAttr(toolPolicyAddr, "send_email.allowed_addresses.#", "0"),
					api.wantLastPut(4, "4", `{"tool":"send_email","rules":[{"kind":"org_members"},`+
						`{"kind":"domain_and_subdomains","domain":"acme.com"}],"checked_headers":["to"],"max_recipients":5}`),
				),
			},
			{
				ResourceName:      toolPolicyAddr,
				ImportState:       true,
				ImportStateId:     "bot-1/send_email",
				ImportStateVerify: true,
			},
			{
				ResourceName:  toolPolicyAddr,
				ImportState:   true,
				ImportStateId: "bot-1/browser",
				ExpectError:   regexp.MustCompile(`Invalid import ID`),
			},
		},
	})
	if len(api.deletes) != 1 || len(api.deletes[0]) != 1 || api.deletes[0][0] != toolPolicySendEmail {
		t.Errorf("deletes = %v, want one DELETE of [send_email]", api.deletes)
	}
}

func TestBotToolPolicy_SudoExecRoundTrip(t *testing.T) {
	api, srv := newFakeToolPolicyAPI(t)
	cfg := toolPolicyConfig(srv.URL, `
  tool     = "sudo_exec"
  fallback = "block"
  enabled  = false
  sudo_exec = {
    commands = [
      {
        program         = "systemctl"
        args            = { kind = "subcommand", subcommands = ["status", "restart"] }
        forbidden_flags = ["--force"]
      },
      {
        program  = "/usr/bin/journalctl"
        args     = { kind = "exact", values = ["-u", "nginx", "-n", "100"] }
        max_args = 4
      },
      {
        program = "/usr/sbin/reboot"
        args    = { kind = "none" }
      },
      {
        program = "apt-get"
        args    = { kind = "subcommand", subcommands = ["install"], then_glob = "nginx*" }
      },
    ]
  }`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             noPolicyLeft(api),
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(toolPolicyAddr, "status"),
					resource.TestCheckResourceAttr(toolPolicyAddr, "sudo_exec.commands.#", "4"),
					resource.TestCheckResourceAttr(toolPolicyAddr, "sudo_exec.commands.0.args.subcommands.#", "2"),
					resource.TestCheckNoResourceAttr(toolPolicyAddr, "sudo_exec.commands.0.args.then_glob"),
					resource.TestCheckNoResourceAttr(toolPolicyAddr, "sudo_exec.commands.0.args.values"),
					resource.TestCheckResourceAttr(toolPolicyAddr, "sudo_exec.commands.1.args.values.0", "-u"),
					resource.TestCheckResourceAttr(toolPolicyAddr, "sudo_exec.commands.1.max_args", "4"),
					resource.TestCheckResourceAttr(toolPolicyAddr, "sudo_exec.commands.2.forbidden_flags.#", "0"),
					resource.TestCheckResourceAttr(toolPolicyAddr, "sudo_exec.commands.3.args.then_glob", "nginx*"),
					api.wantLastPut(1, "null", `{"tool":"sudo_exec","commands":[`+
						`{"program":"systemctl","args":{"kind":"subcommand","subcommands":["restart","status"],"then_glob":null},"forbidden_flags":["--force"],"max_args":null},`+
						`{"program":"/usr/bin/journalctl","args":{"kind":"exact","args":["-u","nginx","-n","100"]},"forbidden_flags":[],"max_args":4},`+
						`{"program":"/usr/sbin/reboot","args":{"kind":"none"},"forbidden_flags":[],"max_args":null},`+
						`{"program":"apt-get","args":{"kind":"subcommand","subcommands":["install"],"then_glob":"nginx*"},"forbidden_flags":[],"max_args":null}]}`),
				),
			},
			{
				ResourceName:      toolPolicyAddr,
				ImportState:       true,
				ImportStateId:     "bot-1/sudo_exec",
				ImportStateVerify: true,
			},
		},
	})
}

// TestBotToolPolicy_ProcessStartPaused: a policy may be saved for a tool the
// bot does not have; status reports it paused until the tool is assigned,
// and that change is a refresh, not a diff.
func TestBotToolPolicy_ProcessStartPaused(t *testing.T) {
	api, srv := newFakeToolPolicyAPI(t)
	cfg := toolPolicyConfig(srv.URL, `
  tool     = "process_start"
  fallback = "block"
  process_start = {
    programs          = ["/usr/bin/git", "/usr/bin/make"]
    allowed_env_names = ["GITHUB_TOKEN"]
  }`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             noPolicyLeft(api),
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(toolPolicyAddr, "status"),
					resource.TestCheckResourceAttr(toolPolicyAddr, "process_start.allow_shells", "false"),
					resource.TestCheckResourceAttr(toolPolicyAddr, "process_start.programs.#", "2"),
					api.wantLastPut(1, "null", `{"tool":"process_start","programs":["/usr/bin/git","/usr/bin/make"],`+
						`"allow_shells":false,"allowed_env_names":["GITHUB_TOKEN"]}`),
				),
			},
			{
				PreConfig:    func() { api.set(func() { api.assigned[toolPolicyProcessStart] = true }) },
				RefreshState: true,
				Check:        resource.TestCheckNoResourceAttr(toolPolicyAddr, "status"),
			},
			{Config: cfg, PlanOnly: true},
		},
	})
}

func TestBotToolPolicy_DeletedOutsideTerraformIsRecreated(t *testing.T) {
	api, srv := newFakeToolPolicyAPI(t)
	cfg := toolPolicyConfig(srv.URL, `
  tool     = "process_start"
  fallback = "block"
  process_start = { programs = ["/usr/bin/git"] }`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig:          func() { api.set(func() { delete(api.policies, toolPolicyProcessStart) }) },
				Config:             cfg,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: cfg,
				// Recreated as a create: expected_revision null again.
				Check: api.wantLastPut(2, "null", ""),
			},
		},
	})
}

func TestBotToolPolicy_CreateWhenPolicyExists(t *testing.T) {
	api, srv := newFakeToolPolicyAPI(t)
	api.policies[toolPolicySendEmail] = &fakeToolPolicy{
		enabled: true, fallback: "ask", revision: 7,
		rules: map[string]any{"tool": "send_email", "rules": []any{}, "checked_headers": []any{"to"}, "max_recipients": nil},
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: toolPolicyConfig(srv.URL, `
  tool       = "send_email"
  fallback   = "ask"
  send_email = {}`),
			ExpectError: regexp.MustCompile(`(?s)Bot tool policy already exists.*terraform import`),
		}},
	})
}

func TestBotToolPolicy_ConcurrentChangeFailsUpdate(t *testing.T) {
	api, srv := newFakeToolPolicyAPI(t)
	cfg := func(fallback string) string {
		return toolPolicyConfig(srv.URL, fmt.Sprintf(`
  tool     = "process_start"
  fallback = %q
  process_start = { programs = ["/usr/bin/git"] }`, fallback))
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg("block")},
			{
				PreConfig:   func() { api.set(func() { api.raceNextPut = true }) },
				Config:      cfg("ask"),
				ExpectError: regexp.MustCompile(`Bot tool policy changed outside Terraform`),
			},
			// The old revision also protects destroy. Refresh the concurrent change
			// before the test harness performs its final destroy.
			{Config: cfg("block"), ConfigPlanChecks: emptyRefreshedPlan},
		},
	})
}

// The generated client must carry revisions as int64 on every platform: they
// come from a BIGINT sequence, and the provider ships 386 and arm builds where
// Go's int is 32 bits. Regenerating without --int64-fields breaks this build.
var (
	_ int64  = client.BotBuiltinEntry{}.Revision
	_ *int64 = client.BotBuiltinDraft{}.ExpectedRevision
)

// TestBotToolPolicy_RevisionAbove32Bits round-trips a revision past 2^32:
// read into state intact and echoed back unchanged as expected_revision,
// while a create still sends an explicit null.
func TestBotToolPolicy_RevisionAbove32Bits(t *testing.T) {
	api, srv := newFakeToolPolicyAPI(t)
	api.set(func() { api.rev = 1<<32 + 5 })
	cfg := func(fallback string) string {
		return toolPolicyConfig(srv.URL, fmt.Sprintf(`
  tool     = "process_start"
  fallback = %q
  process_start = { programs = ["/usr/bin/git"] }`, fallback))
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg("block"),
				Check: resource.ComposeAggregateTestCheckFunc(
					api.wantLastPut(1, "null", ""),
					resource.TestCheckResourceAttr(toolPolicyAddr, "revision", "4294967302"),
				),
			},
			{
				Config: cfg("ask"),
				Check: resource.ComposeAggregateTestCheckFunc(
					api.wantLastPut(2, "4294967302", ""),
					resource.TestCheckResourceAttr(toolPolicyAddr, "revision", "4294967303"),
				),
			},
		},
	})
}

func TestBotToolPolicy_PlanWithoutToolPolicies(t *testing.T) {
	api, srv := newFakeToolPolicyAPI(t)
	api.upgrade = true
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: toolPolicyConfig(srv.URL, `
  tool          = "process_start"
  fallback      = "block"
  process_start = { programs = ["/usr/bin/git"] }`),
			ExpectError: regexp.MustCompile(`Tool policies are not on this organization's plan`),
		}},
	})
}

func TestBotToolPolicy_NotTheBotsOwner(t *testing.T) {
	api, srv := newFakeToolPolicyAPI(t)
	api.forbidWrites = true
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: toolPolicyConfig(srv.URL, `
  tool          = "process_start"
  fallback      = "block"
  process_start = { programs = ["/usr/bin/git"] }`),
			ExpectError: regexp.MustCompile(`Not allowed to change this bot's tool policies`),
		}},
	})
}

func TestBotToolPolicy_ConfigValidation(t *testing.T) {
	_, srv := newFakeToolPolicyAPI(t)
	cases := []struct {
		name, body, want string
	}{
		{"block for another tool", `
  tool       = "send_email"
  fallback   = "ask"
  send_email = {}
  sudo_exec  = { commands = [] }`, `Rules for a different tool`},
		{"missing block", `
  tool     = "sudo_exec"
  fallback = "block"`, `Missing tool policy rules`},
		{"unknown tool", `
  tool     = "browser"
  fallback = "block"`, `Invalid Attribute Value Match`},
		{"exact without values", `
  tool      = "sudo_exec"
  fallback  = "block"
  sudo_exec = { commands = [{ program = "ls", args = { kind = "exact" } }] }`, `Missing argument matcher field`},
		{"subcommands on any", `
  tool      = "sudo_exec"
  fallback  = "block"
  sudo_exec = { commands = [{ program = "ls", args = { kind = "any", subcommands = ["x"] } }] }`, `Field does not apply`},
		{"upper-case domain", `
  tool       = "send_email"
  fallback   = "ask"
  send_email = { allowed_domains = ["Acme.com"] }`, `Invalid tool policy value`},
		{"wildcard domain", `
  tool       = "send_email"
  fallback   = "ask"
  send_email = { allowed_domains_and_subdomains = ["*.acme.com"] }`, `Invalid tool policy value`},
		{"relative program", `
  tool          = "process_start"
  fallback      = "block"
  process_start = { programs = ["bin/git"] }`, `Invalid tool policy value`},
		{"bad env name", `
  tool          = "process_start"
  fallback      = "block"
  process_start = { programs = ["/usr/bin/git"], allowed_env_names = ["1BAD"] }`, `Invalid tool policy value`},
		{"flag with value", `
  tool      = "sudo_exec"
  fallback  = "block"
  sudo_exec = { commands = [{ program = "rm", args = { kind = "any" }, forbidden_flags = ["--force=yes"] }] }`, `Invalid tool policy value`},
		{"too many recipients", `
  tool       = "send_email"
  fallback   = "ask"
  send_email = { max_recipients = 51 }`, `Invalid Attribute Value`},
		{"ask domain required", `
 tool="send_email"
 fallback="allow"
 send_email={ask_rules=[{kind="domain"}]}`, `Invalid ask rule field`},
		{"ask unused address", `
 tool="send_email"
 fallback="ask"
 send_email={ask_rules=[{kind="org_members", address="a@example.org"}]}`, `Invalid ask rule field`},
		{"ask address normalization", `
 tool="send_email"
 fallback="block"
 send_email={ask_rules=[{kind="address", address="A@example.org"}]}`, `Invalid tool policy value`},
		{"ask missing exact", `
 tool="sudo_exec"
 fallback="block"
 sudo_exec={commands=[],ask_commands=[{program="date",args={kind="exact"}}]}`, `Missing argument matcher field`},
		{"ask relative program", `
 tool="process_start"
 fallback="block"
 process_start={programs=[],ask_programs=["bin/git"]}`, `Invalid tool policy value`},
		{"bad fallback", `
  tool          = "process_start"
  fallback      = "invalid"
  process_start = { programs = ["/usr/bin/git"] }`, `Invalid Attribute Value Match`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config:      toolPolicyConfig(srv.URL, tc.body),
					PlanOnly:    true,
					ExpectError: regexp.MustCompile(tc.want),
				}},
			})
		})
	}
}

func TestToolPolicyValueChecks(t *testing.T) {
	cases := []struct {
		name  string
		check func(string) string
		ok    []string
		bad   []string
	}{
		{"domain", checkPolicyDomain,
			[]string{"acme.com", "mail.acme.co.uk", "x-1.io"},
			[]string{"", "acme", "Acme.com", " acme.com", "*.acme.com", "-acme.com", "acme..com", "acme.com."}},
		{"address", checkPolicyAddress,
			// The API caps addresses at 320 characters, not bytes.
			[]string{"jane@acme.com", "jane+x@mail.acme.com", strings.Repeat("é", 311) + "@acme.com"},
			[]string{"jane", "jane@acme", "Jane@acme.com", "ja ne@acme.com", "a@b@acme.com",
				strings.Repeat("é", 312) + "@acme.com"}},
		{"sudo program", func(v string) string { return checkProgram(v, true) },
			[]string{"systemctl", "/usr/bin/systemctl"},
			[]string{"", ".", "..", "bin/ls", "/usr//bin/ls", "/usr/bin/", "/usr/./bin", "/usr/../bin", "ls -la"}},
		{"process program", func(v string) string { return checkProgram(v, false) },
			[]string{"/usr/bin/git"},
			[]string{"git", "/usr/bin/../git"}},
		{"forbidden flag", checkForbiddenFlag,
			[]string{"-f", "--force"},
			[]string{"force", "-", "--", "--force=yes"}},
		{"env name", checkEnvName,
			[]string{"GITHUB_TOKEN", "_x", "a1"},
			[]string{"", "1A", "A-B", strings.Repeat("A", 129)}},
		{"rule string", checkRuleString,
			[]string{"x", strings.Repeat("x", 1024)},
			[]string{"", strings.Repeat("x", 1025), "a\x00b"}},
	}
	for _, tc := range cases {
		for _, v := range tc.ok {
			if msg := tc.check(v); msg != "" {
				t.Errorf("%s: %q refused: %s", tc.name, v, msg)
			}
		}
		for _, v := range tc.bad {
			if tc.check(v) == "" {
				t.Errorf("%s: %q accepted", tc.name, v)
			}
		}
	}
}

func TestApplyPolicyToModel_UnmodeledFieldsAndKinds(t *testing.T) {
	ctx := context.Background()
	apply := func(tool, rules string) ([]string, diag.Diagnostics) {
		var diags diag.Diagnostics
		m := BotToolPolicyResourceModel{BotSlug: types.StringValue("bot-1")}
		var p policyview.ToolPolicyResponse
		body := fmt.Sprintf(`{"tool":%q,"status":"enabled","enabled":true,"fallback":"block","rules":%s,"revision":1}`,
			tool, rules)
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			t.Fatalf("decoding the test policy: %v", err)
		}
		unknown := applyPolicyToModel(ctx, &p, &m, &diags)
		return unknown, diags
	}

	unknown, diags := apply(toolPolicySudoExec, `{"tool":"sudo_exec","future":1,"commands":[`+
		`{"program":"ls","args":{"kind":"any","later":true},"forbidden_flags":[],"max_args":null,"note":"x"}]}`)
	if diags.HasError() {
		t.Fatalf("unexpected error: %v", diags)
	}
	sort.Strings(unknown)
	if want := []string{"commands[0].args.later", "commands[0].note", "future"}; !equalStrs(unknown, want) {
		t.Errorf("unknown = %v, want %v", unknown, want)
	}

	unknown, diags = apply(toolPolicySendEmail, `{"tool":"send_email","rules":[{"kind":"address","address":"a@b.io","label":"x"}],`+
		`"checked_headers":["to"],"max_recipients":null}`)
	if diags.HasError() || !equalStrs(unknown, []string{"rules[0].label"}) {
		t.Errorf("send_email unknown = %v, diags = %v", unknown, diags)
	}

	if _, diags = apply(toolPolicySendEmail, `{"tool":"send_email","rules":[{"kind":"regex","pattern":".*"}],`+
		`"checked_headers":["to"],"max_recipients":null}`); !diags.HasError() {
		t.Error("an unknown email rule kind was accepted")
	}
	if _, diags = apply(toolPolicySudoExec, `{"tool":"sudo_exec","commands":[`+
		`{"program":"ls","args":{"kind":"regex"},"forbidden_flags":[],"max_args":null}]}`); !diags.HasError() {
		t.Error("an unknown sudo args kind was accepted")
	}
	if _, diags = apply(toolPolicySendEmail, `{"tool":"send_email","rules":[],"ask_rules":[{"kind":"future"}]}`); !diags.HasError() {
		t.Error("unknown email ask kind accepted")
	}
	if _, diags = apply(toolPolicySudoExec, `{"tool":"sudo_exec","commands":[],"ask_commands":[{"program":"date","args":{"kind":"future"}}]}`); !diags.HasError() {
		t.Error("unknown sudo ask matcher accepted")
	}
	if _, diags = apply("browser", `{"tool":"browser"}`); !diags.HasError() {
		t.Error("an unknown tool was accepted")
	}
	if _, diags = apply(toolPolicySendEmail, `{"tool":"sudo_exec","commands":[]}`); !diags.HasError() {
		t.Error("rules for another tool were accepted")
	}

	// Typed decoding: every modeled field lands in the flat Terraform shape.
	var diags2 diag.Diagnostics
	m := BotToolPolicyResourceModel{BotSlug: types.StringValue("bot-1")}
	var p policyview.ToolPolicyResponse
	if err := json.Unmarshal([]byte(`{"tool":"sudo_exec","status":"enabled","enabled":true,"fallback":"ask",`+
		`"revision":7,"rules":{"tool":"sudo_exec","commands":[`+
		`{"program":"apt-get","args":{"kind":"subcommand","subcommands":["install"],"then_glob":"nginx*"},`+
		`"forbidden_flags":["-y"],"max_args":3},`+
		`{"program":"ls","args":{"kind":"exact","args":["-la"]},"forbidden_flags":[],"max_args":null}]}}`), &p); err != nil {
		t.Fatal(err)
	}
	if unknown := applyPolicyToModel(ctx, &p, &m, &diags2); diags2.HasError() || len(unknown) != 0 {
		t.Fatalf("diags = %v, unknown = %v", diags2, unknown)
	}
	var sx sudoExecPolicyModel
	diags2.Append(m.SudoExec.As(ctx, &sx, basetypes.ObjectAsOptions{})...)
	var cmds []sudoCommandModel
	diags2.Append(sx.Commands.ElementsAs(ctx, &cmds, false)...)
	if diags2.HasError() || len(cmds) != 2 {
		t.Fatalf("commands = %v, diags = %v", cmds, diags2)
	}
	var a0, a1 sudoArgsModel
	diags2.Append(cmds[0].Args.As(ctx, &a0, basetypes.ObjectAsOptions{})...)
	diags2.Append(cmds[1].Args.As(ctx, &a1, basetypes.ObjectAsOptions{})...)
	if a0.ThenGlob.ValueString() != "nginx*" || cmds[0].MaxArgs.ValueInt64() != 3 || !a1.Subcommands.IsNull() ||
		len(a1.Values.Elements()) != 1 || !cmds[1].MaxArgs.IsNull() || m.Revision.ValueInt64() != 7 ||
		m.Fallback.ValueString() != "ask" || !m.SendEmail.IsNull() || !m.ProcessStart.IsNull() {
		t.Errorf("decoded model = %+v; args = %+v, %+v", m, a0, a1)
	}
}

// TestBotToolPolicy_ValuesKnownOnlyAtApply covers values that are unknown when
// ValidateConfig runs and resolve during apply: what they resolve to is
// checked before the save, so a conflicting value never reaches the API.
func TestBotToolPolicy_ValuesKnownOnlyAtApply(t *testing.T) {
	// late(ifTrue, ifFalse) is unknown at plan time and resolves to ifTrue.
	late := func(ifTrue, ifFalse string) string {
		return fmt.Sprintf(`terraform_data.late.output == "x" ? %s : %s`, ifTrue, ifFalse)
	}
	const lateResource = `
resource "terraform_data" "late" {
  input = "x"
}
`
	cases := []struct {
		name, body, wantErr string
	}{
		{"other tool's block resolves to null", `
  tool       = "send_email"
  fallback   = "ask"
  send_email = { allowed_domains = ["acme.com"] }
  sudo_exec  = ` + late("null", `{ commands = [] }`), ""},
		{"other tool's block resolves to rules", `
  tool       = "send_email"
  fallback   = "ask"
  send_email = { allowed_domains = ["acme.com"] }
  sudo_exec  = ` + late(`{ commands = [] }`, "null"), "Rules for a different tool"},
		{"inapplicable matcher field resolves to null", `
  tool      = "sudo_exec"
  fallback  = "block"
  sudo_exec = { commands = [{ program = "apt-get", args = {
    kind = "subcommand", subcommands = ["install"], values = ` + late("null", `["x"]`) + ` } }] }`, ""},
		{"inapplicable matcher field resolves to a value", `
  tool      = "sudo_exec"
  fallback  = "block"
  sudo_exec = { commands = [{ program = "apt-get", args = {
    kind = "subcommand", subcommands = ["install"], values = ` + late(`["x"]`, "null") + ` } }] }`,
			"Field does not apply"},
		{"required matcher field resolves to null", `
  tool      = "sudo_exec"
  fallback  = "block"
  sudo_exec = { commands = [{ program = "ls", args = {
    kind = "exact", values = ` + late("null", `["-la"]`) + ` } }] }`, "Missing argument matcher field"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api, srv := newFakeToolPolicyAPI(t)
			step := resource.TestStep{Config: toolPolicyConfig(srv.URL, tc.body) + lateResource}
			if tc.wantErr != "" {
				step.ExpectError = regexp.MustCompile(tc.wantErr)
			} else {
				step.Check = api.wantLastPut(1, "null", "")
			}
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps:                    []resource.TestStep{step},
			})
			if tc.wantErr != "" {
				api.set(func() {
					if len(api.puts) != 0 {
						t.Errorf("a refused policy was saved: %d PUTs", len(api.puts))
					}
				})
			}
		})
	}
}

func TestAddToolPolicyAPIError(t *testing.T) {
	cases := []struct {
		name     string
		action   string
		status   int
		body     string
		creating bool
		want     string
	}{
		{"upgrade", "read", 403, problem(403, "upgrade_required", "x"), false, "Tool policies are not on this organization's plan"},
		{"not owner", "save", 403, problem(403, "forbidden", "x"), false, "Not allowed to change this bot's tool policies"},
		{"exists", "save", 409, problem(409, "tool_policy_stale", "x"), true, "Bot tool policy already exists"},
		{"stale", "save", 409, problem(409, "tool_policy_stale", "x"), false, "Bot tool policy changed outside Terraform"},
		{"no bot", "save", 404, problem(404, "not_found", "x"), false, "Bot not found"},
		{"other", "save", 500, `oops`, false, "Unexpected response from the tool policies API"},
	}
	for _, tc := range cases {
		var diags diag.Diagnostics
		addToolPolicyAPIError(&diags, tc.action, "bot-1", "send_email", tc.status, []byte(tc.body), tc.creating)
		if len(diags) != 1 || diags[0].Summary() != tc.want {
			t.Errorf("%s: diags = %v, want summary %q", tc.name, diags, tc.want)
		}
	}
}

// TestValidateToolPolicyShape_FinalPlan covers the re-check create and update
// run before saving. Terraform also validates resolved configuration during
// apply, so the end-to-end test above passes without it; this one does not.
func TestValidateToolPolicyShape_FinalPlan(t *testing.T) {
	ctx := context.Background()
	argsObj := func(kind string, values types.List) types.Object {
		return types.ObjectValueMust(sudoArgsAttrTypes(), map[string]attr.Value{
			"kind":        types.StringValue(kind),
			"subcommands": types.SetValueMust(types.StringType, []attr.Value{types.StringValue("install")}),
			"then_glob":   types.StringNull(),
			"values":      values,
		})
	}
	sudo := func(args types.Object) types.Object {
		cmd := types.ObjectValueMust(sudoCommandAttrTypes(), map[string]attr.Value{
			"program":         types.StringValue("apt-get"),
			"args":            args,
			"forbidden_flags": emptyStringSetDefault(),
			"max_args":        types.Int64Null(),
		})
		return types.ObjectValueMust(sudoExecAttrTypes(), map[string]attr.Value{
			"ask_commands": types.ListNull(sudoAskType),
			"commands":     types.ListValueMust(types.ObjectType{AttrTypes: sudoCommandAttrTypes()}, []attr.Value{cmd}),
		})
	}
	model := func(sudoExec, sendEmail types.Object) *BotToolPolicyResourceModel {
		return &BotToolPolicyResourceModel{
			Tool:         types.StringValue(toolPolicySudoExec),
			SudoExec:     sudoExec,
			SendEmail:    sendEmail,
			ProcessStart: types.ObjectNull(processStartAttrTypes()),
		}
	}
	nullList := types.ListNull(types.StringType)
	xList := types.ListValueMust(types.StringType, []attr.Value{types.StringValue("x")})
	cases := []struct {
		name      string
		m         *BotToolPolicyResourceModel
		planError bool // with final = false
		saveError string
	}{
		{"valid", model(sudo(argsObj(sudoArgsSubcommand, nullList)), types.ObjectNull(sendEmailAttrTypes())), false, ""},
		{"inapplicable field", model(sudo(argsObj(sudoArgsSubcommand, xList)), types.ObjectNull(sendEmailAttrTypes())),
			true, "Field does not apply"},
		{"unknown field", model(sudo(argsObj(sudoArgsSubcommand, types.ListUnknown(types.StringType))),
			types.ObjectNull(sendEmailAttrTypes())), false, "Value unknown at apply"},
		{"unknown other block", model(sudo(argsObj(sudoArgsSubcommand, nullList)), types.ObjectUnknown(sendEmailAttrTypes())),
			false, "Value unknown at apply"},
	}
	for _, tc := range cases {
		var plan, save diag.Diagnostics
		validateToolPolicyShape(ctx, tc.m, false, &plan)
		validateToolPolicyShape(ctx, tc.m, true, &save)
		if plan.HasError() != tc.planError {
			t.Errorf("%s: plan-time diags = %v", tc.name, plan)
		}
		if got := fmt.Sprint(save); (tc.saveError == "") != !save.HasError() || !strings.Contains(got, tc.saveError) {
			t.Errorf("%s: save-time diags = %v, want %q", tc.name, save, tc.saveError)
		}
	}
}

// TestApplyPolicyToModel_UnhandledToolFailsLoudly guards the read switch: a
// tool the guard admits but no case handles is an error, never process_start.
func TestApplyPolicyToModel_UnhandledToolFailsLoudly(t *testing.T) {
	saved := policedTools
	policedTools = append(append([]string(nil), saved...), "future_tool")
	t.Cleanup(func() { policedTools = saved })

	var diags diag.Diagnostics
	m := BotToolPolicyResourceModel{BotSlug: types.StringValue("bot-1")}
	var p policyview.ToolPolicyResponse
	if err := json.Unmarshal([]byte(`{"tool":"future_tool","status":"enabled","enabled":true,"fallback":"block",`+
		`"revision":1,"rules":{"tool":"future_tool","programs":["/usr/bin/git"]}}`), &p); err != nil {
		t.Fatal(err)
	}
	applyPolicyToModel(context.Background(), &p, &m, &diags)
	if !diags.HasError() || !strings.Contains(diags.Errors()[0].Summary(), "Unsupported tool policy") {
		t.Fatalf("diags = %v, want an Unsupported tool policy error", diags)
	}
	if !m.ProcessStart.IsNull() {
		t.Errorf("an unhandled tool was decoded as process_start: %v", m.ProcessStart)
	}
}

func TestBotToolPolicy_AskLifecycle(t *testing.T) {
	for _, tc := range []struct{ tool, key, base, hcl, wire, count string }{
		{"send_email", "ask_rules", "", `[{kind="org_members"},{kind="domain",domain="example.org"},{kind="address",address="a@example.org"},{kind="domain_and_subdomains",domain="example.net"}]`, `[{"kind":"org_members"},{"kind":"domain","domain":"example.org"},{"kind":"address","address":"a@example.org"},{"kind":"domain_and_subdomains","domain":"example.net"}]`, "4"},
		{"sudo_exec", "ask_commands", "commands=[]", `[{program="date",args={kind="any"}},{program="/usr/bin/date",args={kind="none"}},{program="git",args={kind="exact",values=["status","-s"]}},{program="git",args={kind="subcommand",subcommands=["log"],then_glob="*"}}]`, `[{"program":"date","args":{"kind":"any"}},{"program":"/usr/bin/date","args":{"kind":"none"}},{"program":"git","args":{"kind":"exact","args":["status","-s"]}},{"program":"git","args":{"kind":"subcommand","subcommands":["log"],"then_glob":"*"}}]`, "4"},
		{"process_start", "ask_programs", `programs=["/usr/bin/git"]`, `["git","/usr/bin/date"]`, `["git","/usr/bin/date"]`, "2"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			api, srv := newFakeToolPolicyAPI(t)
			cfg := func(fallback, ask string) string {
				if ask != "" {
					ask = tc.key + "=" + ask
				}
				return toolPolicyConfig(srv.URL, fmt.Sprintf("tool=%q\nfallback=%q\n%s={\n%s\n%s\n}", tc.tool, fallback, tc.tool, tc.base, ask))
			}
			want := func(n int, wire, count string) resource.TestCheckFunc {
				return resource.ComposeAggregateTestCheckFunc(resource.TestCheckResourceAttr(toolPolicyAddr, tc.tool+"."+tc.key+".#", count), func(*terraform.State) error {
					api.mu.Lock()
					defer api.mu.Unlock()
					if len(api.puts) != n {
						return fmt.Errorf("got %d PUTs; want %d", len(api.puts), n)
					}
					var fields map[string]json.RawMessage
					if err := json.Unmarshal(api.puts[n-1]["rules"], &fields); err != nil {
						return err
					}
					got, present := fields[tc.key]
					if (wire == "" && present) || (wire != "" && !jsonEqual(got, []byte(wire))) {
						return fmt.Errorf("%s = %s, want %s (empty means omitted)", tc.key, got, wire)
					}
					return nil
				})
			}
			resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories, CheckDestroy: noPolicyLeft(api), Steps: []resource.TestStep{
				{Config: cfg("allow", tc.hcl), Check: resource.ComposeAggregateTestCheckFunc(want(1, tc.wire, tc.count), resource.TestCheckResourceAttr(toolPolicyAddr, "fallback", "allow"))},
				{ResourceName: toolPolicyAddr, ImportState: true, ImportStateVerify: true},
				{Config: cfg("allow", ""), PlanOnly: true},
				{Config: cfg("block", ""), Check: want(2, tc.wire, tc.count)},
				{Config: cfg("block", "[]"), Check: want(3, "[]", "0")},
				{Config: cfg("block", tc.hcl), Check: want(4, tc.wire, tc.count)},
				{Config: cfg("block", tc.hcl), PlanOnly: true},
			}})
		})
	}
}

// The prior schema has no ask list. A newly visible rule from another editor
// must not cause a write or disappear when an existing user upgrades.
func TestBotToolPolicy_UpgradeFromV110(t *testing.T) {
	t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
	api, srv := newFakeToolPolicyAPI(t)
	api.legacy = true
	cfg := toolPolicyConfig(srv.URL, `
 tool="send_email"
 fallback="ask"
 send_email={allowed_domains=["example.org"]}`)
	resource.UnitTest(t, resource.TestCase{
		CheckDestroy: noPolicyLeft(api),
		Steps: []resource.TestStep{
			{ExternalProviders: map[string]resource.ExternalProvider{"botyard": {Source: "Botyard-AI/botyard", VersionConstraint: "1.1.0"}}, Config: cfg},
			{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories, Config: cfg,
				PreConfig: func() {
					api.mutate(toolPolicySendEmail, func(p *fakeToolPolicy) {
						api.legacy = false
						p.rules["ask_rules"] = []policyview.EmailOrgMembersRule{{Kind: emailRuleOrgMembers}}
					})
				},
				ConfigPlanChecks: emptyRefreshedPlan,
				Check:            resource.ComposeAggregateTestCheckFunc(api.wantLastPut(1, "null", ""), resource.TestCheckResourceAttr(toolPolicyAddr, "send_email.ask_rules.0.kind", "org_members")),
			},
			{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories, Config: cfg, PlanOnly: true},
		}})
}
