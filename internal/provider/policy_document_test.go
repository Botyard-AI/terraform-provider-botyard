package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// TestToolPolicyDocumentEdits drives a real Terraform process through ordered
// edits against a double enforcing the live identity contract. After every
// apply a kept rule must still carry its ID, a new rule an ID of its own, and a
// refreshed second plan must be empty.
func TestToolPolicyDocumentEdits(t *testing.T) {
	for _, mcp := range []bool{false, true} {
		t.Run(fmt.Sprintf("mcp=%t", mcp), func(t *testing.T) {
			var config func(allow, ask []string) string
			var address, nameAttr string
			var writes func() int
			if mcp {
				api, url := policyAPI(t)
				address, nameAttr = mcpAddr, "when.0.path.0.key"
				writes = func() int { api.mu.Lock(); defer api.mu.Unlock(); return len(api.puts) }
				rules := func(names []string) string {
					out := []string{}
					for _, name := range names {
						out = append(out, fmt.Sprintf(`{when=[{path=[{key=%q}],test={kind="int"}}]}`, name))
					}
					return strings.Join(out, ",")
				}
				config = func(allow, ask []string) string {
					return policyProviderConfig(url) + fmt.Sprintf(`
resource "botyard_bot_mcp_tool_policy" "example" {
 bot_slug="bot-1"
 mcp_server_id=%q
 tool_name="search"
 document={block=[],ask=[%s],allow=[%s]}
}`, policyServer, rules(ask), rules(allow))
				}
			} else {
				api, srv := newFakeToolPolicyAPI(t)
				address, nameAttr = toolPolicyAddr, "when.0.test.names.0"
				writes = func() int { api.mu.Lock(); defer api.mu.Unlock(); return len(api.puts) }
				rules := func(names []string, presence string) string {
					out := []string{}
					for _, name := range names {
						out = append(out, fmt.Sprintf(`{when=[{path=[{key="program"}],test={kind="program",names=[%q]},presence=%q}]}`, "/bin/"+name, presence))
					}
					return strings.Join(out, ",")
				}
				config = func(allow, ask []string) string {
					return toolPolicyConfig(srv.URL, fmt.Sprintf(`
 tool="process_start"
 fallback="ask"
 document={controls={shells="block",env_names=[]},block=[],ask=[%s],allow=[%s]}`, rules(ask, "absent_holds"), rules(allow, "required")))
				}
			}
			ids := map[string]string{}
			// was names the rule each edited rule used to be.
			check := func(allow, ask []string, want int, was map[string]string) resource.TestCheckFunc {
				return func(state *terraform.State) error {
					if got := writes(); got != want {
						return fmt.Errorf("got %d writes, want %d", got, want)
					}
					attrs := state.RootModule().Resources[address].Primary.Attributes
					now := map[string]string{}
					for list, names := range map[string][]string{"allow": allow, "ask": ask} {
						if got := attrs["document."+list+".#"]; got != fmt.Sprint(len(names)) {
							return fmt.Errorf("%s holds %s rules, want %d", list, got, len(names))
						}
						for i, name := range names {
							at := fmt.Sprintf("document.%s.%d.", list, i)
							if got := strings.TrimPrefix(attrs[at+nameAttr], "/bin/"); got != name {
								return fmt.Errorf("%s is %q, want %q", at, got, name)
							}
							before := name
							if was[name] != "" {
								before = was[name]
							}
							id := attrs[at+"id"]
							if ids[before] != "" && ids[before] != id {
								return fmt.Errorf("%s changed ID from %s to %s", name, ids[before], id)
							}
							if ids[before] == "" {
								for other, used := range ids {
									if used == id {
										return fmt.Errorf("new rule %s took the ID of %s", name, other)
									}
								}
							}
							now[name] = id
						}
					}
					ids = now
					return nil
				}
			}
			var steps []resource.TestStep
			for i, edit := range []struct {
				allow, ask []string
				was        map[string]string
			}{
				{allow: []string{"one", "two", "three"}},
				{allow: []string{"two", "one", "three"}},             // reorder
				{allow: []string{"two", "inserted", "one", "three"}}, // middle insert
				{allow: []string{"two", "inserted", "three"}},        // middle delete
				{allow: []string{"three", "two", "edited"}, was: map[string]string{"edited": "inserted"}},
				{allow: []string{"three", "edited"}, ask: []string{"two"}}, // move between lists
				{allow: []string{"three"}, ask: []string{"two"}},
				{allow: []string{"three"}, ask: []string{"added", "two"}},
				{allow: []string{"three", "extra"}, ask: []string{"two"}},           // add in one list, remove in the other
				{allow: []string{"x", "y", "z"}, ask: []string{"two"}},              // replace several rules
				{allow: []string{"four", "y", "five"}, ask: []string{"six", "ten"}}, // in both lists, around a kept rule
			} {
				cfg := config(edit.allow, edit.ask)
				steps = append(steps,
					resource.TestStep{Config: cfg, Check: check(edit.allow, edit.ask, i+1, edit.was)},
					resource.TestStep{Config: cfg, ConfigPlanChecks: emptyRefreshedPlan})
			}
			allow, ask := []string{"four", "y", "five"}, []string{"six", "ten"}
			steps = append(steps,
				// Which "y" is the stored rule? Refuse before writing, keeping state.
				resource.TestStep{Config: config([]string{"y", "y", "five"}, ask), ExpectError: regexp.MustCompile("Cannot preserve policy rule identities")},
				resource.TestStep{Config: config(allow, ask), ConfigPlanChecks: emptyRefreshedPlan, Check: check(allow, ask, 11, nil)})
			resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories, Steps: steps})
		})
	}
}

func TestToolPolicyRuleIdentity(t *testing.T) {
	rule := func(name string) client.RuleInput {
		return client.RuleInput{Id: newPolicyRuleID(), When: []client.ConditionInput{testCondition(t, (*client.ConditionInput_Test).FromIntTest, client.IntTest{}, pathKey(t, name))}}
	}
	labeled := func(name, label string) client.RuleInput {
		r := rule(name)
		r.Label = &label
		return r
	}
	a, b, c, d := rule("a"), rule("b"), rule("c"), labeled("d", "keep")
	type lists struct{ block, ask, allow []client.RuleInput }
	doc := func(l lists) policyDocument {
		copied := func(rules []client.RuleInput) []client.RuleInput { return append([]client.RuleInput{}, rules...) }
		return policyDocument{Controls: mcpControls{}, Block: copied(l.block), Ask: copied(l.ask), Allow: copied(l.allow)}
	}
	prior := lists{ask: []client.RuleInput{d}, allow: []client.RuleInput{a, b, c}}
	const fresh = "new"
	for _, tc := range []struct {
		name  string
		rules lists
		ids   []string // block, ask, then allow
	}{
		{"unchanged", prior, []string{d.Id, a.Id, b.Id, c.Id}},
		{"reorder", lists{ask: prior.ask, allow: []client.RuleInput{c, a, b}}, []string{d.Id, c.Id, a.Id, b.Id}},
		{"insert", lists{ask: prior.ask, allow: []client.RuleInput{a, rule("x"), b, c}}, []string{d.Id, a.Id, fresh, b.Id, c.Id}},
		{"delete", lists{ask: prior.ask, allow: []client.RuleInput{a, c}}, []string{d.Id, a.Id, c.Id}},
		{"edit and reorder", lists{ask: prior.ask, allow: []client.RuleInput{c, rule("x"), b}}, []string{d.Id, c.Id, a.Id, b.Id}},
		{"move to another list", lists{ask: []client.RuleInput{d, b}, allow: []client.RuleInput{a, c}}, []string{d.Id, b.Id, a.Id, c.Id}},
		{"move and edit another rule", lists{ask: []client.RuleInput{b, d}, allow: []client.RuleInput{rule("x"), c}}, []string{b.Id, d.Id, a.Id, c.Id}},
		{"labeled rule moves with new content", lists{block: []client.RuleInput{labeled("x", "keep")}, allow: prior.allow}, []string{d.Id, a.Id, b.Id, c.Id}},
		{"one edit in each list", lists{ask: []client.RuleInput{rule("x")}, allow: []client.RuleInput{a, b, rule("y")}}, []string{d.Id, a.Id, b.Id, c.Id}},
		{"clear", lists{}, nil},
		{"two replaced in one list", lists{ask: prior.ask, allow: []client.RuleInput{a, rule("x"), rule("y")}}, []string{d.Id, a.Id, fresh, fresh}},
		{"added here, removed there", lists{ask: []client.RuleInput{d, rule("x")}, allow: []client.RuleInput{a, b}}, []string{d.Id, fresh, a.Id, b.Id}},
		{"replaced and added", lists{ask: prior.ask, allow: []client.RuleInput{a, b, rule("x"), rule("y")}}, []string{d.Id, a.Id, b.Id, fresh, fresh}},
		{"every rule replaced", lists{block: []client.RuleInput{rule("p")}, ask: []client.RuleInput{rule("q"), rule("r")}, allow: []client.RuleInput{rule("x"), rule("y")}}, []string{fresh, fresh, fresh, fresh, fresh}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, old := doc(tc.rules), doc(prior)
			if err := got.assignIDs(old); err != nil {
				t.Fatal(err)
			}
			i := 0
			for _, rules := range got.groups() {
				for _, r := range rules {
					want := tc.ids[i]
					i++
					if want == fresh {
						if !ruleIDPattern.MatchString(r.Id) || oneOfStr(r.Id, a.Id, b.Id, c.Id, d.Id) {
							t.Fatal("expected new ULID")
						}
					} else if r.Id != want {
						t.Fatalf("rule %d lost its identity", i)
					}
				}
			}
			if err := got.validate(true); err != nil {
				t.Fatalf("the API would refuse this write: %v", err)
			}
		})
	}
	// Each case starts from its own stored lists. A rule that only shares tests
	// with another must never take the ID of one that moved with its label or
	// content: the API would accept the write and keep the wrong identity.
	labelA, labelB := labeled("x", "A"), labeled("y", "B")
	relabeled := func(r client.RuleInput, name string) client.RuleInput {
		r.When = rule(name).When
		return r
	}
	optional := func(r client.RuleInput) client.RuleInput {
		r.When = []client.ConditionInput{{Path: r.When[0].Path, Test: r.When[0].Test, Presence: new(client.PresenceOptional)}}
		return r
	}
	for _, tc := range []struct {
		name        string
		prior, want lists
		ids         []string // block, ask, then allow; nil means refuse
	}{
		{"labeled rule moves onto a removed rule's tests", lists{ask: []client.RuleInput{labelB}, allow: []client.RuleInput{labelA}}, lists{allow: []client.RuleInput{relabeled(labelB, "x")}}, []string{labelB.Id}},
		{"labeled rules swap lists and tests", lists{ask: []client.RuleInput{labelB}, allow: []client.RuleInput{labelA}}, lists{ask: []client.RuleInput{relabeled(labelA, "y")}, allow: []client.RuleInput{relabeled(labelB, "x")}}, []string{labelA.Id, labelB.Id}},
		{"unchanged rule moves next to an edit of the same tests", lists{ask: []client.RuleInput{b}, allow: []client.RuleInput{optional(b), c}}, lists{allow: []client.RuleInput{b, c}}, []string{b.Id, c.Id}},
		{"same label once in each list", lists{ask: []client.RuleInput{labeled("x", "same")}, allow: []client.RuleInput{labeled("y", "same")}}, lists{ask: []client.RuleInput{labeled("p", "same")}, allow: []client.RuleInput{labeled("q", "same")}}, []string{"ask", "allow"}},
		{"label copied to another list while both change", lists{allow: []client.RuleInput{labelA}}, lists{ask: []client.RuleInput{relabeled(labelA, "p")}, allow: []client.RuleInput{relabeled(labelA, "q")}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, old := doc(tc.want), doc(tc.prior)
			// Two stored rules never share an ID, even when a case reuses one.
			if len(old.Allow) > 0 && len(old.Ask) > 0 && old.Allow[0].Id == old.Ask[0].Id {
				old.Allow[0].Id = newPolicyRuleID()
			}
			err := got.assignIDs(old)
			if tc.ids == nil {
				if !errors.Is(err, errAmbiguousRule) {
					t.Fatalf("got %v, want an ambiguity refusal", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			i := 0
			for _, rules := range got.groups() {
				for _, r := range rules {
					want := tc.ids[i]
					i++
					switch want {
					case "ask":
						want = old.Ask[0].Id
					case "allow":
						want = old.Allow[0].Id
					}
					if r.Id != want {
						t.Fatalf("rule %d took the ID of another rule", i)
					}
				}
			}
			if err := got.validate(true); err != nil {
				t.Fatalf("the API would refuse this write: %v", err)
			}
		})
	}
	for name, rules := range map[string]lists{
		"duplicate of an existing rule": {ask: prior.ask, allow: []client.RuleInput{a, a, c}},
		"label used twice":              {ask: []client.RuleInput{labeled("x", "keep"), labeled("y", "keep")}, allow: prior.allow},
	} {
		t.Run(name, func(t *testing.T) {
			if err := doc(rules).assignIDs(doc(prior)); !errors.Is(err, errAmbiguousRule) {
				t.Fatalf("got %v, want an ambiguity refusal", err)
			}
		})
	}
}

func TestToolPolicyTypedDocumentRoundTrip(t *testing.T) {
	// All discriminators, literal dotted keys, typed numbers, indexed paths,
	// explicit defaults and label/quantifier fidelity in the full MCP view.
	for _, value := range []string{
		`{"kind":"any"}`,
		`{"kind":"int"}`,
		`{"kind":"exact","value":{"when":"2026-01-02T03:04:05Z","number":9007199254740993}}`,
		`{"kind":"enum","values":["1",1,1.0,true]}`,
		`{"kind":"range","minimum":null,"maximum":123.45}`,
		`{"kind":"string_in","values":["a"]}`,
		`{"kind":"email","org_members":true}`,
		`{"kind":"cli_flag","flags":["--force"]}`,
		`{"kind":"args","args":{"kind":"exact","args":["status"]}}`,
		`{"kind":"args","args":{"kind":"subcommand","subcommands":["log"],"then_glob":null}}`,
		`{"kind":"program","names":["git"]}`,
		`{"kind":"glob","pattern":"foo*"}`,
		`{"kind":"range","minimum":1.0,"maximum":null,"integer_only":false}`,
	} {
		raw := fmt.Sprintf(`{"v":2,"block":[{"id":%q,"label":"example","when":[{"path":["literal.key",0,"arg"],"test":%s,"presence":"absent_holds","quant":"some"}]}],"ask":[],"allow":[]}`, newPolicyRuleID(), value)
		doc, err := storedDocument("", json.RawMessage(raw))
		if err != nil {
			t.Fatalf("invalid document %s", value)
		}
		if _, err := doc.legacyView(); err == nil {
			t.Error("accepted lossy conversion")
		}
		obj, err := doc.object(t.Context(), types.ObjectNull(nil))
		if err != nil {
			t.Fatalf("read %s: %v", value, err)
		}
		again, err := configuredDocument(obj, "")
		if err != nil || !doc.equivalent(again) || again.Block[0].Id != doc.Block[0].Id {
			t.Errorf("lost typed content: %s", value)
		}
	}
}

// Each kind of policy accepts only its own controls, and a document without
// any must not pass for an MCP policy, which has none to set.
func TestToolPolicyControls(t *testing.T) {
	raws := map[string]json.RawMessage{
		"":                     nil,
		toolPolicySendEmail:    json.RawMessage(`{"checked_headers":["to"]}`),
		toolPolicySudoExec:     json.RawMessage(`{"forbidden_flags":[]}`),
		toolPolicyProcessStart: json.RawMessage(`{"shells":"block","env_names":[]}`),
	}
	for tool := range raws {
		doc := emptyPolicy()
		for source, raw := range raws {
			controls, err := decodeControls(tool, raw)
			if (err == nil) != (source == tool) {
				t.Errorf("%q policy with %q controls: %v", tool, source, err)
			}
			if source == tool {
				doc.Controls = controls
			}
		}
		if doc.tool() != tool || doc.validate(true) != nil {
			t.Errorf("%q policy is invalid", tool)
		}
		if _, err := doc.builtinDraft(); (err == nil) != (tool != "") {
			t.Errorf("%q built-in draft: %v", tool, err)
		}
		if mcp := emptyPolicy(); doc.equivalent(mcp) != (tool == "") {
			t.Errorf("%q policy compared with an MCP policy", tool)
		}
		doc.Controls = nil
		if doc.validate(true) == nil {
			t.Error("accepted a document without controls")
		}
	}
}
