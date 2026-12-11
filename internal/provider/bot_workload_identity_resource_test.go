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
	for _, s := range []string{"", "has space", "tab\there", "line\n", "ünïcode", "zero​width"} {
		if workloadIdentityPrintableASCII.MatchString(s) {
			t.Errorf("accepted %q", s)
		}
	}
}

func TestWorkloadIdentityCreateError(t *testing.T) {
	problem := func(status int, code string) []byte {
		return []byte(fmt.Sprintf(`{"type":"about:blank","title":"t","status":%d,"detail":"the detail","instance":"/x","error_code":%q}`, status, code))
	}
	cases := []struct {
		name    string
		status  int
		code    string
		summary string
		want    []string
	}{
		{"enrolled device", 409, workloadIdentityErrBotHasDevice, "Bot already has an enrolled device",
			[]string{"Revoke the bot's device first", "the detail", `"hp-probe"`}},
		{"already active", 409, workloadIdentityErrAlreadyActive, "Workload identity already registered",
			[]string{"terraform import"}},
		{"limit", 409, workloadIdentityErrLimitReached, "Too many workload identities", []string{"4 active"}},
		{"forbidden", 403, "forbidden", "Not allowed to register a workload identity",
			[]string{"Owner role", "self-hosted allowlist"}},
		{"bot gone", 404, "not_found", "Bot not found", nil},
		{"profile", 422, "validation_error", "Workload identity refused", []string{"self_hosted"}},
		{"duplicate", 422, workloadIdentityErrDuplicate, "Unexpected response registering bot workload identity", nil},
		{"other 409", 409, "something_else", "Unexpected response registering bot workload identity", []string{"HTTP 409"}},
		{"server error", 500, "", "Unexpected response registering bot workload identity", []string{"HTTP 500"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var diags diag.Diagnostics
			addWorkloadIdentityCreateError(&diags, "hp-probe", c.status, problem(c.status, c.code))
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
		{http.StatusInternalServerError, "Unexpected response revoking bot workload identity"},
	}
	for _, c := range cases {
		t.Run(http.StatusText(c.status), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1/orgs/org-1/bots/workload-identities/revoke" {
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
