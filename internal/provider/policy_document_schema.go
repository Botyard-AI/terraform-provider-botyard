package provider

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const policyDeprecation = "No longer returned by the typed policy API. This attribute is null after refresh. See the v2 upgrade guide: https://registry.terraform.io/providers/Botyard-AI/botyard/latest/docs/guides/upgrading-to-v2"

// Schema version zero has exactly the same attribute types minus document.
// RawState.Unmarshal handles missing pre-parity fields as typed nulls; in particular
// never turn an absent ask list into an explicit clear or round revisions.
func policyStateUpgraders() map[int64]resource.StateUpgrader {
	return map[int64]resource.StateUpgrader{0: {StateUpgrader: func(ctx context.Context, req resource.UpgradeStateRequest, resp *resource.UpgradeStateResponse) {
		old := resp.State.Schema.Type().TerraformType(ctx).(tftypes.Object)
		delete(old.AttributeTypes, "document")
		raw, err := req.RawState.Unmarshal(old)
		var attrs map[string]tftypes.Value
		if err != nil || raw.As(&attrs) != nil || attrs == nil {
			resp.Diagnostics.AddError("Cannot upgrade tool policy state", "Expected the original policy object. Restore the original state and check the upgrade guide.")
			return
		}
		next := resp.State.Schema.Type().TerraformType(ctx).(tftypes.Object)
		attrs["document"] = tftypes.NewValue(next.AttributeTypes["document"], nil)
		resp.State.Raw = tftypes.NewValue(next, attrs)
	}}}
}
func (*BotToolPolicyResource) UpgradeState(context.Context) map[int64]resource.StateUpgrader {
	return policyStateUpgraders()
}
func (*botMCPToolPolicyResource) UpgradeState(context.Context) map[int64]resource.StateUpgrader {
	return policyStateUpgraders()
}

func policyDocumentSchema(builtin bool) schema.SingleNestedAttribute {
	str := schema.StringAttribute{Optional: true}
	strings := schema.ListAttribute{Optional: true, ElementType: types.StringType}
	flag := schema.BoolAttribute{Optional: true}
	number := schema.NumberAttribute{Optional: true}
	kind := schema.StringAttribute{Required: true}
	test := schema.SingleNestedAttribute{
		Required:            true,
		MarkdownDescription: "Choose the fields for one test kind: `any`, `int`, `exact`, `enum`, `string_in`, `range`, `email`, `args`, `program`, `cli_flag` or `glob`.",
		Attributes: map[string]schema.Attribute{
			"kind":        kind,
			"value_json":  schema.StringAttribute{Optional: true, MarkdownDescription: "Exact non-null JSON leaf, including its type."},
			"values_json": schema.ListAttribute{Optional: true, ElementType: types.StringType, MarkdownDescription: "Enum scalar leaves as JSON strings."},
			"values":      strings, "ignore_case": flag,
			"minimum": number, "maximum": number, "integer_only": flag,
			"names": strings, "flags": strings, "pattern": str,
			"addresses": strings, "domains": strings, "domains_and_subdomains": strings, "org_members": flag,
			"args": schema.SingleNestedAttribute{
				Optional:            true,
				MarkdownDescription: "Argument matcher: `any`, `none`, `exact` with `args`, or `subcommand` with `subcommands` and optional `then_glob`.",
				Attributes:          map[string]schema.Attribute{"kind": kind, "args": strings, "subcommands": strings, "then_glob": str},
			},
		},
	}
	segments := schema.ListNestedAttribute{
		Required:            true,
		MarkdownDescription: "1–8 literal steps. Set exactly one of `key` or zero-based `index` per step.",
		NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
			"key": str, "index": schema.Int64Attribute{Optional: true},
		}},
	}
	condition := schema.ListNestedAttribute{
		Required:            true,
		MarkdownDescription: "Ordered AND conditions. Only MCP allow rules can have no conditions.",
		NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
			"path":     segments,
			"test":     test,
			"quant":    schema.StringAttribute{Optional: true, MarkdownDescription: "Omit for the whole value. `all` for allow, `some` for block/ask."},
			"presence": schema.StringAttribute{Optional: true, MarkdownDescription: "Allow: `required` or `optional`; block/ask: `absent_fails` or `absent_holds`."},
		}},
	}
	rules := schema.ListNestedAttribute{
		Required: true,
		NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
			"id":    schema.StringAttribute{Computed: true, MarkdownDescription: "Identity returned by the API. Can change after a write."},
			"label": str,
			"when":  condition,
		}},
	}
	fields := map[string]schema.Attribute{"block": rules, "ask": rules, "allow": rules}
	if builtin {
		fields["controls"] = schema.SingleNestedAttribute{
			Required:            true,
			MarkdownDescription: "Use only the controls for the selected tool: `checked_headers` and optional `max_recipients`, `forbidden_flags`, or `shells` and `env_names`.",
			Attributes: map[string]schema.Attribute{
				"checked_headers": strings,
				"max_recipients":  schema.Int64Attribute{Optional: true},
				"shells":          str, "env_names": strings,
				"forbidden_flags": schema.ListNestedAttribute{
					Optional: true,
					NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
						"program": schema.StringAttribute{Required: true},
						"flags":   schema.ListAttribute{Required: true, ElementType: types.StringType},
					}},
				},
			},
		}
	}
	return schema.SingleNestedAttribute{
		Optional:            true,
		MarkdownDescription: "Full version 2 policy instead of legacy inputs. Specify all three ordered rule lists, including empty ones. No inherited rules. Values are stored in state.",
		Attributes:          fields,
	}
}

// No dynamic Terraform types. Walk only the declared attribute types to keep
// explicit false/zero distinct from omission and numbers out of float64.
func policyConfigJSON(value attr.Value) (json.RawMessage, error) {
	if value.IsUnknown() || value.IsNull() {
		return nil, errInvalidDocument
	}
	switch v := value.(type) {
	case types.String:
		return policyToken(v.ValueString()), nil
	case types.Bool:
		return policyToken(v.ValueBool()), nil
	case types.Int64:
		return policyToken(v.ValueInt64()), nil
	case types.Number:
		return boundText(v)
	case types.List:
		values := make([]json.RawMessage, len(v.Elements()))
		for i, element := range v.Elements() {
			raw, err := policyConfigJSON(element)
			if err != nil {
				return nil, err
			}
			values[i] = raw
		}
		return policyToken(values), nil
	case types.Object:
		fields := policyFields{}
		for k, element := range v.Attributes() {
			if element.IsNull() || k == "id" && element.IsUnknown() {
				continue
			}
			raw, err := policyConfigJSON(element)
			if err != nil {
				return nil, err
			}
			fields[k] = raw
		}
		return policyToken(fields), nil
	default:
		return nil, errInvalidDocument
	}
}

func (c *policyCondition) fromConfig() error {
	for i, raw := range c.Path {
		var step policyFields
		if json.Unmarshal(raw, &step) != nil || len(step) != 1 {
			return errInvalidDocument
		}
		switch {
		case step["key"] != nil:
			c.Path[i] = step["key"]
		case step["index"] != nil:
			c.Path[i] = step["index"]
		default:
			return errInvalidDocument
		}
	}
	t := c.Test
	if t == nil {
		return errInvalidDocument
	}
	if v, ok := t["value_json"]; ok {
		if t.kind() != "exact" {
			return errInvalidDocument
		}
		t["value"] = json.RawMessage(policyString(v))
		delete(t, "value_json")
	}
	if v, ok := t["values_json"]; ok {
		if t.kind() != "enum" || t["values"] != nil {
			return errInvalidDocument
		}
		var values []string
		if json.Unmarshal(v, &values) != nil {
			return errInvalidDocument
		}
		tokens := make([]json.RawMessage, len(values))
		for i, s := range values {
			if checkMatchJSON(s, true) != "" {
				return errInvalidDocument
			}
			tokens[i] = json.RawMessage(s)
		}
		t["values"] = policyToken(tokens)
		delete(t, "values_json")
	} else if t.kind() == "enum" {
		return errInvalidDocument
	}
	return nil
}

// Unknown input can resolve later. Check known discriminators, paths and
// variant fields now; always recheck at apply before calling the API.
func validateConfiguredDocument(ctx context.Context, value types.Object, tool string, d *diag.Diagnostics) {
	raw, err := value.ToTerraformValue(ctx)
	if err != nil {
		d.AddError("Invalid policy document", errInvalidDocument.Error())
		return
	}
	if !raw.IsFullyKnown() {
		return
	}
	if _, err := configuredDocument(value, tool); err != nil {
		d.AddAttributeError(path.Root("document"), "Invalid policy document", err.Error())
	}
}

func configuredDocument(value types.Object, tool string) (policyDocument, error) {
	var doc policyDocument
	raw, err := policyConfigJSON(value)
	if err != nil {
		return doc, err
	}
	if json.Unmarshal(raw, &doc) != nil {
		return doc, errInvalidDocument
	}
	doc.Version = 2
	doc.Tool = tool
	for _, rules := range doc.groups() {
		for _, r := range rules {
			for i := range r.When {
				if err := r.When[i].fromConfig(); err != nil {
					return doc, err
				}
			}
		}
	}
	return doc, doc.validate(tool, false)
}

func (c *policyCondition) toConfig() error {
	for i, step := range c.Path {
		k := "index"
		if policyString(step) != "" {
			k = "key"
		}
		c.Path[i] = policyToken(policyFields{k: step})
	}
	t := c.Test
	switch t.kind() {
	case "exact":
		t["value_json"] = policyToken(string(t["value"]))
		delete(t, "value")
	case "enum":
		var values []json.RawMessage
		if json.Unmarshal(t["values"], &values) != nil {
			return errInvalidDocument
		}
		texts := make([]string, len(values))
		for i, v := range values {
			texts[i] = string(v)
		}
		t["values_json"] = policyToken(texts)
		delete(t, "values")
	}
	return nil
}

// Keep the operator's spelling of equivalent JSON leaves and omitted defaults,
// but always populate computed IDs from this read, even after a reorder.
func (doc policyDocument) object(ctx context.Context, prior types.Object) (types.Object, error) {
	var out types.Object
	var fields policyFields
	if previous, err := configuredDocument(prior, doc.Tool); err == nil && previous.equivalent(doc) {
		raw, err := policyConfigJSON(prior)
		if err != nil {
			return out, err
		}
		if json.Unmarshal(raw, &fields) != nil {
			return out, errInvalidDocument
		}
		for group, key := range []string{"block", "ask", "allow"} {
			var rows []policyFields
			if json.Unmarshal(fields[key], &rows) != nil {
				return out, errInvalidDocument
			}
			for i, row := range rows {
				row["id"] = policyToken(doc.groups()[group][i].ID)
			}
			fields[key] = policyToken(rows)
		}
	} else {
		var copyDoc policyDocument
		if json.Unmarshal(policyToken(doc), &copyDoc) != nil {
			return out, errInvalidDocument
		}
		for _, rules := range copyDoc.groups() {
			for _, r := range rules {
				for i := range r.When {
					if err := r.When[i].toConfig(); err != nil {
						return out, err
					}
				}
			}
		}
		if json.Unmarshal(policyToken(copyDoc), &fields) != nil {
			return out, errInvalidDocument
		}
		delete(fields, "tool")
		delete(fields, "v")
	}
	typ := policyDocumentSchema(doc.Tool != "").GetType()
	raw, err := (tfprotov6.RawState{JSON: policyToken(fields)}).Unmarshal(typ.TerraformType(ctx))
	if err != nil {
		return out, errInvalidDocument
	}
	v, err := typ.ValueFromTerraform(ctx, raw)
	if err != nil {
		return out, errInvalidDocument
	}
	out = v.(types.Object)
	check, err := configuredDocument(out, doc.Tool)
	if err != nil || !check.equivalent(doc) {
		return out, errors.New("cannot represent the stored document losslessly in this provider version")
	}
	return out, nil
}

// Terraform can copy a prior nested computed ID by index when editing a list.
// That is not an assertion of identity. Leave every ID unknown for writes;
// only restore computed state if comparing the whole intent proves a no-op.
func planPolicyDocument(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) bool {
	var plan, prior types.Object
	at := path.Root("document")
	d := &resp.Diagnostics
	d.Append(req.Plan.GetAttribute(ctx, at, &plan)...)
	d.Append(req.State.GetAttribute(ctx, at, &prior)...)
	if d.HasError() || plan.IsUnknown() {
		return true
	}
	if plan.IsNull() {
		return false
	}
	var tool string
	if _, ok := plan.Attributes()["controls"]; ok {
		var name types.String
		d.Append(req.Plan.GetAttribute(ctx, path.Root("tool"), &name)...)
		if name.IsUnknown() || d.HasError() {
			return true
		}
		tool = name.ValueString()
	}
	desired, err := configuredDocument(plan, tool)
	if err == nil && !prior.IsNull() {
		old, readErr := configuredDocument(prior, tool)
		if readErr == nil && desired.equivalent(old) {
			candidate := req.Plan
			d.Append(candidate.SetAttribute(ctx, at, prior)...)
			for _, name := range []string{"revision", "id"} {
				var value attr.Value
				d.Append(req.State.GetAttribute(ctx, path.Root(name), &value)...)
				d.Append(candidate.SetAttribute(ctx, path.Root(name), value)...)
			}
			for _, name := range []string{"status", "fit", "ask_rules"} {
				if _, ok := req.State.Schema.GetAttributes()[name]; ok {
					var value attr.Value
					d.Append(req.State.GetAttribute(ctx, path.Root(name), &value)...)
					d.Append(candidate.SetAttribute(ctx, path.Root(name), value)...)
				}
			}
			if !d.HasError() && candidate.Raw.Equal(req.State.Raw) && plan.Equal(prior) {
				resp.Plan = candidate
				return true
			}
		}
	}
	for _, list := range []string{"block", "ask", "allow"} {
		rules := plan.Attributes()[list].(types.List)
		for i, rule := range rules.Elements() {
			if !rule.IsNull() && !rule.IsUnknown() {
				d.Append(resp.Plan.SetAttribute(ctx, at.AtName(list).AtListIndex(i).AtName("id"), types.StringUnknown())...)
			}
		}
	}
	return true
}
