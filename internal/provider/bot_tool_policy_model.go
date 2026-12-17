package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

// The tools a bot tool policy can limit (botyard_core.tool_policies.PolicedTool).
const (
	toolPolicySendEmail    = "send_email"
	toolPolicySudoExec     = "sudo_exec"
	toolPolicyProcessStart = "process_start"
)

var policedTools = []string{toolPolicySendEmail, toolPolicySudoExec, toolPolicyProcessStart}

// Email recipient rule kinds and sudo argument-matcher kinds.
const (
	emailRuleAddress              = "address"
	emailRuleDomain               = "domain"
	emailRuleDomainAndSubdomains  = "domain_and_subdomains"
	emailRuleOrgMembers           = "org_members"
	sudoArgsAny                   = "any"
	sudoArgsSubcommand            = "subcommand"
	sudoArgsExact                 = "exact"
	sudoArgsNone                  = "none"
	toolPolicyErrorCodeStale      = "tool_policy_stale"
	toolPolicyErrorCodeUpgrade    = "upgrade_required"
	toolPolicyErrorCodeNotAllowed = "forbidden"
)

var sudoArgsKinds = []string{sudoArgsAny, sudoArgsSubcommand, sudoArgsExact, sudoArgsNone}

// ---------------------------------------------------------------------------
// Terraform model
// ---------------------------------------------------------------------------

// BotToolPolicyResourceModel maps the botyard_bot_tool_policy schema. The
// three rule blocks are objects so that ValidateConfig can read them while
// parts are still unknown.
type BotToolPolicyResourceModel struct {
	ID           types.String `tfsdk:"id"`
	BotSlug      types.String `tfsdk:"bot_slug"`
	Tool         types.String `tfsdk:"tool"`
	Enabled      types.Bool   `tfsdk:"enabled"`
	Fallback     types.String `tfsdk:"fallback"`
	SendEmail    types.Object `tfsdk:"send_email"`
	SudoExec     types.Object `tfsdk:"sudo_exec"`
	ProcessStart types.Object `tfsdk:"process_start"`
	Revision     types.Int64  `tfsdk:"revision"`
	Status       types.String `tfsdk:"status"`
}

type sendEmailPolicyModel struct {
	AskRules                    types.List  `tfsdk:"ask_rules"`
	CheckedHeaders              types.Set   `tfsdk:"checked_headers"`
	MaxRecipients               types.Int64 `tfsdk:"max_recipients"`
	AllowOrgMembers             types.Bool  `tfsdk:"allow_org_members"`
	AllowedAddresses            types.Set   `tfsdk:"allowed_addresses"`
	AllowedDomains              types.Set   `tfsdk:"allowed_domains"`
	AllowedDomainsAndSubdomains types.Set   `tfsdk:"allowed_domains_and_subdomains"`
}

type sudoExecPolicyModel struct {
	AskCommands types.List `tfsdk:"ask_commands"`
	Commands    types.List `tfsdk:"commands"`
}

type sudoCommandModel struct {
	Program        types.String `tfsdk:"program"`
	Args           types.Object `tfsdk:"args"`
	ForbiddenFlags types.Set    `tfsdk:"forbidden_flags"`
	MaxArgs        types.Int64  `tfsdk:"max_args"`
}

type sudoArgsModel struct {
	Kind        types.String `tfsdk:"kind"`
	Subcommands types.Set    `tfsdk:"subcommands"`
	ThenGlob    types.String `tfsdk:"then_glob"`
	Values      types.List   `tfsdk:"values"`
}

type processStartPolicyModel struct {
	AskPrograms     types.List `tfsdk:"ask_programs"`
	Programs        types.Set  `tfsdk:"programs"`
	AllowShells     types.Bool `tfsdk:"allow_shells"`
	AllowedEnvNames types.Set  `tfsdk:"allowed_env_names"`
}

var stringSetType = types.SetType{ElemType: types.StringType}

func sendEmailAttrTypes() map[string]attr.Type {
	return map[string]attr.Type{
		"ask_rules":                      types.ListType{ElemType: emailAskType},
		"checked_headers":                stringSetType,
		"max_recipients":                 types.Int64Type,
		"allow_org_members":              types.BoolType,
		"allowed_addresses":              stringSetType,
		"allowed_domains":                stringSetType,
		"allowed_domains_and_subdomains": stringSetType,
	}
}

func sudoArgsAttrTypes() map[string]attr.Type {
	return map[string]attr.Type{
		"kind":        types.StringType,
		"subcommands": stringSetType,
		"then_glob":   types.StringType,
		"values":      types.ListType{ElemType: types.StringType},
	}
}

func sudoCommandAttrTypes() map[string]attr.Type {
	return map[string]attr.Type{
		"program":         types.StringType,
		"args":            types.ObjectType{AttrTypes: sudoArgsAttrTypes()},
		"forbidden_flags": stringSetType,
		"max_args":        types.Int64Type,
	}
}

func sudoExecAttrTypes() map[string]attr.Type {
	return map[string]attr.Type{
		"ask_commands": types.ListType{ElemType: sudoAskType},
		"commands":     types.ListType{ElemType: types.ObjectType{AttrTypes: sudoCommandAttrTypes()}},
	}
}

func processStartAttrTypes() map[string]attr.Type {
	return map[string]attr.Type{
		"ask_programs":      types.ListType{ElemType: types.StringType},
		"programs":          stringSetType,
		"allow_shells":      types.BoolType,
		"allowed_env_names": stringSetType,
	}
}

// ---------------------------------------------------------------------------
// API shapes
//
// Requests and responses use the generated client types: the policy list, the
// upsert and delete requests, and the tagged unions for the rules, with their
// typed From…/As… accessors. The provider keeps a flat representation only at
// the Terraform schema boundary, and inspects raw rule JSON for one thing:
// reporting fields this version does not model.
// ---------------------------------------------------------------------------

// findToolPolicy returns the policy for tool from a tool policy list, or nil
// when the bot has none.
func findToolPolicy(list *client.ToolPolicyListResponse, tool string) *client.ToolPolicyResponse {
	if list == nil {
		return nil
	}
	for i := range list.Policies {
		if string(list.Policies[i].Tool) == tool {
			return &list.Policies[i]
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Terraform -> API
// ---------------------------------------------------------------------------

// rulesFromModel builds the rules union for the model's tool. The model comes
// from a plan that validateToolPolicyShape accepted, so every value is known.
func rulesFromModel(ctx context.Context, m *BotToolPolicyResourceModel, diags *diag.Diagnostics) client.ToolPolicyUpsert_Rules {
	var rules client.ToolPolicyUpsert_Rules
	var err error
	switch tool := m.Tool.ValueString(); tool {
	case toolPolicySendEmail:
		var se sendEmailPolicyModel
		diags.Append(m.SendEmail.As(ctx, &se, basetypes.ObjectAsOptions{})...)
		if diags.HasError() {
			return rules
		}
		p := sendEmailToAPI(ctx, se, diags)
		if diags.HasError() {
			return rules
		}
		err = rules.FromEmailRecipientPolicy(p)
	case toolPolicySudoExec:
		var sx sudoExecPolicyModel
		diags.Append(m.SudoExec.As(ctx, &sx, basetypes.ObjectAsOptions{})...)
		if diags.HasError() {
			return rules
		}
		p := sudoExecToAPI(ctx, sx, diags)
		if diags.HasError() {
			return rules
		}
		err = rules.FromSudoCommandPolicy(p)
	case toolPolicyProcessStart:
		var ps processStartPolicyModel
		diags.Append(m.ProcessStart.As(ctx, &ps, basetypes.ObjectAsOptions{})...)
		if diags.HasError() {
			return rules
		}
		allowShells := ps.AllowShells.ValueBool()
		envNames := sortedStrings(ctx, ps.AllowedEnvNames, diags)
		p := client.ProcessStartPolicy{
			Programs:        sortedStrings(ctx, ps.Programs, diags),
			AllowShells:     &allowShells,
			AllowedEnvNames: &envNames,
		}
		if diags.HasError() {
			return rules
		}
		if !ps.AskPrograms.IsNull() {
			programs := []string{}
			diags.Append(ps.AskPrograms.ElementsAs(ctx, &programs, false)...)
			p.AskPrograms = &programs
		}
		err = rules.FromProcessStartPolicy(p)
	default:
		diags.AddError("Unsupported tool", fmt.Sprintf("Tool %q has no policy. This is a bug in the provider.", tool))
		return rules
	}
	if err != nil {
		diags.AddError("Error encoding tool policy rules", err.Error())
	}
	return rules
}

// sendEmailToAPI flattens the typed allow-lists into the API's rule list:
// org members first, then addresses, domains and domains-with-subdomains, each
// sorted. Order carries no meaning (a recipient is allowed when any rule
// matches), so a fixed order keeps request bodies deterministic.
func sendEmailToAPI(ctx context.Context, se sendEmailPolicyModel, diags *diag.Diagnostics) client.EmailRecipientPolicy {
	items := []client.EmailRecipientPolicy_Rules_Item{}
	add := func(set func(*client.EmailRecipientPolicy_Rules_Item) error) {
		var it client.EmailRecipientPolicy_Rules_Item
		if err := set(&it); err != nil {
			diags.AddError("Error encoding send_email rule", err.Error())
			return
		}
		items = append(items, it)
	}
	if se.AllowOrgMembers.ValueBool() {
		add(func(it *client.EmailRecipientPolicy_Rules_Item) error {
			return it.FromEmailOrgMembersRule(client.EmailOrgMembersRule{})
		})
	}
	for _, a := range sortedStrings(ctx, se.AllowedAddresses, diags) {
		add(func(it *client.EmailRecipientPolicy_Rules_Item) error {
			return it.FromEmailAddressRule(client.EmailAddressRule{Address: a})
		})
	}
	for _, d := range sortedStrings(ctx, se.AllowedDomains, diags) {
		add(func(it *client.EmailRecipientPolicy_Rules_Item) error {
			return it.FromEmailDomainRule(client.EmailDomainRule{Domain: d})
		})
	}
	for _, d := range sortedStrings(ctx, se.AllowedDomainsAndSubdomains, diags) {
		add(func(it *client.EmailRecipientPolicy_Rules_Item) error {
			return it.FromEmailDomainAndSubdomainsRule(client.EmailDomainAndSubdomainsRule{Domain: d})
		})
	}
	headers := []client.EmailHeader{}
	for _, h := range sortedHeaders(sortedStrings(ctx, se.CheckedHeaders, diags)) {
		headers = append(headers, client.EmailHeader(h))
	}
	out := client.EmailRecipientPolicy{CheckedHeaders: headers, Rules: items}
	if !se.AskRules.IsNull() {
		out.AskRules = emailAskToAPI(ctx, se.AskRules, diags)
	}
	if !se.MaxRecipients.IsNull() {
		v := int(se.MaxRecipients.ValueInt64())
		out.MaxRecipients = &v
	}
	return out
}

func sudoExecToAPI(ctx context.Context, sx sudoExecPolicyModel, diags *diag.Diagnostics) client.SudoCommandPolicy {
	var cmds []sudoCommandModel
	diags.Append(sx.Commands.ElementsAs(ctx, &cmds, false)...)
	out := client.SudoCommandPolicy{Commands: []client.SudoCommandRule{}}
	for _, c := range cmds {
		var args client.SudoCommandRule_Args
		sudoArgsToAPI(ctx, c.Args, &args, diags)
		flags := sortedStrings(ctx, c.ForbiddenFlags, diags)
		rule := client.SudoCommandRule{Program: c.Program.ValueString(), Args: args, ForbiddenFlags: &flags}
		if !c.MaxArgs.IsNull() {
			v := int(c.MaxArgs.ValueInt64())
			rule.MaxArgs = &v
		}
		out.Commands = append(out.Commands, rule)
	}
	if !sx.AskCommands.IsNull() {
		var ask []sudoAskModel
		diags.Append(sx.AskCommands.ElementsAs(ctx, &ask, false)...)
		rules := make([]client.SudoAskRule, 0, len(ask))
		for _, c := range ask {
			var args client.SudoAskRule_Args
			sudoArgsToAPI(ctx, c.Args, &args, diags)
			rules = append(rules, client.SudoAskRule{Program: c.Program.ValueString(), Args: args})
		}
		out.AskCommands = &rules
	}
	return out
}

// Share matcher logic, not the representation of the two generated unions.
// Each rule uses its own generated codec in both directions.
type sudoArgsEncoder interface {
	FromAnyArgs(client.AnyArgs) error
	FromNoArgs(client.NoArgs) error
	FromSubcommandArgs(client.SubcommandArgs) error
	FromExactArgs(client.ExactArgs) error
}

type sudoArgsDecoder interface {
	Discriminator() (string, error)
	AsSubcommandArgs() (client.SubcommandArgs, error)
	AsExactArgs() (client.ExactArgs, error)
}

func sudoArgsToAPI(ctx context.Context, obj types.Object, args sudoArgsEncoder, diags *diag.Diagnostics) {
	var a sudoArgsModel
	diags.Append(obj.As(ctx, &a, basetypes.ObjectAsOptions{})...)
	if diags.HasError() {
		return
	}
	var err error
	switch kind := a.Kind.ValueString(); kind {
	case sudoArgsAny:
		err = args.FromAnyArgs(client.AnyArgs{})
	case sudoArgsNone:
		err = args.FromNoArgs(client.NoArgs{})
	case sudoArgsSubcommand:
		sa := client.SubcommandArgs{Subcommands: sortedStrings(ctx, a.Subcommands, diags)}
		if !a.ThenGlob.IsNull() {
			g := a.ThenGlob.ValueString()
			sa.ThenGlob = &g
		}
		err = args.FromSubcommandArgs(sa)
	case sudoArgsExact:
		values := []string{}
		diags.Append(a.Values.ElementsAs(ctx, &values, false)...)
		err = args.FromExactArgs(client.ExactArgs{Args: values})
	default:
		diags.AddError("Unsupported sudo_exec argument matcher",
			fmt.Sprintf("Argument matcher kind %q has no API form. This is a bug in the provider.", kind))
		return
	}
	if err != nil {
		diags.AddError("Error encoding sudo_exec argument matcher", err.Error())
	}
}

// sortedStrings reads a known string set, sorted. A null set is empty.
func sortedStrings(ctx context.Context, s types.Set, diags *diag.Diagnostics) []string {
	out := []string{}
	if s.IsNull() || s.IsUnknown() {
		return out
	}
	diags.Append(s.ElementsAs(ctx, &out, false)...)
	sort.Strings(out)
	return out
}

// sortedHeaders orders recipient headers as an email does: to, cc, bcc.
func sortedHeaders(h []string) []string {
	rank := map[string]int{"to": 0, "cc": 1, "bcc": 2}
	sort.SliceStable(h, func(i, j int) bool { return rank[h[i]] < rank[h[j]] })
	return h
}

// ---------------------------------------------------------------------------
// API -> Terraform
// ---------------------------------------------------------------------------

// applyPolicyToModel writes a stored policy into the model: the rule block for
// the policy's tool, null for the other two. It returns the names of rule
// fields Botyard sent that this provider does not model; the caller warns
// about them, because the next apply replaces the whole policy without them.
//
// A tool, rule kind or argument matcher this version does not know is an
// error, never an empty value: managing such a policy would drop its rules.
func applyPolicyToModel(ctx context.Context, p *client.ToolPolicyResponse, m *BotToolPolicyResourceModel, diags *diag.Diagnostics) []string {
	tool := string(p.Tool)
	m.Tool = types.StringValue(tool)
	m.ID = types.StringValue(m.BotSlug.ValueString() + "/" + tool)
	m.Enabled = types.BoolValue(p.Enabled)
	m.Fallback = types.StringValue(string(p.Fallback))
	m.Revision = types.Int64Value(p.Revision)
	m.Status = types.StringValue(string(p.Status))
	m.SendEmail = types.ObjectNull(sendEmailAttrTypes())
	m.SudoExec = types.ObjectNull(sudoExecAttrTypes())
	m.ProcessStart = types.ObjectNull(processStartAttrTypes())

	if !oneOfStr(tool, policedTools...) {
		diags.AddError("Unsupported tool policy",
			fmt.Sprintf("Botyard returned a policy for tool %q, which this provider version cannot manage. "+
				"Upgrade the provider.", tool))
		return nil
	}
	raw, err := p.Rules.MarshalJSON()
	if err != nil {
		diags.AddError("Error decoding tool policy rules", err.Error())
		return nil
	}
	if disc, err := p.Rules.Discriminator(); err != nil || disc != tool {
		diags.AddError("Error decoding tool policy rules",
			fmt.Sprintf("Botyard returned a %s policy whose rules are for tool %q (%v).", tool, disc, err))
		return nil
	}

	switch tool {
	case toolPolicySendEmail:
		rules, err := p.Rules.AsEmailRecipientPolicy()
		if err != nil {
			diags.AddError("Error decoding send_email rules", err.Error())
			return nil
		}
		unknown := unmodeledKeys(raw, "", "tool", "ask_rules", "rules", "checked_headers", "max_recipients")
		m.SendEmail = sendEmailFromAPI(raw, rules, &unknown, diags)
		return unknown
	case toolPolicySudoExec:
		rules, err := p.Rules.AsSudoCommandPolicy()
		if err != nil {
			diags.AddError("Error decoding sudo_exec rules", err.Error())
			return nil
		}
		unknown := unmodeledKeys(raw, "", "tool", "ask_commands", "commands")
		m.SudoExec = sudoExecFromAPI(ctx, raw, rules, &unknown, diags)
		return unknown
	case toolPolicyProcessStart:
		rules, err := p.Rules.AsProcessStartPolicy()
		if err != nil {
			diags.AddError("Error decoding process_start rules", err.Error())
			return nil
		}
		unknown := unmodeledKeys(raw, "", "tool", "ask_programs", "programs", "allow_shells", "allowed_env_names")
		allowShells := rules.AllowShells != nil && *rules.AllowShells
		var envNames []string
		if rules.AllowedEnvNames != nil {
			envNames = *rules.AllowedEnvNames
		}
		var programs []string
		if rules.AskPrograms != nil {
			programs = *rules.AskPrograms
		}
		askPrograms, d := types.ListValueFrom(ctx, types.StringType, nonNil(programs))
		diags.Append(d...)
		obj, d := types.ObjectValue(processStartAttrTypes(), map[string]attr.Value{
			"programs":          stringSet(rules.Programs, diags),
			"ask_programs":      askPrograms,
			"allow_shells":      types.BoolValue(allowShells),
			"allowed_env_names": stringSet(envNames, diags),
		})
		diags.Append(d...)
		m.ProcessStart = obj
		return unknown
	default:
		// Unreachable while the oneOfStr guard above lists exactly the tools
		// handled here; kept loud so adding a tool without a read path fails
		// instead of being stored as process_start.
		diags.AddError("Unsupported tool policy", fmt.Sprintf(
			"Botyard returned a policy for tool %q, which this provider version cannot manage. Upgrade the provider.", tool))
		return nil
	}
}

func sendEmailFromAPI(raw []byte, p client.EmailRecipientPolicy, unknown *[]string, diags *diag.Diagnostics) types.Object {
	var probe struct {
		Rules    []json.RawMessage `json:"rules"`
		AskRules []json.RawMessage `json:"ask_rules"`
	}
	if json.Unmarshal(raw, &probe) == nil {
		for i, r := range probe.AskRules {
			*unknown = append(*unknown, unmodeledKeys(r, fmt.Sprintf("ask_rules[%d].", i), "kind", "address", "domain")...)
		}
		for i, r := range probe.Rules {
			*unknown = append(*unknown, unmodeledKeys(r, fmt.Sprintf("rules[%d].", i), "kind", "address", "domain")...)
		}
	}
	orgMembers := false
	var addresses, domains, dands []string
	for _, it := range p.Rules {
		kind, err := it.Discriminator()
		if err != nil {
			diags.AddError("Error decoding send_email rule", err.Error())
			return types.ObjectNull(sendEmailAttrTypes())
		}
		switch kind {
		case emailRuleOrgMembers:
			orgMembers = true
		case emailRuleAddress:
			r, err := it.AsEmailAddressRule()
			if err != nil {
				diags.AddError("Error decoding send_email rule", err.Error())
				return types.ObjectNull(sendEmailAttrTypes())
			}
			addresses = append(addresses, r.Address)
		case emailRuleDomain:
			r, err := it.AsEmailDomainRule()
			if err != nil {
				diags.AddError("Error decoding send_email rule", err.Error())
				return types.ObjectNull(sendEmailAttrTypes())
			}
			domains = append(domains, r.Domain)
		case emailRuleDomainAndSubdomains:
			r, err := it.AsEmailDomainAndSubdomainsRule()
			if err != nil {
				diags.AddError("Error decoding send_email rule", err.Error())
				return types.ObjectNull(sendEmailAttrTypes())
			}
			dands = append(dands, r.Domain)
		default:
			diags.AddError("Unsupported send_email rule",
				fmt.Sprintf("Botyard returned a send_email rule of kind %q, which this provider version cannot "+
					"manage. Upgrade the provider, or remove the rule in the Botyard app.", kind))
			return types.ObjectNull(sendEmailAttrTypes())
		}
	}
	headers := make([]string, 0, len(p.CheckedHeaders))
	for _, h := range p.CheckedHeaders {
		headers = append(headers, string(h))
	}
	maxRecipients := types.Int64Null()
	if p.MaxRecipients != nil {
		maxRecipients = types.Int64Value(int64(*p.MaxRecipients))
	}
	obj, d := types.ObjectValue(sendEmailAttrTypes(), map[string]attr.Value{
		"checked_headers":                stringSet(headers, diags),
		"ask_rules":                      emailAskFromAPI(p.AskRules, diags),
		"max_recipients":                 maxRecipients,
		"allow_org_members":              types.BoolValue(orgMembers),
		"allowed_addresses":              stringSet(addresses, diags),
		"allowed_domains":                stringSet(domains, diags),
		"allowed_domains_and_subdomains": stringSet(dands, diags),
	})
	diags.Append(d...)
	return obj
}

func sudoExecFromAPI(ctx context.Context, raw []byte, p client.SudoCommandPolicy, unknown *[]string, diags *diag.Diagnostics) types.Object {
	// Look one level down for unmodeled fields on each command and its args.
	var probe struct {
		Commands    []map[string]json.RawMessage `json:"commands"`
		AskCommands []map[string]json.RawMessage `json:"ask_commands"`
	}
	if json.Unmarshal(raw, &probe) == nil {
		for i, c := range probe.AskCommands {
			for k := range c {
				if !oneOfStr(k, "program", "args") {
					*unknown = append(*unknown, fmt.Sprintf("ask_commands[%d].%s", i, k))
				}
			}
			*unknown = append(*unknown, unmodeledKeys(c["args"], fmt.Sprintf("ask_commands[%d].args.", i), "kind", "subcommands", "then_glob", "args")...)
		}
		for i, c := range probe.Commands {
			for k := range c {
				if !oneOfStr(k, "program", "args", "forbidden_flags", "max_args") {
					*unknown = append(*unknown, fmt.Sprintf("commands[%d].%s", i, k))
				}
			}
			*unknown = append(*unknown,
				unmodeledKeys(c["args"], fmt.Sprintf("commands[%d].args.", i), "kind", "subcommands", "then_glob", "args")...)
		}
	}
	cmdType := types.ObjectType{AttrTypes: sudoCommandAttrTypes()}
	cmds := make([]attr.Value, 0, len(p.Commands))
	for _, c := range p.Commands {
		args := sudoArgsFromAPI(ctx, c.Program, c.Args, diags)
		var flags []string
		if c.ForbiddenFlags != nil {
			flags = *c.ForbiddenFlags
		}
		maxArgs := types.Int64Null()
		if c.MaxArgs != nil {
			maxArgs = types.Int64Value(int64(*c.MaxArgs))
		}
		cmd, d := types.ObjectValue(sudoCommandAttrTypes(), map[string]attr.Value{
			"program":         types.StringValue(c.Program),
			"args":            args,
			"forbidden_flags": stringSet(flags, diags),
			"max_args":        maxArgs,
		})
		diags.Append(d...)
		cmds = append(cmds, cmd)
	}
	list, d := types.ListValue(cmdType, cmds)
	diags.Append(d...)
	var asks []attr.Value
	if p.AskCommands != nil {
		for _, c := range *p.AskCommands {
			args := sudoArgsFromAPI(ctx, c.Program, c.Args, diags)
			cmd, d := types.ObjectValue(sudoAskType.AttrTypes, map[string]attr.Value{"program": types.StringValue(c.Program), "args": args})
			diags.Append(d...)
			asks = append(asks, cmd)
		}
	}
	askList, d := types.ListValue(sudoAskType, asks)
	diags.Append(d...)
	obj, d := types.ObjectValue(sudoExecAttrTypes(), map[string]attr.Value{"commands": list, "ask_commands": askList})
	diags.Append(d...)
	return obj
}

func sudoArgsFromAPI(ctx context.Context, program string, matcher sudoArgsDecoder, diags *diag.Diagnostics) types.Object {
	failed := func(summary string, err error) types.Object {
		diags.AddError(summary, err.Error())
		return types.ObjectNull(sudoArgsAttrTypes())
	}
	kind, err := matcher.Discriminator()
	if err != nil {
		return failed("Error decoding sudo_exec argument matcher", err)
	}
	subcommands := types.SetNull(types.StringType)
	thenGlob := types.StringNull()
	values := types.ListNull(types.StringType)
	switch kind {
	case sudoArgsAny, sudoArgsNone:
	case sudoArgsSubcommand:
		sa, err := matcher.AsSubcommandArgs()
		if err != nil {
			return failed("Error decoding sudo_exec argument matcher", err)
		}
		subcommands = stringSet(sa.Subcommands, diags)
		if sa.ThenGlob != nil {
			thenGlob = types.StringValue(*sa.ThenGlob)
		}
	case sudoArgsExact:
		ea, err := matcher.AsExactArgs()
		if err != nil {
			return failed("Error decoding sudo_exec argument matcher", err)
		}
		l, d := types.ListValueFrom(ctx, types.StringType, nonNil(ea.Args))
		diags.Append(d...)
		values = l
	default:
		diags.AddError("Unsupported sudo_exec argument matcher",
			fmt.Sprintf("Botyard returned a sudo_exec rule for %q whose args kind is %q, which this provider "+
				"version cannot manage. Upgrade the provider, or change the rule in the Botyard app.",
				program, kind))
		return types.ObjectNull(sudoArgsAttrTypes())
	}
	args, d := types.ObjectValue(sudoArgsAttrTypes(), map[string]attr.Value{
		"kind":        types.StringValue(kind),
		"subcommands": subcommands,
		"then_glob":   thenGlob,
		"values":      values,
	})
	diags.Append(d...)
	return args
}

// unmodeledKeys returns the keys of a JSON object that are not in known, each
// prefixed. Unknown keys are tolerated, not refused: the API adds fields with
// defaults, and refusing them would break every refresh until a provider
// upgrade. Anything that is not an object yields none.
func unmodeledKeys(raw []byte, prefix string, known ...string) []string {
	var top map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &top) != nil {
		return nil
	}
	var unknown []string
	for k := range top {
		if !oneOfStr(k, known...) {
			unknown = append(unknown, prefix+k)
		}
	}
	sort.Strings(unknown)
	return unknown
}

func stringSet(values []string, diags *diag.Diagnostics) types.Set {
	elems := make([]attr.Value, 0, len(values))
	for _, v := range values {
		elems = append(elems, types.StringValue(v))
	}
	s, d := types.SetValue(types.StringType, elems)
	diags.Append(d...)
	return s
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func oneOfStr(v string, options ...string) bool {
	for _, o := range options {
		if v == o {
			return true
		}
	}
	return false
}
