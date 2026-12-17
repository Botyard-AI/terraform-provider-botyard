package provider

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// ValidateResourceConfig sees whole unknown containers for expressions such
// as each.value.files, even when the map will be known during planning.
func TestUnknownInputs(t *testing.T) {
	ctx := t.Context()
	srv := botProtoServer(t)
	schemas, err := srv.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	requireNoErrorDiags(t, "schema", schemas.Diagnostics)
	const skill = `{"name":"example","summary":"summary"}`
	const server = `{"name":"example","runtime_kind":"container_image","image":"example.invalid/example:1","port":8080}`
	const bot = `{"name":"example"}`
	const prior = `{"name":"example","harness":"botyard_native","hosting_type":"hosted","deletion_protection":true,"resources":{"cpu_limit":"1"},"native_config":{"resource_budgets":{"mode":"off"}}}`
	for _, tc := range []struct {
		name, resource, config, state string
		unknown                       []string
		wantError                     string
	}{
		{"files", "botyard_skill", skill, "null", []string{"files"}, ""},
		{"bot compute", botTypeName, bot, "null", []string{"resources"}, ""},
		{"bot native", botTypeName, bot, "null", []string{"native_config"}, ""},
		{"nested native object", botTypeName, `{"name":"example","native_config":{}}`, "null", []string{"native_config.tool_images"}, ""},
		{"unknown quantity", botTypeName, `{"name":"example","resources":{"cpu_request":"1"}}`, "null", []string{"resources.cpu_limit"}, ""},
		{"bot update", botTypeName, `{"name":"example","harness":"botyard_native","hosting_type":"hosted","deletion_protection":true}`, prior, []string{"resources", "native_config"}, ""},
		{"server compute", "botyard_mcp_server", server, "null", []string{"resources"}, ""},
		{"empty list", "botyard_skill", `{"name":"example","summary":"summary","files":[]}`, "null", nil, "Skill has no files"},
		{"invalid scope", "botyard_skill", `{"name":"example","summary":"summary","scope":"bad"}`, "null", []string{"files"}, "Invalid scope"},
		{"missing image", "botyard_mcp_server", `{"name":"example","runtime_kind":"container_image","port":8080}`, "null", []string{"resources"}, "Missing image"},
		{"invalid compute", botTypeName, `{"name":"example","resources":{"cpu_request":"2","cpu_limit":"1"}}`, "null", []string{"native_config"}, "Request above limit"},
		{"invalid budgets", botTypeName, `{"name":"example","native_config":{"resource_budgets":{"mode":"off","conversation_memory_percent":30}}}`, "null", []string{"resources"}, "Not allowed while mode is off"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			typ := schemas.ResourceSchemas[tc.resource].ValueType()
			config := objectFromJSON(t, typ, tc.config)
			for _, name := range tc.unknown {
				path := tftypes.NewAttributePath()
				for _, part := range strings.Split(name, ".") {
					path = path.WithAttributeName(part)
				}
				updated, err := tftypes.Transform(config, func(p *tftypes.AttributePath, v tftypes.Value) (tftypes.Value, error) {
					if p.Equal(path) {
						return tftypes.NewValue(v.Type(), tftypes.UnknownValue), nil
					}
					return v, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				config = updated
			}
			cfg := dynamicValue(t, typ, config)
			v, err := srv.ValidateResourceConfig(ctx, &tfprotov6.ValidateResourceConfigRequest{TypeName: tc.resource, Config: cfg})
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantError != "" {
				if len(v.Diagnostics) != 1 || v.Diagnostics[0].Severity != tfprotov6.DiagnosticSeverityError || v.Diagnostics[0].Summary != tc.wantError {
					t.Fatalf("want only %q, got %+v", tc.wantError, v.Diagnostics)
				}
				return
			}
			requireNoErrorDiags(t, "validate", v.Diagnostics)
			p, err := srv.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{
				TypeName:         tc.resource,
				Config:           cfg,
				ProposedNewState: cfg,
				PriorState:       dynamicValue(t, typ, objectFromJSON(t, typ, tc.state)),
			})
			if err != nil {
				t.Fatal(err)
			}
			requireNoErrorDiags(t, "plan", p.Diagnostics)
			if len(p.Diagnostics) != 0 || len(p.RequiresReplace) != 0 {
				t.Fatalf("unexpected warnings or replacement: %v %v", p.Diagnostics, p.RequiresReplace)
			}
			planned, err := p.PlannedState.Unmarshal(typ)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range tc.unknown {
				if attrAt(t, planned, strings.Split(name, ".")...).IsKnown() {
					t.Errorf("%s did not stay unknown", name)
				}
			}
			if tc.resource == botTypeName && !attrAt(t, planned, "harness").Equal(tftypes.NewValue(tftypes.String, harnessNative)) {
				t.Error("lost native runtime default")
			}
		})
	}
}
