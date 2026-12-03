package provider

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// Real Terraform core against a local fake API: no production resources are
// touched. These pin what the practitioner sees, including the replans core
// makes with a null prior state, which unit tests cannot reproduce.

const protectedNativeBot = "botyard_bot.native"

// nativeProtectionConfig is a native bot with deletion_protection set as
// given, or omitted when protection is "". attrs is added to the resource
// body (for lifecycle blocks) and tail after it (for other resources).
// emptyRefreshedPlan replaces a PlanOnly no-op step right after a released
// provider wrote the state. That state has no deletion_protection yet, so a
// -refresh=false plan (which the harness runs after every PlanOnly step) shows
// the default being recorded; Read records it on refresh, so the refreshed
// plan must be empty, and the apply then writes it.
var emptyRefreshedPlan = resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}}

// botResourceOpen matches the opening line of each botyard_bot block.
var botResourceOpen = regexp.MustCompile(`(?m)^(resource "botyard_bot" "[^"]+" \{\n)`)

// unprotectedBotConfig turns deletion protection off in every botyard_bot of
// cfg, so a test that is not about protection can still destroy its bots at
// teardown. Only for the current provider: released providers reject the
// attribute.
func unprotectedBotConfig(cfg string) string {
	return botResourceOpen.ReplaceAllString(cfg, "${1}  deletion_protection = false\n")
}

func nativeProtectionConfig(endpoint, protection, attrs, tail string) string {
	config := nativePromptTestConfig(endpoint, `tool_search = { mode = "off" }`)
	insert := attrs
	if protection != "" {
		insert = "  deletion_protection = " + protection + "\n" + insert
	}
	config = strings.Replace(config, `  name         = "native-probe"`, insert+`  name         = "native-probe"`, 1)
	return config + tail
}

func fakeBotCounts(api *fakeNativeBotAPI) (exists bool, deletes int) {
	api.mu.Lock()
	defer api.mu.Unlock()
	return api.exists, api.deletes
}

func TestDeletionProtection_TerraformNativeLifecycle(t *testing.T) {
	t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
	testDir := t.TempDir()
	t.Setenv("TF_ACC_TEMP_DIR", testDir)
	api, srv := newFakeNativeBotAPI(t)
	trigger := func(input string) string {
		return fmt.Sprintf("\nresource \"terraform_data\" \"trigger\" { input = %q }\n", input)
	}
	lifecycle := "  lifecycle { replace_triggered_by = [terraform_data.trigger] }\n"
	protected := nativeProtectionConfig(srv.URL, "", lifecycle, trigger("before"))
	explicitOn := nativeProtectionConfig(srv.URL, "true", lifecycle, trigger("before"))
	off := nativeProtectionConfig(srv.URL, "false", lifecycle, trigger("before"))
	// Native bot config without native_config, so a harness change is not
	// refused first for its config shape.
	bare := strings.Replace(protected, "  native_config = {\n    tool_search = { mode = \"off\" }\n  }\n", "", 1)
	if bare == protected {
		t.Fatal("test fixture did not drop native_config")
	}
	providerOnly := nativePromptTestConfig(srv.URL, "")
	providerBlock, _, found := strings.Cut(providerOnly, `resource "botyard_bot"`)
	if !found {
		t.Fatal("test fixture has no botyard_bot resource")
	}
	removed := providerBlock + trigger("before")
	replacements := []struct{ attr, from, to string }{
		{"name", `name         = "native-probe"`, `name         = "renamed-probe"`},
		{"hosting_type", `hosting_type = "hosted"`, `hosting_type = "self_hosted"`},
		{"harness", `harness      = "botyard_native"`, `harness      = "claude_code"`},
	}
	unchanged := func(step string) resource.TestCheckFunc {
		return func(_ *terraform.State) error {
			if exists, deletes := fakeBotCounts(api); !exists || deletes != 0 {
				return fmt.Errorf("%s: bot changed: exists=%v deletes=%d", step, exists, deletes)
			}
			return nil
		}
	}

	steps := []resource.TestStep{
		{Config: protected, Check: resource.TestCheckResourceAttr(protectedNativeBot, "deletion_protection", "true")},
		{Config: protected, PlanOnly: true},
		{Config: explicitOn, PlanOnly: true},
		{Config: protected, Destroy: true, PlanOnly: true, ExpectError: regexp.MustCompile(`Bot is protected from deletion`)},
		// Removing the resource block plans a destroy too.
		{Config: removed, PlanOnly: true, ExpectError: regexp.MustCompile(`Bot is protected from deletion`)},
	}
	for _, r := range replacements {
		changed := strings.Replace(bare, r.from, r.to, 1)
		if changed == bare {
			t.Fatalf("fixture has no %s to change", r.attr)
		}
		// Blocked, naming the attribute, also when protection is turned off
		// in the same plan.
		steps = append(steps,
			resource.TestStep{Config: changed, PlanOnly: true, ExpectError: regexp.MustCompile(`(?s)protected from replacement.*Changing ` + r.attr + ` forces`)},
			resource.TestStep{Config: strings.Replace(changed, lifecycle, "  deletion_protection = false\n"+lifecycle, 1), PlanOnly: true,
				ExpectError: regexp.MustCompile(`(?s)protected from replacement.*Changing ` + r.attr + ` forces`)},
		)
	}
	steps = append(steps,
		// Core replans a lifecycle-triggered replacement with a null prior
		// state; the private record still refuses it, before any write.
		resource.TestStep{Config: nativeProtectionConfig(srv.URL, "", lifecycle, trigger("after")), PlanOnly: true,
			ExpectError: regexp.MustCompile(`Terraform requested replacement of a bot that has deletion_protection enabled`)},
		resource.TestStep{Config: nativeProtectionConfig(srv.URL, "", lifecycle, trigger("after")),
			ExpectError: regexp.MustCompile(`Terraform requested replacement of a bot that has deletion_protection enabled`)},
		resource.TestStep{Config: protected, PlanOnly: true, PreConfig: func() {
			if err := unchanged("triggered replacement")(nil); err != nil {
				t.Error(err)
			}
		}},
		// A tainted bot: core hides the tainted state while planning, so the
		// refusal comes from Delete, which still receives it.
		resource.TestStep{Config: protected, Taint: []string{protectedNativeBot}, ExpectError: regexp.MustCompile(`Bot is protected from (deletion|replacement)`)},
		resource.TestStep{Config: off, PreConfig: func() {
			if err := unchanged("tainted replacement")(nil); err != nil {
				t.Error(err)
			}
			untaintLegacyTestBot(t, testDir)
		}, Check: resource.ComposeAggregateTestCheckFunc(
			resource.TestCheckResourceAttr(protectedNativeBot, "deletion_protection", "false"),
			unchanged("unprotect"),
		)},
		// Unprotected: every replacement plans, and destroy plans.
		resource.TestStep{Config: strings.Replace(off, `name         = "native-probe"`, `name         = "renamed-probe"`, 1),
			PlanOnly: true, ExpectNonEmptyPlan: true},
		resource.TestStep{Config: off, Destroy: true, PlanOnly: true, ExpectNonEmptyPlan: true},
		// Off, then on again: protection is restored.
		resource.TestStep{Config: protected, Check: resource.TestCheckResourceAttr(protectedNativeBot, "deletion_protection", "true")},
		resource.TestStep{Config: protected, Destroy: true, PlanOnly: true, ExpectError: regexp.MustCompile(`Bot is protected from deletion`)},
		resource.TestStep{Config: off},
		// Unprotected, a lifecycle-triggered replacement goes through.
		resource.TestStep{Config: nativeProtectionConfig(srv.URL, "false", lifecycle, trigger("after")), Check: func(_ *terraform.State) error {
			if exists, deletes := fakeBotCounts(api); !exists || deletes != 1 {
				return fmt.Errorf("unprotected replacement: exists=%v deletes=%d", exists, deletes)
			}
			return nil
		}},
	)
	for _, r := range replacements {
		changed := strings.Replace(strings.Replace(bare, lifecycle, "  deletion_protection = false\n"+lifecycle, 1), r.from, r.to, 1)
		steps = append(steps, resource.TestStep{Config: strings.Replace(changed, trigger("before"), trigger("after"), 1), PlanOnly: true, ExpectNonEmptyPlan: true})
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(_ *terraform.State) error {
			if exists, deletes := fakeBotCounts(api); exists || deletes != 2 {
				return fmt.Errorf("teardown: exists=%v deletes=%d", exists, deletes)
			}
			return nil
		},
		Steps: steps,
	})
}

// upgradeBaselineVersion is the published release the real-Terraform
// upgrade test starts from: the release users upgrade to 1.0 from.
const upgradeBaselineVersion = "0.9.0"

// A native bot that the baseline release created had no deletion guard at
// all. After the upgrade it is protected, and its unchanged configuration
// plans clean.
func TestDeletionProtection_TerraformUpgradeFromRelease(t *testing.T) {
	t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
	api, srv := newFakeNativeBotAPI(t)
	api.setCurrent()
	config := nativeProtectionConfig(srv.URL, "", "", "")
	resource.UnitTest(t, resource.TestCase{
		CheckDestroy: func(_ *terraform.State) error {
			if exists, deletes := fakeBotCounts(api); exists || deletes != 1 {
				return fmt.Errorf("teardown: exists=%v deletes=%d", exists, deletes)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{ExternalProviders: map[string]resource.ExternalProvider{"botyard": {Source: "Botyard-AI/botyard", VersionConstraint: upgradeBaselineVersion}}, Config: config,
				Check: resource.TestCheckNoResourceAttr(protectedNativeBot, "deletion_protection")},
			// A refreshed plan is clean. Not PlanOnly: the testing framework
			// then also asserts a -refresh=false plan, and a baseline state
			// has never recorded the default (nor several later computed
			// attributes) until one apply after the upgrade, as the
			// CHANGELOG says.
			{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories, Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
				Check:            resource.TestCheckResourceAttr(protectedNativeBot, "deletion_protection", "true")},
			{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories, Config: config, PlanOnly: true},
			{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories, Config: config, Destroy: true, PlanOnly: true, ExpectError: regexp.MustCompile(`Bot is protected from deletion`)},
			{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories, Config: strings.Replace(config, `name         = "native-probe"`, `name         = "renamed-probe"`, 1),
				PlanOnly: true, ExpectError: regexp.MustCompile(`Changing name forces`)},
			{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories, Config: nativeProtectionConfig(srv.URL, "false", "", "")},
		},
	})
}

// An imported bot is protected: Read records the default, so the imported
// state plans clean against a configuration that omits the flag.
func TestDeletionProtection_TerraformImport(t *testing.T) {
	api, srv := newFakeRuntimeBotAPI(t)
	api.exists, api.autoSuspend = true, false
	const addr = "botyard_bot.b"
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:             protectedRuntimeTestConfig(srv.URL, ""),
				ResourceName:       addr,
				ImportState:        true,
				ImportStateId:      "rt-probe",
				ImportStatePersist: true,
				ImportStateCheck: func(states []*terraform.InstanceState) error {
					if len(states) != 1 {
						return fmt.Errorf("imported %d instances", len(states))
					}
					if got := states[0].Attributes["deletion_protection"]; got != "true" {
						return fmt.Errorf("imported deletion_protection = %q, want true", got)
					}
					return nil
				},
			},
			{Config: protectedRuntimeTestConfig(srv.URL, ""), PlanOnly: true},
			{Config: protectedRuntimeTestConfig(srv.URL, ""), Destroy: true, PlanOnly: true, ExpectError: regexp.MustCompile(`Bot is protected from deletion`)},
			{Config: runtimeTestConfig(srv.URL, "")},
		},
	})
}

func fakeBotCalls(api *fakeNativeBotAPI) (creates, deletes int) {
	api.mu.Lock()
	defer api.mu.Unlock()
	return api.creates, api.deletes
}

func fakeAPIWrites(api *fakeNativeBotAPI) int {
	api.mu.Lock()
	defer api.mu.Unlock()
	return api.creates + api.writes + api.patches + api.deletes
}

// Turning protection off on its own is saved without calling the Botyard
// API, so no API response, failed, unreadable or well-typed but different
// from the plan, can leave the bot unprotected or refuse the opt-out. Each
// fault stays armed through the opt-out apply, which must still succeed with
// no write and plan clean afterwards.
func TestDeletionProtection_TerraformOptOutMakesNoAPICalls(t *testing.T) {
	faults := []struct {
		name string
		arm  func(*fakeNativeBotAPI)
	}{
		{"failed_patch", func(a *fakeNativeBotAPI) { a.failPatch = true }},
		{"unreadable_config", func(a *fakeNativeBotAPI) { a.unreadableConfig = true }},
		{"mismatched_config", func(a *fakeNativeBotAPI) { a.respondMode = "always" }},
	}
	for _, fault := range faults {
		t.Run(fault.name, func(t *testing.T) {
			t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
			t.Setenv("TF_ACC_TEMP_DIR", t.TempDir())
			api, srv := newFakeNativeBotAPI(t)
			protected := nativeProtectionConfig(srv.URL, "", "", "")
			off := nativeProtectionConfig(srv.URL, "false", "", "")
			var before int
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				CheckDestroy: func(_ *terraform.State) error {
					if exists, deletes := fakeBotCounts(api); exists || deletes != 1 {
						return fmt.Errorf("teardown: exists=%v deletes=%d", exists, deletes)
					}
					return nil
				},
				Steps: []resource.TestStep{
					{Config: protected},
					{Config: off,
						PreConfig: func() {
							setFake(api, fault.arm)
							before = fakeAPIWrites(api)
						},
						Check: resource.ComposeAggregateTestCheckFunc(
							resource.TestCheckResourceAttr(protectedNativeBot, "deletion_protection", "false"),
							resource.TestCheckResourceAttr(protectedNativeBot, "native_config.tool_search.mode", "off"),
							func(_ *terraform.State) error {
								if got := fakeAPIWrites(api); got != before {
									return fmt.Errorf("the opt-out wrote to the API: %d writes, want %d", got, before)
								}
								return nil
							},
						)},
				},
			})
		})
	}
}

// Turning protection off together with any other change is refused at plan
// time, before any API call, so a response that differs from the plan cannot
// unlock the bot. The opt-out applied on its own is then saved without a
// write, and the remaining change applies normally afterwards.
func TestDeletionProtection_TerraformMixedOptOutRefused(t *testing.T) {
	t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
	t.Setenv("TF_ACC_TEMP_DIR", t.TempDir())
	api, srv := newFakeNativeBotAPI(t)
	protected := nativeProtectionConfig(srv.URL, "", "", "")
	off := nativeProtectionConfig(srv.URL, "false", "", "")
	offAuto := strings.Replace(off, `mode = "off"`, `mode = "auto"`, 1)
	if offAuto == off {
		t.Fatal("test fixture has no tool_search mode to change")
	}
	var before int
	noWrites := func(_ *terraform.State) error {
		if got := fakeAPIWrites(api); got != before {
			return fmt.Errorf("wrote to the API: %d writes, want %d", got, before)
		}
		return nil
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(_ *terraform.State) error {
			if exists, deletes := fakeBotCounts(api); exists || deletes != 1 {
				return fmt.Errorf("teardown: exists=%v deletes=%d", exists, deletes)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{Config: protected},
			{Config: offAuto,
				PreConfig: func() {
					setFake(api, func(a *fakeNativeBotAPI) { a.respondMode = "always" })
					before = fakeAPIWrites(api)
				},
				ExpectError: regexp.MustCompile(`Turn off deletion protection on its own`)},
			{Config: offAuto, Destroy: true, PlanOnly: true, ExpectError: regexp.MustCompile(`Bot is protected from deletion`)},
			{Config: off, Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(protectedNativeBot, "deletion_protection", "false"),
				noWrites,
			)},
			{Config: offAuto,
				PreConfig: func() { setFake(api, func(a *fakeNativeBotAPI) { a.respondMode = "" }) },
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(protectedNativeBot, "deletion_protection", "false"),
					resource.TestCheckResourceAttr(protectedNativeBot, "native_config.tool_search.mode", "auto"),
				)},
		},
	})
}

// Terraform core hides a tainted object's saved state, public and private,
// while it plans. A protected tainted bot therefore plans a replacement
// without error, and the refusal comes at apply time from Delete. With the
// default ordering nothing is created or deleted. With create_before_destroy
// the replacement is created first and the original survives as a deposed
// object, which a removed block with destroy = false forgets without deleting.
func TestDeletionProtection_TerraformTaintedRefusedAtApply(t *testing.T) {
	cases := []struct {
		name        string
		attrs       string
		wantCreates int
	}{
		{"destroy_before_create", "", 1},
		{"create_before_destroy", "  lifecycle { create_before_destroy = true }\n", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
			t.Setenv("TF_ACC_TEMP_DIR", t.TempDir())
			api, srv := newFakeNativeBotAPI(t)
			cfg := nativeProtectionConfig(srv.URL, "", tc.attrs, "")
			providerBlock, _, found := strings.Cut(nativePromptTestConfig(srv.URL, ""), `resource "botyard_bot"`)
			if !found {
				t.Fatal("test fixture has no botyard_bot resource")
			}
			forget := providerBlock + "\nremoved {\n  from = " + protectedNativeBot + "\n  lifecycle { destroy = false }\n}\n"
			calls := func(step string) error {
				if creates, deletes := fakeBotCalls(api); creates != tc.wantCreates || deletes != 0 {
					return fmt.Errorf("%s: creates=%d (want %d) deletes=%d (want 0)", step, creates, tc.wantCreates, deletes)
				}
				return nil
			}
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				CheckDestroy: func(_ *terraform.State) error {
					return calls("teardown")
				},
				Steps: []resource.TestStep{
					{Config: cfg},
					// The plan succeeds: the guard cannot see the tainted state.
					{Config: cfg, Taint: []string{protectedNativeBot}, PlanOnly: true, ExpectNonEmptyPlan: true},
					{Config: cfg, ExpectError: regexp.MustCompile(`Bot is protected from deletion`)},
					{Config: forget, PreConfig: func() {
						if err := calls("tainted apply"); err != nil {
							t.Error(err)
						}
					}},
				},
			})
		})
	}
}

func setFake(api *fakeNativeBotAPI, change func(*fakeNativeBotAPI)) {
	api.mu.Lock()
	defer api.mu.Unlock()
	change(api)
}

// unclassifiedReplacementConfig is an unprotected native bot that leaves
// harness to state and declares no native_config, so a refresh that finds a
// harness this provider does not recognize changes nothing in the plan.
func unclassifiedReplacementConfig(t *testing.T, endpoint, attrs, tail string) string {
	t.Helper()
	cfg := nativeProtectionConfig(endpoint, "false", attrs, tail)
	bare := strings.Replace(cfg, "  native_config = {\n    tool_search = { mode = \"off\" }\n  }\n", "", 1)
	bare = strings.Replace(bare, "  harness      = \"botyard_native\"\n", "", 1)
	if strings.Contains(bare, "native_config") || strings.Contains(bare, "harness") {
		t.Fatal("test fixture did not drop native_config and harness")
	}
	return bare
}

const unknownFakeHarness = "future_runtime"

// An unprotected bot refreshed to a runtime this provider does not recognize
// may not be deleted (the 0.9 rule). A lifecycle-triggered replacement, which
// core replans with a null prior state, is refused too, before any create.
func TestDeletionProtection_TerraformUnclassifiedTriggeredReplacementRefused(t *testing.T) {
	t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
	t.Setenv("TF_ACC_TEMP_DIR", t.TempDir())
	api, srv := newFakeNativeBotAPI(t)
	trigger := func(input string) string {
		return fmt.Sprintf("\nresource \"terraform_data\" \"trigger\" { input = %q }\n", input)
	}
	lifecycle := "  lifecycle { replace_triggered_by = [terraform_data.trigger] }\n"
	before := unclassifiedReplacementConfig(t, srv.URL, lifecycle, trigger("before"))
	after := unclassifiedReplacementConfig(t, srv.URL, lifecycle, trigger("after"))
	unclassified := regexp.MustCompile(`Bot runtime must be classified before deletion`)
	calls := func(step string, wantCreates, wantDeletes int) error {
		if creates, deletes := fakeBotCalls(api); creates != wantCreates || deletes != wantDeletes {
			return fmt.Errorf("%s: creates=%d (want %d) deletes=%d (want %d)", step, creates, wantCreates, deletes, wantDeletes)
		}
		return nil
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(_ *terraform.State) error {
			return calls("teardown", 2, 2)
		},
		Steps: []resource.TestStep{
			{Config: before, Check: resource.TestCheckResourceAttr(protectedNativeBot, "deletion_protection", "false")},
			{RefreshState: true, PreConfig: func() { setFake(api, func(a *fakeNativeBotAPI) { a.harness = unknownFakeHarness }) },
				Check: resource.TestCheckResourceAttr(protectedNativeBot, "harness", unknownFakeHarness)},
			{Config: before, Destroy: true, PlanOnly: true, ExpectError: unclassified},
			{Config: after, PlanOnly: true, ExpectError: unclassified},
			{Config: after, ExpectError: unclassified},
			// Classified again, the same replacement goes through.
			{Config: after, PreConfig: func() {
				if err := calls("refused replacement", 1, 0); err != nil {
					t.Error(err)
				}
				setFake(api, func(a *fakeNativeBotAPI) { a.harness = "" })
			}, Check: func(_ *terraform.State) error { return calls("classified replacement", 2, 1) }},
		},
	})
}
