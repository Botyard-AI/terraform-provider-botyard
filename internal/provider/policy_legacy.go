package provider

import (
	"encoding/json"
	"errors"
	"slices"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

var errFullPolicy = errors.New("the stored policy cannot be represented by the legacy attributes without losing data; adopt its full document in place and plan again, do not destroy it")

// policyFields holds JSON whose layout is this provider's own: the 1.x rule
// view and the flat test object in Terraform configuration. API documents
// always use the generated types.
type policyFields map[string]json.RawMessage

func (f policyFields) kind() string { return policyString(f["kind"]) }

// The conversion mirrors engine/legacy.py. The view never crosses the HTTP
// boundary. Only accept the inverse when converting it back reproduces every
// condition, control, label, order and kind (apart from server IDs/defaults).
func fromPolicyView(raw json.RawMessage) (policyDocument, error) {
	var view policyFields
	if json.Unmarshal(raw, &view) != nil {
		return policyDocument{}, errInvalidDocument
	}
	doc := policyDocument{Tool: policyString(view["tool"]), Block: []client.RuleInput{}, Ask: []client.RuleInput{}, Allow: []client.RuleInput{}}
	allowKey, askKey := "parameter_sets", "ask_rules"
	var controls json.RawMessage
	switch doc.Tool {
	case toolPolicySendEmail:
		allowKey = "rules"
		fields := policyFields{"checked_headers": view["checked_headers"]}
		if view["max_recipients"] != nil {
			fields["max_recipients"] = view["max_recipients"]
		}
		controls = policyToken(fields)
	case toolPolicySudoExec:
		allowKey, askKey = "commands", "ask_commands"
		var commands []struct {
			Program string   `json:"program"`
			Flags   []string `json:"forbidden_flags"`
		}
		if json.Unmarshal(view[allowKey], &commands) != nil {
			return doc, errInvalidDocument
		}
		// The engine keeps one list of forbidden flags per program.
		merged := client.SudoExecControls{ForbiddenFlags: []client.ForbiddenFlags{}}
		for _, c := range commands {
			for _, flag := range c.Flags {
				i := slices.IndexFunc(merged.ForbiddenFlags, func(f client.ForbiddenFlags) bool { return f.Program == c.Program })
				if i < 0 {
					i = len(merged.ForbiddenFlags)
					merged.ForbiddenFlags = append(merged.ForbiddenFlags, client.ForbiddenFlags{Program: c.Program})
				}
				if !slices.Contains(merged.ForbiddenFlags[i].Flags, flag) {
					merged.ForbiddenFlags[i].Flags = append(merged.ForbiddenFlags[i].Flags, flag)
				}
			}
		}
		controls = policyToken(merged)
	case toolPolicyProcessStart:
		allowKey, askKey = "programs", "ask_programs"
		shells := client.ShellsControlBlock
		if string(view["allow_shells"]) == "true" {
			shells = client.ShellsControlAllow
		}
		controls = policyToken(policyFields{"shells": policyToken(shells), "env_names": view["allowed_env_names"]})
	}
	if err := doc.setControls(controls); err != nil {
		return doc, err
	}
	for _, g := range []struct {
		key   string
		rules *[]client.RuleInput
		ask   bool
	}{{allowKey, &doc.Allow, false}, {askKey, &doc.Ask, true}} {
		if g.ask && view[g.key] == nil {
			continue
		}
		var items []json.RawMessage
		if json.Unmarshal(view[g.key], &items) != nil || items == nil {
			return doc, errInvalidDocument
		}
		for _, item := range items {
			when, err := legacyConditions(doc.Tool, item, g.ask)
			if err != nil {
				return doc, err
			}
			*g.rules = append(*g.rules, client.RuleInput{When: when})
		}
	}
	return doc, doc.validate(false)
}

// legacyCondition tests one top-level argument. emit is a generated From
// method, which also sets the discriminator.
func legacyCondition[T any](name string, emit func(*client.ConditionInput_Test, T) error, test T) (client.ConditionInput, error) {
	c := client.ConditionInput{Path: make([]client.ConditionInput_Path_Item, 1)}
	return c, errors.Join(c.Path[0].FromConditionInputPath0(name), emit(&c.Test, test))
}
func legacyConditions(tool string, item json.RawMessage, ask bool) ([]client.ConditionInput, error) {
	fromProgram := (*client.ConditionInput_Test).FromProgramTest
	if tool == toolPolicyProcessStart {
		c, err := legacyCondition("program", fromProgram, client.ProgramTest{Names: []string{policyString(item)}})
		if ask {
			c.Presence = new(client.PresenceAbsentHolds)
		}
		return []client.ConditionInput{c}, err
	}
	var f policyFields
	if json.Unmarshal(item, &f) != nil {
		return nil, errInvalidDocument
	}
	switch tool {
	case toolPolicySendEmail:
		var test client.EmailTest
		switch f.kind() {
		case "org_members":
			test.OrgMembers = new(true)
		case "address":
			test.Addresses = &[]string{policyString(f["address"])}
		case "domain":
			test.Domains = &[]string{policyString(f["domain"])}
		case "domain_and_subdomains":
			test.DomainsAndSubdomains = &[]string{policyString(f["domain"])}
		default:
			return nil, errInvalidDocument
		}
		c, err := legacyCondition("address", (*client.ConditionInput_Test).FromEmailTest, test)
		return []client.ConditionInput{c}, err
	case toolPolicySudoExec:
		var args client.ArgsTest
		if len(f["args"]) == 0 || args.Args.UnmarshalJSON(f["args"]) != nil {
			return nil, errInvalidDocument
		}
		program, programErr := legacyCondition("program", fromProgram, client.ProgramTest{Names: []string{policyString(f["program"])}})
		matcher, argsErr := legacyCondition("args", (*client.ConditionInput_Test).FromArgsTest, args)
		when := []client.ConditionInput{program, matcher}
		if err := errors.Join(programErr, argsErr); err != nil {
			return nil, err
		}
		if len(f["max_args"]) > 0 && string(f["max_args"]) != "null" {
			limit := client.RangeTest{Maximum: &client.RangeTest_Maximum{}}
			if limit.Maximum.UnmarshalJSON(f["max_args"]) != nil {
				return nil, errInvalidDocument
			}
			count, err := legacyCondition("arg_count", (*client.ConditionInput_Test).FromRangeTest, limit)
			if err != nil {
				return nil, err
			}
			when = append(when, count)
		}
		return when, nil
	case "":
		key := "parameters"
		if ask {
			key = "when"
		}
		var items []struct {
			Name       string       `json:"name"`
			Match      policyFields `json:"match"`
			WhenAbsent bool         `json:"when_absent"`
			Required   *bool        `json:"required"`
		}
		if json.Unmarshal(f[key], &items) != nil || items == nil {
			return nil, errInvalidDocument
		}
		when := make([]client.ConditionInput, len(items))
		for i, p := range items {
			// Both versions share every matcher field. Only two kinds were
			// renamed.
			switch p.Match.kind() {
			case "string_allow_list":
				p.Match["kind"] = policyToken("string_in")
			case "number_range":
				p.Match["kind"] = policyToken("range")
			}
			c, err := legacyCondition(p.Name, (*client.ConditionInput_Test).UnmarshalJSON, []byte(policyToken(p.Match)))
			if err != nil {
				return nil, errInvalidDocument
			}
			if ask && p.WhenAbsent {
				c.Presence = new(client.PresenceAbsentHolds)
			}
			if !ask && p.Required != nil && !*p.Required {
				c.Presence = new(client.PresenceOptional)
			}
			when[i] = c
		}
		return when, nil
	default:
		return nil, errInvalidDocument
	}
}

// Set-valued legacy attributes cannot express a reorder. Keep surviving
// rules in server order and append only genuinely new set members.
func preserveSetOrder(want, old []client.RuleInput) []client.RuleInput {
	pending := map[string]client.RuleInput{}
	for _, r := range want {
		pending[ruleSignature(r, 2)] = r
	}
	ordered := make([]client.RuleInput, 0, len(want))
	for _, group := range [][]client.RuleInput{old, want} {
		for _, r := range group {
			key := ruleSignature(r, 2)
			if newRule, ok := pending[key]; ok {
				ordered = append(ordered, newRule)
				delete(pending, key)
			}
		}
	}
	return ordered
}

func distinct[T comparable](items []T) bool {
	seen := map[T]bool{}
	for _, item := range items {
		if seen[item] {
			return false
		}
		seen[item] = true
	}
	return true
}

func (doc policyDocument) legacyView() (json.RawMessage, error) {
	if !doc.validControls() || len(doc.Block) > 0 {
		return nil, errFullPolicy
	}
	if oneOfStr(doc.Tool, toolPolicySendEmail, toolPolicyProcessStart) && len(preserveSetOrder(doc.Allow, nil)) != len(doc.Allow) {
		return nil, errFullPolicy
	}
	view := policyFields{}
	allowKey, askKey := "parameter_sets", "ask_rules"
	if doc.Tool != "" {
		view["tool"] = policyToken(doc.Tool)
	}
	flags := map[string][]string{}
	switch doc.Tool {
	case "":
		if len(doc.Ask) > 50 || len(doc.Allow) > 50 {
			return nil, errFullPolicy
		}
	case toolPolicySendEmail:
		if !distinct(doc.SendEmail.CheckedHeaders) {
			return nil, errFullPolicy
		}
		allowKey = "rules"
		view["checked_headers"] = policyToken(doc.SendEmail.CheckedHeaders)
		if doc.SendEmail.MaxRecipients != nil {
			view["max_recipients"] = policyToken(doc.SendEmail.MaxRecipients)
		}
	case toolPolicySudoExec:
		allowKey, askKey = "commands", "ask_commands"
		for _, f := range doc.SudoExec.ForbiddenFlags {
			flags[f.Program] = f.Flags
		}
	case toolPolicyProcessStart:
		if !distinct(doc.ProcessStart.EnvNames) {
			return nil, errFullPolicy
		}
		allowKey, askKey = "programs", "ask_programs"
		view["allow_shells"] = policyToken(doc.ProcessStart.Shells == client.ShellsControlAllow)
		view["allowed_env_names"] = policyToken(doc.ProcessStart.EnvNames)
	}
	for _, g := range []struct {
		key   string
		rules []client.RuleInput
		ask   bool
	}{{allowKey, doc.Allow, false}, {askKey, doc.Ask, true}} {
		items := make([]json.RawMessage, len(g.rules))
		for i, rule := range g.rules {
			item, err := legacyRule(doc.Tool, rule, flags, g.ask)
			if err != nil {
				return nil, err
			}
			items[i] = item
		}
		view[g.key] = policyToken(items)
	}
	raw := policyToken(view)
	round, err := fromPolicyView(raw)
	if err != nil || !doc.equivalent(round) {
		return nil, errFullPolicy
	}
	return raw, nil
}

// legacyRule may read a test as the only variant the view can express: a
// different one cannot survive the round trip in legacyView.
func legacyRule(tool string, rule client.RuleInput, flags map[string][]string, ask bool) (json.RawMessage, error) {
	if rule.Label != nil || len(rule.When) == 0 && tool != "" {
		return nil, errFullPolicy
	}
	names := make([]string, len(rule.When))
	for i, c := range rule.When {
		if len(c.Path) != 1 || c.Quant != nil {
			return nil, errFullPolicy
		}
		name, _, err := policyStep(c.Path[0])
		if err != nil || name == "" {
			return nil, errFullPolicy
		}
		names[i] = name
	}
	if tool == "" {
		if !distinct(names) {
			return nil, errFullPolicy
		}
		params := []policyFields{}
		key := "parameters"
		if ask {
			key = "when"
		}
		for i, c := range rule.When {
			var match policyFields
			if json.Unmarshal(policyToken(c.Test), &match) != nil {
				return nil, errFullPolicy
			}
			switch match.kind() {
			case "string_in":
				match["kind"] = policyToken("string_allow_list")
			case "range":
				match["kind"] = policyToken("number_range")
			case "enum", "exact", "any", "int":
			default:
				return nil, errFullPolicy
			}
			p := policyFields{"name": policyToken(names[i]), "match": policyToken(match)}
			if ask {
				p["when_absent"] = policyToken(c.Presence != nil && *c.Presence == client.PresenceAbsentHolds)
			} else {
				p["required"] = policyToken(c.Presence == nil || *c.Presence != client.PresenceOptional)
			}
			params = append(params, p)
		}
		return policyToken(policyFields{key: policyToken(params)}), nil
	}
	first := rule.When[0].Test
	if tool == toolPolicySendEmail {
		test, err := first.AsEmailTest()
		if err != nil {
			return nil, errFullPolicy
		}
		if test.OrgMembers != nil && *test.OrgMembers {
			return policyToken(map[string]string{"kind": "org_members"}), nil
		}
		for _, v := range []struct {
			values    *[]string
			kind, key string
		}{{test.Addresses, "address", "address"}, {test.Domains, "domain", "domain"}, {test.DomainsAndSubdomains, "domain_and_subdomains", "domain"}} {
			if v.values != nil && len(*v.values) == 1 {
				return policyToken(map[string]string{"kind": v.kind, v.key: (*v.values)[0]}), nil
			}
		}
		return nil, errFullPolicy
	}
	program, err := first.AsProgramTest()
	if err != nil || len(program.Names) != 1 {
		return nil, errFullPolicy
	}
	name := program.Names[0]
	if tool == toolPolicyProcessStart {
		return policyToken(name), nil
	}
	if len(rule.When) < 2 {
		return nil, errFullPolicy
	}
	args, err := rule.When[1].Test.AsArgsTest()
	if err != nil {
		return nil, errFullPolicy
	}
	if kind, err := args.Args.Discriminator(); err != nil {
		return nil, errFullPolicy
	} else if kind == "subcommand" {
		if sub, err := args.Args.AsSubcommandArgs(); err != nil || !distinct(sub.Subcommands) {
			return nil, errFullPolicy
		}
	}
	cmd := policyFields{"program": policyToken(name), "args": policyToken(args.Args)}
	if !ask {
		cmd["forbidden_flags"] = policyToken(append([]string{}, flags[name]...))
		if len(rule.When) == 3 {
			limit, err := rule.When[2].Test.AsRangeTest()
			if err != nil {
				return nil, errFullPolicy
			}
			cmd["max_args"] = policyToken(limit.Maximum)
		}
	}
	return policyToken(cmd), nil
}
