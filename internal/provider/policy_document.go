package provider

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Keep heterogeneous JSON leaves as tokens. The generated unions model the
// variants, but decoding an unknown variant into a known struct drops fields.
// Validate the full shape before projecting to either Terraform view.
type policyDocument struct {
	Version  int          `json:"v"`
	Tool     string       `json:"tool,omitempty"`
	Controls policyFields `json:"controls,omitempty"`
	Block    []policyRule `json:"block"`
	Ask      []policyRule `json:"ask"`
	Allow    []policyRule `json:"allow"`
}
type policyRule struct {
	ID    string            `json:"id"`
	Label *string           `json:"label,omitempty"`
	When  []policyCondition `json:"when"`
}
type policyCondition struct {
	Path     []json.RawMessage `json:"path"`
	Test     policyFields      `json:"test"`
	Quant    string            `json:"quant,omitempty"`
	Presence string            `json:"presence,omitempty"`
}
type policyFields map[string]json.RawMessage

var (
	ruleIDPattern      = regexp.MustCompile(`^r_[0-7][0-9A-HJKMNP-TV-Z]{25}$`)
	errInvalidDocument = errors.New("unsupported or malformed policy document; check the policy and upgrade the provider if needed")
	errAmbiguousRule   = errors.New("this change adds and removes rules at the same time, or changes rules that cannot be told apart, so existing rules cannot keep their identities. Nothing was saved. Apply the additions and the removals separately, change one rule per list at a time, or, in document, give rules distinct labels before editing them")
)

// Each new rule needs a distinct temporary ID. The API always replaces it, so
// the GET after the receipt is the only source of the stored ID. A ULID has a
// 48-bit millisecond timestamp (ten base32 digits with two leading zero bits)
// and 80 independent random bits.
func newPolicyRuleID() string {
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	var id [28]byte
	copy(id[:], "r_")
	stamp := time.Now().UnixMilli()
	for i := 11; i >= 2; i-- {
		id[i] = alphabet[stamp&31]
		stamp >>= 5
	}
	rand.Read(id[12:])
	for i := 12; i < len(id); i++ {
		id[i] = alphabet[id[i]&31]
	}
	return string(id[:])
}

func policyString(raw json.RawMessage) string { var s string; _ = json.Unmarshal(raw, &s); return s }
func policyToken[T any](v T) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}
func (f policyFields) kind() string { return policyString(f["kind"]) }
func (f policyFields) defaults(key string, value json.RawMessage) {
	if _, ok := f[key]; !ok {
		f[key] = value
	}
}
func (f policyFields) matchKeys(required []string, optional ...string) bool {
	for _, k := range required {
		if len(f[k]) == 0 || string(f[k]) == "null" {
			return false
		}
	}
	for k := range f {
		if !oneOfStr(k, required...) && !oneOfStr(k, optional...) {
			return false
		}
	}
	return true
}

// encoding/json accepts null for scalar targets. Decode pointers instead so
// malformed controls cannot turn into zero values on a read-modify-write.
func policyScalar[T any](raw json.RawMessage) bool {
	var value *T
	return json.Unmarshal(raw, &value) == nil && value != nil
}

func policyStrings(raw json.RawMessage, allowEmpty bool) bool {
	var items []*string
	if json.Unmarshal(raw, &items) != nil || items == nil || (!allowEmpty && len(items) == 0) {
		return false
	}
	return !slices.Contains(items, nil)
}

func (doc policyDocument) groups() [3][]policyRule {
	return [3][]policyRule{doc.Block, doc.Ask, doc.Allow}
}
func (doc policyDocument) validate(tool string, stored bool) error {
	if doc.Tool != tool || doc.Version != 2 {
		return errInvalidDocument
	}
	switch tool {
	case "":
		if doc.Controls != nil {
			return errInvalidDocument
		}
	case toolPolicySendEmail:
		if !doc.Controls.matchKeys([]string{"checked_headers"}, "max_recipients") || !policyStrings(doc.Controls["checked_headers"], false) {
			return errInvalidDocument
		}
		recipientLimit := doc.Controls["max_recipients"]
		if stored && recipientLimit == nil || recipientLimit != nil && string(recipientLimit) != "null" && !policyScalar[int64](recipientLimit) {
			return errInvalidDocument
		}
		doc.Controls.defaults("max_recipients", json.RawMessage("null"))
	case toolPolicyProcessStart:
		if !doc.Controls.matchKeys([]string{"shells", "env_names"}) || !policyStrings(doc.Controls["env_names"], true) || !oneOfStr(policyString(doc.Controls["shells"]), "allow", "block") {
			return errInvalidDocument
		}
	case toolPolicySudoExec:
		if !doc.Controls.matchKeys([]string{"forbidden_flags"}) {
			return errInvalidDocument
		}
		var controls []policyFields
		if json.Unmarshal(doc.Controls["forbidden_flags"], &controls) != nil {
			return errInvalidDocument
		}
		for _, control := range controls {
			if !control.matchKeys([]string{"program", "flags"}) || policyString(control["program"]) == "" || !policyStrings(control["flags"], false) {
				return errInvalidDocument
			}
		}
	default:
		return errInvalidDocument
	}
	ids := map[string]bool{}
	for group, rules := range doc.groups() {
		if rules == nil || len(rules) > 200 {
			return errInvalidDocument
		}
		for _, rule := range rules {
			if stored && (!ruleIDPattern.MatchString(rule.ID) || ids[rule.ID]) {
				return errInvalidDocument
			}
			ids[rule.ID] = true
			if rule.When == nil || len(rule.When) > 50 || len(rule.When) == 0 && (tool != "" || group != 2) {
				return errInvalidDocument
			}
			for _, c := range rule.When {
				if len(c.Path) < 1 || len(c.Path) > 8 {
					return errInvalidDocument
				}
				for _, step := range c.Path {
					var index int
					if policyString(step) == "" && (string(step) == "null" || json.Unmarshal(step, &index) != nil || index < 0 || index > 10000) {
						return errInvalidDocument
					}
				}
				if group == 2 {
					if !oneOfStr(c.Presence, "", "required", "optional") || !oneOfStr(c.Quant, "", "all") {
						return errInvalidDocument
					}
				} else if !oneOfStr(c.Presence, "", "absent_holds", "absent_fails") || !oneOfStr(c.Quant, "", "some") {
					return errInvalidDocument
				}
				if !validPolicyTest(c.Test) {
					return errInvalidDocument
				}
			}
		}
	}
	return nil
}
func validPolicyTest(t policyFields) bool {
	switch t.kind() {
	case "int", "any":
		return t.matchKeys([]string{"kind"})
	case "exact":
		return t.matchKeys([]string{"kind", "value"}) && checkMatchJSON(string(t["value"]), false) == ""
	case "enum":
		var values []json.RawMessage
		if !t.matchKeys([]string{"kind", "values"}) || json.Unmarshal(t["values"], &values) != nil || len(values) == 0 {
			return false
		}
		for _, v := range values {
			if checkMatchJSON(string(v), true) != "" {
				return false
			}
		}
		return true
	case "string_in":
		t.defaults("ignore_case", policyToken(false))
		return t.matchKeys([]string{"kind", "values", "ignore_case"}) && policyStrings(t["values"], false) && policyScalar[bool](t["ignore_case"])
	case "range":
		t.defaults("integer_only", policyToken(false))
		for _, field := range []string{"minimum", "maximum"} {
			if string(t[field]) == "null" {
				delete(t, field)
			} else if t[field] != nil {
				if !policyScalar[float64](t[field]) {
					return false
				}
				// Terraform Number does not distinguish an integral decimal from
				// its integer spelling. Range bounds compare numerically, unlike
				// exact and enum values; never normalize those typed leaves.
				text := string(t[field])
				if strings.ContainsAny(text, ".eE") {
					decimal, err := apiDecimal(text)
					if err != nil {
						return false
					}
					if n, ok := new(big.Rat).SetString(decimal); ok && n.IsInt() {
						t[field] = json.RawMessage(n.Num().String())
					}
				}
			}
		}
		return policyScalar[bool](t["integer_only"]) && (t["minimum"] != nil || t["maximum"] != nil) && t.matchKeys([]string{"kind", "integer_only"}, "minimum", "maximum")
	case "program":
		return t.matchKeys([]string{"kind", "names"}) && policyStrings(t["names"], false)
	case "cli_flag":
		return t.matchKeys([]string{"kind", "flags"}) && policyStrings(t["flags"], false)
	case "glob":
		return t.matchKeys([]string{"kind", "pattern"}) && policyString(t["pattern"]) != ""
	case "email":
		for _, k := range []string{"addresses", "domains", "domains_and_subdomains"} {
			t.defaults(k, policyToken([]string{}))
			if !policyStrings(t[k], true) {
				return false
			}
		}
		t.defaults("org_members", policyToken(false))
		return policyScalar[bool](t["org_members"]) && t.matchKeys([]string{"kind", "addresses", "domains", "domains_and_subdomains", "org_members"})
	case "args":
		var args policyFields
		if !t.matchKeys([]string{"kind", "args"}) || json.Unmarshal(t["args"], &args) != nil {
			return false
		}
		switch args.kind() {
		case "any", "none":
			return args.matchKeys([]string{"kind"})
		case "exact":
			return args.matchKeys([]string{"kind", "args"}) && policyStrings(args["args"], true)
		case "subcommand":
			if string(args["then_glob"]) == "null" {
				delete(args, "then_glob")
				t["args"] = policyToken(args)
			}
			return args.matchKeys([]string{"kind", "subcommands"}, "then_glob") && policyStrings(args["subcommands"], false) && (args["then_glob"] == nil || policyScalar[string](args["then_glob"]))
		}
	}
	return false
}

// Compare exact, ordered inputs, including labels, explicit conditions and
// typed JSON leaves, without treating server normalization as operator intent.
func (r policyRule) signature(group int) string {
	r.ID = ""
	r.When = append([]policyCondition{}, r.When...)
	for i, c := range r.When {
		if group == 2 && c.Presence == "required" || group != 2 && c.Presence == "absent_fails" {
			r.When[i].Presence = ""
		}
	}
	key, err := policyJSONKey(string(policyToken(r)))
	if err != nil {
		return ""
	}
	return key
}
func (doc policyDocument) equivalent(other policyDocument) bool {
	if doc.Tool != other.Tool || doc.Version != other.Version {
		return false
	}
	a, err := policyJSONKey(string(policyToken(doc.Controls)))
	if err != nil {
		return false
	}
	b, err := policyJSONKey(string(policyToken(other.Controls)))
	if err != nil || a != b {
		return false
	}
	for group, rules := range doc.groups() {
		old := other.groups()[group]
		if len(old) != len(rules) {
			return false
		}
		for i, r := range rules {
			key := r.signature(group)
			if key == "" || key != old[i].signature(group) {
				return false
			}
		}
	}
	return true
}

// ruleRef locates a rule that has no counterpart yet.
type ruleRef struct {
	group int
	rule  *policyRule
}

// assignIDs carries the stored rule IDs over to the desired document. The API
// judges identity across the whole document: it keeps every ID it knows, even
// when the rule moves to another list, replaces the others, and refuses a
// write that both adds and removes IDs. Match the whole document on the
// strongest evidence first, so a rule that merely has the same tests can never
// take the ID of one that moved with its content or label. One leftover
// old/new pair in the same list is an edit. Refuse what remains if it both adds
// and removes rules: never guess which rule became which, and never send a
// write the API must reject.
func (doc policyDocument) assignIDs(prior policyDocument) error {
	var added, removed []ruleRef
	for group, rules := range doc.groups() {
		old := prior.groups()[group]
		// An unchanged list has no identity edits, even if two rules are
		// identical. Keep positions only in this case, not across edits.
		if slices.EqualFunc(rules, old, func(a, b policyRule) bool { return a.signature(group) == b.signature(group) }) {
			for i := range rules {
				rules[i].ID = old[i].ID
			}
			continue
		}
		for i := range rules {
			rules[i].ID = ""
			added = append(added, ruleRef{group, &rules[i]})
		}
		for i := range old {
			removed = append(removed, ruleRef{group, &old[i]})
		}
	}
	for _, key := range []func(ruleRef) string{
		// Unchanged content that stayed in its list, then content that moved.
		func(r ruleRef) string {
			if key := r.rule.signature(r.group); key != "" {
				return fmt.Sprint(r.group, key)
			}
			return ""
		},
		func(r ruleRef) string { return r.rule.signature(r.group) },
		func(r ruleRef) string {
			if r.rule.Label == nil {
				return ""
			}
			return *r.rule.Label
		},
		// Each list has its own quantifier and presence defaults, so a rule
		// often changes only those when it moves.
		func(r ruleRef) string {
			plain := policyRule{When: make([]policyCondition, len(r.rule.When))}
			for i, c := range r.rule.When {
				plain.When[i] = policyCondition{Path: c.Path, Test: c.Test}
			}
			return plain.signature(r.group)
		},
	} {
		var err error
		if added, removed, err = pairRules(added, removed, key); err != nil {
			return err
		}
	}
	for group := range doc.groups() {
		inGroup := func(r ruleRef) bool { return r.group == group }
		i, j := slices.IndexFunc(added, inGroup), slices.IndexFunc(removed, inGroup)
		if i < 0 || j < 0 || slices.ContainsFunc(added[i+1:], inGroup) || slices.ContainsFunc(removed[j+1:], inGroup) {
			continue
		}
		added[i].rule.ID = removed[j].rule.ID
		added, removed = slices.Delete(added, i, i+1), slices.Delete(removed, j, j+1)
	}
	if len(added) > 0 && len(removed) > 0 {
		return errAmbiguousRule
	}
	for _, r := range added {
		r.rule.ID = newPolicyRuleID()
	}
	return nil
}

// pairRules matches the rules that share a key and returns those left on each
// side. A key held by one rule on both sides is a match wherever the rule is
// now. A key held once by each of the same lists on both sides matches within
// each list. Any other repeat has several possible pairings: refuse it rather
// than guess.
func pairRules(added, removed []ruleRef, key func(ruleRef) string) ([]ruleRef, []ruleRef, error) {
	index := func(refs []ruleRef) map[string][]ruleRef {
		byKey := map[string][]ruleRef{}
		for _, r := range refs {
			if k := key(r); k != "" {
				byKey[k] = append(byKey[k], r)
			}
		}
		return byKey
	}
	was, matched := index(removed), map[*policyRule]bool{}
	for k, rules := range index(added) {
		old := was[k]
		if len(old) == 0 {
			continue
		}
		if len(rules) != len(old) {
			return nil, nil, errAmbiguousRule
		}
		// Both sides are in list order, so equal lists line up by position.
		for i, r := range rules {
			if len(rules) > 1 && (r.group != old[i].group || i > 0 && r.group == rules[i-1].group) {
				return nil, nil, errAmbiguousRule
			}
			r.rule.ID = old[i].rule.ID
			matched[r.rule], matched[old[i].rule] = true, true
		}
	}
	isMatched := func(r ruleRef) bool { return matched[r.rule] }
	return slices.DeleteFunc(added, isMatched), slices.DeleteFunc(removed, isMatched), nil
}
