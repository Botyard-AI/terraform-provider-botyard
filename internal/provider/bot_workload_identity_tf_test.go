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

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// wiPath is the workload-identity collection. It is its own collection, not
// under /bots, where it shadowed a bot whose slug is `workload-identities`.
const wiPath = "/v1/orgs/org-1/bot-workload-identities"

// wiOldPath is where the routes lived before monorepo #6335's rework. The fake
// fails any request to it, so a regression to the old routes cannot pass by
// falling through to the bot fake.
const wiOldPath = "/v1/orgs/org-1/bots/workload-identities"

// fakeWorkloadIdentity is one identity as the API's status union serves it:
// the Revoked variant adds revoked_at and revoked_by_user_id, the Active
// variant has neither.
type fakeWorkloadIdentity struct {
	ID        string  `json:"workload_identity_id"`
	BotID     string  `json:"bot_id"`
	Issuer    string  `json:"issuer"`
	Subject   string  `json:"subject"`
	Audience  string  `json:"audience"`
	Status    string  `json:"status"`
	Created   string  `json:"created_at"`
	CreatedBy *string `json:"created_by_user_id"`
	LastUsed  *string `json:"last_used_at"`
	RevokedAt *string `json:"revoked_at,omitempty"`
	RevokedBy *string `json:"revoked_by_user_id,omitempty"`
}

func (x *fakeWorkloadIdentity) revoke() {
	at := "2026-12-11T09:00:00Z"
	x.Status, x.RevokedAt = "revoked", &at
}

// fakeWorkloadIdentityAPI serves the workload-identity endpoints the way the
// API does, in front of fakeSelfHostedBotAPI for the bot itself (including its
// suggestions). It also serves the bot by id, as the API's bot path accepts a
// slug or an id; an import recovers the slug that way.
type fakeWorkloadIdentityAPI struct {
	t   *testing.T
	bot *fakeSelfHostedBotAPI

	mu         sync.Mutex
	identities []*fakeWorkloadIdentity
	hasDevice  bool
	// sentAudience records whether each create carried `audience` explicitly.
	sentAudience []bool
	revoked      []string
}

func newFakeWorkloadIdentityAPI(t *testing.T) (*fakeWorkloadIdentityAPI, *httptest.Server) {
	t.Helper()
	bot := &fakeSelfHostedBotAPI{t: t, hosting: "self_hosted", mode: "off"}
	api := &fakeWorkloadIdentityAPI{t: t, bot: bot}
	srv := httptest.NewServer(http.HandlerFunc(api.serve))
	t.Cleanup(srv.Close)
	return api, srv
}

func (a *fakeWorkloadIdentityAPI) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasPrefix(r.URL.Path, wiOldPath):
		a.t.Errorf("request to the pre-rework path: %s %s", r.Method, r.URL.Path)
		writeWIProblem(w, 404, "not_found", "Bot not found")
	case r.URL.Path == wiPath && r.Method == http.MethodPost:
		a.create(w, r)
	case r.URL.Path == wiPath && r.Method == http.MethodGet:
		a.list(w, r)
	case r.URL.Path == wiPath+"/revoke" && r.Method == http.MethodPost:
		a.revoke(w, r)
	case r.URL.Path == "/v1/orgs/org-1/bots/"+hpBotID:
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/v1/orgs/org-1/bots/hp-probe"
		a.bot.serve(w, r2)
	default:
		a.bot.serve(w, r)
	}
}

func writeWIProblem(w http.ResponseWriter, status int, code, detail string) {
	b, _ := json.Marshal(map[string]any{
		"type": "https://docs.botyard.io/problems/" + code, "title": code, "status": status,
		"detail": detail, "instance": wiPath, "error_code": code,
	})
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func (a *fakeWorkloadIdentityAPI) create(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var body struct {
		Identities []map[string]json.RawMessage `json:"identities"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Identities) != 1 {
		a.t.Errorf("create body: %v (%d identities)", err, len(body.Identities))
		writeWIProblem(w, 422, "validation_error", "bad body")
		return
	}
	in := body.Identities[0]
	str := func(k string) string {
		var s string
		_ = json.Unmarshal(in[k], &s)
		return s
	}
	_, hasAud := in["audience"]
	a.sentAudience = append(a.sentAudience, hasAud)
	wi := &fakeWorkloadIdentity{
		BotID: str("bot_id"), Issuer: str("issuer"), Subject: str("subject"), Audience: str("audience"),
		Status: "active", Created: "2026-12-10T10:00:00Z",
	}
	if !hasAud {
		wi.Audience = "botyard"
	}
	if wi.BotID != hpBotID || !a.bot.exists {
		writeWIProblem(w, 404, "not_found", "Bot not found")
		return
	}
	if a.bot.hosting != "self_hosted" {
		writeWIProblem(w, 422, "bot_not_eligible", "Workload identities are only for self-hosted Botyard-native bots.")
		return
	}
	if a.hasDevice {
		writeWIProblem(w, 409, workloadIdentityErrBotHasDevice, "Bot "+hpBotID+" has an enrolled device.")
		return
	}
	active := 0
	for _, x := range a.identities {
		if x.Status != "active" {
			continue
		}
		active++
		if x.Issuer == wi.Issuer && x.Subject == wi.Subject && x.Audience == wi.Audience {
			writeWIProblem(w, 409, workloadIdentityErrAlreadyActive, "already active")
			return
		}
	}
	if active >= workloadIdentityMaxActivePerBot {
		writeWIProblem(w, 409, workloadIdentityErrLimitReached, "limit")
		return
	}
	wi.ID = fmt.Sprintf("55555555-5555-4555-8555-%012d", len(a.identities)+1)
	a.identities = append(a.identities, wi)
	b, _ := json.Marshal([]*fakeWorkloadIdentity{wi})
	writeJSON(w, http.StatusCreated, string(b))
}

func (a *fakeWorkloadIdentityAPI) list(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ids := r.URL.Query()["ids"]
	includeRevoked := r.URL.Query().Get("include_revoked") == "true"
	items := []*fakeWorkloadIdentity{}
	for _, x := range a.identities {
		if x.Status == "revoked" && !includeRevoked {
			continue
		}
		if len(ids) > 0 && !containsString(ids, x.ID) {
			continue
		}
		items = append(items, x)
	}
	b, _ := json.Marshal(map[string]any{"items": items, "total": len(items), "limit": 20, "offset": 0, "has_more": false})
	writeJSON(w, http.StatusOK, string(b))
}

func (a *fakeWorkloadIdentityAPI) revoke(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var body struct {
		IDs []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		a.t.Errorf("revoke body: %v", err)
	}
	var found []*fakeWorkloadIdentity
	for _, id := range body.IDs {
		var hit *fakeWorkloadIdentity
		for _, x := range a.identities {
			if x.ID == id {
				hit = x
			}
		}
		if hit == nil {
			// All or none: one unknown id refuses the whole batch.
			writeWIProblem(w, 404, "not_found", "Workload identity not found")
			return
		}
		found = append(found, hit)
	}
	n := 0
	for _, x := range found {
		if x.Status == "active" {
			x.revoke()
			n++
		}
		a.revoked = append(a.revoked, x.ID)
	}
	b, _ := json.Marshal(map[string]any{"identities": found, "revoked_count": n, "revoked_session_count": 0})
	writeJSON(w, http.StatusOK, string(b))
}

// revokeOutOfBand revokes every active identity, as the app or API would.
func (a *fakeWorkloadIdentityAPI) revokeOutOfBand() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, x := range a.identities {
		if x.Status == "active" {
			x.revoke()
		}
	}
}

// setStatus gives every identity a raw status, as an API newer than this
// provider might.
func (a *fakeWorkloadIdentityAPI) setStatus(status string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, x := range a.identities {
		x.Status = status
	}
}

func (a *fakeWorkloadIdentityAPI) active() []fakeWorkloadIdentity {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []fakeWorkloadIdentity
	for _, x := range a.identities {
		if x.Status == "active" {
			out = append(out, *x)
		}
	}
	return out
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

const (
	wiAddr   = "botyard_bot_workload_identity.runtime"
	wiIssuer = "https://oidc.eks.eu-west-1.amazonaws.com/id/0123456789ABCDEF0123456789ABCDEF"
	wiSub    = "system:serviceaccount:botyard:botyard-runtime"
)

func workloadIdentityConfig(endpoint, subject, extra string) string {
	return hostPolicyTestConfig(endpoint, "self_hosted", "") + fmt.Sprintf(`
resource "botyard_bot_workload_identity" "runtime" {
  bot_slug = botyard_bot.hp.slug
  issuer   = %q
  subject  = %q
%s}
`, wiIssuer, subject, extra)
}

func expectActive(api *fakeWorkloadIdentityAPI, want int) resource.TestCheckFunc {
	return func(*terraform.State) error {
		if got := len(api.active()); got != want {
			return fmt.Errorf("%d active identities, want %d", got, want)
		}
		return nil
	}
}

// TestBotWorkloadIdentity_Lifecycle drives the resource through real
// Terraform: create, a clean re-plan, import by id, drift from an out-of-band
// revoke, replacement on change, and destroy revoking the identity.
func TestBotWorkloadIdentity_Lifecycle(t *testing.T) {
	t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
	api, srv := newFakeWorkloadIdentityAPI(t)
	cfg := workloadIdentityConfig(srv.URL, wiSub, "")
	var firstID string

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             expectActive(api, 0),
		Steps: []resource.TestStep{
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(wiAddr, "id", "55555555-5555-4555-8555-000000000001"),
					resource.TestCheckResourceAttr(wiAddr, "bot_slug", "hp-probe"),
					resource.TestCheckResourceAttr(wiAddr, "bot_id", hpBotID),
					resource.TestCheckResourceAttr(wiAddr, "issuer", wiIssuer),
					resource.TestCheckResourceAttr(wiAddr, "subject", wiSub),
					resource.TestCheckResourceAttr(wiAddr, "audience", "botyard"),
					resource.TestCheckResourceAttr(wiAddr, "created_at", "2026-12-10T10:00:00Z"),
					expectActive(api, 1),
					func(s *terraform.State) error {
						firstID = s.RootModule().Resources[wiAddr].Primary.ID
						api.mu.Lock()
						defer api.mu.Unlock()
						if len(api.sentAudience) != 1 || !api.sentAudience[0] {
							return fmt.Errorf("create did not send the audience explicitly: %v", api.sentAudience)
						}
						return nil
					},
				),
			},
			{
				Config:           cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
			},
			{
				// Import by id alone; the slug is recovered from the bot id.
				Config:            cfg,
				ResourceName:      wiAddr,
				ImportState:       true,
				ImportStateVerify: true,
			},
			{
				Config:        cfg,
				ResourceName:  wiAddr,
				ImportState:   true,
				ImportStateId: "hp-probe",
				ExpectError:   regexp.MustCompile(`Invalid import ID`),
			},
			{
				// Revoked outside Terraform: refresh drops it, apply registers a new one.
				PreConfig: api.revokeOutOfBand,
				Config:    cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(wiAddr, plancheck.ResourceActionCreate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(wiAddr, "id", "55555555-5555-4555-8555-000000000002"),
					expectActive(api, 1),
					func(*terraform.State) error {
						if firstID != "55555555-5555-4555-8555-000000000001" {
							return fmt.Errorf("first id = %q", firstID)
						}
						return nil
					},
				),
			},
			{
				// Every argument forces replacement; the old identity is revoked.
				Config: workloadIdentityConfig(srv.URL, "system:serviceaccount:botyard:other", ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(wiAddr, plancheck.ResourceActionDestroyBeforeCreate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(wiAddr, "id", "55555555-5555-4555-8555-000000000003"),
					resource.TestCheckResourceAttr(wiAddr, "subject", "system:serviceaccount:botyard:other"),
					expectActive(api, 1),
					func(*terraform.State) error {
						api.mu.Lock()
						defer api.mu.Unlock()
						if len(api.revoked) != 1 || api.revoked[0] != "55555555-5555-4555-8555-000000000002" {
							return fmt.Errorf("revoked = %v, want the replaced identity", api.revoked)
						}
						return nil
					},
				),
			},
			{
				Config: workloadIdentityConfig(srv.URL, "system:serviceaccount:botyard:other", `  audience = "sts.amazonaws.com"`+"\n"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(wiAddr, plancheck.ResourceActionDestroyBeforeCreate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(wiAddr, "audience", "sts.amazonaws.com"),
					expectActive(api, 1),
				),
			},
			{
				// create_before_destroy registers the new identity first: a
				// changed argument is a different tuple, so both can be active.
				Config: workloadIdentityConfig(srv.URL, "system:serviceaccount:botyard:third",
					"  audience = \"sts.amazonaws.com\"\n  lifecycle {\n    create_before_destroy = true\n  }\n"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(wiAddr, plancheck.ResourceActionCreateBeforeDestroy),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(wiAddr, "subject", "system:serviceaccount:botyard:third"),
					expectActive(api, 1),
				),
			},
		},
	})
}

// TestBotWorkloadIdentity_EnrolledDevice pins the diagnostic for a bot that
// already runs on an enrolled device.
func TestBotWorkloadIdentity_EnrolledDevice(t *testing.T) {
	t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
	api, srv := newFakeWorkloadIdentityAPI(t)
	api.hasDevice = true
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config:      workloadIdentityConfig(srv.URL, wiSub, ""),
			ExpectError: regexp.MustCompile(`(?s)Bot already has an enrolled device.*Revoke the bot's device\s+first`),
		}},
	})
	if n := len(api.active()); n != 0 {
		t.Fatalf("%d identities registered despite the refusal", n)
	}
}

// TestBotWorkloadIdentity_PlanTimeValidation refuses values the API would
// refuse, before anything is created.
func TestBotWorkloadIdentity_PlanTimeValidation(t *testing.T) {
	t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
	_, srv := newFakeWorkloadIdentityAPI(t)
	base := workloadIdentityConfig(srv.URL, wiSub, "")
	cases := map[string]struct{ from, to, want string }{
		"http issuer":     {wiIssuer, "http://issuer.example.com", `Invalid workload identity issuer`},
		"issuer query":    {wiIssuer, "https://issuer.example.com/?x=1", `Invalid workload identity issuer`},
		"issuer bad port": {wiIssuer, "https://issuer.example.com:bad", `Invalid workload identity issuer`},
		"issuer big port": {wiIssuer, "https://issuer.example.com:99999", `port must be a number from 1 to\s+65535`},
		"subject spaces":  {wiSub, "system:serviceaccount:botyard: runtime", `visible ASCII`},
		"empty subject":   {wiSub, "", `length must be between 1 and 255`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config:      strings.Replace(base, fmt.Sprintf("%q", c.from), fmt.Sprintf("%q", c.to), 1),
					PlanOnly:    true,
					ExpectError: regexp.MustCompile(c.want),
				}},
			})
		})
	}
}

// TestBotWorkloadIdentity_UnknownStatus pins the tolerant union decode: an
// identity in a status this provider does not model keeps its state (with a
// warning) instead of being dropped and registered again, and a later
// revoked status still drops it.
func TestBotWorkloadIdentity_UnknownStatus(t *testing.T) {
	t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
	api, srv := newFakeWorkloadIdentityAPI(t)
	cfg := workloadIdentityConfig(srv.URL, wiSub, "")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: cfg, Check: expectActive(api, 1)},
			{
				PreConfig:        func() { api.setStatus("suspended") },
				Config:           cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(wiAddr, "id", "55555555-5555-4555-8555-000000000001"),
					resource.TestCheckResourceAttr(wiAddr, "subject", wiSub),
				),
			},
			{
				PreConfig: func() { api.setStatus("active"); api.revokeOutOfBand() },
				Config:    cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(wiAddr, plancheck.ResourceActionCreate),
				}},
				Check: resource.TestCheckResourceAttr(wiAddr, "id", "55555555-5555-4555-8555-000000000002"),
			},
		},
	})
}

// TestBotWorkloadIdentity_IneligibleBot pins the diagnostic for a bot that is
// not a self-hosted Botyard-native bot: it names the bot's actual profile.
func TestBotWorkloadIdentity_IneligibleBot(t *testing.T) {
	t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
	api, srv := newFakeWorkloadIdentityAPI(t)
	cfg := strings.Replace(workloadIdentityConfig(srv.URL, wiSub, ""),
		`hosting_type = "self_hosted"`, `hosting_type = "hosted"`, 1)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			PreConfig: func() {
				api.bot.mu.Lock()
				defer api.bot.mu.Unlock()
				api.bot.hosting = "hosted"
			},
			Config:      cfg,
			ExpectError: regexp.MustCompile(`(?s)Bot cannot use workload identities.*hosting_type = "hosted"`),
		}},
	})
	if n := len(api.active()); n != 0 {
		t.Fatalf("%d identities registered despite the refusal", n)
	}
}
