package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

// ---------------------------------------------------------------------------
// Pure helpers
// ---------------------------------------------------------------------------

func strPtr(s string) *string { return &s }

func TestParseSkillImportSource(t *testing.T) {
	for _, tc := range []struct {
		in, head, skill string
		ref             *string
	}{
		{"acme/skills", "acme/skills", "", nil},
		{"acme/skills/deploy#v1", "acme/skills/deploy", "", strPtr("v1")},
		{"  acme/skills#v1  ", "acme/skills", "", strPtr("v1")},
		{"acme/skills#", "acme/skills", "", nil},
		{"acme/skills#main@deploy", "acme/skills", "deploy", strPtr("main")},
		{"acme/skills#@deploy", "acme/skills", "deploy", nil},
		{"acme/skills#release%2Fv2", "acme/skills", "", strPtr("release/v2")},
		{"acme/skills#release/v2", "acme/skills", "", strPtr("release/v2")},
		{"github:acme/skills#v1", "acme/skills", "", strPtr("v1")},
		{"acme/skills@deploy#v3", "acme/skills@deploy", "", strPtr("v3")},
		{"https://github.com/acme/skills/tree/main/deploy", "https://github.com/acme/skills/tree/main/deploy", "", nil},
	} {
		t.Run(tc.in, func(t *testing.T) {
			got := parseSkillImportSource(tc.in)
			if got.head != tc.head || got.skill != tc.skill {
				t.Errorf("head/skill = %q/%q, want %q/%q", got.head, got.skill, tc.head, tc.skill)
			}
			switch {
			case tc.ref == nil && got.ref != nil:
				t.Errorf("ref = %q, want nil", *got.ref)
			case tc.ref != nil && (got.ref == nil || *got.ref != *tc.ref):
				t.Errorf("ref = %v, want %q", got.ref, *tc.ref)
			}
		})
	}
}

func TestSkillImportSourceFromProvenance(t *testing.T) {
	for _, tc := range []struct {
		name     string
		src      client.SkillSourceResponse
		want     string
		wantHead string // what the server's grammar sees before '#'
	}{
		{"root default branch", client.SkillSourceResponse{Url: "https://github.com/acme/skills"}, "acme/skills", "acme/skills"},
		{"path and ref", client.SkillSourceResponse{Url: "https://github.com/acme/skills", Path: strPtr("deploy"), Ref: strPtr("v1")}, "acme/skills/deploy#v1", "acme/skills/deploy"},
		{"nested path, slash ref", client.SkillSourceResponse{Url: "https://github.com/acme/skills/", Path: strPtr("/a/b/"), Ref: strPtr("release/v2")}, "acme/skills/a/b#release/v2", "acme/skills/a/b"},
		{"delimiters in ref escaped", client.SkillSourceResponse{Url: "https://github.com/acme/skills", Ref: strPtr("we@ird#ref")}, "acme/skills#we%40ird%23ref", "acme/skills"},
		// The server never unquotes the part before '#', so '@' and '%' in a
		// path are literal and are written as they are.
		{"at sign in path", client.SkillSourceResponse{Url: "https://github.com/acme/skills", Path: strPtr("team@x/deploy"), Ref: strPtr("v1")}, "acme/skills/team@x/deploy#v1", "acme/skills/team@x/deploy"},
		{"percent in path", client.SkillSourceResponse{Url: "https://github.com/acme/skills", Path: strPtr("100%25/deploy")}, "acme/skills/100%25/deploy", "acme/skills/100%25/deploy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := skillImportSourceFromProvenance(&tc.src)
			if !ok || got != tc.want {
				t.Fatalf("got %q (ok=%v), want %q", got, ok, tc.want)
			}
			p := parseSkillImportSource(got)
			if p.head != tc.wantHead || p.skill != "" {
				t.Errorf("round trip head/skill = %q/%q, want %q with no skill", p.head, p.skill, tc.wantHead)
			}
			switch {
			case tc.src.Ref == nil && p.ref != nil:
				t.Errorf("round trip ref = %q, want none", *p.ref)
			case tc.src.Ref != nil && (p.ref == nil || *p.ref != *tc.src.Ref):
				t.Errorf("round trip ref = %v, want %q", p.ref, *tc.src.Ref)
			}
		})
	}

	// A path the grammar cannot express must not be rebuilt: "dir#notes"
	// would otherwise become path "dir" at ref "notes".
	for _, path := range []string{"dir#notes", "a/b#c", "has space", "tab\there"} {
		t.Run("unrepresentable "+path, func(t *testing.T) {
			src := client.SkillSourceResponse{Url: "https://github.com/acme/skills", Path: strPtr(path), Ref: strPtr("v1")}
			if got, ok := skillImportSourceFromProvenance(&src); ok {
				t.Fatalf("rebuilt %q for unrepresentable path %q", got, path)
			}
		})
	}
}

func TestValidateSkillImportSource(t *testing.T) {
	for _, tc := range []struct {
		in      string
		wantErr bool
	}{
		{"acme/skills#v1", false},
		{"", true},
		{"   ", true},
		{"acme/skills #v1", true},
		{strings.Repeat("a", 501), true},
	} {
		if got := validateSkillImportSource(tc.in).HasError(); got != tc.wantErr {
			t.Errorf("validate(%q) error = %v, want %v", tc.in, got, tc.wantErr)
		}
	}
}

func importModel(source string, commit, ref *string) SkillImportResourceModel {
	m := SkillImportResourceModel{
		Source:    types.StringValue(source),
		CommitSHA: types.StringPointerValue(commit),
		Ref:       types.StringPointerValue(ref),
	}
	return m
}

func TestPlannedSkillImportRefresh(t *testing.T) {
	sha := strPtr("abc")
	for _, tc := range []struct {
		name        string
		plan, state SkillImportResourceModel
		want        bool
	}{
		{"unchanged", importModel("acme/s#v1", nil, nil), importModel("acme/s#v1", sha, strPtr("v1")), false},
		{"ref bump", importModel("acme/s#v2", nil, nil), importModel("acme/s#v1", sha, strPtr("v1")), true},
		{"detached", importModel("acme/s#v1", nil, nil), importModel("acme/s#v1", nil, nil), true},
		{"out-of-band ref drift", importModel("acme/s#v1", nil, nil), importModel("acme/s#v1", sha, strPtr("v3")), true},
		{"out-of-band pin on default branch", importModel("acme/s", nil, nil), importModel("acme/s", sha, strPtr("v3")), true},
		{"url form not judged", importModel("https://github.com/acme/s/tree/v1", nil, nil),
			importModel("https://github.com/acme/s/tree/v1", sha, strPtr("v1")), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := plannedSkillImportRefresh(tc.plan, tc.state, skillImportAccepted{}); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDecideSkillImportRefresh(t *testing.T) {
	attached := func(ref *string) skillImportRecord { return skillImportRecord{attached: true, ref: ref} }
	detached := skillImportRecord{}
	sha := strPtr("abc")
	adopted := importModel("", sha, nil)
	adopted.Source = types.StringNull()

	for _, tc := range []struct {
		name        string
		plan, state SkillImportResourceModel
		recorded    skillImportRecord
		force       bool
		want        skillRefreshKind
		wantRef     string
	}{
		{"ref bump sends only ref", importModel("acme/s#v2", nil, nil), importModel("acme/s#v1", sha, nil),
			attached(strPtr("v1")), false, skillRefreshRef, "v2"},
		{"ref bump ignores force", importModel("acme/s#v2", nil, nil), importModel("acme/s#v1", sha, nil),
			attached(strPtr("v1")), true, skillRefreshRef, "v2"},
		{"new repo without force is blocked", importModel("acme/other#v1", nil, nil), importModel("acme/s#v1", sha, nil),
			attached(strPtr("v1")), false, skillRefreshBlockedRepoint, ""},
		{"new repo with force re-points", importModel("acme/other#v1", nil, nil), importModel("acme/s#v1", sha, nil),
			attached(strPtr("v1")), true, skillRefreshRepoint, ""},
		{"new path without force is blocked", importModel("acme/s/b#v1", nil, nil), importModel("acme/s/a#v1", sha, nil),
			attached(strPtr("v1")), false, skillRefreshBlockedRepoint, ""},
		{"skill selector without force is blocked", importModel("acme/s#v1@a", nil, nil), importModel("acme/s#v1@b", sha, nil),
			attached(strPtr("v1")), false, skillRefreshBlockedRepoint, ""},
		{"skill selector with force re-points", importModel("acme/s#v1@a", nil, nil), importModel("acme/s#v1@b", sha, nil),
			attached(strPtr("v1")), true, skillRefreshRepoint, ""},
		{"dropping the ref without force is blocked", importModel("acme/s", nil, nil), importModel("acme/s#v1", sha, nil),
			attached(strPtr("v1")), false, skillRefreshBlockedRepoint, ""},
		{"dropping the ref with force re-points", importModel("acme/s", nil, nil), importModel("acme/s#v1", sha, nil),
			attached(strPtr("v1")), true, skillRefreshRepoint, ""},
		{"out-of-band pin, config on default branch, no force", importModel("acme/s", nil, nil), importModel("acme/s", sha, nil),
			attached(strPtr("v3")), false, skillRefreshBlockedRepoint, ""},
		{"adopted with unrebuildable source, no force", importModel("acme/s#v1", nil, nil), adopted,
			attached(strPtr("v1")), false, skillRefreshBlockedRepoint, ""},
		{"detached without force is blocked", importModel("acme/s#v1", nil, nil), importModel("acme/s#v1", nil, nil),
			detached, false, skillRefreshBlockedDetached, ""},
		{"detached with force re-attaches", importModel("acme/s#v1", nil, nil), importModel("acme/s#v1", nil, nil),
			detached, true, skillRefreshRepoint, ""},
		{"already matches (e.g. force toggled)", importModel("acme/s#v1", nil, nil), importModel("acme/s#v1", sha, nil),
			attached(strPtr("v1")), false, skillRefreshNone, ""},
		{"out-of-band ref drift restored", importModel("acme/s#v1", nil, nil), importModel("acme/s#v1", sha, nil),
			attached(strPtr("v3")), false, skillRefreshRef, "v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := decideSkillImportRefresh(tc.plan, tc.state, tc.recorded, skillImportAccepted{}, tc.force)
			if got.kind != tc.want {
				t.Fatalf("kind = %d, want %d", got.kind, tc.want)
			}
			switch got.kind {
			case skillRefreshRef:
				if got.body.Source != nil || got.body.Force != nil {
					t.Errorf("a ref bump must not send source/force: %+v", got.body)
				}
				if got.body.Ref == nil || *got.body.Ref != tc.wantRef {
					t.Errorf("ref = %v, want %q", got.body.Ref, tc.wantRef)
				}
			case skillRefreshRepoint:
				if !tc.force {
					t.Errorf("re-pointed without the user's force")
				}
				if got.body.Source == nil || *got.body.Source != tc.plan.Source.ValueString() {
					t.Errorf("source = %v, want %q", got.body.Source, tc.plan.Source.ValueString())
				}
				if got.body.Force == nil || !*got.body.Force {
					t.Errorf("re-point must send force=true: %+v", got.body)
				}
			}
		})
	}
}

// The accepted provenance separates what Terraform applied from what the server
// reports now.
func TestDecideSkillImportRefresh_Accepted(t *testing.T) {
	record := func(url, ref, commit string) skillImportRecord {
		return skillImportRecord{attached: true, url: url, path: "deploy", ref: strPtr(ref), commit: commit}
	}
	accepted := skillImportAccepted{URL: "a", Path: "deploy", Ref: strPtr("v1"), Commit: "c1", RequestedRef: strPtr("v2")}
	v2 := importModel("acme/s/deploy#v2", strPtr("c1"), strPtr("v1"))
	moved := record("a", "v1", "c1")
	moved.path = "elsewhere"

	for _, tc := range []struct {
		name     string
		plan     SkillImportResourceModel
		recorded skillImportRecord
		force    bool
		want     skillRefreshKind
	}{
		{"alias already settled", v2, record("a", "v1", "c1"), false, skillRefreshNone},
		{"alias commit moved", v2, record("a", "v1", "c9"), false, skillRefreshRef},
		{"alias ref moved", v2, record("a", "v3", "c1"), false, skillRefreshRef},
		{"bump from an alias", importModel("acme/s/deploy#v3", nil, nil), record("a", "v1", "c1"), false, skillRefreshRef},
		{"repository changed outside", v2, record("b", "v2", "c1"), false, skillRefreshBlockedOrigin},
		{"path changed outside", v2, moved, false, skillRefreshBlockedOrigin},
		{"bump after repository changed outside", importModel("acme/s/deploy#v3", nil, nil), record("b", "v2", "c1"), false, skillRefreshBlockedOrigin},
		{"restored with force", v2, record("b", "v2", "c1"), true, skillRefreshRepoint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := decideSkillImportRefresh(tc.plan, v2, tc.recorded, accepted, tc.force); got.kind != tc.want {
				t.Errorf("kind = %d, want %d", got.kind, tc.want)
			}
		})
	}
}

func TestSkillImportRecordFromState(t *testing.T) {
	if r := skillImportRecordFromState(importModel("acme/s#v1", nil, strPtr("v1"))); r.attached {
		t.Errorf("null commit_sha must read as detached: %+v", r)
	}
	r := skillImportRecordFromState(importModel("acme/s#v1", strPtr("abc"), strPtr("v1")))
	if !r.attached || r.ref == nil || *r.ref != "v1" {
		t.Errorf("attached record = %+v", r)
	}
}

// ---------------------------------------------------------------------------
// Hermetic lifecycle: real terraform plan/apply against a stateful fake API.
// ---------------------------------------------------------------------------

type fakeSkill struct {
	ID, Slug, Name, Summary string
	Content                 string
	// provenance; URL == "" means detached / never imported.
	URL, Path, Ref, Commit string
}

// fakeCall records one request. Refresh is the only body the tests inspect,
// so it is decoded into the generated request type.
type fakeCall struct {
	Method, Path string
	Refresh      client.SkillRefreshRequest
}

// fakeAPIError is the API's error envelope, reduced to what the provider reads.
type fakeAPIError struct {
	Detail string `json:"detail"`
	Code   string `json:"error_code,omitempty"`
}

// fakeSkillAPI implements the slice of the skills API the resource uses, with
// the refresh coordinate rules of skill_import/service.py::_refresh_coordinate.
type fakeSkillAPI struct {
	mu     sync.Mutex
	skills map[string]*fakeSkill
	calls  []fakeCall
	nextID int
	// sameCommit maps a ref to the ref whose commit it shares.
	sameCommit map[string]string
	// recordsAliases is whether /refresh saves a new ref for an unchanged commit.
	recordsAliases bool
	// refuseRefresh, when set, is the 409 every /refresh answers with.
	refuseRefresh *fakeAPIError
}

func newFakeSkillAPI() *fakeSkillAPI { return &fakeSkillAPI{skills: map[string]*fakeSkill{}} }

func fakeCommit(url, path, ref string) string {
	h := sha256.Sum256([]byte(url + "|" + path + "|" + ref))
	return hex.EncodeToString(h[:20])
}

func (f *fakeSkillAPI) commit(url, path, ref string) string {
	if same, ok := f.sameCommit[ref]; ok {
		ref = same
	}
	return fakeCommit(url, path, ref)
}

// resolve parses `owner/repo[/path][#ref]` (enough grammar for these tests).
func fakeResolve(source string) (url, path, ref string) {
	p := parseSkillImportSource(source)
	parts := strings.SplitN(p.head, "/", 3)
	url = "https://github.com/" + parts[0] + "/" + parts[1]
	if len(parts) == 3 {
		path = parts[2]
	}
	if p.ref != nil {
		ref = *p.ref
	}
	return url, path, ref
}

func (f *fakeSkillAPI) attach(s *fakeSkill, source string) {
	s.URL, s.Path, s.Ref = fakeResolve(source)
	s.Commit = f.commit(s.URL, s.Path, s.Ref)
	s.Content = "# content at " + s.Commit[:8] + "\n"
	s.Summary = "summary at " + s.Ref
}

func (f *fakeSkillAPI) response(s *fakeSkill) client.SkillResponse {
	out := client.SkillResponse{
		Id: s.ID, Slug: s.Slug, Name: s.Name, Summary: s.Summary,
		Scope: client.SkillScopeOrg, Provider: client.SkillProviderCustom,
		CreatedAt: fakeTime, UpdatedAt: fakeTime,
		Files: []client.SkillFileResponse{{
			Id: "f-1", Filename: "SKILL.md", Content: s.Content, ContentHash: "h",
			CreatedAt: fakeTime, UpdatedAt: fakeTime,
		}},
	}
	if s.URL != "" {
		src := client.SkillSourceResponse{
			Kind: client.SkillSourceKindGithub, Url: s.URL, CommitSha: s.Commit, ImportedAt: fakeTime,
		}
		if s.Ref != "" {
			src.Ref = strPtr(s.Ref)
		}
		if s.Path != "" {
			src.Path = strPtr(s.Path)
		}
		out.Source = &src
	}
	return out
}

func writeFakeSkillJSON(w http.ResponseWriter, code int, payload []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(payload)
}

func writeFakeSkill(w http.ResponseWriter, code int, s client.SkillResponse) {
	b, err := json.Marshal(s)
	if err != nil {
		writeFakeError(w, http.StatusInternalServerError, fakeAPIError{Detail: err.Error()})
		return
	}
	writeFakeSkillJSON(w, code, b)
}

func writeFakeError(w http.ResponseWriter, code int, e fakeAPIError) {
	b, _ := json.Marshal(e)
	writeFakeSkillJSON(w, code, b)
}

func (f *fakeSkillAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	raw, _ := io.ReadAll(r.Body)
	call := fakeCall{Method: r.Method, Path: r.URL.Path}

	const prefix = "/v1/orgs/org-1/skills"
	rest := strings.TrimPrefix(r.URL.Path, prefix)
	switch {
	case r.Method == http.MethodPost && rest == "/import":
		f.calls = append(f.calls, call)
		var body client.SkillImportRequest
		if err := json.Unmarshal(raw, &body); err != nil {
			writeFakeError(w, http.StatusUnprocessableEntity, fakeAPIError{Detail: err.Error()})
			return
		}
		f.nextID++
		s := &fakeSkill{ID: fmt.Sprintf("sk-%d", f.nextID), Slug: "deploy", Name: "Deploy"}
		if body.Name != nil {
			s.Name, s.Slug = *body.Name, strings.ToLower(*body.Name)
		}
		f.attach(s, body.Source)
		f.skills[s.Slug] = s
		writeFakeSkill(w, http.StatusCreated, f.response(s))

	case r.Method == http.MethodPost && strings.HasSuffix(rest, "/refresh"):
		var body client.SkillRefreshRequest
		if err := json.Unmarshal(raw, &body); err != nil {
			writeFakeError(w, http.StatusUnprocessableEntity, fakeAPIError{Detail: err.Error()})
			return
		}
		call.Refresh = body
		f.calls = append(f.calls, call)
		if f.refuseRefresh != nil {
			writeFakeError(w, http.StatusConflict, *f.refuseRefresh)
			return
		}
		s, ok := f.skills[strings.TrimSuffix(strings.TrimPrefix(rest, "/"), "/refresh")]
		if !ok {
			writeFakeError(w, http.StatusNotFound, fakeAPIError{Detail: "Skill not found"})
			return
		}
		force := body.Force != nil && *body.Force
		attached := s.URL != ""
		switch {
		case body.Source != nil && !force:
			writeFakeError(w, http.StatusConflict, fakeAPIError{Detail: "pass force", Code: "skill_not_imported"})
		case body.Source != nil:
			f.attach(s, *body.Source)
			writeFakeSkill(w, http.StatusOK, f.response(s))
		case !attached && force:
			writeFakeError(w, http.StatusUnprocessableEntity, fakeAPIError{Detail: "force needs source"})
		case !attached:
			writeFakeError(w, http.StatusConflict, fakeAPIError{Detail: "detached", Code: "skill_not_imported"})
		default:
			ref := s.Ref
			if body.Ref != nil {
				ref = *body.Ref
			}
			if commit := f.commit(s.URL, s.Path, ref); commit != s.Commit || force {
				s.Ref, s.Commit = ref, commit
				s.Content = "# content at " + commit[:8] + "\n"
				s.Summary = "summary at " + ref
			} else if f.recordsAliases {
				s.Ref = ref
			}
			writeFakeSkill(w, http.StatusOK, f.response(s))
		}

	case strings.HasPrefix(rest, "/") && !strings.Contains(rest[1:], "/"):
		f.calls = append(f.calls, call)
		s, ok := f.skills[rest[1:]]
		if !ok {
			writeFakeError(w, http.StatusNotFound, fakeAPIError{Detail: "Skill not found"})
			return
		}
		switch r.Method {
		case http.MethodGet:
			writeFakeSkill(w, http.StatusOK, f.response(s))
		case http.MethodDelete:
			delete(f.skills, s.Slug)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	default:
		writeFakeError(w, http.StatusNotFound, fakeAPIError{Detail: "no route " + r.URL.Path})
	}
}

// detach simulates a skill whose content was written in Botyard.
func (f *fakeSkillAPI) detach() {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.skills["deploy"]
	s.URL, s.Path, s.Ref, s.Commit = "", "", "", ""
	s.Content = "# edited by a human\n"
}

// sync simulates Botyard updating the skill after its branch moved.
func (f *fakeSkillAPI) sync() {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.skills["deploy"]
	s.Commit = fakeCommit(s.URL, s.Path, s.Ref+" moved")
	s.Content, s.Summary = "# synced\n", "synced summary"
}

// repoint simulates someone choosing another source in Botyard.
func (f *fakeSkillAPI) repoint(source string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attach(f.skills["deploy"], source)
}

// reuseSlug simulates the skill being deleted and another one taking its slug.
func (f *fakeSkillAPI) reuseSlug(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.skills["deploy"].ID = id
}

// writes returns "METHOD path" for every call since the last reset that was not
// a read, and resets.
func (f *fakeSkillAPI) writes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if c.Method != http.MethodGet {
			out = append(out, c.Method+" "+c.Path)
		}
	}
	f.calls = nil
	return out
}

func (f *fakeSkillAPI) content() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.skills["deploy"]; ok {
		return s.Content
	}
	return ""
}

// refreshCalls returns the bodies of every /refresh call since the last reset.
func (f *fakeSkillAPI) takeRefreshBodies() []client.SkillRefreshRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []client.SkillRefreshRequest
	for _, c := range f.calls {
		if c.Method == http.MethodPost && strings.HasSuffix(c.Path, "/refresh") {
			out = append(out, c.Refresh)
		}
	}
	f.calls = nil
	return out
}

func skillImportConfig(endpoint, source, extra string) string {
	return fmt.Sprintf(`
provider "botyard" {
  endpoint = %[1]q
  api_key  = "byk_test"
  org_id   = "org-1"
}

resource "botyard_skill_import" "deploy" {
  source = %[2]q
  %[3]s
}
`, endpoint, source, extra)
}

const skillImportAddr = "botyard_skill_import.deploy"

// TestSkillImportResource_Lifecycle drives real terraform plan/apply cycles
// against the fake API. It is the evidence for the in-place-refresh design:
// the id captured at create must survive a ref bump, a forced re-attach after
// a local edit, and a re-point to a different repository.
func TestSkillImportResource_Lifecycle(t *testing.T) {
	fake := newFakeSkillAPI()
	srv := httptest.NewServer(fake)
	defer srv.Close()

	var createdID string
	captureID := func(s *terraform.State) error {
		createdID = s.RootModule().Resources[skillImportAddr].Primary.ID
		if createdID == "" {
			return fmt.Errorf("no id after create")
		}
		return nil
	}
	sameID := func(s *terraform.State) error {
		if got := s.RootModule().Resources[skillImportAddr].Primary.ID; got != createdID {
			return fmt.Errorf("id changed from %q to %q: the skill was replaced, breaking assignments", createdID, got)
		}
		return nil
	}
	expectRefresh := func(want ...client.SkillRefreshRequest) resource.TestCheckFunc {
		return func(*terraform.State) error {
			got := fake.takeRefreshBodies()
			if len(got) != len(want) {
				return fmt.Errorf("refresh calls = %+v, want %+v", got, want)
			}
			for i := range want {
				g, _ := json.Marshal(got[i])
				w, _ := json.Marshal(want[i])
				if string(g) != string(w) {
					return fmt.Errorf("refresh body %d = %s, want %s", i, g, w)
				}
			}
			return nil
		}
	}

	v1, v2 := "acme/skills/deploy#v1", "acme/skills/deploy#v2"
	other := "acme/other/deploy#v1"
	forced := func(source string) client.SkillRefreshRequest {
		force := true
		return client.SkillRefreshRequest{Force: &force, Source: strPtr(source)}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if n := len(fake.skills); n != 0 {
				return fmt.Errorf("%d skill(s) left after destroy", n)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				// 1. Create via /import. The framework also asserts that a
				// follow-up plan is empty.
				PreConfig: func() { fake.takeRefreshBodies() },
				Config:    skillImportConfig(srv.URL, v1, ""),
				Check: resource.ComposeAggregateTestCheckFunc(
					captureID,
					resource.TestCheckResourceAttr(skillImportAddr, "slug", "deploy"),
					resource.TestCheckResourceAttr(skillImportAddr, "source_kind", "github"),
					resource.TestCheckResourceAttr(skillImportAddr, "source_url", "https://github.com/acme/skills"),
					resource.TestCheckResourceAttr(skillImportAddr, "path", "deploy"),
					resource.TestCheckResourceAttr(skillImportAddr, "ref", "v1"),
					resource.TestCheckResourceAttr(skillImportAddr, "commit_sha",
						fakeCommit("https://github.com/acme/skills", "deploy", "v1")),
					resource.TestCheckResourceAttr(skillImportAddr, "files.#", "1"),
					resource.TestCheckResourceAttr(skillImportAddr, "force", "false"),
					expectRefresh(),
				),
			},
			{
				// 2. Unchanged config: a clean no-op plan, and no API writes.
				Config: skillImportConfig(srv.URL, v1, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: expectRefresh(),
			},
			{
				// 3. v1 -> v2 is an in-place update that sends only {ref}.
				Config: skillImportConfig(srv.URL, v2, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(skillImportAddr, plancheck.ResourceActionUpdate),
						plancheck.ExpectUnknownValue(skillImportAddr, tfjsonpath.New("commit_sha")),
					},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					sameID,
					resource.TestCheckResourceAttr(skillImportAddr, "ref", "v2"),
					resource.TestCheckResourceAttr(skillImportAddr, "commit_sha",
						fakeCommit("https://github.com/acme/skills", "deploy", "v2")),
					expectRefresh(client.SkillRefreshRequest{Ref: strPtr("v2")}),
				),
			},
			{
				// 4. The skill no longer has a source. The default is to
				// refuse, with an actionable message, and not to call
				// /refresh at all.
				PreConfig:   func() { fake.detach() },
				Config:      skillImportConfig(srv.URL, v2, ""),
				ExpectError: regexp.MustCompile(`(?s)Skill has no source.*force = true.*terraform state rm`),
			},
			{
				// 5. The edit survived the refused apply.
				PreConfig: func() {
					if got := fake.skills["deploy"].Content; got != "# edited by a human\n" {
						t.Errorf("refused apply overwrote the edit: content = %q", got)
					}
					fake.takeRefreshBodies()
				},
				// 6. force = true re-attaches in place.
				Config: skillImportConfig(srv.URL, v2, "force = true"),
				Check: resource.ComposeAggregateTestCheckFunc(
					sameID,
					resource.TestCheckResourceAttr(skillImportAddr, "ref", "v2"),
					resource.TestCheckResourceAttr(skillImportAddr, "commit_sha",
						fakeCommit("https://github.com/acme/skills", "deploy", "v2")),
					expectRefresh(forced(v2)),
				),
			},
			{
				// 7. Force off again: only the attribute changes, which is an
				// in-place update that makes no API write.
				Config: skillImportConfig(srv.URL, v2, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(skillImportAddr, plancheck.ResourceActionUpdate),
						plancheck.ExpectKnownValue(skillImportAddr, tfjsonpath.New("commit_sha"),
							knownvalue.StringExact(fakeCommit("https://github.com/acme/skills", "deploy", "v2"))),
					},
				},
				Check: resource.ComposeAggregateTestCheckFunc(
					sameID,
					resource.TestCheckResourceAttr(skillImportAddr, "force", "false"),
					expectRefresh(),
				),
			},
			{
				// 8. Re-pointing at a different repository without force is
				// refused before any write: the API needs force for it, and
				// force could overwrite a concurrent edit.
				Config:      skillImportConfig(srv.URL, other, ""),
				ExpectError: regexp.MustCompile(`(?s)Changing the skill's source needs force.*force = true`),
			},
			{
				// 9. Nothing was sent; with force it re-points in place.
				PreConfig: func() {
					if got := fake.takeRefreshBodies(); len(got) != 0 {
						t.Errorf("refused re-point still called /refresh: %+v", got)
					}
					if got := fake.skills["deploy"].URL; got != "https://github.com/acme/skills" {
						t.Errorf("refused re-point changed the source: %q", got)
					}
				},
				Config: skillImportConfig(srv.URL, other, "force = true"),
				Check: resource.ComposeAggregateTestCheckFunc(
					sameID,
					resource.TestCheckResourceAttr(skillImportAddr, "source_url", "https://github.com/acme/other"),
					resource.TestCheckResourceAttr(skillImportAddr, "force", "true"),
					expectRefresh(forced(other)),
				),
			},
			{
				Config: skillImportConfig(srv.URL, other, ""),
				Check:  expectRefresh(),
			},
			{
				// 10. terraform import by slug fills every computed provenance
				// attribute and rebuilds `source`.
				ResourceName:                         skillImportAddr,
				Config:                               skillImportConfig(srv.URL, other, ""),
				ImportState:                          true,
				ImportStateId:                        "deploy",
				ImportStateVerify:                    true,
				ImportStateVerifyIdentifierAttribute: "slug",
			},
		},
	})
}

// TestSkillImportResource_AdoptNeverImported covers `terraform import` of a
// skill authored in Botyard: it has no provenance, so the first apply must be
// refused by default and attach it only with force.
func TestSkillImportResource_AdoptNeverImported(t *testing.T) {
	fake := newFakeSkillAPI()
	fake.skills["deploy"] = &fakeSkill{ID: "sk-authored", Slug: "deploy", Name: "Deploy", Summary: "s", Content: "# hand written\n"}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	src := "acme/skills/deploy#v1"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				ResourceName:       skillImportAddr,
				Config:             skillImportConfig(srv.URL, src, ""),
				ImportState:        true,
				ImportStateId:      "deploy",
				ImportStatePersist: true,
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					a := states[0].Attributes
					if a["id"] != "sk-authored" || a["commit_sha"] != "" || a["source"] != "" {
						return fmt.Errorf("unexpected imported attributes: %v", a)
					}
					return nil
				},
			},
			{
				Config:      skillImportConfig(srv.URL, src, ""),
				ExpectError: regexp.MustCompile(`Skill has no source`),
			},
			{
				Config: skillImportConfig(srv.URL, src, "force = true"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(skillImportAddr, "id", "sk-authored"),
					resource.TestCheckResourceAttr(skillImportAddr, "ref", "v1"),
				),
			},
		},
	})
}

// assertUntouched fails unless the refused apply wrote nothing and kept content.
func assertUntouched(t *testing.T, fake *fakeSkillAPI, content string) {
	t.Helper()
	if got := fake.writes(); len(got) != 0 {
		t.Errorf("refused apply still wrote: %v", got)
	}
	if got := fake.content(); got != content {
		t.Errorf("content = %q, want %q", got, content)
	}
}

const humanEdit = "# edited by a human\n"

// betweenPlanAndApply runs f after the plan is made and before it is applied.
type betweenPlanAndApply func()

func (f betweenPlanAndApply) CheckPlan(context.Context, plancheck.CheckPlanRequest, *plancheck.CheckPlanResponse) {
	f()
}

// Two refs can name one commit. The server may then keep the old ref, and the
// plan must still settle instead of refreshing forever.
func TestSkillImportResource_RefSharingACommitConverges(t *testing.T) {
	for _, recordsAliases := range []bool{false, true} {
		t.Run(fmt.Sprintf("server records the new ref: %t", recordsAliases), func(t *testing.T) {
			fake := newFakeSkillAPI()
			fake.sameCommit = map[string]string{"v2": "v1"}
			fake.recordsAliases = recordsAliases
			srv := httptest.NewServer(fake)
			defer srv.Close()

			wantRef := "v1"
			if recordsAliases {
				wantRef = "v2"
			}
			onlyRefreshes := func(refs ...string) resource.TestCheckFunc {
				return func(*terraform.State) error {
					got := fake.takeRefreshBodies()
					if len(got) != len(refs) {
						return fmt.Errorf("refresh calls = %+v, want refs %v", got, refs)
					}
					for i, ref := range refs {
						if got[i].Force != nil || derefString(got[i].Ref) != ref {
							return fmt.Errorf("refresh %d = %+v, want only ref %q", i, got[i], ref)
						}
					}
					return nil
				}
			}
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{Config: skillImportConfig(srv.URL, "acme/skills/deploy#v1", "")},
					{
						Config: skillImportConfig(srv.URL, "acme/skills/deploy#v2", ""),
						Check: resource.ComposeAggregateTestCheckFunc(
							resource.TestCheckResourceAttr(skillImportAddr, "ref", wantRef),
							onlyRefreshes("v2"),
						),
					},
					{
						Config: skillImportConfig(srv.URL, "acme/skills/deploy#v2", ""),
						ConfigPlanChecks: resource.ConfigPlanChecks{
							PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
						},
						Check: onlyRefreshes(),
					},
					{
						Config: skillImportConfig(srv.URL, "acme/skills/deploy#v3", ""),
						Check: resource.ComposeAggregateTestCheckFunc(
							resource.TestCheckResourceAttr(skillImportAddr, "ref", "v3"),
							onlyRefreshes("v3"),
						),
					},
				},
			})
		})
	}
}

// A `{ref}` refresh runs against whatever source the server has recorded, so a
// source changed outside Terraform must be noticed first.
func TestSkillImportResource_SourceChangedOutside(t *testing.T) {
	fake := newFakeSkillAPI()
	srv := httptest.NewServer(fake)
	defer srv.Close()

	const a1, a2, b1 = "acme/a/deploy#v1", "acme/a/deploy#v2", "acme/b/deploy#v1"
	refused := regexp.MustCompile(`(?s)source was changed in Botyard.*acme/a.*acme/b.*force\s+=\s+true`)
	var contentB string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: skillImportConfig(srv.URL, a1, "")},
			{
				PreConfig: func() {
					fake.repoint(b1)
					contentB = fake.content()
					fake.writes()
				},
				Config:      skillImportConfig(srv.URL, a1, ""),
				ExpectError: refused,
			},
			{
				PreConfig:   func() { assertUntouched(t, fake, contentB) },
				Config:      skillImportConfig(srv.URL, a2, ""),
				ExpectError: refused,
			},
			{
				PreConfig: func() { assertUntouched(t, fake, contentB) },
				Config:    skillImportConfig(srv.URL, a2, "force = true"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(skillImportAddr, "id", "sk-1"),
					resource.TestCheckResourceAttr(skillImportAddr, "source_url", "https://github.com/acme/a"),
					resource.TestCheckResourceAttr(skillImportAddr, "ref", "v2"),
				),
			},
			{
				// The change can also land after the plan. The fresh GET catches it.
				Config: skillImportConfig(srv.URL, "acme/a/deploy#v3", ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{betweenPlanAndApply(func() {
						fake.repoint(b1)
						fake.writes()
					})},
				},
				ExpectError: refused,
			},
			{
				PreConfig: func() { assertUntouched(t, fake, contentB) },
				Config:    skillImportConfig(srv.URL, a2, "force = true"),
			},
		},
	})
}

// Botyard moves a skill along its branch by itself. That is not drift, and it
// must not break an apply it lands in the middle of.
func TestSkillImportResource_AutomaticSyncIsNotDrift(t *testing.T) {
	fake := newFakeSkillAPI()
	srv := httptest.NewServer(fake)
	defer srv.Close()

	const src = "acme/skills/deploy#main"
	synced := resource.ComposeAggregateTestCheckFunc(
		resource.TestCheckResourceAttr(skillImportAddr, "id", "sk-1"),
		resource.TestCheckResourceAttr(skillImportAddr, "summary", "synced summary"),
		resource.TestCheckResourceAttr(skillImportAddr, "commit_sha",
			fakeCommit("https://github.com/acme/skills", "deploy", "main moved")),
	)
	noWrites := func() {
		if got := fake.writes(); len(got) != 0 {
			t.Errorf("a synced skill caused API writes: %v", got)
		}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: skillImportConfig(srv.URL, src, "force = true")},
			{
				// Synced after the plan of an update that calls nothing: the
				// planned values stand, and the next read picks up the rest.
				PreConfig: func() { fake.writes() },
				Config:    skillImportConfig(srv.URL, src, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(skillImportAddr, plancheck.ResourceActionUpdate),
						betweenPlanAndApply(fake.sync),
					},
				},
			},
			{
				PreConfig: noWrites,
				Config:    skillImportConfig(srv.URL, src, ""),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				Check: synced,
			},
			{
				PreConfig: noWrites,
				Config:    skillImportConfig(srv.URL, src, ""),
				PlanOnly:  true,
			},
		},
	})
}

// The API has two 409s for a refresh. Only one of them means there is no source.
func TestSkillImportResource_RefreshConflictKeepsTheAPIMessage(t *testing.T) {
	fake := newFakeSkillAPI()
	srv := httptest.NewServer(fake)
	defer srv.Close()

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: skillImportConfig(srv.URL, "acme/skills/deploy#v1", "")},
			{
				PreConfig: func() {
					fake.refuseRefresh = &fakeAPIError{Detail: "changed by someone else", Code: "skill_source_changed"}
				},
				Config:      skillImportConfig(srv.URL, "acme/skills/deploy#v2", ""),
				ExpectError: regexp.MustCompile(`Unexpected response refreshing skill(?s:.*)changed by someone else`),
			},
			{
				PreConfig: func() {
					fake.refuseRefresh = &fakeAPIError{Detail: "detached", Code: "skill_not_imported"}
				},
				Config:      skillImportConfig(srv.URL, "acme/skills/deploy#v2", ""),
				ExpectError: regexp.MustCompile(`Skill has no source`),
			},
			{
				PreConfig: func() { fake.refuseRefresh = nil },
				Config:    skillImportConfig(srv.URL, "acme/skills/deploy#v2", ""),
			},
		},
	})
}

// Changing `name` replaces the skill, and the delete comes first.
func TestSkillImportResource_RenameKeepsAuthoredContent(t *testing.T) {
	fake := newFakeSkillAPI()
	srv := httptest.NewServer(fake)
	defer srv.Close()

	const src = "acme/skills/deploy#v1"
	refused := regexp.MustCompile(`(?s)Renaming would delete.*force = true`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: skillImportConfig(srv.URL, src, `name = "Deploy"`)},
			{
				// Edited after the plan: the delete itself refuses.
				Config: skillImportConfig(srv.URL, src, `name = "Ship"`),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(skillImportAddr, plancheck.ResourceActionReplace),
						betweenPlanAndApply(func() {
							fake.detach()
							fake.writes()
						}),
					},
				},
				ExpectError: regexp.MustCompile(`(?s)Skill changed after the plan was made.*lost its source`),
			},
			{
				PreConfig:   func() { assertUntouched(t, fake, humanEdit) },
				Config:      skillImportConfig(srv.URL, src, `name = "Ship"`),
				ExpectError: refused,
			},
			{
				PreConfig: func() {
					assertUntouched(t, fake, humanEdit)
					fake.repoint("acme/other/deploy#v1")
				},
				Config:      skillImportConfig(srv.URL, src, `name = "Ship"`),
				ExpectError: refused,
			},
			{
				PreConfig: func() {
					if got := fake.writes(); len(got) != 0 {
						t.Errorf("refused rename still wrote: %v", got)
					}
					fake.detach()
				},
				Config: skillImportConfig(srv.URL, src, "name = \"Ship\"\n  force = true"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(skillImportAddr, "slug", "ship"),
					resource.TestCheckResourceAttr(skillImportAddr, "id", "sk-2"),
				),
			},
		},
	})
}

// Whatever happens to the skill after the plan, the delete half of a rename
// must only ever remove the skill that was planned.
func TestSkillImportResource_RenameRechecksBeforeDelete(t *testing.T) {
	const src = "acme/skills/deploy#v1"
	cases := map[string]struct {
		// applied is extra configuration in the first apply; the rename drops it.
		applied string
		change  func(*fakeSkillAPI)
		want    string
	}{
		"edited, with force removed in the same plan": {
			applied: "force = true", change: (*fakeSkillAPI).detach, want: "lost its source",
		},
		"given another source": {
			change: func(f *fakeSkillAPI) { f.repoint("acme/other/deploy#v1") },
			want:   "was given another source",
		},
		"replaced by another skill": {
			change: func(f *fakeSkillAPI) { f.reuseSlug("sk-other") },
			want:   "was replaced",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			fake := newFakeSkillAPI()
			srv := httptest.NewServer(fake)
			defer srv.Close()

			var content string
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{Config: skillImportConfig(srv.URL, src, "name = \"Deploy\"\n  "+tc.applied)},
					{
						Config: skillImportConfig(srv.URL, src, `name = "Ship"`),
						ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
							plancheck.ExpectResourceAction(skillImportAddr, plancheck.ResourceActionReplace),
							betweenPlanAndApply(func() {
								tc.change(fake)
								content = fake.content()
								fake.writes()
							}),
						}},
						ExpectError: regexp.MustCompile("(?s)Skill changed after the plan was made.*" + tc.want),
					},
					{
						// Planned again with the change in view, the same rename goes through.
						PreConfig: func() { assertUntouched(t, fake, content) },
						Config:    skillImportConfig(srv.URL, src, "name = \"Ship\"\n  force = true"),
					},
				},
			})
		})
	}
}

// A name supplied by another resource is unknown while planning.
func TestSkillImportResource_NameUnknownUntilApply(t *testing.T) {
	fake := newFakeSkillAPI()
	srv := httptest.NewServer(fake)
	defer srv.Close()

	config := func(name, trigger string) string {
		return skillImportConfig(srv.URL, "acme/skills/deploy#v1", "name = terraform_data.name.output") +
			fmt.Sprintf("\nresource \"terraform_data\" \"name\" {\n  input = %q\n  triggers_replace = %q\n}\n", name, trigger)
	}
	sameSkill := resource.ComposeAggregateTestCheckFunc(
		resource.TestCheckResourceAttr(skillImportAddr, "id", "sk-1"),
		resource.TestCheckResourceAttr(skillImportAddr, "name", "Deploy"),
	)
	var content string
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: config("Deploy", "1"), Check: sameSkill},
			{
				// Unknown, and resolves to the same name.
				Config: config("Deploy", "2"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction(skillImportAddr, plancheck.ResourceActionUpdate),
						plancheck.ExpectUnknownValue(skillImportAddr, tfjsonpath.New("name")),
					},
				},
				Check: sameSkill,
			},
			{
				// Unknown, and resolves to a different name: nothing is deleted.
				PreConfig: func() {
					content = fake.content()
					fake.writes()
				},
				Config:      config("Ship", "2"),
				ExpectError: regexp.MustCompile(`inconsistent final plan`),
			},
			{
				PreConfig: func() { assertUntouched(t, fake, content) },
				Config:    config("Deploy", "2"),
				Check:     sameSkill,
			},
		},
	})
}

// With `force` unknown the outcome is not known either. It is decided at apply.
func TestSkillImportResource_ForceUnknownUntilApply(t *testing.T) {
	fake := newFakeSkillAPI()
	srv := httptest.NewServer(fake)
	defer srv.Close()

	config := func(force bool, trigger string) string {
		return skillImportConfig(srv.URL, "acme/skills/deploy#v1", "force = terraform_data.force.output") +
			fmt.Sprintf("\nresource \"terraform_data\" \"force\" {\n  input = %t\n  triggers_replace = %q\n}\n", force, trigger)
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: config(false, "1")},
			{
				PreConfig: func() {
					fake.detach()
					fake.writes()
				},
				Config:      config(false, "2"),
				ExpectError: regexp.MustCompile(`Skill has no source`),
			},
			{
				PreConfig: func() { assertUntouched(t, fake, humanEdit) },
				Config:    config(true, "3"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(skillImportAddr, "id", "sk-1"),
					resource.TestCheckResourceAttr(skillImportAddr, "ref", "v1"),
				),
			},
		},
	})
}

// TestSkillImportResource_SchemaHasNoReservedAttributes mirrors the
// botyard_skill guard.
func TestSkillImportResource_SchemaHasNoReservedAttributes(t *testing.T) {
	var sr fwresource.SchemaResponse
	(&SkillImportResource{}).Schema(context.Background(), fwresource.SchemaRequest{}, &sr)
	if sr.Diagnostics.HasError() {
		t.Fatalf("schema diags: %v", sr.Diagnostics)
	}
	for _, reserved := range []string{"provider", "count", "for_each", "depends_on", "lifecycle"} {
		if _, ok := sr.Schema.Attributes[reserved]; ok {
			t.Errorf("schema declares reserved root attribute %q", reserved)
		}
	}
	src := sr.Schema.Attributes["source"]
	if !src.IsRequired() {
		t.Error("source must be Required")
	}
}
