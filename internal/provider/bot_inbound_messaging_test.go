package provider

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// platform-development #6545: `inbound_bot_messaging` on botyard_bot and
// data.botyard_bot ("Who can message this bot").
//
// fakeInboundBotAPI serves one bot plus PUT /inbound-bot-messaging, owner-gated
// like the real route (require_bot_owner). Flipping `owned` off models a bot
// the provider's API key did not create. `legacy` models an API older than the
// setting: bot responses carry no `inbound_bot_messaging` and the PUT is 404.
type fakeInboundBotAPI struct {
	t *testing.T

	mu      sync.Mutex
	exists  bool
	owned   bool
	legacy  bool
	inbound string
	puts    []string
	patches int
	deletes int
	// legacyPatch answers the metadata PATCH like an API older than the
	// setting (no field), while the PUT and GET carry it: a mid-rollout mix.
	legacyPatch bool
	// refusePut answers the PUT 403 while every other write is allowed.
	refusePut bool
	// putEcho, when set, is what the PUT's 200 claims the bot holds ("-" for
	// no field at all); the server still stores nothing.
	putEcho string
}

const inboundBotPath = "/v1/orgs/org-1/bots/inbound-probe"

func newFakeInboundBotAPI(t *testing.T) (*fakeInboundBotAPI, *httptest.Server) {
	t.Helper()
	api := &fakeInboundBotAPI{t: t, owned: true, inbound: "any_bot"}
	srv := httptest.NewServer(http.HandlerFunc(api.serve))
	t.Cleanup(srv.Close)
	return api, srv
}

func (a *fakeInboundBotAPI) set(fn func(*fakeInboundBotAPI)) func() {
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		fn(a)
	}
}

// wantPuts checks the inbound-bot-messaging writes so far, in order.
func (a *fakeInboundBotAPI) wantPuts(want ...string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		a.mu.Lock()
		defer a.mu.Unlock()
		if fmt.Sprint(a.puts) != fmt.Sprint(want) {
			return fmt.Errorf("inbound-bot-messaging PUTs = %v, want %v", a.puts, want)
		}
		return nil
	}
}

func (a *fakeInboundBotAPI) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()

	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/orgs/org-1/bots":
		// A new bot accepts messages from any bot; the create body cannot
		// carry the setting.
		raw, _ := io.ReadAll(r.Body)
		if regexp.MustCompile(`inbound_bot_messaging`).Match(raw) {
			a.t.Errorf("create body carries inbound_bot_messaging: %s", raw)
		}
		a.exists, a.owned, a.inbound = true, true, "any_bot"
		a.writeBot(w, http.StatusCreated)
	case r.Method == http.MethodGet && r.URL.Path == inboundBotPath && a.exists:
		a.writeBot(w, http.StatusOK)
	case r.Method == http.MethodPatch && r.URL.Path == inboundBotPath && a.exists:
		a.patches++
		if a.forbid(w) {
			return
		}
		if a.legacyPatch {
			a.writeBotAs(w, http.StatusOK, "-")
			return
		}
		a.writeBot(w, http.StatusOK)
	case r.Method == http.MethodDelete && r.URL.Path == inboundBotPath && a.exists:
		if a.forbid(w) {
			return
		}
		a.exists = false
		a.deletes++
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPut && r.URL.Path == inboundBotPath+"/inbound-bot-messaging" && a.exists && !a.legacy:
		if a.forbid(w) {
			return
		}
		if a.refusePut {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(botOwnerForbiddenBody))
			return
		}
		var body struct {
			Inbound *string `json:"inbound_bot_messaging"`
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil || body.Inbound == nil {
			a.t.Errorf("inbound PUT body %s: want {\"inbound_bot_messaging\": string}", raw)
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		a.puts = append(a.puts, *body.Inbound)
		if a.putEcho != "" {
			a.writeBotAs(w, http.StatusOK, a.putEcho)
			return
		}
		a.inbound = *body.Inbound
		a.writeBot(w, http.StatusOK)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/orgs/org-1/packs/installs":
		// Import looks for Bot Pack installs; this bot has none.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"bots":[{"bot_id":"8a1b2c3d-0000-4000-8000-0000000006a5","installs":[]}],"not_found":[]}`))
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"detail":"Not Found"}`))
	}
}

func (a *fakeInboundBotAPI) forbid(w http.ResponseWriter) bool {
	if a.owned {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte(botOwnerForbiddenBody))
	return true
}

func (a *fakeInboundBotAPI) writeBot(w http.ResponseWriter, status int) {
	if a.legacy {
		a.writeBotAs(w, status, "-")
		return
	}
	a.writeBotAs(w, status, a.inbound)
}

// writeBotAs writes the bot with inbound_bot_messaging = value, or with no
// such field when value is "-".
func (a *fakeInboundBotAPI) writeBotAs(w http.ResponseWriter, status int, value string) {
	inbound := ""
	if value != "-" {
		inbound = fmt.Sprintf(`"inbound_bot_messaging": %q,`, value)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{
		%s
		"description": null, "suggestions_opt_out": false,
		"id": "8a1b2c3d-0000-4000-8000-0000000006a5", "slug": "inbound-probe", "org_id": "org-1", "cluster_id": "c-1",
		"name": "inbound-probe", "namespace": "bot-inbound-probe", "tier": "starter",
		"runtime_class": "kata_qemu", "storage_class": "cluster_default",
		"runtime_privilege_mode": "standard", "onboarding_state": "complete",
		"health_status": "healthy", "desired_state": "running", "config_generation": 1,
		"access": "open", "hosting_type": "hosted", "harness": "botyard_native",
		"created_at": "2026-12-11T10:00:00Z", "updated_at": "2026-12-11T10:00:00Z",
		"desired_config": {}
	}`, inbound)
}

func inboundTestConfig(endpoint, attr string) string {
	return unprotectedBotConfig(fmt.Sprintf(`
provider "botyard" {
  endpoint = %q
  api_key  = "byk_test"
  org_id   = "org-1"
}

resource "botyard_bot" "b" {
  name = "inbound-probe"
  %s
}
`, endpoint, attr))
}

// TestInboundBotMessaging_Lifecycle drives real Terraform core through the
// round trip: an omitted value is read, not written; a declared value is
// written once and re-plans clean; restating the server's value sends nothing;
// drift made in the app is planned back and re-applied; removing the attribute
// leaves the server value alone; import reads it with no diff.
func TestInboundBotMessaging_Lifecycle(t *testing.T) {
	api, srv := newFakeInboundBotAPI(t)
	const addr = "botyard_bot.b"
	omitted := inboundTestConfig(srv.URL, "")
	members := inboundTestConfig(srv.URL, `inbound_bot_messaging = "member_bots"`)
	anyBot := inboundTestConfig(srv.URL, `inbound_bot_messaging = "any_bot"`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: omitted,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "inbound_bot_messaging", "any_bot"),
					api.wantPuts(),
				),
			},
			{
				// Restating the value the bot holds sends nothing.
				Config: anyBot,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "inbound_bot_messaging", "any_bot"),
					api.wantPuts(),
				),
			},
			{
				Config: members,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "inbound_bot_messaging", "member_bots"),
					api.wantPuts("member_bots"),
				),
			},
			{Config: members, PlanOnly: true},
			{
				// Someone opens the bot to every bot in the app: drift.
				PreConfig:          api.set(func(a *fakeInboundBotAPI) { a.inbound = "any_bot" }),
				Config:             members,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config: members,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "inbound_bot_messaging", "member_bots"),
					api.wantPuts("member_bots", "member_bots"),
				),
			},
			{
				// Dropping the attribute stops managing it: no diff, no write,
				// and the state follows the server.
				PreConfig: api.set(func(a *fakeInboundBotAPI) { a.inbound = "any_bot" }),
				Config:    omitted,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "inbound_bot_messaging", "any_bot"),
					api.wantPuts("member_bots", "member_bots"),
				),
			},
			{Config: omitted, PlanOnly: true},
			{
				ResourceName:            addr,
				ImportState:             true,
				ImportStateId:           "inbound-probe",
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"deletion_protection"},
				Config:                  omitted,
			},
		},
	})
}

// TestInboundBotMessaging_CreateDeclared: a value declared on a new bot is
// written right after the create (the create body cannot carry it), once.
func TestInboundBotMessaging_CreateDeclared(t *testing.T) {
	api, srv := newFakeInboundBotAPI(t)
	const addr = "botyard_bot.b"
	members := inboundTestConfig(srv.URL, `inbound_bot_messaging = "member_bots"`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: members,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "inbound_bot_messaging", "member_bots"),
					api.wantPuts("member_bots"),
				),
			},
			{Config: members, PlanOnly: true},
		},
	})
}

// TestInboundBotMessaging_NotBotOwner: on a bot the key did not create,
// refresh and plan keep working, and changing the setting fails with the
// owner diagnostic before the metadata PATCH is sent.
func TestInboundBotMessaging_NotBotOwner(t *testing.T) {
	api, srv := newFakeInboundBotAPI(t)
	const addr = "botyard_bot.b"
	omitted := inboundTestConfig(srv.URL, "")
	members := inboundTestConfig(srv.URL, `inbound_bot_messaging = "member_bots"`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: omitted, Check: resource.TestCheckResourceAttr(addr, "inbound_bot_messaging", "any_bot")},
			{
				PreConfig:    api.set(func(a *fakeInboundBotAPI) { a.owned = false; a.patches = 0 }),
				RefreshState: true,
				Check:        resource.TestCheckResourceAttr(addr, "inbound_bot_messaging", "any_bot"),
			},
			{Config: omitted, PlanOnly: true},
			{
				Config:      members,
				ExpectError: regexp.MustCompile(`(?s)Not the bot's owner.*inbound_bot_messaging.*Only\s+a\s+bot\s+owner`),
			},
			{
				// The refused write left the prior value in state, and no
				// metadata PATCH went out ahead of the owner diagnostic.
				PreConfig: func() {
					if err := api.wantPuts()(nil); err != nil {
						t.Error(err)
					}
					api.mu.Lock()
					defer api.mu.Unlock()
					if api.patches != 0 {
						t.Errorf("bot PATCH attempts = %d, want 0: the owner diagnostic must come first", api.patches)
					}
				},
				Config:             members,
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				PreConfig: api.set(func(a *fakeInboundBotAPI) { a.owned = true }),
				Config:    omitted,
				PlanOnly:  true,
			},
		},
	})
}

// TestInboundBotMessaging_LegacyAPI: an API older than the setting sends no
// field. It reads as any_bot (how such an API behaves), so an omitted
// attribute plans clean, and declaring member_bots fails with a diagnostic
// that names the likely cause.
func TestInboundBotMessaging_LegacyAPI(t *testing.T) {
	api, srv := newFakeInboundBotAPI(t)
	api.legacy = true
	const addr = "botyard_bot.b"
	omitted := inboundTestConfig(srv.URL, "")

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: omitted, Check: resource.TestCheckResourceAttr(addr, "inbound_bot_messaging", "any_bot")},
			{Config: omitted, PlanOnly: true},
			{Config: inboundTestConfig(srv.URL, `inbound_bot_messaging = "any_bot"`), PlanOnly: true},
			{
				Config:      inboundTestConfig(srv.URL, `inbound_bot_messaging = "member_bots"`),
				ExpectError: regexp.MustCompile(`(?s)HTTP 404.*older\s+than\s+this\s+setting`),
			},
			{Config: omitted, PlanOnly: true},
		},
	})
}

// TestInboundBotMessaging_RejectsUnknownValue: the plan refuses a value the
// API does not define.
func TestInboundBotMessaging_RejectsUnknownValue(t *testing.T) {
	_, srv := newFakeInboundBotAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      inboundTestConfig(srv.URL, `inbound_bot_messaging = "nobody"`),
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(`(?s)inbound_bot_messaging.*any_bot.*member_bots`),
		}},
	})
}

// TestInboundBotMessaging_DataSource: data.botyard_bot reads the setting, and
// an API older than it reads as any_bot.
func TestInboundBotMessaging_DataSource(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			api, srv := newFakeInboundBotAPI(t)
			api.exists, api.legacy, api.inbound = true, legacy, "member_bots"
			want := "member_bots"
			if legacy {
				want = "any_bot"
			}
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config: fmt.Sprintf(`
provider "botyard" {
  endpoint = %q
  api_key  = "byk_test"
  org_id   = "org-1"
}

data "botyard_bot" "b" {
  slug = "inbound-probe"
}
`, srv.URL),
					Check: resource.TestCheckResourceAttr("data.botyard_bot.b", "inbound_bot_messaging", want),
				}},
			})
		})
	}
}

// TestInboundBotMessaging_MixedVersionPatch (Rivet, PR 75): mid-rollout, the
// PUT confirms member_bots and then the metadata PATCH, sent on every update,
// answers from an API without the field. The confirmed value is kept: reading
// the PATCH's silence as any_bot would make Terraform reject the apply as an
// inconsistent result after both writes had happened.
func TestInboundBotMessaging_MixedVersionPatch(t *testing.T) {
	api, srv := newFakeInboundBotAPI(t)
	const addr = "botyard_bot.b"
	members := inboundTestConfig(srv.URL, `inbound_bot_messaging = "member_bots"`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: inboundTestConfig(srv.URL, "")},
			{
				PreConfig: api.set(func(a *fakeInboundBotAPI) { a.legacyPatch = true }),
				Config:    members,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "inbound_bot_messaging", "member_bots"),
					api.wantPuts("member_bots"),
					func(*terraform.State) error {
						api.mu.Lock()
						defer api.mu.Unlock()
						if api.patches == 0 {
							return fmt.Errorf("no metadata PATCH was sent: the mixed response was not exercised")
						}
						return nil
					},
				),
			},
			{Config: members, PlanOnly: true},
		},
	})
}

// TestInboundBotMessaging_UnconfirmedPut (Rivet, PR 75): a 200 from the PUT
// is not enough. The bot it returns must hold the requested value; otherwise
// the update fails and state keeps the value it had, so the next plan tries
// again instead of recording a write nobody confirmed.
func TestInboundBotMessaging_UnconfirmedPut(t *testing.T) {
	for _, echo := range []string{"-", "any_bot"} {
		t.Run("echo="+echo, func(t *testing.T) {
			api, srv := newFakeInboundBotAPI(t)
			const addr = "botyard_bot.b"
			omitted := inboundTestConfig(srv.URL, "")
			members := inboundTestConfig(srv.URL, `inbound_bot_messaging = "member_bots"`)

			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{Config: omitted},
					{
						PreConfig:   api.set(func(a *fakeInboundBotAPI) { a.putEcho = echo; a.patches = 0 }),
						Config:      members,
						ExpectError: regexp.MustCompile(`(?s)Unconfirmed change to who can message the bot.*member_bots`),
					},
					{
						// Nothing after the unconfirmed write was sent, and the
						// saved value is still the old one: the plan re-tries.
						PreConfig: func() {
							api.mu.Lock()
							defer api.mu.Unlock()
							if api.patches != 0 {
								t.Errorf("bot PATCH attempts = %d after an unconfirmed PUT, want 0", api.patches)
							}
							api.putEcho = ""
						},
						Config:             members,
						PlanOnly:           true,
						ExpectNonEmptyPlan: true,
					},
					{
						Config: members,
						Check: resource.ComposeAggregateTestCheckFunc(
							resource.TestCheckResourceAttr(addr, "inbound_bot_messaging", "member_bots"),
							api.wantPuts("member_bots", "member_bots"),
						),
					},
				},
			})
		})
	}
}

// TestInboundBotMessaging_RefusedAfterCreate (Rivet, PR 75): a PUT refused
// right after the create leaves the new bot in state (tainted) with its id and
// slug and the value it really holds, so the next apply replaces that one bot
// rather than orphaning it or recording member_bots.
func TestInboundBotMessaging_RefusedAfterCreate(t *testing.T) {
	api, srv := newFakeInboundBotAPI(t)
	const addr = "botyard_bot.b"
	members := inboundTestConfig(srv.URL, `inbound_bot_messaging = "member_bots"`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				PreConfig:   api.set(func(a *fakeInboundBotAPI) { a.refusePut = true }),
				Config:      members,
				ExpectError: regexp.MustCompile(`(?s)Not the bot's owner.*inbound_bot_messaging`),
			},
			{
				PreConfig: api.set(func(a *fakeInboundBotAPI) { a.refusePut = false }),
				Config:    members,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(addr, plancheck.ResourceActionDestroyBeforeCreate),
					priorStateHas{res: addr, want: map[string]string{
						"id":                    "8a1b2c3d-0000-4000-8000-0000000006a5",
						"slug":                  "inbound-probe",
						"inbound_bot_messaging": "any_bot",
					}},
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "inbound_bot_messaging", "member_bots"),
					api.wantPuts("member_bots"),
					func(*terraform.State) error {
						api.mu.Lock()
						defer api.mu.Unlock()
						if api.deletes != 1 {
							return fmt.Errorf("bot deletes = %d, want 1: the tainted bot removed before its replacement", api.deletes)
						}
						return nil
					},
				),
			},
		},
	})
}
