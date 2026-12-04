package provider

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// fakeSelfHostedBotAPI serves one self-hosted botyard_native bot and stores
// native_config.host_policy the way the API does for SELF_HOSTED bots: as
// given, never healed, so a cleared policy reads back as null.
//
// It records how every config write carried host_policy ("omitted", "null" or
// "object") and refuses, like a REPLACE_WHOLE contract would be broken by, any
// object that leaves out a top-level key.
type fakeSelfHostedBotAPI struct {
	t *testing.T

	mu      sync.Mutex
	exists  bool
	hosting string
	mode    string
	policy  json.RawMessage
	wire    []string
	partial []string
	// browserSentNull records a write that sent `browser: null` explicitly.
	browserSentNull bool
}

// hpBotID is a UUID: an import reads the bot's pack installs by id.
const hpBotID = "44444444-4444-4444-8444-444444444444"

func newFakeSelfHostedBotAPI(t *testing.T) (*fakeSelfHostedBotAPI, *httptest.Server) {
	t.Helper()
	api := &fakeSelfHostedBotAPI{t: t, hosting: "self_hosted", mode: "off"}
	srv := httptest.NewServer(http.HandlerFunc(api.serve))
	t.Cleanup(srv.Close)
	return api, srv
}

// seed creates the bot out of band, as `terraform import` finds it.
func (a *fakeSelfHostedBotAPI) seed(policy string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.exists = true
	if policy != "" {
		a.policy = json.RawMessage(policy)
	}
}

func (a *fakeSelfHostedBotAPI) wireLog() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.wire...)
}

// storedPolicy is the stored policy's top-level fields, each still raw JSON
// so an explicit null stays distinguishable from an absent key.
func (a *fakeSelfHostedBotAPI) storedPolicy() map[string]json.RawMessage {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.policy == nil {
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(a.policy, &m); err != nil {
		a.t.Errorf("decode stored policy: %v", err)
	}
	return m
}

func (a *fakeSelfHostedBotAPI) serve(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()

	const base = "/v1/orgs/org-1/bots"
	const bot = base + "/hp-probe"
	switch {
	case r.Method == http.MethodPost && r.URL.Path == base:
		a.applyConfig(r)
		a.exists = true
		a.writeBot(w, http.StatusCreated)
	case r.Method == http.MethodGet && r.URL.Path == bot && a.exists:
		a.writeBot(w, http.StatusOK)
	case r.Method == http.MethodPatch && r.URL.Path == bot && a.exists:
		a.writeBot(w, http.StatusOK)
	case r.Method == http.MethodPatch && r.URL.Path == bot+"/config" && a.exists:
		a.applyConfig(r)
		a.writeBot(w, http.StatusOK)
	case r.Method == http.MethodDelete && r.URL.Path == bot && a.exists:
		a.exists = false
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && r.URL.Path == bot+"/suggestions" && a.exists:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"skills":[],"tools":[],"opt_out":false}`))
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"detail":"not found"}`))
	}
}

// hostPolicyKeys is every top-level scalar HostPolicy field. A whole-object
// write carries all of them, unset ones as explicit null. `browser` is the
// exception: unset, it is omitted (never sent as `browser: null`), and the
// API reads it back as null, which the fake mirrors.
var hostPolicyKeys = []string{
	"service_owner", "enabled", "root", "allow_sudo",
	"sudo_executables", "child_oom_score_adj",
}

func (a *fakeSelfHostedBotAPI) applyConfig(r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		a.t.Errorf("read body: %v", err)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		a.t.Errorf("decode body %s: %v", raw, err)
	}
	var cfg map[string]json.RawMessage
	if c := body["config"]; len(c) > 0 {
		if err := json.Unmarshal(c, &cfg); err != nil {
			a.t.Errorf("decode config %s: %v", c, err)
		}
	}
	if ts := cfg["tool_search"]; len(ts) > 0 && string(ts) != "null" {
		var v struct {
			Mode *string `json:"mode"`
		}
		if err := json.Unmarshal(ts, &v); err != nil {
			a.t.Errorf("decode tool_search %s: %v", ts, err)
		}
		if v.Mode != nil {
			a.mode = *v.Mode
		}
	}
	hp, sent := cfg["host_policy"]
	switch {
	case !sent:
		a.wire = append(a.wire, "omitted")
	case string(hp) == "null":
		a.wire = append(a.wire, "null")
		a.policy = nil
	default:
		a.wire = append(a.wire, "object")
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(hp, &obj); err != nil {
			a.t.Errorf("decode host_policy %s: %v", hp, err)
		}
		for _, k := range hostPolicyKeys {
			if _, ok := obj[k]; !ok {
				a.partial = append(a.partial, k)
			}
		}
		if b, ok := obj["browser"]; ok && string(b) == "null" {
			a.browserSentNull = true
		}
		// Like the API, an unset browser is stored and returned as null.
		if _, ok := obj["browser"]; !ok {
			obj["browser"] = json.RawMessage("null")
		}
		norm, err := json.Marshal(obj)
		if err != nil {
			a.t.Errorf("encode host_policy: %v", err)
		}
		a.policy = norm
	}
}

// fakeSelfHostedDesiredConfig is the native desired_config the fake returns.
// HostPolicy is kept raw: the fake stores exactly what was written.
type fakeSelfHostedDesiredConfig struct {
	BotType    string          `json:"bot_type"`
	Model      fakeModelRef    `json:"model"`
	ToolSearch fakeToolSearch  `json:"tool_search"`
	HostPolicy json.RawMessage `json:"host_policy"`
}

func (a *fakeSelfHostedBotAPI) writeBot(w http.ResponseWriter, status int) {
	dc := fakeSelfHostedDesiredConfig{
		BotType:    "native",
		Model:      fakeModelRef{Provider: "botyard", Model: "m"},
		ToolSearch: fakeToolSearch{Mode: a.mode, AutoThresholdPercent: 40},
		HostPolicy: a.policy, // a nil RawMessage marshals as null
	}
	dcRaw, err := json.Marshal(dc)
	if err != nil {
		a.t.Errorf("encode desired_config: %v", err)
	}
	b, err := json.Marshal(fakeNativeBot{
		ID: hpBotID, Slug: "hp-probe", OrgID: "org-1", ClusterID: "c-1",
		Name: "hp-probe", Namespace: "bot-hp-probe", Tier: "starter",
		RuntimeClass: "kata_qemu", StorageClass: "cluster_default",
		RuntimePrivilegeMode: "standard", OnboardingState: "complete",
		HealthStatus: "healthy", DesiredState: "running", ConfigGeneration: 1,
		HostingType: a.hosting, Harness: "botyard_native",
		CreatedAt: "2026-12-03T10:00:00Z", UpdatedAt: "2026-12-03T10:00:00Z",
		DesiredConfig: dcRaw,
	})
	if err != nil {
		a.t.Errorf("encode bot: %v", err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// hostPolicyTestConfig is an unprotected bot (deletion_protection = false), so
// the post-test destroy can delete it. hostPolicyProtected removes the opt-out.
func hostPolicyTestConfig(endpoint, hosting, nativeBody string) string {
	native := ""
	if nativeBody != "" {
		native = fmt.Sprintf("  native_config = {\n    %s\n  }\n", nativeBody)
	}
	return fmt.Sprintf(`
terraform {
  required_providers {
    botyard = { source = "Botyard-AI/botyard" }
  }
}

provider "botyard" {
  endpoint = %q
  api_key  = "byk_test"
  org_id   = "org-1"
}

resource "botyard_bot" "hp" {
  deletion_protection = false
  name         = "hp-probe"
  hosting_type = %q
  harness      = "botyard_native"
%s}
`, endpoint, hosting, native)
}

// hostPolicyProtected is config with the deletion_protection opt-out removed:
// the default, protected bot.
func hostPolicyProtected(config string) string {
	return strings.Replace(config, "  deletion_protection = false\n", "", 1)
}

const hpMinimal = `host_policy = {
      service_owner = "native"
      enabled       = ["read", "write", "exec", "service_status"]
    }`

const hpFull = `host_policy = {
      service_owner       = "native"
      enabled             = ["read", "exec", "sudo_exec", "service_start", "service_logs"]
      root                = "/srv/bot"
      allow_sudo          = true
      sudo_executables    = ["/usr/bin/apt-get", "/usr/bin/systemctl"]
      child_oom_score_adj = 500
      browser = {
        executable        = "/opt/chrome/chrome"
        mmap_shim         = "/opt/chrome/shim.so"
        library_path      = ["/opt/chrome/lib", "/opt/extra/lib"]
        cache_dir         = "/var/cache/browser"
        display           = ":99"
        allow_unsandboxed = false
        helper = {
          node   = "/usr/bin/node"
          script = "/opt/helper/index.js"
        }
        view = {
          xvfb       = "/usr/bin/Xvfb"
          x11vnc     = "/usr/bin/x11vnc"
          websockify = "/usr/bin/websockify"
          novnc      = "/usr/share/novnc"
          vnc_port   = 5901
          web_port   = 6081
        }
      }
    }`

func expectWire(api *fakeSelfHostedBotAPI, want ...string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		got := api.wireLog()
		if strings.Join(got, ",") != strings.Join(want, ",") {
			return fmt.Errorf("host_policy on the wire: got %v, want %v", got, want)
		}
		api.mu.Lock()
		defer api.mu.Unlock()
		if len(api.partial) > 0 {
			return fmt.Errorf("host_policy object missing keys %v: writes must be whole-object", api.partial)
		}
		if api.browserSentNull {
			return fmt.Errorf("host_policy sent an explicit browser: null; an unset browser must be omitted")
		}
		return nil
	}
}

// TestHostPolicy_SelfHostedRoundTrip drives real Terraform core: create with a
// minimal policy, re-plan clean, replace it with a full browser policy (sent as
// one whole object), re-plan clean, then drop it and see an explicit null clear
// the server's copy.
func TestHostPolicy_SelfHostedRoundTrip(t *testing.T) {
	t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
	api, srv := newFakeSelfHostedBotAPI(t)
	const addr = "botyard_bot.hp"
	minimal := hostPolicyTestConfig(srv.URL, "self_hosted", hpMinimal)
	full := hostPolicyTestConfig(srv.URL, "self_hosted", hpFull)
	cleared := hostPolicyTestConfig(srv.URL, "self_hosted", `tool_search = { mode = "off" }`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: minimal,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "native_config.host_policy.service_owner", "native"),
					resource.TestCheckResourceAttr(addr, "native_config.host_policy.enabled.#", "4"),
					resource.TestCheckTypeSetElemAttr(addr, "native_config.host_policy.enabled.*", "service_status"),
					resource.TestCheckResourceAttr(addr, "native_config.host_policy.allow_sudo", "false"),
					resource.TestCheckResourceAttr(addr, "native_config.host_policy.sudo_executables.#", "0"),
					resource.TestCheckNoResourceAttr(addr, "native_config.host_policy.root"),
					resource.TestCheckNoResourceAttr(addr, "native_config.host_policy.browser"),
					resource.TestCheckResourceAttrSet(addr, "native_config.host_policy_json"),
					expectWire(api, "object"),
					func(*terraform.State) error {
						p := api.storedPolicy()
						for _, k := range []string{"root", "child_oom_score_adj", "browser"} {
							if v, ok := p[k]; !ok || string(v) != "null" {
								return fmt.Errorf("stored %s = %s (present %v), want explicit null", k, v, ok)
							}
						}
						return nil
					},
				),
			},
			{
				Config: minimal,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: full,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(addr, plancheck.ResourceActionUpdate),
					},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "id", hpBotID),
					resource.TestCheckResourceAttr(addr, "native_config.host_policy.root", "/srv/bot"),
					resource.TestCheckResourceAttr(addr, "native_config.host_policy.allow_sudo", "true"),
					resource.TestCheckResourceAttr(addr, "native_config.host_policy.child_oom_score_adj", "500"),
					resource.TestCheckResourceAttr(addr, "native_config.host_policy.browser.library_path.1", "/opt/extra/lib"),
					resource.TestCheckResourceAttr(addr, "native_config.host_policy.browser.helper.node", "/usr/bin/node"),
					resource.TestCheckResourceAttr(addr, "native_config.host_policy.browser.view.vnc_port", "5901"),
					resource.TestCheckNoResourceAttr(addr, "native_config.host_policy.browser.view.display"),
					expectWire(api, "object", "object"),
				),
			},
			{
				Config: full,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				// Dropping host_policy clears it: the whole-object field is
				// sent as explicit null, and the self-hosted API keeps null.
				Config: cleared,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(addr, "native_config.host_policy"),
					resource.TestCheckNoResourceAttr(addr, "native_config.host_policy_json"),
					expectWire(api, "object", "object", "null"),
					func(*terraform.State) error {
						if p := api.storedPolicy(); p != nil {
							return fmt.Errorf("server still holds a policy with %d fields after host_policy was removed", len(p))
						}
						return nil
					},
				),
			},
			{
				// With no policy declared or held, later writes leave the
				// field alone rather than sending null on every apply.
				Config: hostPolicyTestConfig(srv.URL, "self_hosted", `tool_search = { mode = "always" }`),
				Check:  expectWire(api, "object", "object", "null", "omitted"),
			},
		},
	})
}

// TestHostPolicy_NullClears pins that an explicit `host_policy = null` is the
// same as removing the attribute: the policy is cleared, not left in place.
func TestHostPolicy_NullClears(t *testing.T) {
	t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
	api, srv := newFakeSelfHostedBotAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: hostPolicyTestConfig(srv.URL, "self_hosted", hpMinimal)},
			{
				Config: hostPolicyTestConfig(srv.URL, "self_hosted", `host_policy = null`),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr("botyard_bot.hp", "native_config.host_policy"),
					expectWire(api, "object", "null"),
				),
			},
			{
				Config: hostPolicyTestConfig(srv.URL, "self_hosted", `host_policy = null`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}

// TestHostPolicy_PlanTimeRejections: everything here fails at plan, before any
// request, so the platform never stores a policy the daemon would refuse.
func TestHostPolicy_PlanTimeRejections(t *testing.T) {
	t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
	api, srv := newFakeSelfHostedBotAPI(t)
	sh := func(body string) string { return hostPolicyTestConfig(srv.URL, "self_hosted", body) }

	cases := []struct {
		name   string
		config string
		want   string
	}{
		{
			// The `jack` incident: an operation the daemon does not know.
			name:   "unknown operation",
			config: sh(`host_policy = { service_owner = "native", enabled = ["read", "jack"] }`),
			want:   `(?s)Invalid Attribute Value Match.*"jack"`,
		},
		{
			name:   "unknown service_owner",
			config: sh(`host_policy = { service_owner = "systemd" }`),
			want:   `Invalid Attribute Value Match`,
		},
		{
			name:   "hosted bot",
			config: hostPolicyTestConfig(srv.URL, "hosted", hpMinimal),
			want:   `host_policy requires a self-hosted bot`,
		},
		{
			name: "browser without native service owner",
			config: sh(`host_policy = {
      service_owner = "disabled"
      browser = { executable = "/opt/chrome/chrome" }
    }`),
			want: `service_owner = "native"`,
		},
		{
			name: "relative browser executable",
			config: sh(`host_policy = {
      service_owner = "native"
      browser = { executable = "chrome" }
    }`),
			want: `Path must be absolute`,
		},
		{
			name: "relative library path",
			config: sh(`host_policy = {
      service_owner = "native"
      browser = { executable = "/opt/chrome/chrome", library_path = ["lib"] }
    }`),
			want: `Path must be absolute`,
		},
		{
			name: "view display mismatch",
			config: sh(`host_policy = {
      service_owner = "native"
      browser = {
        executable = "/opt/chrome/chrome"
        display    = ":1"
        view = {
          xvfb = "/usr/bin/Xvfb", x11vnc = "/usr/bin/x11vnc"
          websockify = "/usr/bin/websockify", novnc = "/usr/share/novnc"
        }
      }
    }`),
			want: `display`,
		},
		{
			name:   "oom score out of range",
			config: sh(`host_policy = { child_oom_score_adj = 0 }`),
			want:   `Invalid Attribute Value`,
		},
	}
	steps := make([]resource.TestStep, 0, len(cases))
	for _, c := range cases {
		steps = append(steps, resource.TestStep{
			Config:      c.config,
			PlanOnly:    true,
			ExpectError: regexp.MustCompile(c.want),
		})
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps:                    steps,
	})
	if got := api.wireLog(); len(got) != 0 {
		t.Fatalf("rejected configs reached the API: %v", got)
	}
}

// TestHostPolicy_Import: a self-hosted bot whose policy was set outside
// Terraform imports with that policy, and the matching config plans clean.
// Matching it does not make Terraform its owner: nothing was written, so
// dropping the declaration afterwards leaves the policy on the bot.
// Import saves the bot as protected, so the import and the clean plan use the
// default (protected) config. A last flag-only step turns protection off,
// without an API write, so the post-test destroy can delete it.
func TestHostPolicy_Import(t *testing.T) {
	t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
	api, srv := newFakeSelfHostedBotAPI(t)
	api.seed(hpSeed)
	const addr = "botyard_bot.hp"
	config := hostPolicyProtected(hostPolicyTestConfig(srv.URL, "self_hosted", hpMinimal))
	dropped := hostPolicyTestConfig(srv.URL, "self_hosted", `tool_search = { mode = "always" }`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:             config,
				ResourceName:       addr,
				ImportState:        true,
				ImportStateId:      "hp-probe",
				ImportStatePersist: true,
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					if len(states) != 1 {
						return fmt.Errorf("imported %d instances", len(states))
					}
					attrs := states[0].Attributes
					want := map[string]string{
						"native_config.host_policy.service_owner": "native",
						"native_config.host_policy.enabled.#":     "4",
						"native_config.host_policy.allow_sudo":    "false",
					}
					keys := make([]string, 0, len(want))
					for k := range want {
						keys = append(keys, k)
					}
					sort.Strings(keys)
					for _, k := range keys {
						if attrs[k] != want[k] {
							return fmt.Errorf("imported %s = %q, want %q", k, attrs[k], want[k])
						}
					}
					return nil
				},
			},
			{
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: expectWire(api),
			},
			{
				Config: hostPolicyProtected(dropped),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(addr, "native_config.host_policy"),
					expectWire(api, "omitted"),
					expectStoredPolicy(api, true),
				),
			},
			{
				Config: dropped,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "deletion_protection", "false"),
					expectWire(api, "omitted"),
				),
			},
		},
	})
}

// TestHostPolicy_ImportOmitted: importing a bot whose policy was set outside
// Terraform, into a configuration that does not declare one, must not clear
// it. The import only observed the policy; Terraform never wrote it.
func TestHostPolicy_ImportOmitted(t *testing.T) {
	t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
	api, srv := newFakeSelfHostedBotAPI(t)
	api.seed(hpSeed)
	const addr = "botyard_bot.hp"
	unprotected := hostPolicyTestConfig(srv.URL, "self_hosted", `tool_search = { mode = "always" }`)
	config := hostPolicyProtected(unprotected)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:             config,
				ResourceName:       addr,
				ImportState:        true,
				ImportStateId:      "hp-probe",
				ImportStatePersist: true,
			},
			{
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "native_config.tool_search.mode", "always"),
					resource.TestCheckNoResourceAttr(addr, "native_config.host_policy"),
					expectWire(api, "omitted"),
					expectStoredPolicy(api, true),
				),
			},
			{
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: unprotected,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "deletion_protection", "false"),
					expectWire(api, "omitted"),
					expectStoredPolicy(api, true),
				),
			},
		},
	})
}

// TestHostPolicy_ImportThenOwn: once Terraform writes a declared policy over
// an imported one, it owns it, and removing the declaration clears it.
func TestHostPolicy_ImportThenOwn(t *testing.T) {
	t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
	api, srv := newFakeSelfHostedBotAPI(t)
	api.seed(hpSeed)
	const addr = "botyard_bot.hp"
	full := hostPolicyProtected(hostPolicyTestConfig(srv.URL, "self_hosted", hpFull))
	unprotected := hostPolicyTestConfig(srv.URL, "self_hosted", `tool_search = { mode = "off" }`)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:             full,
				ResourceName:       addr,
				ImportState:        true,
				ImportStateId:      "hp-probe",
				ImportStatePersist: true,
			},
			{
				Config: full,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(addr, "native_config.host_policy.root", "/srv/bot"),
					expectWire(api, "object"),
				),
			},
			{
				Config: hostPolicyProtected(unprotected),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(addr, "native_config.host_policy"),
					expectWire(api, "object", "null"),
					expectStoredPolicy(api, false),
				),
			},
			{
				Config: unprotected,
				Check:  expectWire(api, "object", "null"),
			},
		},
	})
}

// hpSeed is a full server-side dump of hpMinimal, the way the API serializes
// a stored policy.
const hpSeed = `{"service_owner":"native","enabled":["read","write","exec","service_status"],` +
	`"root":null,"allow_sudo":false,"sudo_executables":[],"child_oom_score_adj":null,"browser":null}`

// expectStoredPolicy checks whether the fake API still holds a policy.
func expectStoredPolicy(api *fakeSelfHostedBotAPI, want bool) resource.TestCheckFunc {
	return func(*terraform.State) error {
		p := api.storedPolicy()
		if got := p != nil; got != want {
			return fmt.Errorf("server holds a policy: %v, want %v", got, want)
		}
		if want && string(p["service_owner"]) != `"native"` {
			return fmt.Errorf("stored service_owner = %s, want the seeded \"native\"", p["service_owner"])
		}
		return nil
	}
}
