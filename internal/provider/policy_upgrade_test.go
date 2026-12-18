package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	tf "github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

func TestPolicyStateUpgrade(t *testing.T) {
	// There is deliberately no configured provider or HTTP server here.
	for _, tc := range []struct {
		name           string
		r              resource.Resource
		prefix, suffix string
		ask            path.Path
		populated      string
		metadata       string
	}{
		{"built-in", NewBotToolPolicyResource(), `{"status":"enabled","tool":"process_start","revision":9223372036854775806,"process_start":{"programs":[]`, `}}`, path.Root("process_start").AtName("ask_programs"), `["git"]`, "status"},
		{"MCP", NewBotMCPToolPolicyResource(), `{"fit":"fits","revision":9223372036854775806,"parameter_sets":[]`, `}`, path.Root("ask_rules"), `[{"when":[{"name":"x","when_absent":false,"match":{"kind":"int"}}]}]`, "fit"},
	} {
		var schema resource.SchemaResponse
		tc.r.Schema(t.Context(), resource.SchemaRequest{}, &schema)
		if schema.Diagnostics.HasError() || schema.Schema.Version != 1 {
			t.Fatal("unexpected schema version")
		}
		for _, v := range []string{"", "null", "[]", tc.populated} {
			t.Run(tc.name, func(t *testing.T) {
				body := tc.prefix
				if v != "" {
					name := "ask_rules"
					if tc.metadata == "status" {
						name = "ask_programs"
					}
					body += `,"` + name + `":` + v
				}
				body += tc.suffix
				req := resource.UpgradeStateRequest{RawState: &tfprotov6.RawState{JSON: []byte(body)}}
				var resp resource.UpgradeStateResponse
				resp.State.Schema = schema.Schema
				tc.r.(resource.ResourceWithUpgradeState).UpgradeState(t.Context())[0].StateUpgrader(t.Context(), req, &resp)
				if resp.Diagnostics.HasError() {
					t.Fatal("schema-zero upgrade failed")
				}
				var ask types.List
				var doc types.Object
				var rev types.Int64
				var metadata types.String
				for _, attr := range []struct {
					p   path.Path
					ptr any
				}{{tc.ask, &ask}, {path.Root("document"), &doc}, {path.Root("revision"), &rev}, {path.Root(tc.metadata), &metadata}} {
					if resp.State.GetAttribute(t.Context(), attr.p, attr.ptr).HasError() {
						t.Fatal("cannot decode upgraded state")
					}
				}
				if !doc.IsNull() || metadata.IsNull() || rev.ValueInt64() != 9223372036854775806 || ask.IsNull() != (v == "" || v == "null") || (len(ask.Elements()) == 1) != (v == tc.populated) {
					t.Fatal("state values, ownership or revision changed")
				}
			})
		}
	}
}

func TestBotToolPolicy_UpgradeFromV130(t *testing.T) {
	t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
	api, srv := newFakeToolPolicyAPI(t)
	api.legacy = true
	cfg := toolPolicyConfig(srv.URL, `
 tool="sudo_exec"
 fallback="ask"
 sudo_exec={
   commands=[
     {program="git",args={kind="none"},forbidden_flags=["--force"]},
     {program="git",args={kind="exact",values=["status"]},forbidden_flags=["--delete"]}
   ]
   ask_commands=[{program="date",args={kind="any"}}]
 }`)
	tf.UnitTest(t, tf.TestCase{CheckDestroy: noPolicyLeft(api), Steps: []tf.TestStep{
		{ExternalProviders: map[string]tf.ExternalProvider{"botyard": {Source: "Botyard-AI/botyard", VersionConstraint: "1.3.0"}}, Config: cfg},
		{PreConfig: func() { api.mu.Lock(); api.legacy = false; api.mu.Unlock() }, ProtoV6ProviderFactories: testAccProtoV6ProviderFactories, Config: cfg, ConfigPlanChecks: emptyRefreshedPlan, Check: tf.ComposeAggregateTestCheckFunc(
			api.wantLastPut(1, "null", ""), tf.TestCheckResourceAttr(toolPolicyAddr, "revision", "1"), tf.TestCheckNoResourceAttr(toolPolicyAddr, "status"), tf.TestCheckResourceAttr(toolPolicyAddr, "sudo_exec.ask_commands.#", "1"))},
	}})
}

func TestPolicyFullImport(t *testing.T) {
	// Unlike the legacy doubles this server stores a v2-only document. Import
	// must not project away the block, literal path, label or server ID.
	var mu sync.Mutex
	stored := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case "GET":
			if stored {
				writeJSON(w, 200, mcpPage(labeledPolicy))
			} else {
				writeJSON(w, 200, `{"bot_id":"b","policies":[],"next_cursor":null}`)
			}
		case "PUT":
			var req struct {
				Policies []testMCPEntry `json:"policies"`
			}
			var expected policyDocument
			if stored || json.Unmarshal([]byte(labeledPolicy), &expected) != nil || json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Policies) != 1 || !req.Policies[0].Document.equivalent(expected) || string(req.Policies[0].Expected) != "null" {
				t.Error("unexpected policy write")
				w.WriteHeader(409)
				return
			}
			stored = true
			writeJSON(w, 200, `{"bot_id":"b","policies":[{`+typedMCPKey+`,"outcome":"saved","revision":17}]}`)
		case "DELETE":
			stored = false
			writeJSON(w, 200, `{"bot_id":"b","policies":[{`+typedMCPKey+`,"outcome":"deleted"}]}`)
		default:
			w.WriteHeader(405)
		}
	}))
	defer srv.Close()
	cfg := policyProviderConfig(srv.URL) + fmt.Sprintf(`
resource "botyard_bot_mcp_tool_policy" "example" {
 bot_slug="bot-1"
 mcp_server_id=%q
 tool_name="search"
 document={
   block=[{label="match nested",when=[{path=[{key="filter"},{index=0},{key="key"}],test={kind="int"}}]}]
   ask=[]
   allow=[]
 }
}`, policyServer)
	tf.UnitTest(t, tf.TestCase{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories, Steps: []tf.TestStep{
		{Config: cfg, Check: tf.TestCheckResourceAttr(mcpAddr, "document.block.0.id", "r_00000000000000000000000001")},
		{ResourceName: mcpAddr, ImportState: true, ImportStateId: strings.Join([]string{"bot-1", policyServer, "search"}, "/"), ImportStateVerify: true},
		{Config: cfg, ConfigPlanChecks: emptyRefreshedPlan},
	}})
}
