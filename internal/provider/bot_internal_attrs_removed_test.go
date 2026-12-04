package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
)

// `namespace`, `storage_class` and `durable_root_owns_home` were removed from
// botyard_bot, and `namespace` and `storage_class` from the botyard_bot data
// source, before 1.0. They are internal hosting details of Botyard's own
// cluster (the Kubernetes namespace, the workspace PVC's storage class and an
// operator rollout flag for the durable-root layout) and are not part of the
// public provider contract.
//
// As with the v0.7.0 removals (bot_v07_removals_test.go), no
// ResourceWithUpgradeState is needed and the schema version stays at 0: when
// the stored state version equals the schema version, the framework decodes the
// raw state with tftypes' IgnoreUndefinedAttributes, so the removed keys are
// dropped on upgrade. The tests below prove that through the protocol server
// and through real Terraform core, from state written by the released v0.8.0
// and v0.9.0.
// data.botyard_bot state is persisted too, but it is not upgraded through the
// resource UpgradeResourceState RPC: Terraform re-reads data sources on plan.
// The schema test below covers the data source instead.

var removedBotAttrs = []string{"namespace", "storage_class", "durable_root_owns_home"}

// legacyInternalAttrsBotState is the shape v0.8.0 (and every release back to
// v0.1.0) wrote for a hosted native bot: the three internal attributes are
// present alongside attributes that are still valid today.
const legacyInternalAttrsBotState = `{
	"id": "bot_789",
	"slug": "native-probe",
	"org_id": "org-1",
	"name": "native-probe",
	"hosting_type": "hosted",
	"harness": "botyard_native",
	"namespace": "bot-native-probe",
	"runtime_class": "kata_qemu",
	"storage_class": "cluster_default",
	"runtime_privilege_mode": "standard",
	"durable_root_owns_home": true,
	"native_config": {
		"tool_search": {"mode": "auto", "auto_threshold_percent": 40},
		"model_provider": "botyard",
		"model_name": "m",
		"host_policy_json": null
	}
}`

func TestBotSchema_NoInternalHostingAttributes(t *testing.T) {
	obj := botObjectType(t)
	for _, k := range removedBotAttrs {
		if _, ok := obj.AttributeTypes[k]; ok {
			t.Errorf("botyard_bot.%s must not exist (internal hosting detail, removed before 1.0)", k)
		}
	}
	// Guard the neighbours so this cannot pass on an accidentally empty schema.
	for _, k := range []string{"id", "slug", "org_id", "runtime_class", "runtime_privilege_mode"} {
		if _, ok := obj.AttributeTypes[k]; !ok {
			t.Errorf("botyard_bot.%s missing", k)
		}
	}
}

func TestBotDataSourceSchema_NoInternalHostingAttributes(t *testing.T) {
	resp := &datasource.SchemaResponse{}
	(&BotDataSource{}).Schema(context.Background(), datasource.SchemaRequest{}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("schema: %v", resp.Diagnostics.Errors())
	}
	for _, k := range removedBotAttrs {
		if _, ok := resp.Schema.Attributes[k]; ok {
			t.Errorf("data.botyard_bot.%s must not exist (internal hosting detail, removed before 1.0)", k)
		}
	}
	for _, k := range []string{"id", "org_id", "name", "runtime_class", "runtime_privilege_mode"} {
		if _, ok := resp.Schema.Attributes[k]; !ok {
			t.Errorf("data.botyard_bot.%s missing", k)
		}
	}
}

func TestBotState_InternalHostingAttrsDroppedOnUpgrade(t *testing.T) {
	ctx := context.Background()
	srv := botProtoServer(t)
	typ := botObjectType(t)

	// Positive control: a strict decode must reject the fixture, so it really
	// carries attributes the schema no longer has. Strict decoding stops at the
	// first one, so check each key separately.
	for _, k := range removedBotAttrs {
		if !strings.Contains(legacyInternalAttrsBotState, `"`+k+`"`) {
			t.Fatalf("fixture must carry %s", k)
		}
	}
	if _, err := tftypes.ValueFromJSONWithOpts([]byte(legacyInternalAttrsBotState), typ, tftypes.ValueFromJSONOpts{}); err == nil ||
		!strings.Contains(err.Error(), "unsupported attribute") {
		t.Fatalf("strict decode should reject the removed attributes, got err = %v", err)
	}

	uResp, err := srv.UpgradeResourceState(ctx, &tfprotov6.UpgradeResourceStateRequest{
		TypeName: botTypeName,
		Version:  0,
		RawState: &tfprotov6.RawState{JSON: []byte(legacyInternalAttrsBotState)},
	})
	if err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	requireNoErrorDiags(t, "upgrade", uResp.Diagnostics)
	if uResp.UpgradedState == nil {
		t.Fatal("upgrade returned no state")
	}
	upgraded, err := uResp.UpgradedState.Unmarshal(typ)
	if err != nil {
		t.Fatalf("decoding upgraded state: %v", err)
	}

	// Every other value survives the upgrade unchanged.
	stripped := legacyInternalAttrsBotState
	for _, line := range []string{
		`"namespace": "bot-native-probe",`,
		`"storage_class": "cluster_default",`,
		`"durable_root_owns_home": true,`,
	} {
		if !strings.Contains(stripped, line) {
			t.Fatalf("fixture lost line %q", line)
		}
		stripped = strings.Replace(stripped, line, "", 1)
	}
	want := objectFromJSON(t, typ, stripped)
	if !upgraded.Equal(want) {
		t.Fatalf("upgraded state differs from the legacy state minus the removed attributes:\n got: %s\nwant: %s", upgraded, want)
	}

	// An unchanged configuration plans as a no-op: no diff, no replacement.
	// Terraform refreshes before it plans, and Read records the
	// deletion_protection default that pre-1.0 state never saved, so plan
	// against that refreshed state. Only a -refresh=false plan shows the
	// default being recorded, until one apply after the upgrade (CHANGELOG).
	refreshed := objectFromJSON(t, typ, strings.Replace(stripped,
		`"harness": "botyard_native",`, `"harness": "botyard_native", "deletion_protection": true,`, 1))
	config := objectFromJSON(t, typ, `{
		"name": "native-probe",
		"hosting_type": "hosted",
		"harness": "botyard_native",
		"native_config": {"tool_search": {"mode": "auto"}}
	}`)
	pResp, err := srv.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{
		TypeName:         botTypeName,
		PriorState:       dynamicValue(t, typ, refreshed),
		ProposedNewState: dynamicValue(t, typ, proposedNewState(t, botSchema(t).Attributes, config, refreshed)),
		Config:           dynamicValue(t, typ, config),
	})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	requireNoErrorDiags(t, "plan", pResp.Diagnostics)
	planned, err := pResp.PlannedState.Unmarshal(typ)
	if err != nil {
		t.Fatalf("decoding planned state: %v", err)
	}
	if !planned.Equal(refreshed) {
		t.Errorf("plan after upgrade is not a no-op:\n got: %s\nwant: %s", planned, refreshed)
	}
	if len(pResp.RequiresReplace) != 0 {
		t.Errorf("plan after upgrade requires replacement of %v", pResp.RequiresReplace)
	}
}

// internalAttrsUpgradeBaselines are the released versions whose state this
// build must load: the two most recent releases, which both write the removed
// attributes.
var internalAttrsUpgradeBaselines = []string{"0.8.0", "0.9.0"}

// TestInternalHostingAttrsRemoved_UpgradeFromReleased drives real Terraform
// core through the upgrade a customer makes, once per release in
// internalAttrsUpgradeBaselines:
//
//  1. the baseline release (from the Registry) creates a native bot whose
//     state carries namespace, storage_class and durable_root_owns_home;
//  2. this build loads that state and plans the unchanged configuration as a
//     no-op. The plan is a refreshed one, applied: pre-1.0 state never saved
//     the deletion_protection default, so a -refresh=false plan records it
//     until one apply after the upgrade, as the CHANGELOG says;
//  3. a no-change apply rewrites state through this build, which is what clears
//     the stale keys (the harness reads state with `terraform show -json`,
//     which decodes raw state WITHOUT the provider's upgrade pass, so it would
//     fail with `unsupported attribute` otherwise; see
//     TestNativePromptRemoved_UpgradeFromV060);
//  4. a configuration that still references a removed attribute fails at plan
//     time with Terraform's "Unsupported attribute" error: the breaking change
//     the CHANGELOG describes.
func TestInternalHostingAttrsRemoved_UpgradeFromReleased(t *testing.T) {
	t.Setenv("TF_ACC_PROVIDER_NAMESPACE", "botyard-ai")
	for _, version := range internalAttrsUpgradeBaselines {
		t.Run("v"+version, func(t *testing.T) {
			testInternalHostingAttrsUpgradeFrom(t, version)
		})
	}
}

func testInternalHostingAttrsUpgradeFrom(t *testing.T, version string) {
	t.Helper()
	api, srv := newFakeNativeBotAPI(t)
	api.setCurrent()
	auto := nativePromptTestConfig(srv.URL, `tool_search = { mode = "auto" }`)
	const addr = "botyard_bot.native"

	steps := []resource.TestStep{
		{
			ExternalProviders: map[string]resource.ExternalProvider{
				"botyard": {Source: "Botyard-AI/botyard", VersionConstraint: version},
			},
			Config: auto,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(addr, "namespace", "bot-native-probe"),
				resource.TestCheckResourceAttr(addr, "storage_class", "cluster_default"),
				resource.TestCheckResourceAttr(addr, "durable_root_owns_home", "false"),
			),
		},
		// Not PlanOnly: the testing framework then also asserts a
		// -refresh=false plan, which records deletion_protection (see 2.).
		{
			ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
			Config:                   auto,
			ConfigPlanChecks:         resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
		},
		{
			ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
			Config:                   auto,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckNoResourceAttr(addr, "namespace"),
				resource.TestCheckNoResourceAttr(addr, "storage_class"),
				resource.TestCheckNoResourceAttr(addr, "durable_root_owns_home"),
				resource.TestCheckResourceAttr(addr, "runtime_class", "kata_qemu"),
				resource.TestCheckResourceAttr(addr, "slug", "native-probe"),
			),
		},
		{ProtoV6ProviderFactories: testAccProtoV6ProviderFactories, Config: auto, PlanOnly: true},
	}
	for _, k := range removedBotAttrs {
		steps = append(steps, resource.TestStep{
			ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
			Config:                   auto + fmt.Sprintf("\noutput \"removed\" {\n  value = %s.%s\n}\n", addr, k),
			PlanOnly:                 true,
			ExpectError:              regexp.MustCompile(`Unsupported attribute`),
		})
	}
	// Back to a valid config, unprotected so the post-test destroy can run.
	// That update sends the declared native_config, so count writes before it.
	var writes int
	var refused []string
	steps = append(steps, resource.TestStep{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories, Config: unprotectedBotConfig(auto),
		PreConfig: func() { writes, refused = api.stats() },
	})

	resource.UnitTest(t, resource.TestCase{Steps: steps})

	if len(refused) > 0 || writes != 1 {
		t.Fatalf("config writes = %d (want only the v%s create), refused = %v", writes, version, refused)
	}
}
