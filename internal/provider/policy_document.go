package provider

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

// policyDocument is a version 2 policy built from the generated request types.
// Rules read from the API use the request types too, so both sides compare
// directly.
type policyDocument struct {
	Controls          policyControls
	Block, Ask, Allow []client.RuleInput
}

// policyControls is the part of a document that depends on its tool. Exactly
// one of the types below implements it for each kind of policy, so a document
// cannot carry the controls of another tool. A document without any is invalid.
type policyControls interface {
	// tool names the built-in tool. It is empty for an MCP policy.
	tool() string
	valid() bool
}
type (
	mcpControls          struct{}
	sendEmailControls    struct{ client.SendEmailControls }
	sudoExecControls     struct{ client.SudoExecControls }
	processStartControls struct{ client.ProcessStartControls }
)

func (mcpControls) tool() string          { return "" }
func (sendEmailControls) tool() string    { return toolPolicySendEmail }
func (sudoExecControls) tool() string     { return toolPolicySudoExec }
func (processStartControls) tool() string { return toolPolicyProcessStart }

func (mcpControls) valid() bool         { return true }
func (c sendEmailControls) valid() bool { return len(c.CheckedHeaders) > 0 }
func (c sudoExecControls) valid() bool {
	return c.ForbiddenFlags != nil && !slices.ContainsFunc(c.ForbiddenFlags, func(f client.ForbiddenFlags) bool {
		return f.Program == "" || len(f.Flags) == 0
	})
}
func (c processStartControls) valid() bool {
	return c.EnvNames != nil && (c.Shells == client.ShellsControlAllow || c.Shells == client.ShellsControlBlock)
}

// decodeControls reads our own input for the given tool.
func decodeControls(tool string, raw json.RawMessage) (policyControls, error) {
	switch tool {
	case "":
		if len(raw) > 0 {
			return nil, errInvalidDocument
		}
		return mcpControls{}, nil
	case toolPolicySendEmail:
		c, err := decodePolicy[client.SendEmailControls](raw, false)
		return sendEmailControls{c}, err
	case toolPolicySudoExec:
		c, err := decodePolicy[client.SudoExecControls](raw, false)
		return sudoExecControls{c}, err
	case toolPolicyProcessStart:
		c, err := decodePolicy[client.ProcessStartControls](raw, false)
		return processStartControls{c}, err
	}
	return nil, errInvalidDocument
}

var (
	ruleIDPattern      = regexp.MustCompile(`^r_[0-7][0-9A-HJKMNP-TV-Z]{25}$`)
	errInvalidDocument = errors.New("unsupported or malformed policy document; check the policy and upgrade the provider if needed")
	errAmbiguousRule   = errors.New("this change affects rules that have the same tests or the same label, so Terraform cannot tell which stored rule each one is. Nothing was saved. Remove those rules in one apply and add the ones you want in the next. In document, distinct labels keep rules apart")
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

// decodePolicy reads JSON into a generated type and refuses whatever plain
// decoding would drop or invent: unknown or misspelled keys, missing required
// fields and null. The API always sends nullable fields. Our own input
// (stored = false) may leave them out.
func decodePolicy[T any](raw []byte, stored bool) (T, error) {
	var value T
	if !policyShape(raw, reflect.TypeFor[T](), stored) || json.Unmarshal(raw, &value) != nil {
		return value, errInvalidDocument
	}
	return value, nil
}

func policyShape(raw json.RawMessage, typ reflect.Type, stored bool) bool {
	if string(raw) == "null" {
		return false
	}
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	// A generated union keeps its raw text. The code that picks the variant
	// checks it against that variant's own type.
	if reflect.PointerTo(typ).Implements(reflect.TypeFor[json.Unmarshaler]()) {
		return true
	}
	switch typ.Kind() {
	case reflect.Struct:
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			return false
		}
		for i := range typ.NumField() {
			field := typ.Field(i)
			name, option, _ := strings.Cut(field.Tag.Get("json"), ",")
			value, present := fields[name]
			delete(fields, name)
			// The generator marks an optional field omitempty, and a
			// required nullable one as a pointer without it.
			optional := option == "omitempty"
			nullable := field.Type.Kind() == reflect.Pointer && !optional
			switch {
			case !present:
				if !optional && (stored || !nullable) {
					return false
				}
			case nullable && string(value) == "null":
			case name == "document" && string(value) != "null":
				// storedDocument checks the managed row. A newer document
				// in another row must not block this one.
			case !policyShape(value, field.Type, stored):
				return false
			}
		}
		return len(fields) == 0
	case reflect.Slice:
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return false
		}
		return !slices.ContainsFunc(items, func(item json.RawMessage) bool { return !policyShape(item, typ.Elem(), stored) })
	}
	return true
}

// storedDocument decodes a document in the API's wire form. An empty tool means
// an MCP policy, which has a single document type.
func storedDocument(tool string, raw json.RawMessage) (policyDocument, error) {
	var doc policyDocument
	var rules [3][]client.RuleOutput
	var version int
	if tool == "" {
		d, err := decodePolicy[client.McpPolicyDocumentOutput](raw, true)
		if err != nil {
			return doc, err
		}
		doc.Controls = mcpControls{}
		version, rules = int(d.V), [3][]client.RuleOutput{d.Block, d.Ask, d.Allow}
	} else {
		var union client.BotBuiltinEntry_Document
		if union.UnmarshalJSON(raw) != nil {
			return doc, errInvalidDocument
		}
		if variant, err := union.Discriminator(); err != nil || variant != tool {
			return doc, errInvalidDocument
		}
		switch tool {
		case toolPolicySendEmail:
			d, err := decodePolicy[client.SendEmailPolicyDocumentOutput](raw, true)
			if err != nil {
				return doc, err
			}
			doc.Controls = sendEmailControls{d.Controls}
			version, rules = int(d.V), [3][]client.RuleOutput{d.Block, d.Ask, d.Allow}
		case toolPolicySudoExec:
			d, err := decodePolicy[client.SudoExecPolicyDocumentOutput](raw, true)
			if err != nil {
				return doc, err
			}
			doc.Controls = sudoExecControls{d.Controls}
			version, rules = int(d.V), [3][]client.RuleOutput{d.Block, d.Ask, d.Allow}
		case toolPolicyProcessStart:
			d, err := decodePolicy[client.ProcessStartPolicyDocumentOutput](raw, true)
			if err != nil {
				return doc, err
			}
			doc.Controls = processStartControls{d.Controls}
			version, rules = int(d.V), [3][]client.RuleOutput{d.Block, d.Ask, d.Allow}
		default:
			return doc, errInvalidDocument
		}
	}
	if version != 2 {
		return doc, errInvalidDocument
	}
	// The API types a rule separately in requests and responses, with one wire
	// form. The unions hold raw text, so no number is rewritten here.
	for i, list := range []*[]client.RuleInput{&doc.Block, &doc.Ask, &doc.Allow} {
		if json.Unmarshal(policyToken(rules[i]), list) != nil {
			return doc, errInvalidDocument
		}
	}
	return doc, doc.validate(true)
}

func (doc policyDocument) mcpDraft() client.McpPolicyDocumentInput {
	return client.McpPolicyDocumentInput{V: client.McpPolicyDocumentInputVN2, Block: doc.Block, Ask: doc.Ask, Allow: doc.Allow}
}
func (doc policyDocument) builtinDraft() (client.BotBuiltinDraft_Document, error) {
	var out client.BotBuiltinDraft_Document
	err := errInvalidDocument
	switch c := doc.Controls.(type) {
	case sendEmailControls:
		err = out.FromSendEmailPolicyDocumentInput(client.SendEmailPolicyDocumentInput{V: client.SendEmailPolicyDocumentInputVN2, Controls: c.SendEmailControls, Block: doc.Block, Ask: doc.Ask, Allow: doc.Allow})
	case sudoExecControls:
		err = out.FromSudoExecPolicyDocumentInput(client.SudoExecPolicyDocumentInput{V: client.SudoExecPolicyDocumentInputVN2, Controls: c.SudoExecControls, Block: doc.Block, Ask: doc.Ask, Allow: doc.Allow})
	case processStartControls:
		err = out.FromProcessStartPolicyDocumentInput(client.ProcessStartPolicyDocumentInput{V: client.ProcessStartPolicyDocumentInputVN2, Controls: c.ProcessStartControls, Block: doc.Block, Ask: doc.Ask, Allow: doc.Allow})
	}
	return out, err
}

func (doc policyDocument) groups() [3][]client.RuleInput {
	return [3][]client.RuleInput{doc.Block, doc.Ask, doc.Allow}
}

func (doc policyDocument) validControls() bool { return doc.Controls != nil && doc.Controls.valid() }

// tool is the document's built-in tool. It is empty for an MCP policy, and for
// a document without controls, which validControls refuses.
func (doc policyDocument) tool() string {
	if doc.Controls == nil {
		return ""
	}
	return doc.Controls.tool()
}

// validate checks a complete document and puts every test in one canonical
// form, so documents compare by content whichever side wrote them.
func (doc policyDocument) validate(stored bool) error {
	if !doc.validControls() {
		return errInvalidDocument
	}
	ids := map[string]bool{}
	for group, rules := range doc.groups() {
		if rules == nil || len(rules) > 200 {
			return errInvalidDocument
		}
		for _, rule := range rules {
			if stored && (!ruleIDPattern.MatchString(rule.Id) || ids[rule.Id]) {
				return errInvalidDocument
			}
			ids[rule.Id] = true
			if rule.When == nil || len(rule.When) > 50 || len(rule.When) == 0 && (doc.tool() != "" || group != 2) {
				return errInvalidDocument
			}
			for i, c := range rule.When {
				if len(c.Path) < 1 || len(c.Path) > 8 || slices.ContainsFunc(c.Path, invalidPolicyStep) {
					return errInvalidDocument
				}
				presence, quant := []client.Presence{client.PresenceAbsentFails, client.PresenceAbsentHolds}, client.QuantSome
				if group == 2 {
					presence, quant = []client.Presence{client.PresenceRequired, client.PresenceOptional}, client.QuantAll
				}
				if c.Presence != nil && !slices.Contains(presence, *c.Presence) || c.Quant != nil && *c.Quant != quant {
					return errInvalidDocument
				}
				test, err := canonicalTest(c.Test, stored)
				if err != nil {
					return errInvalidDocument
				}
				rule.When[i].Test = test
			}
		}
	}
	return nil
}

// policyStep returns an object key, or an index when the key is empty.
func policyStep(step client.ConditionInput_Path_Item) (string, int, error) {
	if key, err := step.AsConditionInputPath0(); err == nil {
		if key == "" {
			return "", 0, errInvalidDocument
		}
		return key, 0, nil
	}
	index, err := step.AsConditionInputPath1()
	return "", index, err
}
func invalidPolicyStep(step client.ConditionInput_Path_Item) bool {
	_, index, err := policyStep(step)
	return err != nil || index < 0 || index > 10000
}

// policyVariant decodes the variant its discriminator names, checks and
// normalizes it, then stores it back in the union through emit.
func policyVariant[T any](raw []byte, stored bool, check func(*T) bool, emit func(T) error) error {
	value, err := decodePolicy[T](raw, stored)
	if err != nil {
		return err
	}
	if check != nil && !check(&value) {
		return errInvalidDocument
	}
	return emit(value)
}
func setDefault[T any](field **T, value T) {
	if *field == nil {
		*field = &value
	}
}

func canonicalTest(test client.ConditionInput_Test, stored bool) (client.ConditionInput_Test, error) {
	var out client.ConditionInput_Test
	raw, err := test.MarshalJSON()
	if err != nil {
		return out, err
	}
	kind, err := test.Discriminator()
	if err != nil {
		return out, err
	}
	switch kind {
	case "any":
		err = policyVariant(raw, stored, nil, out.FromAnyTest)
	case "int":
		err = policyVariant(raw, stored, nil, out.FromIntTest)
	case "exact":
		err = policyVariant(raw, stored, func(t *client.ExactTestInput) bool {
			return t.Value != nil && checkMatchJSON(string(policyToken(t.Value)), false) == ""
		}, out.FromExactTestInput)
	case "enum":
		err = policyVariant(raw, stored, func(t *client.EnumTest) bool {
			return len(t.Values) > 0 && !slices.ContainsFunc(t.Values, func(v client.EnumTest_Values_Item) bool {
				return checkMatchJSON(string(policyToken(v)), true) != ""
			})
		}, out.FromEnumTest)
	case "string_in":
		err = policyVariant(raw, stored, func(t *client.StringInTest) bool {
			setDefault(&t.IgnoreCase, false)
			return len(t.Values) > 0
		}, out.FromStringInTest)
	case "range":
		err = policyVariant(raw, stored, func(t *client.RangeTest) bool {
			setDefault(&t.IntegerOnly, false)
			return (t.Minimum != nil || t.Maximum != nil) && (t.Minimum == nil || canonicalBound(t.Minimum)) && (t.Maximum == nil || canonicalBound(t.Maximum))
		}, out.FromRangeTest)
	case "program":
		err = policyVariant(raw, stored, func(t *client.ProgramTest) bool { return len(t.Names) > 0 }, out.FromProgramTest)
	case "cli_flag":
		err = policyVariant(raw, stored, func(t *client.CliFlagTest) bool { return len(t.Flags) > 0 }, out.FromCliFlagTest)
	case "glob":
		err = policyVariant(raw, stored, func(t *client.GlobTest) bool { return t.Pattern != "" }, out.FromGlobTest)
	case "email":
		err = policyVariant(raw, stored, func(t *client.EmailTest) bool {
			setDefault(&t.Addresses, []string{})
			setDefault(&t.Domains, []string{})
			setDefault(&t.DomainsAndSubdomains, []string{})
			setDefault(&t.OrgMembers, false)
			return true
		}, out.FromEmailTest)
	case "args":
		err = policyVariant(raw, stored, func(t *client.ArgsTest) bool {
			args, err := canonicalArgs(t.Args, stored)
			t.Args = args
			return err == nil
		}, out.FromArgsTest)
	default:
		err = errInvalidDocument
	}
	return out, err
}

func canonicalArgs(args client.ArgsTest_Args, stored bool) (client.ArgsTest_Args, error) {
	var out client.ArgsTest_Args
	raw, err := args.MarshalJSON()
	if err != nil {
		return out, err
	}
	kind, err := args.Discriminator()
	if err != nil {
		return out, err
	}
	switch kind {
	case "any":
		err = policyVariant(raw, stored, nil, out.FromAnyArgs)
	case "none":
		err = policyVariant(raw, stored, nil, out.FromNoArgs)
	case "exact":
		err = policyVariant(raw, stored, nil, out.FromExactArgs)
	case "subcommand":
		err = policyVariant(raw, stored, func(a *client.SubcommandArgs) bool { return len(a.Subcommands) > 0 }, out.FromSubcommandArgs)
	default:
		err = errInvalidDocument
	}
	return out, err
}

// Terraform Number does not distinguish an integral decimal from its integer
// spelling. Range bounds compare numerically, unlike exact and enum values;
// never normalize those typed leaves.
func canonicalBound(bound interface {
	json.Marshaler
	json.Unmarshaler
}) bool {
	raw, err := bound.MarshalJSON()
	var number float64
	if err != nil || json.Unmarshal(raw, &number) != nil {
		return false
	}
	text := string(raw)
	if !strings.ContainsAny(text, ".eE") {
		return true
	}
	decimal, err := apiDecimal(text)
	if err != nil {
		return false
	}
	if n, ok := new(big.Rat).SetString(decimal); ok && n.IsInt() {
		return bound.UnmarshalJSON([]byte(n.Num().String())) == nil
	}
	return true
}

// ruleSignature compares exact, ordered inputs, including labels, explicit
// conditions and typed JSON leaves, without treating server normalization as
// operator intent.
func ruleSignature(r client.RuleInput, group int) string {
	r.Id = ""
	r.When = slices.Clone(r.When)
	unset := client.PresenceAbsentFails
	if group == 2 {
		unset = client.PresenceRequired
	}
	for i, c := range r.When {
		if c.Presence != nil && *c.Presence == unset {
			r.When[i].Presence = nil
		}
	}
	key, err := policyJSONKey(string(policyToken(r)))
	if err != nil {
		return ""
	}
	return key
}
func (doc policyDocument) equivalent(other policyDocument) bool {
	if !reflect.DeepEqual(doc.Controls, other.Controls) {
		return false
	}
	for group, rules := range doc.groups() {
		if !slices.EqualFunc(rules, other.groups()[group], func(a, b client.RuleInput) bool {
			key := ruleSignature(a, group)
			return key != "" && key == ruleSignature(b, group)
		}) {
			return false
		}
	}
	return true
}

// ruleRef locates a rule that has no counterpart yet.
type ruleRef struct {
	group int
	rule  *client.RuleInput
}

// assignIDs carries the stored rule IDs over to the desired document. The API
// judges identity across the whole document: it keeps every ID it knows, even
// when the rule moves to another list, and replaces the others. Match the whole
// document on the strongest evidence first, so a rule that merely has the same
// tests can never take the ID of one that moved with its content or label. One
// leftover old/new pair in the same list is an edit. Whatever remains was
// removed or is new. Refuse rules that cannot be told apart: never guess which
// rule became which.
func (doc policyDocument) assignIDs(prior policyDocument) error {
	var added, removed []ruleRef
	for group, rules := range doc.groups() {
		old := prior.groups()[group]
		// An unchanged list has no identity edits, even if two rules are
		// identical. Keep positions only in this case, not across edits.
		if slices.EqualFunc(rules, old, func(a, b client.RuleInput) bool { return ruleSignature(a, group) == ruleSignature(b, group) }) {
			for i := range rules {
				rules[i].Id = old[i].Id
			}
			continue
		}
		for i := range rules {
			rules[i].Id = ""
			added = append(added, ruleRef{group, &rules[i]})
		}
		for i := range old {
			removed = append(removed, ruleRef{group, &old[i]})
		}
	}
	for _, key := range []func(ruleRef) string{
		// Unchanged content that stayed in its list, then content that moved.
		func(r ruleRef) string {
			if key := ruleSignature(*r.rule, r.group); key != "" {
				return fmt.Sprint(r.group, key)
			}
			return ""
		},
		func(r ruleRef) string { return ruleSignature(*r.rule, r.group) },
		func(r ruleRef) string {
			if r.rule.Label == nil {
				return ""
			}
			return *r.rule.Label
		},
		// Each list has its own quantifier and presence defaults, so a rule
		// often changes only those when it moves.
		func(r ruleRef) string {
			plain := client.RuleInput{When: make([]client.ConditionInput, len(r.rule.When))}
			for i, c := range r.rule.When {
				plain.When[i] = client.ConditionInput{Path: c.Path, Test: c.Test}
			}
			return ruleSignature(plain, r.group)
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
		added[i].rule.Id = removed[j].rule.Id
		added = slices.Delete(added, i, i+1)
	}
	for _, r := range added {
		r.rule.Id = newPolicyRuleID()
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
	was, matched := index(removed), map[*client.RuleInput]bool{}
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
			r.rule.Id = old[i].rule.Id
			matched[r.rule], matched[old[i].rule] = true, true
		}
	}
	isMatched := func(r ruleRef) bool { return matched[r.rule] }
	return slices.DeleteFunc(added, isMatched), slices.DeleteFunc(removed, isMatched), nil
}
