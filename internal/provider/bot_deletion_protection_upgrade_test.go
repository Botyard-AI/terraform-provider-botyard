package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// v0.9.0 saved `allow_legacy_deletion` and no `deletion_protection`. The
// schema version stays 0 and no state upgrader is needed: for a same-version
// upgrade the framework decodes raw state with IgnoreUndefinedAttributes, so
// the removed attribute is dropped and deletion_protection arrives null.
// deletionProtected treats null as protected, and Read persists the default.
// The cases below drive that through the real protocol server and prove the
// upgraded state is never less protected than v0.9.0 left it: an OpenClaw bot
// whose opt-in was applied, and a native bot that v0.9.0 deleted freely, are
// both protected from destroy and replacement after the upgrade.
func TestDeletionProtection_UpgradeFromV090State(t *testing.T) {
	for _, tc := range []struct {
		name    string
		harness string
		optIn   string
		// The replacement refusal expected for a rename. OpenClaw bots keep
		// their own, unconditional refusal, which is checked first.
		renameError string
	}{
		{"openclaw opted in", harnessOpenClaw, "true", "OpenClaw is existing-bots-only"},
		{"openclaw protected", harnessOpenClaw, "false", "OpenClaw is existing-bots-only"},
		{"native", harnessNative, "null", "Bot is protected from replacement"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			srv := botProtoServer(t)
			typ := botObjectType(t)
			v090 := `{
	"id": "bot_123",
	"slug": "legacy-bot",
	"name": "Legacy Bot",
	"hosting_type": "hosted",
	"harness": "` + tc.harness + `",
	"allow_legacy_deletion": ` + tc.optIn + `
}`
			// Positive control: the fixture really carries the removed attribute.
			if _, err := tftypes.ValueFromJSONWithOpts([]byte(v090), typ, tftypes.ValueFromJSONOpts{}); err == nil ||
				!strings.Contains(err.Error(), `unsupported attribute "allow_legacy_deletion"`) {
				t.Fatalf("strict decode should reject allow_legacy_deletion, got err = %v", err)
			}

			uResp, err := srv.UpgradeResourceState(ctx, &tfprotov6.UpgradeResourceStateRequest{
				TypeName: botTypeName,
				Version:  0,
				RawState: &tfprotov6.RawState{JSON: []byte(v090)},
			})
			if err != nil {
				t.Fatalf("upgrade: %v", err)
			}
			requireNoErrorDiags(t, "upgrade", uResp.Diagnostics)
			upgraded, err := uResp.UpgradedState.Unmarshal(typ)
			if err != nil {
				t.Fatalf("decoding upgraded state: %v", err)
			}
			stripped := strings.Replace(v090, `,
	"allow_legacy_deletion": `+tc.optIn, "", 1)
			if want := objectFromJSON(t, typ, stripped); !upgraded.Equal(want) {
				t.Fatalf("upgraded state differs from v0.9.0 state minus allow_legacy_deletion:\n got: %s\nwant: %s", upgraded, want)
			}

			plan := func(config tftypes.Value) *tfprotov6.PlanResourceChangeResponse {
				t.Helper()
				resp, err := srv.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{
					TypeName:         botTypeName,
					PriorState:       uResp.UpgradedState,
					ProposedNewState: dynamicValue(t, typ, proposedNewState(t, botSchema(t).Attributes, config, upgraded)),
					Config:           dynamicValue(t, typ, config),
				})
				if err != nil {
					t.Fatalf("plan: %v", err)
				}
				return resp
			}
			requireError := func(step, summary string, diags []*tfprotov6.Diagnostic) {
				t.Helper()
				for _, d := range diags {
					if d.Severity == tfprotov6.DiagnosticSeverityError && d.Summary == summary {
						return
					}
				}
				t.Fatalf("%s: want error %q, got %v", step, summary, diags)
			}

			// terraform destroy, or the resource block removed.
			requireError("destroy", "Bot is protected from deletion",
				plan(tftypes.NewValue(typ, nil)).Diagnostics)

			// A rename forces replacement and is refused before it is planned.
			renamed := objectFromJSON(t, typ, `{"name": "Renamed Bot"}`)
			requireError("rename", tc.renameError, plan(renamed).Diagnostics)

			// Turning protection off in the same plan does not unlock it.
			renamedOff := objectFromJSON(t, typ, `{"name": "Renamed Bot", "deletion_protection": false}`)
			requireError("rename with protection off", tc.renameError, plan(renamedOff).Diagnostics)

			// The unchanged configuration plans in place, defaulting to
			// protected. Terraform's refresh (Read) records the same default,
			// so a real plan after the upgrade shows no changes; see
			// TestDeletionProtection_TerraformUpgradeFromV080.
			unchanged := plan(objectFromJSON(t, typ, `{"name": "Legacy Bot"}`))
			requireNoErrorDiags(t, "unchanged", unchanged.Diagnostics)
			if len(unchanged.RequiresReplace) != 0 {
				t.Fatalf("unchanged plan requires replacement of %v", unchanged.RequiresReplace)
			}
			planned, err := unchanged.PlannedState.Unmarshal(typ)
			if err != nil {
				t.Fatalf("decoding planned state: %v", err)
			}
			var attrs map[string]tftypes.Value
			if err := planned.As(&attrs); err != nil {
				t.Fatal(err)
			}
			if !attrs[deletionProtectionAttr].Equal(tftypes.NewValue(tftypes.Bool, true)) {
				t.Fatalf("planned deletion_protection = %s, want true", attrs[deletionProtectionAttr])
			}
		})
	}
}
