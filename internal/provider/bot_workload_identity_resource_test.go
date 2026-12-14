package provider

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

func TestWorkloadIdentityIssuerProblem(t *testing.T) {
	cases := []struct {
		issuer string
		ok     bool
	}{
		{"https://oidc.eks.eu-west-1.amazonaws.com/id/0123456789ABCDEF", true},
		{"https://kubernetes.default.svc.cluster.local", true},
		{"https://issuer.example.com:8443/path/", true},
		{"HTTPS://issuer.example.com", true}, // the API lowercases the scheme before comparing
		{"http://issuer.example.com", false},
		{"issuer.example.com", false},
		{"https://", false},
		{"https:///path", false},
		{"https://issuer.example.com/?a=b", false},
		{"https://issuer.example.com/?", false},
		{"https://issuer.example.com/#frag", false},
		{"https://user:pw@issuer.example.com", false},
		{"https://user@issuer.example.com", false},
		{"https://issuer.example.com:443", true},
		{"https://issuer.example.com:65535/path", true},
		{"https://issuer.example.com:bad", false},
		{"https://issuer.example.com:99999", false},
		{"https://issuer.example.com:0", false},
		{"https://issuer.example.com:0443", true}, // the API reads the port as a decimal number
		{"https://issuer.example.com:", false},
		{"https://issuer.example.com:/path", false},
		{"https://issuer.example.com:+80", false},
		{"https://issuer.example.com:80:90", false},
		{"https://@issuer.example.com", false},
		// Host: a DNS name (dotted IPv4 included) or a bracketed IPv6 literal.
		{"https://10.0.0.1/id", true},
		{"https://[::1]", true},
		{"https://[2001:db8::1]:8443/id", true},
		{"https://[::ffff:10.0.0.1]", true},
		{"https://a-b.example.com", true},
		{"https://" + strings.Repeat("a", 63) + ".example.com", true},
		{"https://" + strings.Repeat("a", 64) + ".example.com", false},
		{"https://" + strings.Repeat("a.", 126) + "ab", false}, // 254 characters
		{"https://-issuer.example.com", false},
		{"https://issuer-.example.com", false},
		{"https://issuer..example.com", false},
		{"https://issuer.example.com./id", false},
		{"https://under_score.example.com", false},
		{"https://ex%41mple.com", false}, // net/url would unescape this host
		{"https://[::1", false},
		{"https://::1]", false},
		{"https://::1", false},
		{"https://[]", false},
		{"https://[10.0.0.1]", false},
		{"https://[zz::1]", false},
		{"https://x[::1]", false},
		{"https:issuer.example.com", false},
		// Path: RFC 3986 syntax with well-formed %-escapes.
		{"https://issuer.example.com/", true},
		{"https://issuer.example.com/a%20b/c", true},
		{"https://issuer.example.com/a:b@c/~d!$&'()*+,;=", true},
		{"https://issuer.example.com/a%zz", false},
		{"https://issuer.example.com/a%2", false},
		{"https://issuer.example.com/a\\b", false},
		{"https://issuer.example.com/a[b]", false},
		{"https://issuer.example.com/a\"b", false},
	}
	for _, c := range cases {
		t.Run(c.issuer, func(t *testing.T) {
			msg := workloadIdentityIssuerProblem(c.issuer)
			if c.ok && msg != "" {
				t.Fatalf("refused a valid issuer: %s", msg)
			}
			if !c.ok && msg == "" {
				t.Fatal("accepted an invalid issuer")
			}
		})
	}
	if msg := workloadIdentityIssuerProblem("https://user:hunter2@issuer.example.com"); strings.Contains(msg, "hunter2") {
		t.Fatalf("the credentials diagnostic echoes the password: %s", msg)
	}
}

func TestWorkloadIdentityIssuerValidator_SkipsUnknownAndNull(t *testing.T) {
	for _, v := range []types.String{types.StringNull(), types.StringUnknown()} {
		resp := &validator.StringResponse{}
		workloadIdentityIssuerValidator{}.ValidateString(context.Background(),
			validator.StringRequest{Path: path.Root("issuer"), ConfigValue: v}, resp)
		if resp.Diagnostics.HasError() {
			t.Fatalf("%v: %v", v, resp.Diagnostics)
		}
	}
}

func TestWorkloadIdentityPrintableASCII(t *testing.T) {
	for _, s := range []string{"botyard", "system:serviceaccount:botyard:botyard-runtime", "sts.amazonaws.com"} {
		if !workloadIdentityPrintableASCII.MatchString(s) {
			t.Errorf("refused %q", s)
		}
	}
	for _, s := range []string{"", "has space", "tab\there", "line\n", "ünïcode", "zero\u200bwidth"} {
		if workloadIdentityPrintableASCII.MatchString(s) {
			t.Errorf("accepted %q", s)
		}
	}
}

func TestWorkloadIdentityCreateError(t *testing.T) {
	problem := func(status int, code string) []byte {
		return []byte(fmt.Sprintf(`{"type":"about:blank","title":"t","status":%d,"detail":"the detail","instance":"/x","error_code":%q}`, status, code))
	}
	eligible := &client.Bot{Harness: client.BotHarnessBotyardNative}
	eligible.Slug, eligible.HostingType = "hp-probe", client.BotHostingTypeSelfHosted
	hosted := &client.Bot{Harness: client.BotHarnessBotyardNative}
	hosted.Slug, hosted.HostingType = "hp-probe", client.BotHostingTypeHosted
	claude := &client.Bot{Harness: client.BotHarnessClaudeCode}
	claude.Slug, claude.HostingType = "hp-probe", client.BotHostingTypeSelfHosted
	cases := []struct {
		name    string
		bot     *client.Bot
		status  int
		code    string
		summary string
		want    []string
		notWant []string
	}{
		{"enrolled device", eligible, 409, workloadIdentityErrBotHasDevice, "Bot already has an enrolled device",
			[]string{"Revoke the bot's device first", "the detail", `"hp-probe"`}, nil},
		{"already active", eligible, 409, workloadIdentityErrAlreadyActive, "Workload identity already registered",
			[]string{"terraform import"}, nil},
		{"limit", eligible, 409, workloadIdentityErrLimitReached, "Too many workload identities", []string{"4 active"}, nil},
		{"forbidden", eligible, 403, "forbidden", "Not allowed to register a workload identity",
			[]string{"Owner role", "self-hosted allowlist", "bot principals", "user or owner API key"}, []string{"Workload identities are only for"}},
		{"forbidden hosted bot", hosted, 403, "forbidden", "Not allowed to register a workload identity",
			[]string{"bot principals", `hosting_type = "hosted"`}, nil},
		{"bot gone", eligible, 404, "not_found", "Bot not found", nil, nil},
		{"issuer refused", eligible, 422, "validation_error", "Workload identity refused",
			[]string{"the detail", "port (1-65535)"}, []string{"Workload identities are only for"}},
		{"hosted bot 422", hosted, 422, "validation_error", "Bot cannot use workload identities",
			[]string{`hosting_type = "self_hosted", harness = "botyard_native"`, `hosting_type = "hosted"`, "HTTP 422", "the detail"}, nil},
		{"claude code bot 409", claude, 409, "bot_not_eligible", "Bot cannot use workload identities",
			[]string{`harness = "claude_code"`, "HTTP 409"}, nil},
		{"hosted bot 400", hosted, 400, "bad_request", "Bot cannot use workload identities", []string{"HTTP 400"}, nil},
		{"issuer unavailable", eligible, 422, workloadIdentityErrIssuerUnavailable, "Workload identity issuer unavailable",
			[]string{"the detail", ".well-known/openid-configuration", "HTTP 422", `"hp-probe"`}, []string{"port (1-65535)"}},
		{"issuer unavailable hosted bot", hosted, 422, workloadIdentityErrIssuerUnavailable, "Workload identity issuer unavailable", nil, nil},
		{"issuer check busy", eligible, 503, workloadIdentityErrIssuerCheckBusy, "Workload identity issuer check busy",
			[]string{"apply again", "HTTP 503"}, nil},
		{"other 503", eligible, 503, "", "Unexpected response registering bot workload identity", []string{"HTTP 503"}, nil},
		{"duplicate", eligible, 422, workloadIdentityErrDuplicate, "Unexpected response registering bot workload identity", nil, nil},
		{"other 409", eligible, 409, "something_else", "Unexpected response registering bot workload identity", []string{"HTTP 409"}, nil},
		{"server error", hosted, 500, "", "Unexpected response registering bot workload identity", []string{"HTTP 500"}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var diags diag.Diagnostics
			addWorkloadIdentityCreateError(&diags, c.bot, c.status, problem(c.status, c.code))
			if diags.ErrorsCount() != 1 {
				t.Fatalf("want one error, got %v", diags)
			}
			got := diags.Errors()[0]
			if got.Summary() != c.summary {
				t.Fatalf("summary = %q, want %q", got.Summary(), c.summary)
			}
			for _, w := range c.want {
				if !strings.Contains(got.Detail(), w) {
					t.Errorf("detail %q does not contain %q", got.Detail(), w)
				}
			}
			for _, w := range c.notWant {
				if strings.Contains(got.Detail(), w) {
					t.Errorf("detail %q contains %q", got.Detail(), w)
				}
			}
		})
	}
}

// TestWorkloadIdentityDelete pins what destroy does with each revoke answer:
// 200 and 404 (already gone) succeed, anything else is an error.
func TestWorkloadIdentityDelete(t *testing.T) {
	cases := []struct {
		status  int
		wantErr string
	}{
		{http.StatusOK, ""},
		{http.StatusNotFound, ""},
		{http.StatusForbidden, "Not allowed to revoke bot workload identity"},
		{http.StatusUnauthorized, "Unexpected response revoking bot workload identity"},
		{http.StatusInternalServerError, "Unexpected response revoking bot workload identity"},
	}
	for _, c := range cases {
		t.Run(http.StatusText(c.status), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1/orgs/org-1/bot-workload-identities/revoke" {
					t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
				}
				body, err := readBody(r)
				if err != nil || string(body["ids"]) != `["55555555-5555-4555-8555-555555555555"]` {
					t.Errorf("revoke body ids = %s (%v)", body["ids"], err)
				}
				calls.Add(1)
				writeJSON(w, c.status, `{"detail":"d","identities":[],"revoked_count":0,"revoked_session_count":0}`)
			}))
			defer srv.Close()

			ctx := context.Background()
			r := &BotWorkloadIdentityResource{data: &providerData{client: newBotClient(t, srv.URL, "byk_test"), orgID: "org-1"}}
			sresp := &resource.SchemaResponse{}
			r.Schema(ctx, resource.SchemaRequest{}, sresp)
			state := tfsdk.State{Raw: tftypes.NewValue(sresp.Schema.Type().TerraformType(ctx), nil), Schema: sresp.Schema}
			if d := state.Set(ctx, BotWorkloadIdentityResourceModel{
				ID:        types.StringValue("55555555-5555-4555-8555-555555555555"),
				BotSlug:   types.StringValue("hp-probe"),
				BotID:     types.StringValue(hpBotID),
				Issuer:    types.StringValue("https://issuer.example.com"),
				Subject:   types.StringValue("system:serviceaccount:botyard:botyard-runtime"),
				Audience:  types.StringValue("botyard"),
				CreatedAt: types.StringValue("2026-12-10T10:00:00Z"),
			}); d.HasError() {
				t.Fatal(d)
			}
			resp := &resource.DeleteResponse{}
			r.Delete(ctx, resource.DeleteRequest{State: state}, resp)
			if calls.Load() != 1 {
				t.Fatalf("revoke called %d times, want 1", calls.Load())
			}
			switch {
			case c.wantErr == "" && resp.Diagnostics.HasError():
				t.Fatalf("unexpected error: %v", resp.Diagnostics)
			case c.wantErr != "" && (!resp.Diagnostics.HasError() || resp.Diagnostics.Errors()[0].Summary() != c.wantErr):
				t.Fatalf("want %q, got %v", c.wantErr, resp.Diagnostics)
			case c.status == http.StatusForbidden && !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "bot principals"):
				t.Fatalf("the 403 diagnostic does not say bot principals are refused: %v", resp.Diagnostics)
			}
		})
	}
}

func TestWorkloadIdentityImportState_RequiresUUID(t *testing.T) {
	ctx := context.Background()
	r := &BotWorkloadIdentityResource{}
	sresp := &resource.SchemaResponse{}
	r.Schema(ctx, resource.SchemaRequest{}, sresp)
	newResp := func() *resource.ImportStateResponse {
		return &resource.ImportStateResponse{State: tfsdk.State{
			Raw: tftypes.NewValue(sresp.Schema.Type().TerraformType(ctx), nil), Schema: sresp.Schema}}
	}

	bad := newResp()
	r.ImportState(ctx, resource.ImportStateRequest{ID: "hp-probe"}, bad)
	if !bad.Diagnostics.HasError() || bad.Diagnostics.Errors()[0].Summary() != "Invalid import ID" {
		t.Fatalf("a slug was accepted as an import ID: %v", bad.Diagnostics)
	}

	good := newResp()
	r.ImportState(ctx, resource.ImportStateRequest{ID: " 55555555-5555-4555-8555-555555555555 "}, good)
	if good.Diagnostics.HasError() {
		t.Fatal(good.Diagnostics)
	}
	var id types.String
	good.State.GetAttribute(ctx, path.Root("id"), &id)
	if id.ValueString() != "55555555-5555-4555-8555-555555555555" {
		t.Fatalf("imported id = %q", id.ValueString())
	}
}
