package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

const (
	wiActiveJSON = `{"workload_identity_id":"55555555-5555-4555-8555-000000000001","bot_id":"44444444-4444-4444-8444-444444444444",` +
		`"issuer":"https://issuer.example.com","subject":"system:serviceaccount:botyard:runtime","audience":"botyard",` +
		`"status":"active","created_at":"2026-12-10T10:00:00Z","created_by_user_id":null,"last_used_at":null}`
	wiRevokedJSON = `{"workload_identity_id":"55555555-5555-4555-8555-000000000002","bot_id":"44444444-4444-4444-8444-444444444444",` +
		`"issuer":"https://issuer.example.com","subject":"system:serviceaccount:botyard:runtime","audience":"botyard",` +
		`"status":"revoked","created_at":"2026-12-10T10:00:00Z","created_by_user_id":"u-1","last_used_at":"2026-12-10T11:00:00Z",` +
		`"revoked_at":"2026-12-11T09:00:00Z","revoked_by_user_id":null}`
	// wiFutureJSON is a status this client does not model, with a field it
	// does not know either.
	wiFutureJSON = `{"workload_identity_id":"55555555-5555-4555-8555-000000000003","bot_id":"44444444-4444-4444-8444-444444444444",` +
		`"issuer":"https://issuer.example.com","subject":"s","audience":"botyard",` +
		`"status":"suspended","created_at":"2026-12-10T10:00:00Z","suspended_until":"2027-01-01T00:00:00Z"}`
)

func TestDecodeWorkloadIdentity_Active(t *testing.T) {
	w, err := DecodeWorkloadIdentity([]byte(wiActiveJSON))
	if err != nil {
		t.Fatal(err)
	}
	if w.Status != WorkloadIdentityStatusActive || !w.Status.Known() || w.Issuer != "https://issuer.example.com" ||
		w.CreatedAt.IsZero() || w.LastUsedAt != nil {
		t.Fatalf("decoded %+v", w)
	}
	a, err := w.Active()
	if err != nil || a.WorkloadIdentityId != w.WorkloadIdentityId || a.Status != ActiveWorkloadIdentityStatusActive {
		t.Fatalf("Active() = %+v, %v", a, err)
	}
	if _, err := w.Revoked(); !errors.Is(err, ErrWorkloadIdentityVariant) || !strings.Contains(err.Error(), "is active, not revoked") {
		t.Fatalf("Revoked() on an active identity: %v", err)
	}
}

// jsonFieldTypes maps each JSON field of struct type t to its Go type.
func jsonFieldTypes(t reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		out[name] = f.Type
	}
	return out
}

// TestWorkloadIdentitySharedIsCommonToEveryVariant pins that the generated
// Active variant, used as the shared projection, is exactly the fields every
// variant has: each of its fields except the per-variant `status` const is in
// Revoked with the same type, and Revoked has nothing else but `status` and
// `revoked_*`. A regeneration that gives Active a field of its own, or gives
// Revoked a new shared field, fails here instead of decoding the wrong thing.
func TestWorkloadIdentitySharedIsCommonToEveryVariant(t *testing.T) {
	shared := jsonFieldTypes(reflect.TypeOf(workloadIdentityShared{}))
	revoked := jsonFieldTypes(reflect.TypeOf(RevokedWorkloadIdentity{}))
	revokedOnly := map[string]bool{"status": true, "revoked_at": true, "revoked_by_user_id": true}
	if _, ok := shared["status"]; !ok {
		t.Fatal("ActiveWorkloadIdentity no longer has `status`")
	}
	for f, typ := range shared {
		if f == "status" {
			continue
		}
		if rt, ok := revoked[f]; !ok {
			t.Errorf("ActiveWorkloadIdentity has %q, which RevokedWorkloadIdentity does not", f)
		} else if rt != typ {
			t.Errorf("%q is %v in ActiveWorkloadIdentity but %v in RevokedWorkloadIdentity", f, typ, rt)
		}
	}
	for f := range revoked {
		if _, ok := shared[f]; !ok && !revokedOnly[f] {
			t.Errorf("RevokedWorkloadIdentity has %q, which ActiveWorkloadIdentity does not", f)
		}
	}
	for f := range revokedOnly {
		if _, ok := revoked[f]; !ok {
			t.Errorf("RevokedWorkloadIdentity no longer has %q", f)
		}
	}
}

// TestDecodedWorkloadIdentity_OpenStatusShadowsGenerated pins that the open
// Status, not the embedded generated const, receives `status`, so a revoked
// or unknown status is kept as found.
func TestDecodedWorkloadIdentity_OpenStatusShadowsGenerated(t *testing.T) {
	for _, raw := range []string{wiRevokedJSON, wiFutureJSON} {
		w, err := DecodeWorkloadIdentity([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if w.Status == "" || w.workloadIdentityShared.Status != "" {
			t.Fatalf("status = %q, embedded status = %q", w.Status, w.workloadIdentityShared.Status)
		}
	}
}

func TestDecodeWorkloadIdentity_Revoked(t *testing.T) {
	w, err := DecodeWorkloadIdentity([]byte(wiRevokedJSON))
	if err != nil {
		t.Fatal(err)
	}
	r, err := w.Revoked()
	if err != nil {
		t.Fatal(err)
	}
	if r.RevokedAt.IsZero() || r.RevokedByUserId != nil || r.CreatedByUserId == nil || *r.CreatedByUserId != "u-1" || r.LastUsedAt == nil {
		t.Fatalf("revoked variant %+v", r)
	}
	if _, err := w.Active(); !errors.Is(err, ErrWorkloadIdentityVariant) {
		t.Fatalf("Active() on a revoked identity: %v", err)
	}
}

func TestDecodeWorkloadIdentity_RevokedWithoutRevokedAt(t *testing.T) {
	raw := strings.Replace(wiRevokedJSON, `"revoked_at":"2026-12-11T09:00:00Z",`, "", 1)
	w, err := DecodeWorkloadIdentity([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Revoked(); err == nil || !strings.Contains(err.Error(), "no revoked_at") {
		t.Fatalf("want a missing revoked_at error, got %v", err)
	}
}

// TestDecodeWorkloadIdentity_UnknownStatus pins Option A: an unknown status
// decodes every shared field, and is an error only through the accessors.
func TestDecodeWorkloadIdentity_UnknownStatus(t *testing.T) {
	w, err := DecodeWorkloadIdentity([]byte(wiFutureJSON))
	if err != nil {
		t.Fatalf("an unknown status must not fail decoding: %v", err)
	}
	if w.Status != "suspended" || w.Status.Known() || w.Subject != "s" || w.BotId == "" || w.CreatedAt.IsZero() {
		t.Fatalf("decoded %+v", w)
	}
	for name, call := range map[string]func() error{
		"Active":  func() error { _, err := w.Active(); return err },
		"Revoked": func() error { _, err := w.Revoked(); return err },
	} {
		err := call()
		var ve *WorkloadIdentityVariantError
		if !errors.As(err, &ve) || ve.Status != "suspended" || !strings.Contains(err.Error(), "not one this provider version models") {
			t.Errorf("%s(): %v", name, err)
		}
	}
}

func TestDecodeWorkloadIdentity_NoStatus(t *testing.T) {
	raw := strings.Replace(wiActiveJSON, `"status":"active",`, "", 1)
	w, err := DecodeWorkloadIdentity([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Active(); err == nil || !strings.Contains(err.Error(), "has no status") {
		t.Fatalf("Active() without status: %v", err)
	}
}

func TestDecodeWorkloadIdentity_RejectsNonIdentities(t *testing.T) {
	for _, raw := range []string{``, `null`, `[]`, `"x"`, `{}`, `{"workload_identity_id":"x"}`,
		`{"type":"about:blank","title":"Not Found","status":404}`, `{"workload_identity_id":1}`} {
		if _, err := DecodeWorkloadIdentity([]byte(raw)); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
}

func TestDecodeWorkloadIdentities(t *testing.T) {
	got, err := DecodeWorkloadIdentities([]byte("[" + wiActiveJSON + "," + wiRevokedJSON + "," + wiFutureJSON + "]"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Status != "active" || got[1].Status != "revoked" || got[2].Status != "suspended" {
		t.Fatalf("decoded %+v", got)
	}
	// Each item keeps its own raw object for the accessors.
	if r, err := got[1].Revoked(); err != nil || r.WorkloadIdentityId != got[1].WorkloadIdentityId {
		t.Fatalf("Revoked() on item 1: %+v, %v", r, err)
	}
	if _, err := DecodeWorkloadIdentities([]byte(`{"items":[]}`)); err == nil {
		t.Fatal("accepted an object as a list")
	}
	if _, err := DecodeWorkloadIdentities([]byte("[" + wiActiveJSON + `,{}]`)); err == nil || !strings.Contains(err.Error(), "item 1") {
		t.Fatalf("want an item 1 error, got %v", err)
	}
}

type wiRequest struct {
	method, path, query, auth, contentType string
	body                                   map[string]json.RawMessage
}

// newWIServer records each request and answers with the given status/body.
func newWIServer(t *testing.T, status int, body string) (*ClientWithResponses, *[]wiRequest) {
	t.Helper()
	var got []wiRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := wiRequest{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery,
			auth: r.Header.Get("Authorization"), contentType: r.Header.Get("Content-Type")}
		if b, _ := io.ReadAll(r.Body); len(b) > 0 {
			if err := json.Unmarshal(b, &rec.body); err != nil {
				t.Errorf("request body %q: %v", b, err)
			}
		}
		got = append(got, rec)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	// A server URL with a base path must keep it, as for generated calls.
	c, err := NewClientWithResponses(srv.URL+"/api", WithRequestEditorFn(func(_ context.Context, req *http.Request) error {
		req.Header.Set("Authorization", "Bearer byk_test")
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	return c, &got
}

func TestCreateBotWorkloadIdentities(t *testing.T) {
	c, got := newWIServer(t, http.StatusCreated, "["+wiActiveJSON+"]")
	aud := "botyard"
	out, status, _, err := c.CreateBotWorkloadIdentities(context.Background(), "org 1", []WorkloadIdentityInput{{
		BotId: "44444444-4444-4444-8444-444444444444", Issuer: "https://issuer.example.com", Subject: "s", Audience: &aud,
	}})
	if err != nil || status != http.StatusCreated || len(out) != 1 || out[0].Status != WorkloadIdentityStatusActive {
		t.Fatalf("create = %+v, %d, %v", out, status, err)
	}
	req := (*got)[0]
	if req.method != http.MethodPost || req.path != "/api/v1/orgs/org 1/bot-workload-identities" || req.query != "" ||
		req.auth != "Bearer byk_test" || req.contentType != "application/json" {
		t.Fatalf("request %+v", req)
	}
	var ids []map[string]string
	if err := json.Unmarshal(req.body["identities"], &ids); err != nil || len(ids) != 1 || ids[0]["audience"] != "botyard" {
		t.Fatalf("identities = %s (%v)", req.body["identities"], err)
	}
}

func TestCreateBotWorkloadIdentities_RefusalIsNotAnError(t *testing.T) {
	problem := `{"title":"Forbidden","status":403,"error_code":"forbidden"}`
	c, _ := newWIServer(t, http.StatusForbidden, problem)
	out, status, body, err := c.CreateBotWorkloadIdentities(context.Background(), "org-1", []WorkloadIdentityInput{{BotId: "b"}})
	if err != nil || status != http.StatusForbidden || out != nil || string(body) != problem {
		t.Fatalf("refusal = %+v, %d, %q, %v", out, status, body, err)
	}
}

func TestCreateBotWorkloadIdentities_BadSuccessBody(t *testing.T) {
	c, _ := newWIServer(t, http.StatusCreated, `{}`)
	_, status, _, err := c.CreateBotWorkloadIdentities(context.Background(), "org-1", []WorkloadIdentityInput{{BotId: "b"}})
	if err == nil || status != http.StatusCreated {
		t.Fatalf("want a decode error with status 201, got %d, %v", status, err)
	}
}

func TestListBotWorkloadIdentitiesByID(t *testing.T) {
	c, got := newWIServer(t, http.StatusOK,
		`{"items":[`+wiActiveJSON+`,`+wiFutureJSON+`],"total":2,"limit":20,"offset":0,"has_more":false}`)
	out, status, _, err := c.ListBotWorkloadIdentitiesByID(context.Background(), "org-1", []string{"a", "b"}, true)
	if err != nil || status != http.StatusOK || len(out) != 2 || out[1].Status != "suspended" {
		t.Fatalf("list = %+v, %d, %v", out, status, err)
	}
	req := (*got)[0]
	if req.method != http.MethodGet || req.path != "/api/v1/orgs/org-1/bot-workload-identities" ||
		req.query != "ids=a&ids=b&include_revoked=true" || req.auth != "Bearer byk_test" || req.contentType != "" {
		t.Fatalf("request %+v", req)
	}

	c, got = newWIServer(t, http.StatusOK, `{"items":[],"total":0,"limit":20,"offset":0,"has_more":false}`)
	out, _, _, err = c.ListBotWorkloadIdentitiesByID(context.Background(), "org-1", []string{"a"}, false)
	if err != nil || len(out) != 0 || (*got)[0].query != "ids=a" {
		t.Fatalf("empty list = %+v, %v, query %q", out, err, (*got)[0].query)
	}

	c, got = newWIServer(t, http.StatusOK, `{"items":[]}`)
	for _, ids := range [][]string{nil, {}} {
		if _, _, _, err := c.ListBotWorkloadIdentitiesByID(context.Background(), "org-1", ids, false); err == nil {
			t.Fatalf("accepted an empty id filter %#v", ids)
		}
	}
	if len(*got) != 0 {
		t.Fatalf("an empty id filter sent %d requests", len(*got))
	}

	c, _ = newWIServer(t, http.StatusOK, `{"total":0}`)
	if _, _, _, err := c.ListBotWorkloadIdentitiesByID(context.Background(), "org-1", []string{"a"}, false); err == nil {
		t.Fatal("accepted a list response without items")
	}
}

func TestRevokeBotWorkloadIdentities(t *testing.T) {
	c, got := newWIServer(t, http.StatusOK, `{"identities":[`+wiRevokedJSON+`],"revoked_count":1,"revoked_session_count":0}`)
	status, body, err := c.RevokeBotWorkloadIdentities(context.Background(), "org-1", []string{"x"})
	if err != nil || status != http.StatusOK || !strings.Contains(string(body), "revoked_count") {
		t.Fatalf("revoke = %d, %q, %v", status, body, err)
	}
	req := (*got)[0]
	if req.method != http.MethodPost || req.path != "/api/v1/orgs/org-1/bot-workload-identities/revoke" ||
		string(req.body["ids"]) != `["x"]` || req.auth != "Bearer byk_test" {
		t.Fatalf("request %+v", req)
	}
}
