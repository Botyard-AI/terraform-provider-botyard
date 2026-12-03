package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

// A 200 whose body is not a bot must stop Read with a diagnostic, not hand
// mapBotResource a zero Bot whose empty id/slug would overwrite saved identity.
// The generated parser accepts each of these bodies as JSON200, so the guard
// has to be decodeBotResponse's.
func TestDecodeBotResponse_MalformedSuccessBodyErrors(t *testing.T) {
	for name, body := range map[string]string{
		"null":         `null`,
		"empty object": `{}`,
		"problem":      `{"type":"about:blank","title":"Internal Server Error","status":500,"detail":"boom"}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()

			c := newBotClient(t, srv.URL, "byk_test")
			resp, err := c.GetBotV1OrgsOrgIdBotsBotSlugGetWithResponse(context.Background(), "org-1", "my-bot")
			if err != nil {
				t.Fatalf("GetBot...: %v", err)
			}
			if resp.JSON200 == nil {
				t.Fatalf("the generated parser did not take %s as JSON200; this test no longer exercises the Read guard", body)
			}
			var diags diag.Diagnostics
			bot, ok := decodeBotResponse(resp.Body, "Read", &diags)
			if ok || bot != nil {
				t.Fatalf("decoded %+v from %s, want a failure", bot, body)
			}
			if !diags.HasError() || !strings.Contains(diags.Errors()[0].Summary(), "Unreadable bot response") {
				t.Errorf("diagnostics = %v, want an Unreadable bot response error", diags)
			}
		})
	}
}

// Controls: a real bot body decodes with a known harness, without one, and
// with one this provider does not model.
func TestDecodeBotResponse_ValidIdentityDecodes(t *testing.T) {
	for name, body := range map[string]string{
		"known harness":   `{"id":"b-1","slug":"my-bot","harness":"openclaw"}`,
		"missing harness": `{"id":"b-1","slug":"my-bot"}`,
		"unknown harness": `{"id":"b-1","slug":"my-bot","harness":"hermes"}`,
	} {
		var diags diag.Diagnostics
		bot, ok := decodeBotResponse([]byte(body), "Read", &diags)
		if !ok || diags.HasError() {
			t.Errorf("%s: want a decode, got diagnostics %v", name, diags)
			continue
		}
		if bot.Id != "b-1" || bot.Slug != "my-bot" {
			t.Errorf("%s: identity = %q/%q", name, bot.Id, bot.Slug)
		}
	}
}
