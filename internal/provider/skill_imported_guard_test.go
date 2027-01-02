package provider

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

const importedSkillSource = `{"kind":"github","url":"https://github.com/acme/skills","path":"deploy","ref":"main",` +
	`"commit_sha":"41bbe19d3f0c5a7e8b2d6c9f1e4a7b0d3c6f9e2a","imported_at":"2027-01-01T00:00:00Z"}`

// guardedSkillServer serves one skill, which becomes an imported one when told to.
func guardedSkillServer(t *testing.T, imported *atomic.Bool, patched *atomic.Int32) *httptest.Server {
	t.Helper()
	common := `"id":"sk-1","slug":"deploy","name":"Deploy","summary":"Deploys.","scope":"org","provider":"custom",` +
		`"created_at":"2027-01-01T00:00:00Z","updated_at":"2027-01-01T00:00:00Z"`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		source, kind := "null", "null"
		if imported.Load() {
			source, kind = importedSkillSource, `"github"`
		}
		full := fmt.Sprintf(`{%s,"files":[{"id":"f-1","filename":"SKILL.md","content":"# Deploy\n","sort_order":0}],"source":%s}`,
			common, source)
		switch {
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(full))
		case r.Method == http.MethodPatch:
			patched.Add(1)
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"detail":"Skill 'deploy' is synced from https://github.com/acme/skills.",` +
				`"error_code":"skill_synced_read_only"}`))
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/skills"):
			_, _ = fmt.Fprintf(w, `{"items":[{%s,"file_count":1,"source_kind":%s}],"total":1,"limit":100,"offset":0,"has_more":false}`,
				common, kind)
		default:
			_, _ = w.Write([]byte(full))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func skillGuardConfig(endpoint, body string) string {
	return fmt.Sprintf(`
provider "botyard" {
  endpoint = %q
  api_key  = "byk_test"
  org_id   = "org-1"
}
%s`, endpoint, body)
}

func authoredSkill(content string) string {
	return fmt.Sprintf(`
resource "botyard_skill" "deploy" {
  name    = "Deploy"
  summary = "Deploys."
  files   = [{ filename = "SKILL.md", content = %q }]
}`, content)
}

func TestSkillResource_RefusesImportedSkill(t *testing.T) {
	var imported atomic.Bool
	var patched atomic.Int32
	srv := guardedSkillServer(t, &imported, &patched)

	named := regexp.MustCompile(`(?s)imported from a repository.*acme/skills.*41bbe19.*botyard_skill_import`)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: skillGuardConfig(srv.URL, authoredSkill("# Deploy\n"))},
			{
				// Attached to a repository after the plan: the API refuses.
				Config:      skillGuardConfig(srv.URL, authoredSkill("# Deploy v2\n")),
				ExpectError: regexp.MustCompile(`(?s)imported from a repository.*is synced from.*terraform state rm`),
			},
			{
				PreConfig: func() {
					if patched.Load() != 1 {
						t.Errorf("PATCH calls = %d, want 1", patched.Load())
					}
					imported.Store(true)
				},
				Config:      skillGuardConfig(srv.URL, authoredSkill("# Deploy\n")),
				ExpectError: named,
			},
			{
				ResourceName:  "botyard_skill.deploy",
				ImportState:   true,
				ImportStateId: "deploy",
				ExpectError:   named,
			},
			{
				// Reading it back as authored lets the test clean up.
				PreConfig: func() { imported.Store(false) },
				Config:    skillGuardConfig(srv.URL, authoredSkill("# Deploy\n")),
			},
		},
	})
}

func TestSkillDataSources_ExposeSource(t *testing.T) {
	var imported atomic.Bool
	var patched atomic.Int32
	srv := guardedSkillServer(t, &imported, &patched)

	config := skillGuardConfig(srv.URL, `
data "botyard_skill" "deploy" { slug = "deploy" }
data "botyard_skills" "all" {}`)
	const one, all = "data.botyard_skill.deploy", "data.botyard_skills.all"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckNoResourceAttr(one, "source.url"),
					resource.TestCheckNoResourceAttr(all, "skills.0.source_kind"),
				),
			},
			{
				PreConfig: func() { imported.Store(true) },
				Config:    config,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(one, "source.kind", "github"),
					resource.TestCheckResourceAttr(one, "source.url", "https://github.com/acme/skills"),
					resource.TestCheckResourceAttr(one, "source.path", "deploy"),
					resource.TestCheckResourceAttr(one, "source.ref", "main"),
					resource.TestCheckResourceAttr(one, "source.commit_sha", "41bbe19d3f0c5a7e8b2d6c9f1e4a7b0d3c6f9e2a"),
					resource.TestCheckResourceAttr(all, "skills.0.source_kind", "github"),
				),
			},
		},
	})
}

// A skill can be synced, or replaced under the same slug, between the list and
// the read of one skill. The state must describe one of them, not a mix.
func TestSkillDataSource_ImportedSkillComesFromOneResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/skills") {
			_, _ = w.Write([]byte(`{"items":[{"id":"sk-old","slug":"deploy","name":"Old","summary":"Old.","scope":"member",` +
				`"provider":"custom","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z",` +
				`"file_count":1,"source_kind":"github"}],"total":1,"limit":100,"offset":0,"has_more":false}`))
			return
		}
		_, _ = fmt.Fprintf(w, `{"id":"sk-new","slug":"deploy","name":"New","summary":"New.","scope":"org","provider":"custom",`+
			`"created_at":"2027-01-01T00:00:00Z","updated_at":"2027-01-02T00:00:00Z","source":%s,"files":[`+
			`{"id":"f-1","filename":"SKILL.md","content":"# New","sort_order":0},`+
			`{"id":"f-2","filename":"notes.md","content":"n","sort_order":1}]}`, importedSkillSource)
	}))
	t.Cleanup(srv.Close)

	const one = "data.botyard_skill.deploy"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: skillGuardConfig(srv.URL, `data "botyard_skill" "deploy" { slug = "deploy" }`),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(one, "id", "sk-new"),
				resource.TestCheckResourceAttr(one, "name", "New"),
				resource.TestCheckResourceAttr(one, "summary", "New."),
				resource.TestCheckResourceAttr(one, "scope", "org"),
				resource.TestCheckResourceAttr(one, "file_count", "2"),
				resource.TestCheckResourceAttr(one, "created_at", "2027-01-01T00:00:00Z"),
				resource.TestCheckResourceAttr(one, "updated_at", "2027-01-02T00:00:00Z"),
				resource.TestCheckResourceAttr(one, "source.commit_sha", "41bbe19d3f0c5a7e8b2d6c9f1e4a7b0d3c6f9e2a"),
			),
		}},
	})
}
