package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/policyview"
)

var emailAskType = types.ObjectType{AttrTypes: map[string]attr.Type{"kind": types.StringType, "address": types.StringType, "domain": types.StringType}}
var sudoAskType = types.ObjectType{AttrTypes: map[string]attr.Type{"program": types.StringType, "args": types.ObjectType{AttrTypes: sudoArgsAttrTypes()}}}

type sudoAskModel struct {
	Program types.String `tfsdk:"program"`
	Args    types.Object `tfsdk:"args"`
}
type emailAskModel struct {
	Kind    types.String `tfsdk:"kind"`
	Address types.String `tfsdk:"address"`
	Domain  types.String `tfsdk:"domain"`
}

// Optional+Computed lets refresh and import expose unmanaged rules. A plan may
// contain the prior state or an unknown for an omitted list. Only configuration
// tells us whether we own it: send nil (omit) vs a pointer to [] (clear).
func useConfiguredAskList(ctx context.Context, config tfsdk.Config, plan *BotToolPolicyResourceModel, diags *diag.Diagnostics) {
	var block *types.Object
	var name string
	tool := plan.Tool.ValueString()
	switch tool {
	case toolPolicySendEmail:
		block, name = &plan.SendEmail, "ask_rules"
	case toolPolicySudoExec:
		block, name = &plan.SudoExec, "ask_commands"
	case toolPolicyProcessStart:
		block, name = &plan.ProcessStart, "ask_programs"
	default:
		return
	}
	if block.IsNull() || block.IsUnknown() {
		return
	}
	var list types.List
	at := path.Root(tool).AtName(name)
	diags.Append(config.GetAttribute(ctx, at, &list)...)
	if diags.HasError() {
		return
	}
	if list.IsUnknown() {
		diags.AddAttributeError(at, "Value unknown at apply", "Resolve the ask rules before saving this policy.")
		return
	}
	attrs := block.Attributes()
	attrs[name] = list
	obj, d := types.ObjectValue(block.AttributeTypes(ctx), attrs)
	diags.Append(d...)
	*block = obj
}

func validateEmailAskRules(list types.List, unresolved func(path.Path, attr.Value) bool, diags *diag.Diagnostics) {
	root := path.Root(toolPolicySendEmail).AtName("ask_rules")
	if unresolved(root, list) || list.IsNull() {
		return
	}
	for i, v := range list.Elements() {
		at := root.AtListIndex(i)
		if unresolved(at, v) || v.IsNull() {
			continue
		}
		fields := v.(types.Object).Attributes()
		if unresolved(at.AtName("kind"), fields["kind"]) {
			continue
		}
		kind := fields["kind"].(types.String).ValueString()
		for name, needed := range map[string]bool{"address": kind == emailRuleAddress, "domain": kind == emailRuleDomain || kind == emailRuleDomainAndSubdomains} {
			p := at.AtName(name)
			if !unresolved(p, fields[name]) && fields[name].IsNull() == needed {
				diags.AddAttributeError(p, "Invalid ask rule field", fmt.Sprintf("Set address only for address rules and domain only for domain or domain_and_subdomains rules. Check %s for kind %q.", name, kind))
			}
		}
	}
}

func emailAskToAPI(ctx context.Context, list types.List, diags *diag.Diagnostics) *[]policyview.EmailRecipientPolicy_AskRules_Item {
	var rules []emailAskModel
	diags.Append(list.ElementsAs(ctx, &rules, false)...)
	items := make([]policyview.EmailRecipientPolicy_AskRules_Item, len(rules))
	for i, r := range rules {
		var err error
		switch r.Kind.ValueString() {
		case emailRuleOrgMembers:
			err = items[i].FromEmailOrgMembersRule(policyview.EmailOrgMembersRule{})
		case emailRuleAddress:
			err = items[i].FromEmailAddressRule(policyview.EmailAddressRule{Address: r.Address.ValueString()})
		case emailRuleDomain:
			err = items[i].FromEmailDomainRule(policyview.EmailDomainRule{Domain: r.Domain.ValueString()})
		case emailRuleDomainAndSubdomains:
			err = items[i].FromEmailDomainAndSubdomainsRule(policyview.EmailDomainAndSubdomainsRule{Domain: r.Domain.ValueString()})
		default:
			err = fmt.Errorf("unsupported ask rule kind %q", r.Kind.ValueString())
		}
		if err != nil {
			diags.AddError("Error encoding send_email ask rule", err.Error())
			return nil
		}
	}
	return &items
}

func emailAskFromAPI(items *[]policyview.EmailRecipientPolicy_AskRules_Item, diags *diag.Diagnostics) types.List {
	var values []attr.Value
	if items != nil {
		for _, it := range *items {
			kind, err := it.Discriminator()
			address, domain := types.StringNull(), types.StringNull()
			if err == nil {
				switch kind {
				case emailRuleOrgMembers:
				case emailRuleAddress:
					var r policyview.EmailAddressRule
					r, err = it.AsEmailAddressRule()
					address = types.StringValue(r.Address)
				case emailRuleDomain:
					var r policyview.EmailDomainRule
					r, err = it.AsEmailDomainRule()
					domain = types.StringValue(r.Domain)
				case emailRuleDomainAndSubdomains:
					var r policyview.EmailDomainAndSubdomainsRule
					r, err = it.AsEmailDomainAndSubdomainsRule()
					domain = types.StringValue(r.Domain)
				default:
					err = fmt.Errorf("unsupported ask rule kind %q; upgrade the provider", kind)
				}
			}
			if err != nil {
				diags.AddError("Error decoding send_email ask rule", err.Error())
				return types.ListNull(emailAskType)
			}
			obj, d := types.ObjectValue(emailAskType.AttrTypes, map[string]attr.Value{"kind": types.StringValue(kind), "address": address, "domain": domain})
			diags.Append(d...)
			values = append(values, obj)
		}
	}
	list, d := types.ListValue(emailAskType, values)
	diags.Append(d...)
	return list
}

var _ resource.ResourceWithModifyPlan = (*BotToolPolicyResource)(nil)

// Terraform can plan an omitted nested list of objects as unknown even when
// nothing changed. That also makes computed metadata unknown. Restore the
// refreshed state only for a proven no-op. On a real edit or replacement the
// revision and unmanaged rules must still come from the API.
func (r *BotToolPolicyResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	if planPolicyDocument(ctx, req, resp) {
		return
	}
	var tool string
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("tool"), &tool)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var name string
	switch tool {
	case toolPolicySendEmail:
		name = "ask_rules"
	case toolPolicySudoExec:
		name = "ask_commands"
	case toolPolicyProcessStart:
		name = "ask_programs"
	default:
		return
	}
	var planned types.Object
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root(tool), &planned)...)
	if resp.Diagnostics.HasError() || planned.IsUnknown() || planned.IsNull() {
		return
	}
	restoreUnmanagedAskPlan(ctx, req, resp, path.Root(tool).AtName(name), "status")
}

// Compare all other fields before restoring computed state. A real update
// still needs the server's new revision.
func restoreUnmanagedAskPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, askPath path.Path, status string) {
	var configured types.List
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, askPath, &configured)...)
	if resp.Diagnostics.HasError() || !configured.IsNull() {
		return
	}
	// Compare the entire proposed resource apart from the unmanaged list
	// and computed fields. Never mask a change to another input.
	candidate := req.Plan
	for _, at := range []path.Path{askPath, path.Root("revision"), path.Root(status), path.Root("id")} {
		var value attr.Value
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, at, &value)...)
		if resp.Diagnostics.HasError() {
			return
		}
		resp.Diagnostics.Append(candidate.SetAttribute(ctx, at, value)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}
	if candidate.Raw.Equal(req.State.Raw) {
		resp.Plan = candidate
	}
}
