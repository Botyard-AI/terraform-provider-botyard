package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

// PlatDev #4383: the `pack` block on botyard_bot, driven through real
// Terraform core against fakePackBotAPI.

const (
	fpBotID     = "11111111-1111-4111-8111-111111111111"
	fpInstallID = "22222222-2222-4222-8222-222222222222"
	fpPV1       = "33333333-3333-4333-8333-333333333331"
	fpPV2       = "33333333-3333-4333-8333-333333333332"
	fpConnCRM   = "44444444-4444-4444-8444-444444444441" // credential_form, metered
	fpConnMail  = "44444444-4444-4444-8444-444444444442" // oauth
	fpServerID  = "55555555-5555-4555-8555-555555555555"
	fpSetupID   = "66666666-6666-4666-8666-666666666666"
	fpPackAvURL = "https://example.test/pack-avatar.png"

	fpExtraInstallPrefix = "77777777-7777-4777-8777-77777777777"
)

// fakePackBotAPI models one native bot plus the packs routes P2 uses.
type fakePackBotAPI struct {
	t *testing.T

	mu        sync.Mutex
	exists    bool
	installed bool
	foreign   bool // the bot was not created by this key: uninstall is 403
	extra     int  // further installs added in the app (P5.1 multi-pack)

	failConfig   bool // PATCH /config answers 500
	failInstalls bool // GET /packs/installs answers 500
	failOptOut   bool // PUT /suggestions/opt-out answers 500
	failInbound  bool // PUT /inbound-bot-messaging answers 403 (owner gate)
	inbound      string
	inboundPuts  []string
	optOut       bool
	optOutPuts   []bool
	mode         string
	avatar       string
	calls        []string
	fromPack     []byte
	configPats   [][]byte
	botPatches   [][]byte
	// resources is the bot's effective `resources` JSON; a pack create
	// carries none, so it is set only by a PATCH.
	resources string
}

func newFakePackBotAPI(t *testing.T) (*fakePackBotAPI, *httptest.Server) {
	t.Helper()
	api := &fakePackBotAPI{t: t, mode: "off"}
	srv := httptest.NewServer(http.HandlerFunc(api.serve))
	t.Cleanup(srv.Close)
	return api, srv
}

func (a *fakePackBotAPI) set(f func(a *fakePackBotAPI)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f(a)
}

func (a *fakePackBotAPI) callLog() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.calls...)
}

func (a *fakePackBotAPI) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, r.Method+" "+r.URL.Path)
	raw, _ := io.ReadAll(r.Body)

	const base = "/v1/orgs/org-1"
	const bot = base + "/bots/pack-probe"
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == base+"/bots/from-pack":
		a.fromPack = raw
		a.exists, a.installed = true, true
		var body struct {
			Bots []struct {
				Avatar *struct {
					AvatarURL string `json:"avatar_url"`
				} `json:"avatar"`
			} `json:"bots"`
		}
		if err := json.Unmarshal(raw, &body); err != nil || len(body.Bots) != 1 {
			a.t.Errorf("from-pack body %s: %v", raw, err)
		}
		a.avatar = fpPackAvURL
		if av := body.Bots[0].Avatar; av != nil {
			a.avatar = av.AvatarURL
		}
		a.mode = "auto" // the pack's tool_search setting
		a.inbound = ""  // a new bot accepts messages from any bot
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"bots":[{"bot":%s,"install":{"bot_pack_install_id":%q,"plan":{}},"model":{"kind":"default"}}],"setups":[]}`,
			a.botJSON(), fpInstallID)
	case r.Method == http.MethodPost && r.URL.Path == base+"/bots":
		a.exists, a.avatar, a.inbound = true, "", ""
		a.applyToolSearch(raw)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(a.botJSON()))
	case r.Method == http.MethodGet && r.URL.Path == bot && a.exists:
		_, _ = w.Write([]byte(a.botJSON()))
	case r.Method == http.MethodPatch && r.URL.Path == bot && a.exists:
		a.botPatches = append(a.botPatches, raw)
		var body map[string]json.RawMessage
		_ = json.Unmarshal(raw, &body)
		if _, ok := body["resources"]; ok {
			// The test PATCHes a complete shape, so the overlay is the shape.
			a.resources = string(body["resources"])
		}
		if v, ok := body["avatar_url"]; ok {
			var s *string
			_ = json.Unmarshal(v, &s)
			a.avatar = ""
			if s != nil {
				a.avatar = *s
			}
		}
		_, _ = w.Write([]byte(a.botJSON()))
	case r.Method == http.MethodPatch && r.URL.Path == bot+"/config" && a.failConfig:
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"title":"injected config failure","status":500}`))
	case r.Method == http.MethodGet && r.URL.Path == base+"/packs/installs" && a.failInstalls:
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"title":"injected installs failure","status":500}`))
	case r.Method == http.MethodPatch && r.URL.Path == bot+"/config" && a.exists:
		a.configPats = append(a.configPats, raw)
		a.applyToolSearch(raw)
		_, _ = w.Write([]byte(a.botJSON()))
	case r.Method == http.MethodDelete && r.URL.Path == bot && a.exists:
		a.exists, a.installed = false, false
		w.Header().Del("Content-Type")
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && r.URL.Path == base+"/packs/installs":
		if got := r.URL.Query().Get("bot_ids"); got != fpBotID {
			a.t.Errorf("installs read bot_ids=%q, want %q", got, fpBotID)
		}
		// pack.pending_connections comes from this read, so it must be the
		// full one: the light read (include_connection_health=false) returns
		// pending_connections empty, unevaluated.
		if got, ok := r.URL.Query()["include_connection_health"]; ok {
			a.t.Errorf("installs read include_connection_health=%q, want it omitted (full read)", got)
		}
		var parts []string
		if a.installed {
			parts = append(parts, a.installJSON())
		}
		for i := 0; i < a.extra; i++ {
			parts = append(parts, extraInstallJSON(i))
		}
		installs := strings.Join(parts, ",")
		_, _ = fmt.Fprintf(w, `{"bots":[{"bot_id":%q,"installs":[%s]}],"not_found":[]}`, fpBotID, installs)
	case r.Method == http.MethodDelete && r.URL.Path == base+"/packs/installs":
		if got := r.URL.Query().Get("bot_pack_install_ids"); got != fpInstallID {
			a.t.Errorf("uninstall ids=%q, want %q", got, fpInstallID)
		}
		if a.foreign {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"type":"about:blank","title":"Forbidden","status":403,"detail":"Only the bot's owner can uninstall its packs."}`))
			return
		}
		a.installed, a.avatar = false, ""
		_, _ = w.Write([]byte(`{"uninstalls":[]}`))
	// botyard_bot reads suggestions_opt_out off the bot responses (#4524); the
	// suggestions GET, which also computes suggestions, is never called.
	case r.Method == http.MethodGet && r.URL.Path == bot+"/suggestions":
		a.t.Errorf("unexpected suggestions GET: the flag is on the bot responses")
		w.WriteHeader(http.StatusInternalServerError)
	case r.Method == http.MethodPut && r.URL.Path == bot+"/suggestions/opt-out" && a.failOptOut:
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"title":"injected opt-out failure","status":500}`))
	case r.Method == http.MethodPut && r.URL.Path == bot+"/suggestions/opt-out" && a.exists:
		var body struct {
			OptOut *bool `json:"opt_out"`
		}
		if err := json.Unmarshal(raw, &body); err != nil || body.OptOut == nil {
			a.t.Errorf("opt-out PUT body %s", raw)
		} else {
			a.optOut = *body.OptOut
			a.optOutPuts = append(a.optOutPuts, *body.OptOut)
		}
		_, _ = fmt.Fprintf(w, `{"skills":[],"tools":[],"opt_out":%t}`, a.optOut)
	case r.Method == http.MethodPut && r.URL.Path == bot+"/inbound-bot-messaging" && a.failInbound:
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(botOwnerForbiddenBody))
	case r.Method == http.MethodPut && r.URL.Path == bot+"/inbound-bot-messaging" && a.exists:
		var body struct {
			Inbound *string `json:"inbound_bot_messaging"`
		}
		if err := json.Unmarshal(raw, &body); err != nil || body.Inbound == nil {
			a.t.Errorf("inbound PUT body %s", raw)
		} else {
			a.inbound = *body.Inbound
			a.inboundPuts = append(a.inboundPuts, *body.Inbound)
		}
		_, _ = w.Write([]byte(a.botJSON()))
	case r.Method == http.MethodPost && r.URL.Path == base+"/packs/connections/preview":
		_, _ = fmt.Fprintf(w, `{"versions":[{"pack_version_id":%q,"connections":[%s,%s,%s]}],"not_found":[]}`, fpPV1,
			previewMcp(fpConnCRM, "credential_form", true), previewMcp(fpConnMail, "oauth", false),
			`{"kind":"vault_secret","pack_version_connection_id":"v-1","key_path":"k","required":true,"purpose":null}`)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"detail":"not found"}`))
	}
}

// applyToolSearch applies `config.tool_search.mode` from a create or config
// PATCH body.
func (a *fakePackBotAPI) applyToolSearch(raw []byte) {
	var body struct {
		Config struct {
			ToolSearch *struct {
				Mode string `json:"mode"`
			} `json:"tool_search"`
		} `json:"config"`
	}
	_ = json.Unmarshal(raw, &body)
	if body.Config.ToolSearch != nil {
		a.mode = body.Config.ToolSearch.Mode
	}
}

func previewMcp(id, setupKind string, metered bool) string {
	return fmt.Sprintf(`{"kind":"mcp_catalog_entry","pack_version_connection_id":%q,"required":true,"purpose":null,`+
		`"mcp_catalog_entry_id":"e-1","setup":{"kind":%q},"metered":%t,"candidates":[],"more_candidates_count":0}`,
		id, setupKind, metered)
}

func (a *fakePackBotAPI) installJSON() string {
	return fmt.Sprintf(`{"bot_pack_install_id":%q,"connections":[],"installed_at":"2026-10-28T10:00:00Z",`+
		`"installed_by_bot_id":null,"installed_by_user_id":"u-1","items":[],"name":"Support","pack_id":"pk-support",`+
		`"pack_slug":"support","pack_version_id":%q,"pending_connections":[{"pack_version_connection_id":%q,`+
		`"bot_pack_connection_setup_id":%q,"state":"needs_input"}],"updated_at":"2026-10-28T10:00:00Z","version_no":3}`,
		fpInstallID, fpPV1, fpConnCRM, fpSetupID)
}

// extraInstallJSON is an install added in the app: the "crm" pack, ids
// fpExtraInstallPrefix + i.
func extraInstallJSON(i int) string {
	return fmt.Sprintf(`{"bot_pack_install_id":"%s%d","connections":[],"installed_at":"2026-10-27T10:00:00Z",`+
		`"installed_by_bot_id":null,"installed_by_user_id":"u-1","items":[],"name":"CRM","pack_id":"pk-crm",`+
		`"pack_slug":"crm","pack_version_id":%q,"pending_connections":[],"updated_at":"2026-10-27T10:00:00Z","version_no":1}`,
		fpExtraInstallPrefix, i, fpPV2)
}

func (a *fakePackBotAPI) botJSON() string {
	avatar := "null"
	if a.avatar != "" {
		avatar = fmt.Sprintf("%q", a.avatar)
	}
	resources := a.resources
	if resources == "" {
		resources = "null"
	}
	inbound := a.inbound
	if inbound == "" {
		inbound = "any_bot"
	}
	return fmt.Sprintf(`{"inbound_bot_messaging":%q,"suggestions_opt_out":%t,"resources":%s,"id":%q,"slug":"pack-probe","org_id":"org-1","cluster_id":"c-1","name":"pack-probe",`+
		`"namespace":"bot-pack-probe","tier":"starter","runtime_class":"kata_qemu","storage_class":"cluster_default",`+
		`"runtime_privilege_mode":"standard","onboarding_state":"complete","health_status":"healthy",`+
		`"desired_state":"running","config_generation":1,"hosting_type":"hosted","harness":"botyard_native",`+
		`"avatar_url":%s,"created_at":"2026-10-28T10:00:00Z","updated_at":"2026-10-28T10:00:00Z",`+
		`"desired_config":{"bot_type":"native","model":{"provider":"botyard","model":"m"},`+
		`"tool_search":{"mode":%q,"auto_threshold_percent":40}}}`, inbound, a.optOut, resources, fpBotID, avatar, a.mode)
}

func packBotConfig(endpoint, extra string) string {
	return packBotConfigMode(endpoint, "auto", extra)
}

func packBotConfigMode(endpoint, mode, extra string) string {
	return unprotectedBotConfig(protectedPackBotConfig(endpoint, mode, extra))
}

// protectedPackBotConfig omits deletion_protection, as released providers
// require.
func protectedPackBotConfig(endpoint, mode, extra string) string {
	return fmt.Sprintf(`
provider "botyard" {
  endpoint = %q
  api_key  = "byk_test"
  org_id   = "org-1"
}

resource "botyard_bot" "p" {
  name    = "pack-probe"
  harness = "botyard_native"
  native_config = {
    tool_search = { mode = %q }
  }
%s
}
`, endpoint, mode, extra)
}

func packBlock(pv, connections string) string {
	return fmt.Sprintf(`
  pack = {
    pack_version_id = %q
    settings = [{ path = "tool_search", choice = "pack" }]
    connections = [%s]
  }`, pv, connections)
}

const useServerConn = `{ pack_version_connection_id = "` + fpConnCRM + `", choice = "use_server", use_server = { mcp_server_id = "` + fpServerID + `" } }`

const addr = "botyard_bot.p"

// Create → no-op plan → import → remove the block (uninstall, bot kept).
func TestBotPack_Lifecycle(t *testing.T) {
	api, srv := newFakePackBotAPI(t)
	withPack := packBotConfig(srv.URL, packBlock(fpPV1, useServerConn))
	withoutPack := packBotConfig(srv.URL, "")

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: withPack,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "id", fpBotID),
					resource.TestCheckResourceAttr(addr, "pack.pack_version_id", fpPV1),
					resource.TestCheckResourceAttr(addr, "pack.bot_pack_install_id", fpInstallID),
					resource.TestCheckResourceAttr(addr, "pack.pack_slug", "support"),
					resource.TestCheckResourceAttr(addr, "pack.version_no", "3"),
					resource.TestCheckResourceAttr(addr, "pack.pending_connections.#", "1"),
					resource.TestCheckResourceAttr(addr, "pack.pending_connections.0.state", "needs_input"),
					// The pack's avatar stays the pack's: avatar_url was left unset.
					resource.TestCheckNoResourceAttr(addr, "avatar_url"),
					resource.TestCheckResourceAttr(addr, "native_config.tool_search.mode", "auto"),
					func(*terraform.State) error {
						a := api
						a.mu.Lock()
						defer a.mu.Unlock()
						if !strings.Contains(string(a.fromPack), `"choice":"use_server"`) ||
							!strings.Contains(string(a.fromPack), fpServerID) {
							return fmt.Errorf("from-pack body lacks the use_server choice: %s", a.fromPack)
						}
						if strings.Contains(string(a.fromPack), `"avatar"`) {
							return fmt.Errorf("from-pack sent an avatar though avatar_url is unset: %s", a.fromPack)
						}
						if len(a.configPats) != 1 {
							return fmt.Errorf("config PATCHes = %d, want exactly 1 after from-pack", len(a.configPats))
						}
						return nil
					},
				),
			},
			{
				// The pack already set tool_search = auto: the sparse config
				// patch converges, so the next plan is empty.
				Config: withPack,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				ResourceName:      addr,
				ImportState:       true,
				ImportStateId:     "pack-probe",
				ImportStateVerify: true,
				// Create-time choices are not readable back; everything else is.
				ImportStateVerifyIgnore:              []string{"pack.settings", "pack.connections", "native_config", "deletion_protection"},
				ImportStateVerifyIdentifierAttribute: "slug",
			},
			{
				Config: withoutPack,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "id", fpBotID), // updated in place, not replaced
					resource.TestCheckNoResourceAttr(addr, "pack.pack_version_id"),
					func(*terraform.State) error {
						for _, c := range api.callLog() {
							if c == "DELETE /v1/orgs/org-1/bots/pack-probe" {
								return fmt.Errorf("the bot was deleted; removing `pack` must only uninstall")
							}
						}
						for _, c := range api.callLog() {
							if c == "DELETE /v1/orgs/org-1/packs/installs" {
								return nil
							}
						}
						return fmt.Errorf("no uninstall call in %v", api.callLog())
					},
				),
			},
		},
	})
}

func TestBotPack_ChangingVersionIsAPlanError(t *testing.T) {
	_, srv := newFakePackBotAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: packBotConfig(srv.URL, packBlock(fpPV1, ""))},
			{
				Config:      packBotConfig(srv.URL, packBlock(fpPV2, "")),
				ExpectError: regexp.MustCompile(`Cannot change an installed pack version`),
			},
		},
	})
}

func TestBotPack_AddingToExistingBotIsAPlanError(t *testing.T) {
	_, srv := newFakePackBotAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: packBotConfig(srv.URL, "")},
			{
				Config:      packBotConfig(srv.URL, packBlock(fpPV1, "")),
				ExpectError: regexp.MustCompile(`Cannot add a pack to an existing bot`),
			},
		},
	})
}

// An install removed outside Terraform reads back as no pack, and the block
// still in config is then refused rather than silently re-created.
func TestBotPack_RemoteUninstall(t *testing.T) {
	api, srv := newFakePackBotAPI(t)
	cfg := packBotConfig(srv.URL, packBlock(fpPV1, ""))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig:   func() { api.set(func(a *fakePackBotAPI) { a.installed = false }) },
				Config:      cfg,
				ExpectError: regexp.MustCompile(`Cannot add a pack to an existing bot`),
			},
		},
	})
}

func TestBotPack_UnownedBotUninstallIs403Diagnostic(t *testing.T) {
	api, srv := newFakePackBotAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: packBotConfig(srv.URL, packBlock(fpPV1, ""))},
			{
				PreConfig:   func() { api.set(func(a *fakePackBotAPI) { a.foreign = true }) },
				Config:      packBotConfig(srv.URL, ""),
				ExpectError: regexp.MustCompile(`(?s)Not allowed to uninstall this pack.*owned by the`),
			},
			{
				// Let the test's destroy succeed.
				PreConfig: func() { api.set(func(a *fakePackBotAPI) { a.foreign = false }) },
				Config:    packBotConfig(srv.URL, ""),
			},
		},
	})
}

// J-C card 3/3 (refuse_plan_time): an OAuth connection cannot be `create`d.
func TestBotPack_OAuthCreateIsAPlanError(t *testing.T) {
	api, srv := newFakePackBotAPI(t)
	conn := `{ pack_version_connection_id = "` + fpConnMail + `", choice = "create", create = { setup = { kind = "none" } } }`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      packBotConfig(srv.URL, packBlock(fpPV1, conn)),
			ExpectError: regexp.MustCompile(`(?s)Connection needs a vendor sign-in.*use_server`),
		}},
	})
	for _, c := range api.callLog() {
		if strings.HasSuffix(c, "/bots/from-pack") {
			t.Fatalf("from-pack was called despite the plan-time refusal: %v", api.callLog())
		}
	}
}

func TestBotPack_CreateWithVaultRefsSendsCredentialForm(t *testing.T) {
	api, srv := newFakePackBotAPI(t)
	conn := `{
      pack_version_connection_id = "` + fpConnCRM + `"
      choice = "create"
      create = {
        accept_metered = true
        setup = { kind = "credential_form", credential_form = { vault_entry_refs = { api_key = "` + fpServerID + `" } } }
      }
    }`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: packBotConfig(srv.URL, packBlock(fpPV1, conn)),
			Check: func(*terraform.State) error {
				api.mu.Lock()
				defer api.mu.Unlock()
				var body struct {
					Bots []struct {
						Connections []json.RawMessage `json:"connections"`
					} `json:"bots"`
				}
				if err := json.Unmarshal(api.fromPack, &body); err != nil {
					return err
				}
				got := string(body.Bots[0].Connections[0])
				for _, want := range []string{`"choice":"create"`, `"kind":"credential_form"`, `"api_key":"` + fpServerID + `"`, `"accept_metered":true`} {
					if !strings.Contains(got, want) {
						return fmt.Errorf("create choice %s lacks %s", got, want)
					}
				}
				return nil
			},
		}},
	})
}

func TestBotPack_MeteredCreateNeedsAcceptance(t *testing.T) {
	_, srv := newFakePackBotAPI(t)
	conn := `{ pack_version_connection_id = "` + fpConnCRM + `", choice = "create", create = { setup = { kind = "credential_form", credential_form = { vault_entry_refs = { api_key = "x" } } } } }`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      packBotConfig(srv.URL, packBlock(fpPV1, conn)),
			ExpectError: regexp.MustCompile(`accept_metered = true`),
		}},
	})
}

func TestValidatePackConfig(t *testing.T) {
	str := types.StringValue
	custom := func(v string) *botPackSettingCustomModel { return &botPackSettingCustomModel{Value: str(v)} }
	conn := func(choice string) botPackConnectionModel {
		return botPackConnectionModel{PackVersionConnectionID: str("c1"), Choice: str(choice)}
	}
	create := func(kind string, sf *botPackSetupFormModel, cf *botPackCredentialFormModel) botPackConnectionModel {
		c := conn("create")
		c.Create = &botPackCreateModel{Setup: botPackCreateSetupModel{Kind: str(kind), SetupForm: sf, CredentialForm: cf}}
		return c
	}
	withServer := conn("use_server")
	withServer.UseServer = &botPackUseServerModel{McpServerID: str("s")}
	pendingWithServer := conn("leave_pending")
	pendingWithServer.UseServer = &botPackUseServerModel{McpServerID: str("s")}
	cases := []struct {
		name string
		pack botPackModel
		want string // substring of the single expected error summary; "" = valid
	}{
		{"valid", botPackModel{
			Settings:    []botPackSettingModel{{Path: str("tool_search"), Choice: str("custom"), Custom: custom(`{"mode":"auto"}`)}},
			Connections: []botPackConnectionModel{conn("leave_pending"), func() botPackConnectionModel { c := withServer; c.PackVersionConnectionID = str("c2"); return c }()},
		}, ""},
		{"custom without payload", botPackModel{
			Settings: []botPackSettingModel{{Path: str("tool_search"), Choice: str("custom")}},
		}, "Missing variant payload"},
		{"payload on pack choice", botPackModel{
			Settings: []botPackSettingModel{{Path: str("tool_search"), Choice: str("pack"), Custom: custom("1")}},
		}, "does not match its discriminator"},
		{"invalid json", botPackModel{
			Settings: []botPackSettingModel{{Path: str("tool_search"), Choice: str("custom"), Custom: custom("{")}},
		}, "not JSON"},
		{"duplicate path", botPackModel{
			Settings: []botPackSettingModel{{Path: str("tool_search"), Choice: str("pack")}, {Path: str("tool_search"), Choice: str("keep")}},
		}, "Duplicate pack setting"},
		{"use_server without payload", botPackModel{Connections: []botPackConnectionModel{conn("use_server")}}, "Missing variant payload"},
		{"use_server payload on leave_pending", botPackModel{Connections: []botPackConnectionModel{pendingWithServer}}, "does not match its discriminator"},
		{"create without payload", botPackModel{Connections: []botPackConnectionModel{conn("create")}}, "Missing variant payload"},
		{"duplicate connection", botPackModel{Connections: []botPackConnectionModel{conn("leave_pending"), conn("leave_pending")}}, "Duplicate pack connection"},
		{"credential_form without payload", botPackModel{Connections: []botPackConnectionModel{create("credential_form", nil, nil)}}, "Missing variant payload"},
		{"credential_form empty refs", botPackModel{Connections: []botPackConnectionModel{
			create("credential_form", nil, &botPackCredentialFormModel{VaultEntryRefs: map[string]types.String{}})}}, "Missing vault references"},
		{"setup_form payload on none", botPackModel{Connections: []botPackConnectionModel{
			create("none", &botPackSetupFormModel{}, nil)}}, "does not match its discriminator"},
		{"unknown choice skipped", botPackModel{Connections: []botPackConnectionModel{
			{PackVersionConnectionID: str("c1"), Choice: types.StringUnknown()}}}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var diags diag.Diagnostics
			validatePackConfig(&c.pack, &diags)
			if c.want == "" {
				if diags.HasError() {
					t.Fatalf("unexpected errors: %v", diags)
				}
				return
			}
			if diags.ErrorsCount() != 1 || !strings.Contains(diags.Errors()[0].Summary(), c.want) {
				t.Fatalf("errors = %v, want one containing %q", diags, c.want)
			}
		})
	}
}

// decodePackChoices yields exactly one sealed variant per DTO and refuses a
// payload that does not match its discriminator.
func TestDecodePackChoices(t *testing.T) {
	str := types.StringValue
	p := &botPackModel{
		Settings: []botPackSettingModel{
			{Path: str("a"), Choice: str("pack")},
			{Path: str("b"), Choice: str("keep")},
			{Path: str("c"), Choice: str("custom"), Custom: &botPackSettingCustomModel{Value: str(`{"x":1}`)}},
		},
		Connections: []botPackConnectionModel{
			{PackVersionConnectionID: str("u"), Choice: str("use_server"), UseServer: &botPackUseServerModel{McpServerID: str("s")}},
			{PackVersionConnectionID: str("l"), Choice: str("leave_pending")},
			{PackVersionConnectionID: str("n"), Choice: str("create"), Create: &botPackCreateModel{Setup: botPackCreateSetupModel{Kind: str("none")}}},
			{PackVersionConnectionID: str("f"), Choice: str("create"), Create: &botPackCreateModel{Setup: botPackCreateSetupModel{Kind: str("setup_form"),
				SetupForm: &botPackSetupFormModel{CatalogFormAnswers: map[string]botPackFormAnswerModel{"k": {Mode: str("secret_ref"), Value: str("v.p")}}}}}},
			{PackVersionConnectionID: str("v"), Choice: str("create"), Create: &botPackCreateModel{Setup: botPackCreateSetupModel{Kind: str("credential_form"),
				CredentialForm: &botPackCredentialFormModel{VaultEntryRefs: map[string]types.String{"api_key": str("id")}}}}},
		},
	}
	settings, conns, err := decodePackChoices(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := settings[0].(*settingPack); !ok {
		t.Errorf("settings[0] = %T", settings[0])
	}
	if _, ok := settings[1].(*settingKeep); !ok {
		t.Errorf("settings[1] = %T", settings[1])
	}
	if v, ok := settings[2].(*settingCustom); !ok || string(v.value) != `{"x":1}` {
		t.Errorf("settings[2] = %#v", settings[2])
	}
	if v, ok := conns[0].(*connUseServer); !ok || v.mcpServerID != "s" {
		t.Errorf("conns[0] = %#v", conns[0])
	}
	if _, ok := conns[1].(*connLeavePending); !ok {
		t.Errorf("conns[1] = %T", conns[1])
	}
	for i, want := range []string{"*provider.setupNone", "*provider.setupForm", "*provider.setupVaultRefs"} {
		cc, ok := conns[2+i].(*connCreate)
		if !ok || fmt.Sprintf("%T", cc.setup) != want {
			t.Errorf("conns[%d] = %#v, want create with %s", 2+i, conns[2+i], want)
		}
	}

	bad := &botPackModel{Connections: []botPackConnectionModel{
		{PackVersionConnectionID: str("x"), Choice: str("leave_pending"), UseServer: &botPackUseServerModel{McpServerID: str("s")}},
	}}
	if _, _, err := decodePackChoices(bad); err == nil {
		t.Error("mismatched payload decoded without error")
	}
}

func TestCreateChoiceDiagnostics(t *testing.T) {
	at := path.Root("pack").AtName("connections").AtListIndex(0)
	conn := func(kind string, accept bool) botPackConnectionModel {
		return botPackConnectionModel{Choice: types.StringValue("create"), Create: &botPackCreateModel{
			AcceptMetered: types.BoolValue(accept), Setup: botPackCreateSetupModel{Kind: types.StringValue(kind)},
		}}
	}
	cases := []struct {
		name string
		c    botPackConnectionModel
		pv   connectionPreview
		want string
	}{
		{"ok", conn("none", false), connectionPreview{setupKind: "none"}, ""},
		{"oauth", conn("none", false), connectionPreview{setupKind: "oauth"}, "vendor sign-in"},
		{"unavailable", conn("none", false), connectionPreview{setupKind: "unavailable"}, "cannot be created"},
		{"kind mismatch", conn("none", false), connectionPreview{setupKind: "setup_form"}, "Wrong setup kind"},
		{"metered", conn("none", false), connectionPreview{setupKind: "none", metered: true}, "Metered"},
		{"metered accepted", conn("none", true), connectionPreview{setupKind: "none", metered: true}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := createChoiceDiagnostics(at, c.c, c.pv)
			if c.want == "" {
				if d.HasError() {
					t.Fatalf("unexpected: %v", d)
				}
				return
			}
			if d.ErrorsCount() != 1 || !strings.Contains(d.Errors()[0].Summary(), c.want) {
				t.Fatalf("diags = %v, want %q", d, c.want)
			}
		})
	}
}

// Bots written by released providers, which had no `pack` attribute, plan as
// a no-op under this build: `pack` reads back null and no installs call is
// made for a bot without a pack.
func TestBotPack_StateUpgradeFromReleases(t *testing.T) {
	for _, version := range []string{"0.5.1", "0.6.0"} {
		t.Run(version, func(t *testing.T) {
			t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
			api, srv := newFakePackBotAPI(t)
			header := `
terraform {
  required_providers {
    botyard = { source = "Botyard-AI/botyard" }
  }
}
`
			cfg := header + protectedPackBotConfig(srv.URL, "auto", "")
			resource.UnitTest(t, resource.TestCase{
				Steps: []resource.TestStep{
					{
						ExternalProviders: map[string]resource.ExternalProvider{
							"botyard": {Source: "Botyard-AI/botyard", VersionConstraint: version},
						},
						Config: cfg,
					},
					{
						ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
						Config:                   cfg,
						ConfigPlanChecks: resource.ConfigPlanChecks{
							PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
						},
						Check: func(*terraform.State) error {
							for _, c := range api.callLog() {
								if strings.Contains(c, "/packs/") {
									return fmt.Errorf("a bot without a pack read pack installs: %v", api.callLog())
								}
							}
							return nil
						},
					},
					// Unprotect for the post-test destroy.
					{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories, Config: header + packBotConfig(srv.URL, "")},
				},
			})
		})
	}
}

// Rivet, PR 38: the config PATCH after from-pack must send the config as
// declared, not the pack's values mapped over it. The pack sets `auto`.
func TestBotPack_ConfigPatchSendsDeclaredNotPackValue(t *testing.T) {
	api, srv := newFakePackBotAPI(t)
	cfg := packBotConfigMode(srv.URL, "off", packBlock(fpPV1, ""))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "native_config.tool_search.mode", "off"),
					func(*terraform.State) error {
						api.mu.Lock()
						defer api.mu.Unlock()
						if len(api.configPats) != 1 || !strings.Contains(string(api.configPats[0]), `"mode":"off"`) {
							return fmt.Errorf("config PATCHes = %q, want one sending mode off", api.configPats)
						}
						return nil
					},
				),
			},
			{
				Config:           cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
			},
		},
	})
}

// Rivet, PR 38: removing a custom avatar_url from a pack bot clears it rather
// than leaving the custom avatar in place behind a null in state.
func TestBotPack_RemovingCustomAvatarClearsIt(t *testing.T) {
	api, srv := newFakePackBotAPI(t)
	custom := `avatar_url = "https://example.test/custom.png"` + packBlock(fpPV1, "")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: packBotConfig(srv.URL, custom),
				Check:  resource.TestCheckResourceAttr(addr, "avatar_url", "https://example.test/custom.png"),
			},
			{
				Config: packBotConfig(srv.URL, packBlock(fpPV1, "")),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(addr, "avatar_url"),
					func(*terraform.State) error {
						api.mu.Lock()
						defer api.mu.Unlock()
						if api.avatar != "" {
							return fmt.Errorf("remote avatar is still %q after removing avatar_url", api.avatar)
						}
						return nil
					},
				),
			},
		},
	})
}

// Import is strict about which install it adopts (P5.1: several per bot).
func TestBotPack_ImportSelectsInstall(t *testing.T) {
	api, srv := newFakePackBotAPI(t)
	cfg := packBotConfig(srv.URL, packBlock(fpPV1, ""))
	importStep := func(id string) resource.TestStep {
		return resource.TestStep{
			ResourceName:                         addr,
			ImportState:                          true,
			ImportStateId:                        id,
			ImportStateVerify:                    true,
			ImportStateVerifyIgnore:              []string{"pack.settings", "pack.connections", "native_config", "deletion_protection"},
			ImportStateVerifyIdentifierAttribute: "slug",
		}
	}
	addExtra := func() { api.set(func(a *fakePackBotAPI) { a.extra = 1 }) }
	byID := importStep("pack-probe:" + fpInstallID)
	byID.PreConfig = addExtra
	ambiguous := importStep("pack-probe")
	ambiguous.ExpectError = regexp.MustCompile(`(?s)Bot has several pack installs.*` + fpInstallID + `.*support.*crm`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			importStep("pack-probe"), // exactly one install: adopted
			byID,                     // two installs, named by id
			importStep("pack-probe:support"),
			ambiguous,
		},
	})
}

// A bot with no install imports with no `pack`.
func TestBotPack_ImportWithoutInstalls(t *testing.T) {
	_, srv := newFakePackBotAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: packBotConfig(srv.URL, "")},
			{
				ResourceName:                         addr,
				ImportState:                          true,
				ImportStateId:                        "pack-probe",
				ImportStateVerify:                    true,
				ImportStateVerifyIgnore:              []string{"native_config", "deletion_protection"},
				ImportStateVerifyIdentifierAttribute: "slug",
			},
		},
	})
}

// A tracked install deleted out-of-band is never swapped for another one the
// bot still has.
func TestBotPack_TrackedInstallGoneDoesNotAdoptAnother(t *testing.T) {
	api, srv := newFakePackBotAPI(t)
	cfg := packBotConfig(srv.URL, packBlock(fpPV1, ""))
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig:   func() { api.set(func(a *fakePackBotAPI) { a.installed, a.extra = false, 1 }) },
				Config:      cfg,
				ExpectError: regexp.MustCompile(`Cannot add a pack to an existing bot`),
			},
		},
	})
}

func TestSelectImportInstall(t *testing.T) {
	in := func(id, slug string) client.BotPackInstallView {
		return client.BotPackInstallView{BotPackInstallId: id, PackSlug: slug}
	}
	two := []client.BotPackInstallView{in("i-1", "support"), in("i-2", "crm")}
	dup := []client.BotPackInstallView{in("i-1", "crm"), in("i-2", "crm")}
	cases := []struct {
		name, selector string
		installs       []client.BotPackInstallView
		wantID, errSub string
	}{
		{"none", "", nil, "", ""},
		{"one", "", two[:1], "i-1", ""},
		{"many, no selector", "", two, "", "several pack installs"},
		{"by id", "i-2", two, "i-2", ""},
		{"by slug", "crm", two, "i-2", ""},
		{"ambiguous slug", "crm", dup, "", "ambiguous"},
		{"ambiguous slug, by id", "i-2", dup, "i-2", ""},
		{"unknown", "nope", two, "", "No such pack install"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, d := selectImportInstall(c.installs, "bot", c.selector)
			if c.errSub != "" {
				if !d.HasError() || !strings.Contains(d.Errors()[0].Summary(), c.errSub) {
					t.Fatalf("diags = %v, want error %q", d, c.errSub)
				}
				return
			}
			if d.HasError() {
				t.Fatalf("unexpected: %v", d)
			}
			gotID := ""
			if got != nil {
				gotID = got.BotPackInstallId
			}
			if gotID != c.wantID {
				t.Fatalf("got %q, want %q", gotID, c.wantID)
			}
		})
	}
}

func TestSplitBotImportID(t *testing.T) {
	for id, want := range map[string][2]string{
		"bot": {"bot", ""}, "bot:i-1": {"bot", "i-1"}, "bot:crm": {"bot", "crm"},
	} {
		slug, sel, err := splitBotImportID(id)
		if err != nil || slug != want[0] || sel != want[1] {
			t.Errorf("%q -> %q %q %v", id, slug, sel, err)
		}
	}
	for _, bad := range []string{"", ":x", "a:b:c"} {
		if _, _, err := splitBotImportID(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
}

// priorStateHas asserts, on the plan that follows a failed create, what the
// failed create saved: the bot and its install, with no unknown values. Keys
// are top-level attributes, or `pack.<attr>`; res defaults to addr.
type priorStateHas struct {
	res  string
	want map[string]string
}

func (c priorStateHas) CheckPlan(_ context.Context, req plancheck.CheckPlanRequest, resp *plancheck.CheckPlanResponse) {
	if req.Plan.PriorState == nil || req.Plan.PriorState.Values == nil {
		resp.Error = fmt.Errorf("no prior state: the failed create saved nothing")
		return
	}
	res := c.res
	if res == "" {
		res = addr
	}
	for _, r := range req.Plan.PriorState.Values.RootModule.Resources {
		if r.Address != res {
			continue
		}
		for k, v := range c.want {
			var got any
			if attr, ok := strings.CutPrefix(k, "pack."); ok {
				if p, ok := r.AttributeValues["pack"].(map[string]any); ok {
					got = p[attr]
				}
			} else {
				got = r.AttributeValues[k]
			}
			if fmt.Sprint(got) != v {
				resp.Error = fmt.Errorf("prior state %s = %q, want %q", k, fmt.Sprint(got), v)
				return
			}
		}
		return
	}
	resp.Error = fmt.Errorf("%s not in prior state", res)
}

// A create that fails after from-pack saves the bot (tainted) with its
// install id, so the next apply replaces that one bot: it is deleted before
// a new one is made, never orphaned or duplicated.
func TestBotPack_PartialCreateIsTaintedNotOrphaned(t *testing.T) {
	for _, tc := range []struct {
		name   string
		inject func(a *fakePackBotAPI, on bool)
		errRe  string
		// inbound is what the tainted bot holds before its replacement:
		// member_bots only when the PUT went through before the failure.
		inbound string
	}{
		{"config patch fails", func(a *fakePackBotAPI, on bool) { a.failConfig = on }, `Unexpected response updating bot config`, "any_bot"},
		{"installs read fails", func(a *fakePackBotAPI, on bool) { a.failInstalls = on }, `Unexpected response reading bot pack installs`, "member_bots"},
		{"opt-out write fails", func(a *fakePackBotAPI, on bool) { a.failOptOut = on }, `Unexpected response setting bot suggestions opt-out`, "member_bots"},
		{"inbound messaging write refused", func(a *fakePackBotAPI, on bool) { a.failInbound = on }, `(?s)Not the bot's owner.*inbound_bot_messaging`, "any_bot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, srv := newFakePackBotAPI(t)
			// A declared opt-out: the failed create must not record it as
			// applied (state holds null, not true), and only the replacement
			// writes it.
			cfg := packBotConfig(srv.URL, packBlock(fpPV1, "")+"\n  suggestions_opt_out = true\n  inbound_bot_messaging = \"member_bots\"")
			countCalls := func(call string) int {
				n := 0
				for _, c := range api.callLog() {
					if c == call {
						n++
					}
				}
				return n
			}
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{
						PreConfig:   func() { api.set(func(a *fakePackBotAPI) { tc.inject(a, true) }) },
						Config:      cfg,
						ExpectError: regexp.MustCompile(tc.errRe),
					},
					{
						PreConfig: func() { api.set(func(a *fakePackBotAPI) { tc.inject(a, false) }) },
						Config:    cfg,
						ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
							plancheck.ExpectResourceAction(addr, plancheck.ResourceActionDestroyBeforeCreate),
							priorStateHas{want: map[string]string{
								// The failed create saved null; the plan's refresh then
								// reads the server's value. Either way, never the
								// configured `true` the server does not hold.
								"id": fpBotID, "pack.bot_pack_install_id": fpInstallID, "suggestions_opt_out": "false",
								// Only what the server holds: never a refused value.
								"inbound_bot_messaging": tc.inbound,
							}},
						}},
						Check: func(*terraform.State) error {
							if n := countCalls("POST /v1/orgs/org-1/bots/from-pack"); n != 2 {
								return fmt.Errorf("from-pack calls = %d, want 2 (failed create, then the replacement)", n)
							}
							if n := countCalls("DELETE /v1/orgs/org-1/bots/pack-probe"); n != 1 {
								return fmt.Errorf("bot deletes = %d, want 1: the tainted bot removed before its replacement", n)
							}
							api.mu.Lock()
							defer api.mu.Unlock()
							if fmt.Sprint(api.optOutPuts) != "[true]" {
								return fmt.Errorf("applied opt-out PUTs = %v, want [true] (the replacement only)", api.optOutPuts)
							}
							return nil
						},
					},
				},
			})
		})
	}
}

// A pack-created bot settles suggestions_opt_out like any other: omitted is
// read and never written; true and an explicit false are written once and
// re-plan clean.
func TestBotPack_SuggestionsOptOut(t *testing.T) {
	for _, tc := range []struct {
		name, attr, want, puts string
	}{
		{"omitted", "", "false", "[]"},
		{"true", "\n  suggestions_opt_out = true", "true", "[true]"},
		{"explicit false", "\n  suggestions_opt_out = false", "false", "[false]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, srv := newFakePackBotAPI(t)
			cfg := packBotConfig(srv.URL, packBlock(fpPV1, "")+tc.attr)
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{
						Config: cfg,
						Check: resource.ComposeAggregateTestCheckFunc(
							resource.TestCheckResourceAttr(addr, "pack.bot_pack_install_id", fpInstallID),
							resource.TestCheckResourceAttr(addr, "suggestions_opt_out", tc.want),
							func(*terraform.State) error {
								api.mu.Lock()
								defer api.mu.Unlock()
								if got := fmt.Sprint(api.optOutPuts); got != tc.puts {
									return fmt.Errorf("opt-out PUTs = %s, want %s", got, tc.puts)
								}
								return nil
							},
						),
					},
					{Config: cfg, PlanOnly: true},
				},
			})
		})
	}
}

// TestBotPack_RuntimeSettings: a pack create carries no runtime settings, so
// the declared `resources` go out in one PATCH right after from-pack, and an
// unrelated change later resends nothing.
func TestBotPack_RuntimeSettings(t *testing.T) {
	api, srv := newFakePackBotAPI(t)
	sized := packBlock(fpPV1, "") + `
  resources = {
    cpu_request    = "500m"
    cpu_limit      = "1"
    memory_request = "1Gi"
    memory_limit   = "2Gi"
    storage        = "10Gi"
  }`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: packBotConfig(srv.URL, sized),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "resources.cpu_limit", "1"),
					func(*terraform.State) error {
						api.mu.Lock()
						defer api.mu.Unlock()
						if strings.Contains(string(api.fromPack), "resources") {
							return fmt.Errorf("from-pack body carried resources: %s", api.fromPack)
						}
						if len(api.botPatches) != 1 || !strings.Contains(string(api.botPatches[0]), `"cpu_limit"`) {
							return fmt.Errorf("bot PATCHes = %q, want one carrying the resources", api.botPatches)
						}
						return nil
					},
				),
			},
			{Config: packBotConfig(srv.URL, sized), PlanOnly: true},
		},
	})
}

// savePartialPackBot runs when a pack create fails after from-pack, before the
// opt-out was read or written. It must record suggestions_opt_out as null,
// never the configured value the server does not hold. Asserted on the state
// it returns, with no refresh: TestBotPack_PartialCreateIsTaintedNotOrphaned
// goes through Terraform core, whose next plan re-reads the flag first.
func TestBotPack_PartialCreateSavesNullOptOut(t *testing.T) {
	for _, tc := range []struct {
		name    string
		planned types.Bool
	}{
		{"configured true", types.BoolValue(true)},
		{"configured false", types.BoolValue(false)},
		{"omitted (unknown)", types.BoolUnknown()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			sch := botSchema(t)
			plan := BotResourceModel{
				Name:              types.StringValue("pack-probe"),
				Slug:              types.StringValue("pack-probe"),
				ID:                types.StringValue(fpBotID),
				SuggestionsOptOut: tc.planned,
				Pack: &botPackModel{
					PackVersionID:      types.StringValue(fpPV1),
					BotPackInstallID:   types.StringValue(fpInstallID),
					PackID:             types.StringUnknown(),
					PackSlug:           types.StringUnknown(),
					VersionNo:          types.Int64Unknown(),
					PendingConnections: types.ListUnknown(pendingConnectionObjectType),
				},
			}
			resp := fwresource.CreateResponse{State: tfsdk.State{Schema: sch}}
			(&BotResource{}).savePartialPackBot(ctx, plan, types.StringNull(), &resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("diags: %v", resp.Diagnostics)
			}
			var got BotResourceModel
			if d := resp.State.Get(ctx, &got); d.HasError() {
				t.Fatalf("saved state: %v", d)
			}
			if !got.SuggestionsOptOut.IsNull() {
				t.Errorf("saved suggestions_opt_out = %s, want null", got.SuggestionsOptOut)
			}
		})
	}
}

// TestBotPack_ConfigFailureSavesUnsentResources: a pack create carries
// `resources` only in the runtime PATCH after the config PATCH. When the
// config PATCH fails, that PATCH was never sent, so the saved state must hold
// what the bot actually has (the from-pack response's resources, or null),
// never the configured quantities. Refresh-free: through core, the next
// plan's refresh would mask the saved state.
func TestBotPack_ConfigFailureSavesUnsentResources(t *testing.T) {
	for _, tc := range []struct {
		name, fromPackResources, wantCPULimit string
	}{
		{"response carries resources", `{"resources":[{"quantity":"250m","resource_type":"cpu_request"},` +
			`{"quantity":"1000m","resource_type":"cpu_limit"},{"quantity":"1536Mi","resource_type":"memory_request"},` +
			`{"quantity":"2Gi","resource_type":"memory_limit"},{"quantity":"10Gi","resource_type":"storage"}]}`, "1000m"},
		{"response without resources", "", "<null>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			api, srv := newFakePackBotAPI(t)
			api.failConfig, api.resources = true, tc.fromPackResources
			r := &BotResource{data: &providerData{client: newBotClient(t, srv.URL, "byk_test"), orgID: "org-1"}}
			sch := botSchema(t)

			unknownQ := func(k quantityKind) quantityValue {
				return quantityValue{StringValue: basetypes.NewStringUnknown(), kind: k}
			}
			plan := BotResourceModel{
				Name:                 types.StringValue("pack-probe"),
				Description:          types.StringNull(),
				AvatarURL:            types.StringNull(),
				HostingType:          types.StringValue("hosted"),
				Harness:              types.StringValue("botyard_native"),
				SuggestionsOptOut:    types.BoolUnknown(),
				AutoSuspendEnabled:   types.BoolUnknown(),
				RuntimePrivilegeMode: types.StringUnknown(),
				NativeConfig: &botNativeConfigModel{
					ModelProvider:  types.StringUnknown(),
					ModelName:      types.StringUnknown(),
					HostPolicyJSON: types.StringUnknown(),
				},
				Pack: &botPackModel{
					PackVersionID:      types.StringValue(fpPV1),
					BotPackInstallID:   types.StringUnknown(),
					PackID:             types.StringUnknown(),
					PackSlug:           types.StringUnknown(),
					VersionNo:          types.Int64Unknown(),
					PendingConnections: types.ListUnknown(pendingConnectionObjectType),
				},
				Resources: &mcpServerResourcesModel{
					CPURequest:    unknownQ(quantityCPU),
					CPULimit:      quantityValue{StringValue: basetypes.NewStringValue("2"), kind: quantityCPU},
					MemoryRequest: unknownQ(quantityBytes),
					MemoryLimit:   unknownQ(quantityBytes),
					Storage:       unknownQ(quantityBytes),
				},
			}
			unknownComputed(&plan)
			planned := tfsdk.Plan{Schema: sch}
			if d := planned.Set(ctx, &plan); d.HasError() {
				t.Fatalf("plan: %v", d)
			}
			resp := fwresource.CreateResponse{State: tfsdk.State{Schema: sch}}
			r.Create(ctx, fwresource.CreateRequest{Plan: planned}, &resp)
			if !resp.Diagnostics.HasError() {
				t.Fatal("Create succeeded; want the injected config failure")
			}
			var got BotResourceModel
			if d := resp.State.Get(ctx, &got); d.HasError() {
				t.Fatalf("saved state: %v", d)
			}
			if got.Slug.ValueString() != "pack-probe" {
				t.Fatalf("slug = %s: the created bot was not recorded", got.Slug)
			}
			if got.Resources == nil {
				t.Fatal("resources block dropped")
			}
			if s := got.Resources.CPULimit.String(); strings.Trim(s, `"`) != tc.wantCPULimit {
				t.Errorf("cpu_limit = %s, want %s: the configured 2 was never sent", s, tc.wantCPULimit)
			}
			api.mu.Lock()
			defer api.mu.Unlock()
			if len(api.botPatches) != 0 {
				t.Errorf("bot PATCHes = %q, want none after the config failure", api.botPatches)
			}
		})
	}
}
