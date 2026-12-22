package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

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
			} {
				cfg := config(edit.allow, edit.ask)
				steps = append(steps,
					resource.TestStep{Config: cfg, Check: check(edit.allow, edit.ask, i+1, edit.was)},
					resource.TestStep{Config: cfg, ConfigPlanChecks: emptyRefreshedPlan})
			}
			last := config([]string{"three"}, []string{"added", "two"})
			steps = append(steps,
				// The API answers 422 to this pair of edits: refuse it first, keeping state.
				resource.TestStep{Config: config([]string{"three", "extra"}, []string{"two"}), ExpectError: regexp.MustCompile("Cannot preserve policy rule identities")},
				resource.TestStep{Config: last, ConfigPlanChecks: emptyRefreshedPlan, Check: check([]string{"three"}, []string{"added", "two"}, 8, nil)})
			resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories, Steps: steps})
		})
	}
}

func TestToolPolicyRuleIdentity(t *testing.T) {
	rule := func(name string) policyRule {
		return policyRule{ID: newPolicyRuleID(), When: []policyCondition{legacyCondition(name, "int", policyFields{})}}
	}
	labeled := func(name, label string) policyRule {
		r := rule(name)
		r.Label = &label
		return r
	}
	a, b, c, d := rule("a"), rule("b"), rule("c"), labeled("d", "keep")
	type lists struct{ block, ask, allow []policyRule }
	doc := func(l lists) policyDocument {
		copied := func(rules []policyRule) []policyRule { return append([]policyRule{}, rules...) }
		return policyDocument{Version: 2, Block: copied(l.block), Ask: copied(l.ask), Allow: copied(l.allow)}
	}
	prior := lists{ask: []policyRule{d}, allow: []policyRule{a, b, c}}
	const fresh = "new"
	for _, tc := range []struct {
		name  string
		rules lists
		ids   []string // block, ask, then allow
	}{
		{"unchanged", prior, []string{d.ID, a.ID, b.ID, c.ID}},
		{"reorder", lists{ask: prior.ask, allow: []policyRule{c, a, b}}, []string{d.ID, c.ID, a.ID, b.ID}},
		{"insert", lists{ask: prior.ask, allow: []policyRule{a, rule("x"), b, c}}, []string{d.ID, a.ID, fresh, b.ID, c.ID}},
		{"delete", lists{ask: prior.ask, allow: []policyRule{a, c}}, []string{d.ID, a.ID, c.ID}},
		{"edit and reorder", lists{ask: prior.ask, allow: []policyRule{c, rule("x"), b}}, []string{d.ID, c.ID, a.ID, b.ID}},
		{"move to another list", lists{ask: []policyRule{d, b}, allow: []policyRule{a, c}}, []string{d.ID, b.ID, a.ID, c.ID}},
		{"move and edit another rule", lists{ask: []policyRule{b, d}, allow: []policyRule{rule("x"), c}}, []string{b.ID, d.ID, a.ID, c.ID}},
		{"labeled rule moves with new content", lists{block: []policyRule{labeled("x", "keep")}, allow: prior.allow}, []string{d.ID, a.ID, b.ID, c.ID}},
		{"one edit in each list", lists{ask: []policyRule{rule("x")}, allow: []policyRule{a, b, rule("y")}}, []string{d.ID, a.ID, b.ID, c.ID}},
		{"clear", lists{}, nil},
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
						if !ruleIDPattern.MatchString(r.ID) || oneOfStr(r.ID, a.ID, b.ID, c.ID, d.ID) {
							t.Fatal("expected new ULID")
						}
					} else if r.ID != want {
						t.Fatalf("rule %d lost its identity", i)
					}
				}
			}
			live := liveRuleIDs{doc: &old}
			if !live.put(got, false) {
				t.Fatal("the API would refuse this write")
			}
		})
	}
	// Each case starts from its own stored lists. A rule that only shares tests
	// with another must never take the ID of one that moved with its label or
	// content: the API would accept the write and delete the wrong identity.
	labelA, labelB := labeled("x", "A"), labeled("y", "B")
	relabeled := func(r policyRule, name string) policyRule {
		r.When = rule(name).When
		return r
	}
	optional := func(r policyRule) policyRule {
		r.When = []policyCondition{{Path: r.When[0].Path, Test: r.When[0].Test, Presence: "optional"}}
		return r
	}
	for _, tc := range []struct {
		name        string
		prior, want lists
		ids         []string // block, ask, then allow; nil means refuse
	}{
		{"labeled rule moves onto a removed rule's tests", lists{ask: []policyRule{labelB}, allow: []policyRule{labelA}}, lists{allow: []policyRule{relabeled(labelB, "x")}}, []string{labelB.ID}},
		{"labeled rules swap lists and tests", lists{ask: []policyRule{labelB}, allow: []policyRule{labelA}}, lists{ask: []policyRule{relabeled(labelA, "y")}, allow: []policyRule{relabeled(labelB, "x")}}, []string{labelA.ID, labelB.ID}},
		{"unchanged rule moves next to an edit of the same tests", lists{ask: []policyRule{b}, allow: []policyRule{optional(b), c}}, lists{allow: []policyRule{b, c}}, []string{b.ID, c.ID}},
		{"same label once in each list", lists{ask: []policyRule{labeled("x", "same")}, allow: []policyRule{labeled("y", "same")}}, lists{ask: []policyRule{labeled("p", "same")}, allow: []policyRule{labeled("q", "same")}}, []string{"ask", "allow"}},
		{"label copied to another list while both change", lists{allow: []policyRule{labelA}}, lists{ask: []policyRule{relabeled(labelA, "p")}, allow: []policyRule{relabeled(labelA, "q")}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, old := doc(tc.want), doc(tc.prior)
			// Two stored rules never share an ID, even when a case reuses one.
			if len(old.Allow) > 0 && len(old.Ask) > 0 && old.Allow[0].ID == old.Ask[0].ID {
				old.Allow[0].ID = newPolicyRuleID()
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
						want = old.Ask[0].ID
					case "allow":
						want = old.Allow[0].ID
					}
					if r.ID != want {
						t.Fatalf("rule %d took the ID of another rule", i)
					}
				}
			}
			if live := (liveRuleIDs{doc: &old}); !live.put(got, false) {
				t.Fatal("the API would refuse this write")
			}
		})
	}
	for name, rules := range map[string]lists{
		"two replaced in one list":      {ask: prior.ask, allow: []policyRule{a, rule("x"), rule("y")}},
		"added here, removed there":     {ask: []policyRule{d, rule("x")}, allow: []policyRule{a, b}},
		"replaced and added":            {ask: prior.ask, allow: []policyRule{a, b, rule("x"), rule("y")}},
		"duplicate of an existing rule": {ask: prior.ask, allow: []policyRule{a, a, c}},
		"label used twice":              {ask: []policyRule{labeled("x", "keep"), labeled("y", "keep")}, allow: prior.allow},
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
		`{"kind":"range","maximum":123.45}`,
		`{"kind":"string_in","values":["a"]}`,
		`{"kind":"email","org_members":true}`,
		`{"kind":"cli_flag","flags":["--force"]}`,
		`{"kind":"args","args":{"kind":"exact","args":["status"]}}`,
		`{"kind":"program","names":["git"]}`,
		`{"kind":"glob","pattern":"foo*"}`,
		`{"kind":"range","minimum":1.0,"maximum":null,"integer_only":false}`,
	} {
		raw := fmt.Sprintf(`{"v":2,"block":[{"id":%q,"label":"example","when":[{"path":["literal.key",0,"arg"],"test":%s,"presence":"absent_holds","quant":"some"}]}],"ask":[],"allow":[]}`, newPolicyRuleID(), value)
		var doc policyDocument
		if json.Unmarshal([]byte(raw), &doc) != nil || doc.validate("", true) != nil {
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
		if err != nil || !doc.equivalent(again) || again.Block[0].ID != doc.Block[0].ID {
			t.Errorf("lost typed content: %s", value)
		}
	}
}
