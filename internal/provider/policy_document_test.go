package provider

import (
	"encoding/json"
	"fmt"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

func TestToolPolicyDocumentEdits(t *testing.T) {
	// The loopback server assigns positional IDs like P2. A real Terraform
	// process must not see a planned ID changed by the provider after apply.
	for _, mcp := range []bool{false, true} {
		t.Run(fmt.Sprintf("mcp=%t", mcp), func(t *testing.T) {
			var config func([]string) string
			var address string
			var writes func() int
			if mcp {
				api, url := policyAPI(t)
				address = mcpAddr
				writes = func() int { api.mu.Lock(); defer api.mu.Unlock(); return len(api.puts) }
				config = func(names []string) string {
					rules := []string{}
					for _, name := range names {
						rules = append(rules, fmt.Sprintf(`{when=[{path=[{key=%q}],test={kind="int"}}]}`, name))
					}
					return policyProviderConfig(url) + fmt.Sprintf(`
resource "botyard_bot_mcp_tool_policy" "example" {
 bot_slug="bot-1"
 mcp_server_id=%q
 tool_name="search"
 document={block=[],ask=[],allow=[%s]}
}`, policyServer, strings.Join(rules, ","))
				}
			} else {
				api, srv := newFakeToolPolicyAPI(t)
				address = toolPolicyAddr
				writes = func() int { api.mu.Lock(); defer api.mu.Unlock(); return len(api.puts) }
				config = func(names []string) string {
					rules := []string{}
					for _, name := range names {
						rules = append(rules, fmt.Sprintf(`{when=[{path=[{key="program"}],test={kind="program",names=[%q]}}]}`, "/bin/"+name))
					}
					return toolPolicyConfig(srv.URL, fmt.Sprintf(`
 tool="process_start"
 fallback="ask"
 document={controls={shells="block",env_names=[]},block=[],ask=[],allow=[%s]}`, strings.Join(rules, ",")))
				}
			}
			var steps []resource.TestStep
			for i, names := range [][]string{{"one", "two", "three"}, {"two", "one", "three"}, {"two", "inserted", "one", "three"}, {"two", "inserted", "three"}, {"three", "two", "edited"}} {
				cfg := config(names)
				steps = append(steps, resource.TestStep{Config: cfg, Check: resource.ComposeAggregateTestCheckFunc(resource.TestCheckResourceAttr(address, "document.allow.0.id", "r_00000000000000000000020000"), func(*terraform.State) error {
					if got := writes(); got != i+1 {
						return fmt.Errorf("got %d writes, want %d", got, i+1)
					}
					return nil
				})}, resource.TestStep{Config: cfg, ConfigPlanChecks: emptyRefreshedPlan})
			}
			resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories, Steps: steps})
		})
	}
}

func TestToolPolicyRuleIdentity(t *testing.T) {
	rule := func(name string) policyRule {
		return policyRule{ID: newPolicyRuleID(), When: []policyCondition{legacyCondition(name, "int", policyFields{})}}
	}
	a, b, c := rule("a"), rule("b"), rule("c")
	prior := []policyRule{a, b, c}
	for _, tc := range []struct {
		name  string
		rules []policyRule
		ids   []string
	}{
		{"reorder", []policyRule{c, a, b}, []string{c.ID, a.ID, b.ID}},
		{"insert", []policyRule{a, rule("new"), b, c}, []string{a.ID, "", b.ID, c.ID}},
		{"delete", []policyRule{a, c}, []string{a.ID, c.ID}},
		{"edit and reorder", []policyRule{c, rule("edited"), b}, []string{c.ID, a.ID, b.ID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := matchRuleIDs(2, tc.rules, prior); err != nil {
				t.Fatal(err)
			}
			for i, id := range tc.ids {
				got := tc.rules[i].ID
				if id == "" {
					if !ruleIDPattern.MatchString(got) || oneOfStr(got, a.ID, b.ID, c.ID) {
						t.Fatal("expected new ULID")
					}
				} else if id != got {
					t.Fatal("lost known identity")
				}
			}
		})
	}
	for _, bad := range [][]policyRule{{rule("unknown"), rule("other")}, {a, a, c}} {
		if matchRuleIDs(2, bad, prior) == nil {
			t.Error("ambiguous identity accepted")
		}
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
