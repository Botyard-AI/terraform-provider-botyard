package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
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
	CheckedHeaders              types.Set   `tfsdk:"checked_headers"`
	MaxRecipients               types.Int64 `tfsdk:"max_recipients"`
	AllowOrgMembers             types.Bool  `tfsdk:"allow_org_members"`
	AllowedAddresses            types.Set   `tfsdk:"allowed_addresses"`
	AllowedDomains              types.Set   `tfsdk:"allowed_domains"`
	AllowedDomainsAndSubdomains types.Set   `tfsdk:"allowed_domains_and_subdomains"`
}

type sudoExecPolicyModel struct {
	Commands types.List `tfsdk:"commands"`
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
	Programs        types.Set  `tfsdk:"programs"`
	AllowShells     types.Bool `tfsdk:"allow_shells"`
	AllowedEnvNames types.Set  `tfsdk:"allowed_env_names"`
}

var stringSetType = types.SetType{ElemType: types.StringType}

func sendEmailAttrTypes() map[string]attr.Type {
	return map[string]attr.Type{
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
		"commands": types.ListType{ElemType: types.ObjectType{AttrTypes: sudoCommandAttrTypes()}},
	}
}

func processStartAttrTypes() map[string]attr.Type {
	return map[string]attr.Type{
		"programs":          stringSetType,
		"allow_shells":      types.BoolType,
		"allowed_env_names": stringSetType,
	}
}

// ---------------------------------------------------------------------------
// Wire shapes
//
// The provider owns these instead of using the generated union wrappers: the
// rules are a discriminated union whose members the provider has to tell
// apart anyway, and decoding them here makes an unknown kind an explicit
// error rather than a silently empty value.
// ---------------------------------------------------------------------------

type wireEmailRule struct {
	Kind    string `json:"kind"`
	Address string `json:"address,omitempty"`
	Domain  string `json:"domain,omitempty"`
}

type wireSendEmailRules struct {
	Tool           string          `json:"tool"`
	Rules          []wireEmailRule `json:"rules"`
	CheckedHeaders []string        `json:"checked_headers"`
	MaxRecipients  *int64          `json:"max_recipients"`
}

type wireSudoArgs struct {
	Kind        string   `json:"kind"`
	Subcommands []string `json:"subcommands,omitempty"`
	ThenGlob    *string  `json:"then_glob,omitempty"`
	Args        []string `json:"args,omitempty"`
}

type wireSudoCommand struct {
	Program        string       `json:"program"`
	Args           wireSudoArgs `json:"args"`
	ForbiddenFlags []string     `json:"forbidden_flags"`
	MaxArgs        *int64       `json:"max_args"`
}

type wireSudoExecRules struct {
	Tool     string            `json:"tool"`
	Commands []wireSudoCommand `json:"commands"`
}

type wireProcessStartRules struct {
	Tool            string   `json:"tool"`
	Programs        []string `json:"programs"`
	AllowShells     bool     `json:"allow_shells"`
	AllowedEnvNames []string `json:"allowed_env_names"`
}

// wireToolPolicyUpsert is one entry of PUT /tool-policies. ExpectedRevision
// has no omitempty: null is meaningful ("I expect no policy yet").
type wireToolPolicyUpsert struct {
	Enabled          bool            `json:"enabled"`
	Fallback         string          `json:"fallback"`
	Rules            json.RawMessage `json:"rules"`
	ExpectedRevision *int64          `json:"expected_revision"`
}

type wireToolPolicyUpsertRequest struct {
	Policies []wireToolPolicyUpsert `json:"policies"`
}

type wireToolPolicyDeleteRequest struct {
	Tools []string `json:"tools"`
}

type wireToolPolicy struct {
	Tool     string          `json:"tool"`
	Status   string          `json:"status"`
	Enabled  bool            `json:"enabled"`
	Fallback string          `json:"fallback"`
	Rules    json.RawMessage `json:"rules"`
	Revision int64           `json:"revision"`
}

type wireToolPolicyList struct {
	Policies []wireToolPolicy `json:"policies"`
}

// findToolPolicy decodes a ToolPolicyListResponse body and returns the policy
// for tool, or nil when the bot has none.
func findToolPolicy(body []byte, tool string) (*wireToolPolicy, error) {
	var list wireToolPolicyList
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("decoding tool policy list: %w", err)
	}
	for i := range list.Policies {
		if list.Policies[i].Tool == tool {
			return &list.Policies[i], nil
		}
	}
	return nil, nil
}

// ---------------------------------------------------------------------------
// Terraform -> wire
// ---------------------------------------------------------------------------

// rulesFromModel builds the rules JSON for the model's tool. The model comes
// from a plan, so every value is known.
func rulesFromModel(ctx context.Context, m *BotToolPolicyResourceModel, diags *diag.Diagnostics) json.RawMessage {
	var payload any
	switch tool := m.Tool.ValueString(); tool {
	case toolPolicySendEmail:
		var se sendEmailPolicyModel
		diags.Append(m.SendEmail.As(ctx, &se, basetypes.ObjectAsOptions{})...)
		if diags.HasError() {
			return nil
		}
		payload = sendEmailToWire(ctx, se, diags)
	case toolPolicySudoExec:
		var sx sudoExecPolicyModel
		diags.Append(m.SudoExec.As(ctx, &sx, basetypes.ObjectAsOptions{})...)
		if diags.HasError() {
			return nil
		}
		payload = sudoExecToWire(ctx, sx, diags)
	case toolPolicyProcessStart:
		var ps processStartPolicyModel
		diags.Append(m.ProcessStart.As(ctx, &ps, basetypes.ObjectAsOptions{})...)
		if diags.HasError() {
			return nil
		}
		payload = wireProcessStartRules{
			Tool:            toolPolicyProcessStart,
			Programs:        sortedStrings(ctx, ps.Programs, diags),
			AllowShells:     ps.AllowShells.ValueBool(),
			AllowedEnvNames: sortedStrings(ctx, ps.AllowedEnvNames, diags),
		}
	default:
		diags.AddError("Unsupported tool", fmt.Sprintf("Tool %q has no policy. This is a bug in the provider.", tool))
		return nil
	}
	if diags.HasError() {
		return nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		diags.AddError("Error encoding tool policy rules", err.Error())
		return nil
	}
	return raw
}

// sendEmailToWire flattens the typed allow-lists into the API's rule list:
// org members first, then addresses, domains and domains-with-subdomains, each
// sorted. Order carries no meaning (a recipient is allowed when any rule
// matches), so a fixed order keeps request bodies deterministic.
func sendEmailToWire(ctx context.Context, se sendEmailPolicyModel, diags *diag.Diagnostics) wireSendEmailRules {
	rules := []wireEmailRule{}
	if se.AllowOrgMembers.ValueBool() {
		rules = append(rules, wireEmailRule{Kind: emailRuleOrgMembers})
	}
	for _, a := range sortedStrings(ctx, se.AllowedAddresses, diags) {
		rules = append(rules, wireEmailRule{Kind: emailRuleAddress, Address: a})
	}
	for _, d := range sortedStrings(ctx, se.AllowedDomains, diags) {
		rules = append(rules, wireEmailRule{Kind: emailRuleDomain, Domain: d})
	}
	for _, d := range sortedStrings(ctx, se.AllowedDomainsAndSubdomains, diags) {
		rules = append(rules, wireEmailRule{Kind: emailRuleDomainAndSubdomains, Domain: d})
	}
	out := wireSendEmailRules{
		Tool:           toolPolicySendEmail,
		Rules:          rules,
		CheckedHeaders: sortedHeaders(sortedStrings(ctx, se.CheckedHeaders, diags)),
	}
	if !se.MaxRecipients.IsNull() {
		v := se.MaxRecipients.ValueInt64()
		out.MaxRecipients = &v
	}
	return out
}

func sudoExecToWire(ctx context.Context, sx sudoExecPolicyModel, diags *diag.Diagnostics) wireSudoExecRules {
	var cmds []sudoCommandModel
	diags.Append(sx.Commands.ElementsAs(ctx, &cmds, false)...)
	out := wireSudoExecRules{Tool: toolPolicySudoExec, Commands: []wireSudoCommand{}}
	for _, c := range cmds {
		var a sudoArgsModel
		diags.Append(c.Args.As(ctx, &a, basetypes.ObjectAsOptions{})...)
		if diags.HasError() {
			return out
		}
		args := wireSudoArgs{Kind: a.Kind.ValueString()}
		switch args.Kind {
		case sudoArgsSubcommand:
			args.Subcommands = sortedStrings(ctx, a.Subcommands, diags)
			if !a.ThenGlob.IsNull() {
				g := a.ThenGlob.ValueString()
				args.ThenGlob = &g
			}
		case sudoArgsExact:
			diags.Append(a.Values.ElementsAs(ctx, &args.Args, false)...)
		}
		wc := wireSudoCommand{
			Program:        c.Program.ValueString(),
			Args:           args,
			ForbiddenFlags: sortedStrings(ctx, c.ForbiddenFlags, diags),
		}
		if !c.MaxArgs.IsNull() {
			v := c.MaxArgs.ValueInt64()
			wc.MaxArgs = &v
		}
		out.Commands = append(out.Commands, wc)
	}
	return out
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
// wire -> Terraform
// ---------------------------------------------------------------------------

// applyPolicyToModel writes a stored policy into the model: the rule block for
// the policy's tool, null for the other two. It returns the names of rule
// fields Botyard sent that this provider does not model; the caller warns
// about them, because the next apply replaces the whole policy without them.
func applyPolicyToModel(ctx context.Context, p *wireToolPolicy, m *BotToolPolicyResourceModel, diags *diag.Diagnostics) []string {
	m.Tool = types.StringValue(p.Tool)
	m.ID = types.StringValue(m.BotSlug.ValueString() + "/" + p.Tool)
	m.Enabled = types.BoolValue(p.Enabled)
	m.Fallback = types.StringValue(p.Fallback)
	m.Revision = types.Int64Value(p.Revision)
	m.Status = types.StringValue(p.Status)
	m.SendEmail = types.ObjectNull(sendEmailAttrTypes())
	m.SudoExec = types.ObjectNull(sudoExecAttrTypes())
	m.ProcessStart = types.ObjectNull(processStartAttrTypes())

	switch p.Tool {
	case toolPolicySendEmail:
		var w wireSendEmailRules
		unknown := decodeRules(p.Rules, &w, diags, "tool", "rules", "checked_headers", "max_recipients")
		if diags.HasError() {
			return nil
		}
		m.SendEmail = sendEmailFromWire(p.Rules, w, &unknown, diags)
		return unknown
	case toolPolicySudoExec:
		var w wireSudoExecRules
		unknown := decodeRules(p.Rules, &w, diags, "tool", "commands")
		if diags.HasError() {
			return nil
		}
		m.SudoExec = sudoExecFromWire(ctx, p.Rules, w, &unknown, diags)
		return unknown
	case toolPolicyProcessStart:
		var w wireProcessStartRules
		unknown := decodeRules(p.Rules, &w, diags, "tool", "programs", "allow_shells", "allowed_env_names")
		if diags.HasError() {
			return nil
		}
		obj, d := types.ObjectValue(processStartAttrTypes(), map[string]attr.Value{
			"programs":          stringSet(w.Programs, diags),
			"allow_shells":      types.BoolValue(w.AllowShells),
			"allowed_env_names": stringSet(w.AllowedEnvNames, diags),
		})
		diags.Append(d...)
		m.ProcessStart = obj
		return unknown
	default:
		diags.AddError("Unsupported tool policy",
			fmt.Sprintf("Botyard returned a policy for tool %q, which this provider version cannot manage. "+
				"Upgrade the provider.", p.Tool))
		return nil
	}
}

func sendEmailFromWire(raw json.RawMessage, w wireSendEmailRules, unknown *[]string, diags *diag.Diagnostics) types.Object {
	var probe struct {
		Rules []map[string]json.RawMessage `json:"rules"`
	}
	if err := json.Unmarshal(raw, &probe); err == nil {
		for i, r := range probe.Rules {
			for k := range r {
				if !oneOfStr(k, "kind", "address", "domain") {
					*unknown = append(*unknown, fmt.Sprintf("rules[%d].%s", i, k))
				}
			}
		}
	}
	orgMembers := false
	var addresses, domains, dands []string
	for _, r := range w.Rules {
		switch r.Kind {
		case emailRuleOrgMembers:
			orgMembers = true
		case emailRuleAddress:
			addresses = append(addresses, r.Address)
		case emailRuleDomain:
			domains = append(domains, r.Domain)
		case emailRuleDomainAndSubdomains:
			dands = append(dands, r.Domain)
		default:
			diags.AddError("Unsupported send_email rule",
				fmt.Sprintf("Botyard returned a send_email rule of kind %q, which this provider version cannot "+
					"manage. Upgrade the provider, or remove the rule in the Botyard app.", r.Kind))
			return types.ObjectNull(sendEmailAttrTypes())
		}
	}
	maxRecipients := types.Int64Null()
	if w.MaxRecipients != nil {
		maxRecipients = types.Int64Value(*w.MaxRecipients)
	}
	obj, d := types.ObjectValue(sendEmailAttrTypes(), map[string]attr.Value{
		"checked_headers":                stringSet(w.CheckedHeaders, diags),
		"max_recipients":                 maxRecipients,
		"allow_org_members":              types.BoolValue(orgMembers),
		"allowed_addresses":              stringSet(addresses, diags),
		"allowed_domains":                stringSet(domains, diags),
		"allowed_domains_and_subdomains": stringSet(dands, diags),
	})
	diags.Append(d...)
	return obj
}

func sudoExecFromWire(ctx context.Context, raw json.RawMessage, w wireSudoExecRules, unknown *[]string, diags *diag.Diagnostics) types.Object {
	// Look one level down for unmodeled fields on each command and its args.
	var probe struct {
		Commands []map[string]json.RawMessage `json:"commands"`
	}
	if err := json.Unmarshal(raw, &probe); err == nil {
		for i, c := range probe.Commands {
			for k := range c {
				if !oneOfStr(k, "program", "args", "forbidden_flags", "max_args") {
					*unknown = append(*unknown, fmt.Sprintf("commands[%d].%s", i, k))
				}
			}
			var args map[string]json.RawMessage
			if json.Unmarshal(c["args"], &args) == nil {
				for k := range args {
					if !oneOfStr(k, "kind", "subcommands", "then_glob", "args") {
						*unknown = append(*unknown, fmt.Sprintf("commands[%d].args.%s", i, k))
					}
				}
			}
		}
	}
	cmdType := types.ObjectType{AttrTypes: sudoCommandAttrTypes()}
	cmds := make([]attr.Value, 0, len(w.Commands))
	for _, c := range w.Commands {
		subcommands := types.SetNull(types.StringType)
		thenGlob := types.StringNull()
		values := types.ListNull(types.StringType)
		switch c.Args.Kind {
		case sudoArgsAny, sudoArgsNone:
		case sudoArgsSubcommand:
			subcommands = stringSet(c.Args.Subcommands, diags)
			if c.Args.ThenGlob != nil {
				thenGlob = types.StringValue(*c.Args.ThenGlob)
			}
		case sudoArgsExact:
			l, d := types.ListValueFrom(ctx, types.StringType, nonNil(c.Args.Args))
			diags.Append(d...)
			values = l
		default:
			diags.AddError("Unsupported sudo_exec argument matcher",
				fmt.Sprintf("Botyard returned a sudo_exec rule for %q whose args kind is %q, which this provider "+
					"version cannot manage. Upgrade the provider, or change the rule in the Botyard app.",
					c.Program, c.Args.Kind))
			return types.ObjectNull(sudoExecAttrTypes())
		}
		args, d := types.ObjectValue(sudoArgsAttrTypes(), map[string]attr.Value{
			"kind":        types.StringValue(c.Args.Kind),
			"subcommands": subcommands,
			"then_glob":   thenGlob,
			"values":      values,
		})
		diags.Append(d...)
		maxArgs := types.Int64Null()
		if c.MaxArgs != nil {
			maxArgs = types.Int64Value(*c.MaxArgs)
		}
		cmd, d := types.ObjectValue(sudoCommandAttrTypes(), map[string]attr.Value{
			"program":         types.StringValue(c.Program),
			"args":            args,
			"forbidden_flags": stringSet(c.ForbiddenFlags, diags),
			"max_args":        maxArgs,
		})
		diags.Append(d...)
		cmds = append(cmds, cmd)
	}
	list, d := types.ListValue(cmdType, cmds)
	diags.Append(d...)
	obj, d := types.ObjectValue(sudoExecAttrTypes(), map[string]attr.Value{"commands": list})
	diags.Append(d...)
	return obj
}

// decodeRules decodes rules into dst and returns the top-level keys it does
// not know. Unknown keys are tolerated, not refused: the API adds fields with
// defaults, and refusing them would break every refresh until a provider
// upgrade.
func decodeRules(raw json.RawMessage, dst any, diags *diag.Diagnostics, known ...string) []string {
	if err := json.Unmarshal(raw, dst); err != nil {
		diags.AddError("Error decoding tool policy rules", err.Error())
		return nil
	}
	var top map[string]json.RawMessage
	if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&top); err != nil {
		return nil
	}
	var unknown []string
	for k := range top {
		if !oneOfStr(k, known...) {
			unknown = append(unknown, k)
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
