package provider

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
)

func checkServerID(s string) string {
	id, err := parseUUID(s)
	if err != nil || id.String() != s {
		return "must be a canonical lower-case MCP server UUID"
	}
	return ""
}

func checkMCPToolName(s string) string {
	if s == "" || utf8.RuneCountInString(s) > 255 || strings.ContainsRune(s, 0) {
		return "must be 1 to 255 characters without NUL"
	}
	return ""
}

func policyBool(def bool, description string) schema.BoolAttribute {
	return schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(def), MarkdownDescription: description}
}

func (r *botMCPToolPolicyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{Version: 1, MarkdownDescription: "Manages one MCP server tool policy for one bot (Enterprise). A policy limits existing access; it " +
		"does not grant the tool. A stale enabled policy blocks calls. Block rules take precedence, followed by ask rules, " +
		"allowed parameter sets, then the fallback decides. An allow fallback lets unmatched calls " +
		"through.\n\nWrites replace the parameter sets. Include any additions approved outside Terraform to " +
		"keep them. A revision conflict requires refreshing and reviewing the plan. Destroy and identity " +
		"replacement check the planned revision and remove the entire policy including unmanaged asks. Use `document` instead of `parameter_sets` and `ask_rules` for the full policy.\n\nBotyard checks the tool listing and parameter compatibility when saving. Do " +
		"not put credentials in matchers: policy values are stored in Terraform state.", Attributes: map[string]schema.Attribute{
		"id":             schema.StringAttribute{Computed: true, MarkdownDescription: "`<bot_slug>/<mcp_server_id>/<tool_name>`."},
		"bot_slug":       policyBotSlug(),
		"mcp_server_id":  policyIdentity("The server instance UUID. Changing it replaces the policy.", policyValueCheck{"a server UUID", checkServerID}),
		"tool_name":      policyIdentity("Tool name as listed by the server, without a bot-facing prefix. Changing it replaces the policy.", policyValueCheck{"a tool name", checkMCPToolName}),
		"enabled":        policyBool(true, "Whether the policy applies. Defaults to true; false pauses it."),
		"fallback":       schema.StringAttribute{Optional: true, Computed: true, Default: stringdefault.StaticString("block"), Validators: []validator.String{stringvalidator.OneOf("allow", "ask", "block")}, MarkdownDescription: "For unmatched calls: `block` (default), `ask` or `allow`."},
		"document":       policyDocumentSchema(false),
		"revision":       schema.Int64Attribute{Computed: true, MarkdownDescription: "Last stored revision, checked on update and delete."},
		"fit":            schema.StringAttribute{Computed: true, DeprecationMessage: policyDeprecation, MarkdownDescription: policyDeprecation},
		"parameter_sets": mcpGroups(false),
		"ask_rules":      mcpGroups(true),
	}}
}

func mcpGroups(ask bool) schema.ListNestedAttribute {
	inner, flag := "parameters", "required"
	desc := "Allowed call shapes (up to 50). A call must match one whole set, with no extra arguments. Use `[]` for no allow rules."
	innerDesc := "Up to 50 distinct parameters. An empty set matches a call with no arguments."
	flagDesc := "Defaults to true. If false, omission and null also match."
	minCount := 0
	if ask {
		inner, flag = "when", "when_absent"
		minCount = 1
		desc = "Ask for approval if any rule matches (up to 50). Omit to read without managing; `[]` clears."
		innerDesc = "All conditions must hold. Use 1 to 50 distinct parameter names."
		flagDesc = "Also match an absent or null value. Defaults to false."
	}
	return schema.ListNestedAttribute{Optional: true, Computed: ask, MarkdownDescription: desc,
		Validators: []validator.List{listvalidator.SizeAtMost(50), listvalidator.NoNullValues()},
		NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
			inner: schema.ListNestedAttribute{Required: true, MarkdownDescription: innerDesc,
				Validators: []validator.List{listvalidator.SizeBetween(minCount, 50), listvalidator.NoNullValues()},
				NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
					"name":  schema.StringAttribute{Required: true, MarkdownDescription: "Parameter name in the tool's input schema.", Validators: []validator.String{stringvalidator.LengthBetween(1, 128), policyValueCheck{"no NUL", noPolicyNUL}}},
					flag:    policyBool(!ask, flagDesc),
					"match": mcpMatchSchema(),
				}}},
		}}}
}

func noPolicyNUL(s string) string {
	if strings.ContainsRune(s, 0) {
		return "must not contain NUL"
	}
	return ""
}

// Do not echo matcher JSON in configuration diagnostics.
type matchJSONValidator struct{ scalar bool }

func (v matchJSONValidator) Description(_ context.Context) string {
	if v.scalar {
		return "a JSON scalar"
	}
	return "a non-null JSON value"
}
func (v matchJSONValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}
func (v matchJSONValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if msg := checkMatchJSON(req.ConfigValue.ValueString(), v.scalar); msg != "" {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid tool policy value", "The matcher value "+msg+".")
	}
}

func mcpMatchSchema() schema.SingleNestedAttribute {
	values := func(desc string, checks ...validator.String) schema.ListAttribute {
		return schema.ListAttribute{Optional: true, ElementType: types.StringType, MarkdownDescription: desc, Validators: []validator.List{listvalidator.SizeBetween(1, 200), listvalidator.NoNullValues(), listvalidator.UniqueValues(), listvalidator.ValueStringsAre(checks...)}}
	}
	return schema.SingleNestedAttribute{Required: true, MarkdownDescription: "Choose only fields for this kind, even for false flags. Decimal values must round-trip without precision loss through the API. Use JSON strings where types matter: `1`, `1.0`, `true` and `\"1\"` differ.", Attributes: map[string]schema.Attribute{
		"kind": schema.StringAttribute{Required: true, MarkdownDescription: "`any`, `int`, `exact`, `enum`, `string_allow_list` or `number_range`.", Validators: []validator.String{stringvalidator.OneOf("any", "int", "exact", "enum", "string_allow_list", "number_range")}},
		"value_json": schema.StringAttribute{Optional: true, MarkdownDescription: "For `exact`: one JSON value other than null (up to 4096 canonical JSON characters). Imports use " +
			"compact JSON with sorted object keys. Use `jsonencode` for objects; use a literal JSON string to " +
			"preserve a decimal like `1.0`.", Validators: []validator.String{matchJSONValidator{}}},
		"values_json":  values("For `enum`: 1 to 200 distinct JSON scalars, each encoded as JSON text.", matchJSONValidator{scalar: true}),
		"values":       values("For `string_allow_list`: 1 to 200 distinct strings.", stringvalidator.LengthAtMost(1024), policyValueCheck{"no NUL", noPolicyNUL}),
		"ignore_case":  policyBool(false, "For `string_allow_list`, ignore case and surrounding whitespace. Defaults to false."),
		"minimum":      schema.NumberAttribute{Optional: true, MarkdownDescription: "Inclusive lower bound for `number_range`. Set at least one bound."},
		"maximum":      schema.NumberAttribute{Optional: true, MarkdownDescription: "Inclusive upper bound for `number_range`. Set at least one bound."},
		"integer_only": policyBool(false, "For `number_range`, match only integers. Defaults to false."),
	}}
}

// Check the resolved plan again before a write; unknown configuration values
// can otherwise introduce conflicting fields or duplicate parameter names.
func (r *botMCPToolPolicyResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m mcpToolPolicyModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if !resp.Diagnostics.HasError() {
		validateMCPGroups(ctx, m, &resp.Diagnostics)
	}
}

func validateMCPGroups(ctx context.Context, m mcpToolPolicyModel, d *diag.Diagnostics) {
	if m.Document.IsUnknown() {
		return
	}
	if !m.Document.IsNull() {
		validateConfiguredDocument(ctx, m.Document, "", d)
		if !m.ParameterSets.IsNull() || !m.AskRules.IsNull() {
			d.AddError("Conflicting MCP policy views", "Do not combine document with parameter_sets or ask_rules.")
		}
		return
	}
	if m.ParameterSets.IsNull() {
		d.AddError("Missing MCP policy view", "Set document or parameter_sets.")
		return
	}
	for _, g := range []struct {
		key, inner string
		list       types.List
	}{{"parameter_sets", "parameters", m.ParameterSets}, {"ask_rules", "when", m.AskRules}} {
		for i, v := range g.list.Elements() {
			if v.IsUnknown() || v.IsNull() {
				continue
			}
			items := v.(types.Object).Attributes()[g.inner].(types.List)
			seen := make(map[string]bool)
			for j, it := range items.Elements() {
				if it.IsNull() || it.IsUnknown() {
					continue
				}
				at := path.Root(g.key).AtListIndex(i).AtName(g.inner).AtListIndex(j)
				attrs := it.(types.Object).Attributes()
				name := attrs["name"].(types.String)
				if !name.IsUnknown() && !name.IsNull() {
					if seen[name.ValueString()] {
						d.AddAttributeError(at.AtName("name"), "Duplicate parameter name", "Each group may name a parameter only once.")
					}
					seen[name.ValueString()] = true
				}
				obj := attrs["match"].(types.Object)
				if obj.IsNull() || obj.IsUnknown() {
					continue
				}
				var match mcpMatchFields
				d.Append(obj.As(ctx, &match, basetypes.ObjectAsOptions{})...)
				seenValues := make(map[string]bool)
				for idx, item := range match.ValuesJSON.Elements() {
					if item.IsUnknown() || item.IsNull() {
						continue
					}
					key, err := policyJSONKey(item.(types.String).ValueString())
					if err != nil {
						continue
					}
					if seenValues[key] {
						d.AddAttributeError(at.AtName("match").AtName("values_json").AtListIndex(idx), "Duplicate enum value", "Values of the same JSON type must be distinct.")
					}
					seenValues[key] = true
				}
				if err := match.validateShape(true); err != nil {
					d.AddAttributeError(at.AtName("match"), "Invalid parameter matcher", err.Error())
				}
			}
		}
	}
}

// Enforce foreign flag presence on raw configuration; framework defaults
// populate both booleans in a resolved plan, even when the user omitted them.
func (m mcpMatchFields) validateShape(config bool) error {
	if m.Kind.IsUnknown() || m.Kind.IsNull() {
		return nil
	}
	kind := m.Kind.ValueString()
	for _, f := range []struct {
		name, kind    string
		null, unknown bool
	}{
		{"value_json", "exact", m.ValueJSON.IsNull(), m.ValueJSON.IsUnknown()},
		{"values_json", "enum", m.ValuesJSON.IsNull(), m.ValuesJSON.IsUnknown()},
		{"values", "string_allow_list", m.Values.IsNull(), m.Values.IsUnknown()},
	} {
		if !f.unknown && f.null == (kind == f.kind) {
			return fmt.Errorf("%s is required for %s and must be omitted otherwise", f.name, f.kind)
		}
	}
	if kind != "string_allow_list" && !m.IgnoreCase.IsUnknown() && (m.IgnoreCase.ValueBool() || config && !m.IgnoreCase.IsNull()) {
		return fmt.Errorf("ignore_case applies only to string_allow_list")
	}
	if kind != "number_range" {
		if !m.IntegerOnly.IsUnknown() && (m.IntegerOnly.ValueBool() || config && !m.IntegerOnly.IsNull()) {
			return fmt.Errorf("integer_only applies only to number_range")
		}
		if (!m.Minimum.IsNull() && !m.Minimum.IsUnknown()) || (!m.Maximum.IsNull() && !m.Maximum.IsUnknown()) {
			return fmt.Errorf("bounds apply only to number_range")
		}
	} else if config && !m.Minimum.IsUnknown() && !m.Maximum.IsUnknown() {
		_, err := rangeVariant(m.Minimum, m.Maximum, m.IntegerOnly.ValueBool())
		return err
	}
	return nil
}
