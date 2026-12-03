package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

// fakeDeviceAPI serves exactly what the self-hosted read surface reads: the
// device list, the presence batch and the hosting options. Bodies use the API's
// wire shapes (BotDeviceResponse, BotDevicePresenceBatchResponse,
// BotHostingOptions). Any other route fails the test, so a data source that
// starts calling something new (a mint or revoke, say) is caught here.
type fakeDeviceAPI struct {
	t  *testing.T
	mu sync.Mutex
	// devices maps bot slug to its raw device list JSON; a slug absent here
	// answers 404, as an unknown or invisible bot does.
	devices map[string]string
	// presence maps bot slug to its raw presence result JSON.
	presence map[string]string
	hosting  string
	// presenceBodies records every presence request body, to prove the read is
	// scoped to the one bot.
	presenceBodies []string
}

func newFakeDeviceAPI(t *testing.T) (*fakeDeviceAPI, *httptest.Server) {
	t.Helper()
	api := &fakeDeviceAPI{t: t, devices: map[string]string{}, presence: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(api.serve))
	t.Cleanup(srv.Close)
	return api, srv
}

var fakeDevicesPath = regexp.MustCompile(`^/v1/orgs/org-1/bots/([^/]+)/devices$`)

func (a *fakeDeviceAPI) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer byk_test" {
		http.Error(w, `{"detail":"unauthenticated"}`, http.StatusUnauthorized)
		return
	}
	reply := func(status int, body string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
	switch {
	case r.Method == http.MethodGet && fakeDevicesPath.MatchString(r.URL.Path):
		slug := fakeDevicesPath.FindStringSubmatch(r.URL.Path)[1]
		body, ok := a.devices[slug]
		if !ok {
			reply(http.StatusNotFound, `{"type":"about:blank","title":"Not Found","status":404,"detail":"Bot not found"}`)
			return
		}
		reply(http.StatusOK, body)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/orgs/org-1/bots/device-presence/batch":
		raw, _ := io.ReadAll(r.Body)
		a.presenceBodies = append(a.presenceBodies, string(raw))
		// Decode with the client's own request type, strictly, as the API does
		// (additionalProperties: false), so a drift in the wire shape fails here.
		var req client.BotDevicePresenceBatchRequest
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil || len(req.BotSlugs) == 0 {
			reply(http.StatusUnprocessableEntity, `{"detail":"bot_slugs required"}`)
			return
		}
		results := make([]string, 0, len(req.BotSlugs))
		for _, slug := range req.BotSlugs {
			res, ok := a.presence[slug]
			if !ok {
				res = fmt.Sprintf(`{"status":"not_found","bot_slug":%q}`, slug)
			}
			results = append(results, res)
		}
		reply(http.StatusOK, `{"results":[`+strings.Join(results, ",")+`]}`)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/orgs/org-1/bots/hosting-options":
		reply(http.StatusOK, a.hosting)
	default:
		a.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected", http.StatusNotFound)
	}
}

const fakeDeviceProvider = `
provider "botyard" {
  endpoint = %q
  api_key  = "byk_test"
  org_id   = "org-1"
}
`

// A self-hosted runner: one active device that reported a policy admitting exec
// with sudo restricted to one executable, and an older revoked device that never
// reported one.
const fakeRunnerDevices = `[
  {
    "device_id": "dev-new",
    "bot_id": "bot-runner",
    "public_key": "MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE",
    "label": "eks-node-a",
    "status": "active",
    "custody_tier": "file",
    "effect_coverage": "partial",
    "enrolled_at": "2026-12-01T10:00:00Z",
    "last_seen_at": "2026-12-03T18:59:30Z",
    "revoked_at": null,
    "reported_local_host_policy": {
      "service_owner": "native",
      "enabled_operations": ["read", "write", "exec", "sudo_exec", "service_status"],
      "file_root": "/srv/botyard",
      "allow_sudo": true,
      "sudo_executables": ["/usr/bin/systemctl"],
      "browser_configured": false,
      "truncated": false,
      "reported_at": "2026-12-03T18:58:00Z"
    }
  },
  {
    "device_id": "dev-old",
    "bot_id": "bot-runner",
    "public_key": "MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAF",
    "label": null,
    "status": "revoked",
    "custody_tier": "os_keystore",
    "effect_coverage": "partial",
    "enrolled_at": "2026-11-20T09:00:00Z",
    "last_seen_at": null,
    "revoked_at": "2026-12-01T09:59:00Z",
    "reported_local_host_policy": null
  }
]`

// TestBotDevicesDataSource_SelfHosted reads a connected self-hosted bot: both
// devices newest first (revoked included), the typed reported policy, and the
// bot's presence. The output proves the documented "connected and allows exec"
// assertion works as written in the example.
func TestBotDevicesDataSource_SelfHosted(t *testing.T) {
	api, srv := newFakeDeviceAPI(t)
	api.devices["runner"] = fakeRunnerDevices
	api.presence["runner"] = `{"status":"read","bot_slug":"runner","presence":"connected","last_seen_at":"2026-12-03T18:59:30Z"}`

	const addr = "data.botyard_bot_devices.runner"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(fakeDeviceProvider, srv.URL) + `
data "botyard_bot_devices" "runner" {
  bot_slug = "runner"
}

output "ready" {
  value = data.botyard_bot_devices.runner.presence == "connected" && anytrue([
    for d in data.botyard_bot_devices.runner.devices :
    d.status == "active" && try(contains(d.reported_local_host_policy.enabled_operations, "exec"), false)
  ])
}
`,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(addr, "presence", "connected"),
				resource.TestCheckResourceAttr(addr, "presence_last_seen_at", "2026-12-03T18:59:30Z"),
				resource.TestCheckResourceAttr(addr, "devices.#", "2"),

				resource.TestCheckResourceAttr(addr, "devices.0.device_id", "dev-new"),
				resource.TestCheckResourceAttr(addr, "devices.0.label", "eks-node-a"),
				resource.TestCheckResourceAttr(addr, "devices.0.status", "active"),
				resource.TestCheckResourceAttr(addr, "devices.0.custody_tier", "file"),
				resource.TestCheckResourceAttr(addr, "devices.0.effect_coverage", "partial"),
				resource.TestCheckResourceAttr(addr, "devices.0.public_key", "MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE"),
				resource.TestCheckResourceAttr(addr, "devices.0.enrolled_at", "2026-12-01T10:00:00Z"),
				resource.TestCheckResourceAttr(addr, "devices.0.last_seen_at", "2026-12-03T18:59:30Z"),
				resource.TestCheckNoResourceAttr(addr, "devices.0.revoked_at"),
				resource.TestCheckResourceAttr(addr, "devices.0.reported_local_host_policy.service_owner", "native"),
				resource.TestCheckResourceAttr(addr, "devices.0.reported_local_host_policy.enabled_operations.#", "5"),
				resource.TestCheckResourceAttr(addr, "devices.0.reported_local_host_policy.enabled_operations.2", "exec"),
				resource.TestCheckResourceAttr(addr, "devices.0.reported_local_host_policy.file_root", "/srv/botyard"),
				resource.TestCheckResourceAttr(addr, "devices.0.reported_local_host_policy.allow_sudo", "true"),
				resource.TestCheckResourceAttr(addr, "devices.0.reported_local_host_policy.sudo_executables.#", "1"),
				resource.TestCheckResourceAttr(addr, "devices.0.reported_local_host_policy.sudo_executables.0", "/usr/bin/systemctl"),
				resource.TestCheckResourceAttr(addr, "devices.0.reported_local_host_policy.browser_configured", "false"),
				resource.TestCheckResourceAttr(addr, "devices.0.reported_local_host_policy.truncated", "false"),
				resource.TestCheckResourceAttr(addr, "devices.0.reported_local_host_policy.reported_at", "2026-12-03T18:58:00Z"),

				resource.TestCheckResourceAttr(addr, "devices.1.device_id", "dev-old"),
				resource.TestCheckNoResourceAttr(addr, "devices.1.label"),
				resource.TestCheckResourceAttr(addr, "devices.1.status", "revoked"),
				resource.TestCheckResourceAttr(addr, "devices.1.custody_tier", "os_keystore"),
				resource.TestCheckNoResourceAttr(addr, "devices.1.last_seen_at"),
				resource.TestCheckResourceAttr(addr, "devices.1.revoked_at", "2026-12-01T09:59:00Z"),
				resource.TestCheckNoResourceAttr(addr, "devices.1.reported_local_host_policy"),

				resource.TestCheckOutput("ready", "true"),
				func(_ *terraform.State) error {
					api.mu.Lock()
					defer api.mu.Unlock()
					for _, body := range api.presenceBodies {
						if body != `{"bot_slugs":["runner"]}` {
							return fmt.Errorf("presence request body = %s, want only this bot", body)
						}
					}
					if len(api.presenceBodies) == 0 {
						return fmt.Errorf("presence was never read")
					}
					return nil
				},
			),
		}},
	})
}

// TestBotDevicesDataSource_PresenceStates passes each non-connected presence
// through verbatim, with no translation: held and unknown are not offline, and
// a policy that reported truncation keeps its null file root and empty sudo
// list as reported.
func TestBotDevicesDataSource_PresenceStates(t *testing.T) {
	for _, presence := range []string{"held", "offline", "unknown"} {
		t.Run(presence, func(t *testing.T) {
			api, srv := newFakeDeviceAPI(t)
			api.devices["runner"] = `[{
  "device_id": "dev-1", "bot_id": "bot-runner", "public_key": "pk", "label": null,
  "status": "active", "custody_tier": "hardware", "effect_coverage": "partial",
  "enrolled_at": "2026-12-01T10:00:00Z", "last_seen_at": null, "revoked_at": null,
  "reported_local_host_policy": {
    "service_owner": "disabled", "enabled_operations": [], "file_root": null,
    "allow_sudo": false, "sudo_executables": [], "browser_configured": true,
    "truncated": true, "reported_at": "2026-12-02T10:00:00Z"
  }
}]`
			api.presence["runner"] = fmt.Sprintf(`{"status":"read","bot_slug":"runner","presence":%q,"last_seen_at":null}`, presence)

			const addr = "data.botyard_bot_devices.runner"
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config: fmt.Sprintf(fakeDeviceProvider, srv.URL) + `
data "botyard_bot_devices" "runner" {
  bot_slug = "runner"
}
`,
					Check: resource.ComposeAggregateTestCheckFunc(
						resource.TestCheckResourceAttr(addr, "presence", presence),
						resource.TestCheckNoResourceAttr(addr, "presence_last_seen_at"),
						resource.TestCheckResourceAttr(addr, "devices.0.reported_local_host_policy.service_owner", "disabled"),
						resource.TestCheckResourceAttr(addr, "devices.0.reported_local_host_policy.enabled_operations.#", "0"),
						resource.TestCheckNoResourceAttr(addr, "devices.0.reported_local_host_policy.file_root"),
						resource.TestCheckResourceAttr(addr, "devices.0.reported_local_host_policy.sudo_executables.#", "0"),
						resource.TestCheckResourceAttr(addr, "devices.0.reported_local_host_policy.browser_configured", "true"),
						resource.TestCheckResourceAttr(addr, "devices.0.reported_local_host_policy.truncated", "true"),
					),
				}},
			})
		})
	}
}

// TestBotDevicesDataSource_HostedBot: a bot that runs on Botyard has no devices
// and the API answers not_applicable for presence. Presence is null, not a
// made-up "offline".
func TestBotDevicesDataSource_HostedBot(t *testing.T) {
	api, srv := newFakeDeviceAPI(t)
	api.devices["assistant"] = `[]`
	api.presence["assistant"] = `{"status":"not_applicable","bot_slug":"assistant"}`

	const addr = "data.botyard_bot_devices.assistant"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(fakeDeviceProvider, srv.URL) + `
data "botyard_bot_devices" "assistant" {
  bot_slug = "assistant"
}
`,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(addr, "devices.#", "0"),
				resource.TestCheckNoResourceAttr(addr, "presence"),
				resource.TestCheckNoResourceAttr(addr, "presence_last_seen_at"),
			),
		}},
	})
}

// TestBotDevicesDataSource_UnknownBot: an unknown or invisible bot 404s on the
// device list, which surfaces as a named error.
func TestBotDevicesDataSource_UnknownBot(t *testing.T) {
	_, srv := newFakeDeviceAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(fakeDeviceProvider, srv.URL) + `
data "botyard_bot_devices" "ghost" {
  bot_slug = "ghost"
}
`,
			ExpectError: regexp.MustCompile(`Bot "ghost" not found`),
		}},
	})
}

// TestBotDevicesDataSource_PresenceNotFound: the bot vanished between the two
// reads. That is an error, not null presence.
func TestBotDevicesDataSource_PresenceNotFound(t *testing.T) {
	api, srv := newFakeDeviceAPI(t)
	api.devices["runner"] = `[]`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(fakeDeviceProvider, srv.URL) + `
data "botyard_bot_devices" "runner" {
  bot_slug = "runner"
}
`,
			ExpectError: regexp.MustCompile(`(?s)Bot "runner" not found.*device presence read did not find`),
		}},
	})
}

// TestBotHostingOptionsDataSource reads the permitted pairs and the default, and
// proves the documented plan-time guard expression works.
func TestBotHostingOptionsDataSource(t *testing.T) {
	api, srv := newFakeDeviceAPI(t)
	api.hosting = `{
  "pairs": [
    {"hosting_type": "hosted", "harness": "botyard_native"},
    {"hosting_type": "hosted", "harness": "openclaw"},
    {"hosting_type": "self_hosted", "harness": "botyard_native"}
  ],
  "default": {"hosting_type": "hosted", "harness": "botyard_native"}
}`

	const addr = "data.botyard_bot_hosting_options.this"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf(fakeDeviceProvider, srv.URL) + `
data "botyard_bot_hosting_options" "this" {}

output "self_hosted_native" {
  value = anytrue([
    for p in data.botyard_bot_hosting_options.this.pairs :
    p.hosting_type == "self_hosted" && p.harness == "botyard_native"
  ])
}

output "self_hosted_claude" {
  value = anytrue([
    for p in data.botyard_bot_hosting_options.this.pairs :
    p.hosting_type == "self_hosted" && p.harness == "claude_code"
  ])
}
`,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(addr, "pairs.#", "3"),
				resource.TestCheckResourceAttr(addr, "pairs.0.hosting_type", "hosted"),
				resource.TestCheckResourceAttr(addr, "pairs.0.harness", "botyard_native"),
				resource.TestCheckResourceAttr(addr, "pairs.2.hosting_type", "self_hosted"),
				resource.TestCheckResourceAttr(addr, "pairs.2.harness", "botyard_native"),
				resource.TestCheckResourceAttr(addr, "default.hosting_type", "hosted"),
				resource.TestCheckResourceAttr(addr, "default.harness", "botyard_native"),
				resource.TestCheckOutput("self_hosted_native", "true"),
				resource.TestCheckOutput("self_hosted_claude", "false"),
			),
		}},
	})
}
