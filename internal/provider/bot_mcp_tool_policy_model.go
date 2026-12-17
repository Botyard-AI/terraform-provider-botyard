package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

type mcpSet struct {
	Parameters []mcpParameter `tfsdk:"parameters"`
}

type mcpParameter struct {
	Name     types.String   `tfsdk:"name"`
	Required types.Bool     `tfsdk:"required"`
	Match    mcpMatchFields `tfsdk:"match"`
}

type mcpAsk struct {
	When []mcpCondition `tfsdk:"when"`
}

type mcpCondition struct {
	Name       types.String   `tfsdk:"name"`
	WhenAbsent types.Bool     `tfsdk:"when_absent"`
	Match      mcpMatchFields `tfsdk:"match"`
}

func (m mcpToolPolicyModel) groups(ctx context.Context, d *diag.Diagnostics) ([]mcpSet, []mcpAsk) {
	var sets []mcpSet
	var asks []mcpAsk
	if !m.ParameterSets.IsNull() && !m.ParameterSets.IsUnknown() {
		d.Append(m.ParameterSets.ElementsAs(ctx, &sets, false)...)
	}
	if !m.AskRules.IsNull() && !m.AskRules.IsUnknown() {
		d.Append(m.AskRules.ElementsAs(ctx, &asks, false)...)
	}
	return sets, asks
}

func (m mcpToolPolicyModel) encode(ctx context.Context, d *diag.Diagnostics) client.McpToolParameterRulesInput {
	sets, asks := m.groups(ctx, d)
	rules := client.McpToolParameterRulesInput{ParameterSets: make([]client.McpParameterSetInput, len(sets))}
	if d.HasError() {
		return rules
	}
	for i, set := range sets {
		params := make([]client.McpParameterRuleInput, len(set.Parameters))
		for j, p := range set.Parameters {
			params[j] = client.McpParameterRuleInput{Name: p.Name.ValueString(), Required: p.Required.ValueBoolPointer()}
			if err := encodeMatcher(ctx, p.Match, &params[j].Match, d); err != nil {
				d.AddError("Invalid MCP parameter matcher", err.Error())
				return rules
			}
		}
		rules.ParameterSets[i].Parameters = params
	}
	if !m.AskRules.IsNull() {
		entries := make([]client.McpAskRuleInput, len(asks))
		for i, ask := range asks {
			when := make([]client.McpAskConditionInput, len(ask.When))
			for j, c := range ask.When {
				when[j] = client.McpAskConditionInput{Name: c.Name.ValueString(), WhenAbsent: c.WhenAbsent.ValueBoolPointer()}
				if err := encodeMatcher(ctx, c.Match, &when[j].Match, d); err != nil {
					d.AddError("Invalid MCP ask matcher", err.Error())
					return rules
				}
			}
			entries[i].When = when
		}
		rules.AskRules = &entries
	}
	return rules
}

func (m *mcpToolPolicyModel) store(ctx context.Context, p *client.McpToolPolicyResponse, state *tfsdk.State, d *diag.Diagnostics) {
	fit, err := p.Fit.Discriminator()
	if err != nil || !oneOfStr(fit, "fits", "schema_mismatch", "not_listed", "tool_missing") {
		d.AddError("Unknown MCP policy fit", "Check the API response or upgrade the provider.")
		return
	}
	oldSets, oldAsks := m.groups(ctx, d)
	if d.HasError() {
		return
	}
	sets := make([]mcpSet, len(p.Rules.ParameterSets))
	for i, set := range p.Rules.ParameterSets {
		if set.Parameters == nil {
			d.AddError("Invalid MCP parameter set", "Botyard did not return parameters.")
			return
		}
		params := make([]mcpParameter, len(set.Parameters))
		for j, item := range set.Parameters {
			var prior mcpMatchFields
			if i < len(oldSets) && j < len(oldSets[i].Parameters) {
				prior = oldSets[i].Parameters[j].Match
			}
			match, err := matchFromAPI(ctx, item.Match, prior, d)
			if err != nil {
				d.AddError("Cannot decode MCP parameter matcher", err.Error())
				return
			}
			params[j] = mcpParameter{Name: types.StringValue(item.Name), Required: types.BoolValue(item.Required == nil || *item.Required), Match: match}
		}
		sets[i].Parameters = params
	}
	asks := []mcpAsk{}
	if p.Rules.AskRules != nil {
		for i, ask := range *p.Rules.AskRules {
			if len(ask.When) == 0 {
				d.AddError("Invalid MCP ask rule", "Botyard returned no conditions.")
				return
			}
			when := make([]mcpCondition, len(ask.When))
			for j, item := range ask.When {
				var prior mcpMatchFields
				if i < len(oldAsks) && j < len(oldAsks[i].When) {
					prior = oldAsks[i].When[j].Match
				}
				match, err := matchFromAPI(ctx, item.Match, prior, d)
				if err != nil {
					d.AddError("Cannot decode MCP ask matcher", err.Error())
					return
				}
				when[j] = mcpCondition{Name: types.StringValue(item.Name), WhenAbsent: types.BoolValue(item.WhenAbsent != nil && *item.WhenAbsent), Match: match}
			}
			asks = append(asks, mcpAsk{When: when})
		}
	}
	setList, ds := types.ListValueFrom(ctx, mcpGroups(false).NestedObject.Type(), sets)
	d.Append(ds...)
	askList, ds := types.ListValueFrom(ctx, mcpGroups(true).NestedObject.Type(), asks)
	d.Append(ds...)
	if d.HasError() {
		return
	}
	m.ParameterSets = setList
	m.AskRules = askList
	m.ID = types.StringValue(m.id())
	m.Enabled = types.BoolValue(p.Enabled)
	m.Fallback = types.StringValue(string(p.Fallback))
	m.Revision = types.Int64Value(p.Revision)
	m.Fit = types.StringValue(fit)
	d.Append(state.Set(ctx, m)...)
}
