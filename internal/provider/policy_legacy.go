package provider

import (
	"encoding/json"
	"errors"
	"slices"
)

var errFullPolicy = errors.New("the stored policy cannot be represented by the legacy attributes without losing data; adopt its full document in place and plan again, do not destroy it")

// The conversion mirrors engine/legacy.py. These values never cross the HTTP
// boundary. Only accept the inverse when converting it back reproduces every
// condition, control, label, order and kind (apart from server IDs/defaults).
func fromPolicyView(raw json.RawMessage) (policyDocument, error) {
	var view policyFields
	if json.Unmarshal(raw, &view) != nil {
		return policyDocument{}, errInvalidDocument
	}
	doc := policyDocument{Version: 2, Tool: policyString(view["tool"]), Block: []policyRule{}, Ask: []policyRule{}, Allow: []policyRule{}}
	allowKey, askKey := "parameter_sets", "ask_rules"
	switch doc.Tool {
	case toolPolicySendEmail:
		allowKey = "rules"
		doc.Controls = policyFields{"checked_headers": view["checked_headers"]}
		if view["max_recipients"] != nil {
			doc.Controls["max_recipients"] = view["max_recipients"]
		}
	case toolPolicySudoExec:
		allowKey, askKey = "commands", "ask_commands"
		var commands []struct {
			Program string   `json:"program"`
			Flags   []string `json:"forbidden_flags"`
		}
		if json.Unmarshal(view[allowKey], &commands) != nil {
			return doc, errInvalidDocument
		}
		order := []string{}
		flags := map[string][]string{}
		for _, c := range commands {
			for _, flag := range c.Flags {
				if flags[c.Program] == nil {
					order = append(order, c.Program)
				}
				if !slices.Contains(flags[c.Program], flag) {
					flags[c.Program] = append(flags[c.Program], flag)
				}
			}
		}
		controls := []policyFields{}
		for _, p := range order {
			controls = append(controls, policyFields{"program": policyToken(p), "flags": policyToken(flags[p])})
		}
		doc.Controls = policyFields{"forbidden_flags": policyToken(controls)}
	case toolPolicyProcessStart:
		allowKey, askKey = "programs", "ask_programs"
		shells := "block"
		if string(view["allow_shells"]) == "true" {
			shells = "allow"
		}
		doc.Controls = policyFields{"shells": policyToken(shells), "env_names": view["allowed_env_names"]}
	}
	for _, g := range []struct {
		key   string
		rules *[]policyRule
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
			*g.rules = append(*g.rules, policyRule{When: when})
		}
	}
	return doc, doc.validate(doc.Tool, false)
}
func legacyCondition(name, kind string, fields policyFields) policyCondition {
	fields["kind"] = policyToken(kind)
	return policyCondition{Path: []json.RawMessage{policyToken(name)}, Test: fields}
}
func legacyConditions(tool string, item json.RawMessage, ask bool) ([]policyCondition, error) {
	if tool == toolPolicyProcessStart {
		c := legacyCondition("program", "program", policyFields{"names": policyToken([]json.RawMessage{item})})
		if ask {
			c.Presence = "absent_holds"
		}
		return []policyCondition{c}, nil
	}
	var f policyFields
	if json.Unmarshal(item, &f) != nil {
		return nil, errInvalidDocument
	}
	switch tool {
	case toolPolicySendEmail:
		test := policyFields{}
		switch f.kind() {
		case "org_members":
			test["org_members"] = policyToken(true)
		case "address":
			test["addresses"] = policyToken([]json.RawMessage{f["address"]})
		case "domain":
			test["domains"] = policyToken([]json.RawMessage{f["domain"]})
		case "domain_and_subdomains":
			test["domains_and_subdomains"] = policyToken([]json.RawMessage{f["domain"]})
		default:
			return nil, errInvalidDocument
		}
		return []policyCondition{legacyCondition("address", "email", test)}, nil
	case toolPolicySudoExec:
		when := []policyCondition{legacyCondition("program", "program", policyFields{"names": policyToken([]json.RawMessage{f["program"]})}), legacyCondition("args", "args", policyFields{"args": f["args"]})}
		if len(f["max_args"]) > 0 && string(f["max_args"]) != "null" {
			when = append(when, legacyCondition("arg_count", "range", policyFields{"maximum": f["max_args"]}))
		}
		return when, nil
	case "":
		key := "parameters"
		if ask {
			key = "when"
		}
		var items []policyFields
		if json.Unmarshal(f[key], &items) != nil || items == nil {
			return nil, errInvalidDocument
		}
		when := make([]policyCondition, len(items))
		for i, p := range items {
			var test policyFields
			if json.Unmarshal(p["match"], &test) != nil || test == nil {
				return nil, errInvalidDocument
			}
			kind := test.kind()
			switch kind {
			case "string_allow_list":
				kind = "string_in"
			case "number_range":
				kind = "range"
			}
			c := legacyCondition(policyString(p["name"]), kind, test)
			if ask && string(p["when_absent"]) == "true" {
				c.Presence = "absent_holds"
			}
			if !ask && string(p["required"]) == "false" {
				c.Presence = "optional"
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
func preserveSetOrder(want, old []policyRule) []policyRule {
	pending := map[string]policyRule{}
	for _, r := range want {
		pending[r.signature(2)] = r
	}
	ordered := make([]policyRule, 0, len(want))
	for _, group := range [][]policyRule{old, want} {
		for _, r := range group {
			key := r.signature(2)
			if newRule, ok := pending[key]; ok {
				ordered = append(ordered, newRule)
				delete(pending, key)
			}
		}
	}
	return ordered
}

func distinctPolicyStrings(raw json.RawMessage) bool {
	var items []string
	if json.Unmarshal(raw, &items) != nil {
		return false
	}
	seen := map[string]bool{}
	for _, s := range items {
		if seen[s] {
			return false
		}
		seen[s] = true
	}
	return true
}

func (doc policyDocument) legacyView() (json.RawMessage, error) {
	if oneOfStr(doc.Tool, toolPolicySendEmail, toolPolicyProcessStart) && len(preserveSetOrder(doc.Allow, nil)) != len(doc.Allow) {
		return nil, errFullPolicy
	}
	if doc.Tool == toolPolicySendEmail && !distinctPolicyStrings(doc.Controls["checked_headers"]) || doc.Tool == toolPolicyProcessStart && !distinctPolicyStrings(doc.Controls["env_names"]) {
		return nil, errFullPolicy
	}
	if doc.Tool == "" && (len(doc.Ask) > 50 || len(doc.Allow) > 50) {
		return nil, errFullPolicy
	}
	if len(doc.Block) > 0 {
		return nil, errFullPolicy
	}
	view := policyFields{}
	allowKey, askKey := "parameter_sets", "ask_rules"
	if doc.Tool != "" {
		view["tool"] = policyToken(doc.Tool)
	}
	flags := map[string]json.RawMessage{}
	switch doc.Tool {
	case toolPolicySendEmail:
		allowKey = "rules"
		view["checked_headers"] = doc.Controls["checked_headers"]
		if string(doc.Controls["max_recipients"]) != "null" {
			view["max_recipients"] = doc.Controls["max_recipients"]
		}
	case toolPolicySudoExec:
		allowKey, askKey = "commands", "ask_commands"
		var controls []policyFields
		if json.Unmarshal(doc.Controls["forbidden_flags"], &controls) != nil {
			return nil, errFullPolicy
		}
		for _, c := range controls {
			flags[policyString(c["program"])] = c["flags"]
		}
	case toolPolicyProcessStart:
		allowKey, askKey = "programs", "ask_programs"
		view["allow_shells"] = policyToken(policyString(doc.Controls["shells"]) == "allow")
		view["allowed_env_names"] = doc.Controls["env_names"]
	}
	for _, g := range []struct {
		key   string
		rules []policyRule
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
func singleName(raw json.RawMessage) string {
	var names []string
	if json.Unmarshal(raw, &names) != nil || len(names) != 1 {
		return ""
	}
	return names[0]
}
func legacyRule(tool string, rule policyRule, flags map[string]json.RawMessage, ask bool) (json.RawMessage, error) {
	if rule.Label != nil || len(rule.When) == 0 && tool != "" {
		return nil, errFullPolicy
	}
	for _, c := range rule.When {
		if len(c.Path) != 1 || policyString(c.Path[0]) == "" || c.Quant != "" {
			return nil, errFullPolicy
		}
	}
	if tool == "" {
		params := []policyFields{}
		seen := map[string]bool{}
		key := "parameters"
		if ask {
			key = "when"
		}
		for _, c := range rule.When {
			name := policyString(c.Path[0])
			if seen[name] {
				return nil, errFullPolicy
			}
			seen[name] = true
			test := policyFields{}
			for k, v := range c.Test {
				test[k] = v
			}
			switch test.kind() {
			case "string_in":
				test["kind"] = policyToken("string_allow_list")
			case "range":
				test["kind"] = policyToken("number_range")
			case "enum", "exact", "any", "int":
			default:
				return nil, errFullPolicy
			}
			p := policyFields{"name": c.Path[0], "match": policyToken(test)}
			if ask {
				p["when_absent"] = policyToken(c.Presence == "absent_holds")
			} else {
				p["required"] = policyToken(c.Presence != "optional")
			}
			params = append(params, p)
		}
		return policyToken(policyFields{key: policyToken(params)}), nil
	}
	test := rule.When[0].Test
	switch tool {
	case toolPolicySendEmail:
		if string(test["org_members"]) == "true" {
			return policyToken(map[string]string{"kind": "org_members"}), nil
		}
		for _, v := range []struct{ field, kind, key string }{{"addresses", "address", "address"}, {"domains", "domain", "domain"}, {"domains_and_subdomains", "domain_and_subdomains", "domain"}} {
			if value := singleName(test[v.field]); value != "" {
				return policyToken(map[string]string{"kind": v.kind, v.key: value}), nil
			}
		}
	case toolPolicyProcessStart:
		if name := singleName(test["names"]); name != "" {
			return policyToken(name), nil
		}
	case toolPolicySudoExec:
		name := singleName(test["names"])
		if name == "" || len(rule.When) < 2 {
			return nil, errFullPolicy
		}
		var args policyFields
		if json.Unmarshal(rule.When[1].Test["args"], &args) != nil || args.kind() == "subcommand" && !distinctPolicyStrings(args["subcommands"]) {
			return nil, errFullPolicy
		}
		cmd := policyFields{"program": policyToken(name), "args": rule.When[1].Test["args"]}
		if !ask {
			cmd["forbidden_flags"] = flags[name]
			if cmd["forbidden_flags"] == nil {
				cmd["forbidden_flags"] = policyToken([]string{})
			}
			if len(rule.When) == 3 {
				cmd["max_args"] = rule.When[2].Test["maximum"]
			}
		}
		return policyToken(cmd), nil
	}
	return nil, errFullPolicy
}
