package provider

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

// Plan-time checks mirroring botyard_core.tool_policies.models, so a bad rule
// fails at `terraform plan` instead of as a 422 halfway through an apply.
//
// Botyard also normalises domains and addresses (strip + lower-case). The
// provider refuses anything that is not already normalised instead of
// normalising it: Terraform would otherwise read back a value that differs
// from configuration and plan a change on every run.

const (
	toolPolicyMaxRules          = 200
	toolPolicyMaxRuleListItems  = 100
	toolPolicyMaxRuleStringLen  = 1024
	toolPolicyMaxArgsLimit      = 10000
	toolPolicyMaxEmailRecipient = 50
	toolPolicyMaxDomainLen      = 253
	toolPolicyMaxAddressLen     = 320
)

const dnsLabel = `[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?`

var (
	toolPolicyDomainRE  = regexp.MustCompile(`^(?:` + dnsLabel + `\.)+` + dnsLabel + `$`)
	toolPolicyAddressRE = regexp.MustCompile(`^[^\s@]+@(?:` + dnsLabel + `\.)+` + dnsLabel + `$`)
	toolPolicyEnvNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
)

// checkRuleString is _check_rule_string: 1 to 1024 characters, no NUL byte.
func checkRuleString(v string) string {
	if v == "" || utf8.RuneCountInString(v) > toolPolicyMaxRuleStringLen || strings.ContainsRune(v, 0) {
		return fmt.Sprintf("must be 1 to %d characters with no NUL byte", toolPolicyMaxRuleStringLen)
	}
	return ""
}

// checkNormalised refuses a value Botyard would change on the way in.
func checkNormalised(v string) string {
	if n := strings.ToLower(strings.TrimSpace(v)); n != v {
		return fmt.Sprintf("must be lower-case with no surrounding whitespace: write %q (Botyard stores it that way, "+
			"so anything else plans a change on every run)", n)
	}
	return ""
}

func checkPolicyDomain(v string) string {
	if msg := checkNormalised(v); msg != "" {
		return msg
	}
	if len(v) > toolPolicyMaxDomainLen || !toolPolicyDomainRE.MatchString(v) {
		return "is not a domain: use letters, digits, hyphens and dots, with at least two labels and no '@' or " +
			"'*.' (internationalised domains in their xn-- form)"
	}
	return ""
}

func checkPolicyAddress(v string) string {
	if msg := checkNormalised(v); msg != "" {
		return msg
	}
	if utf8.RuneCountInString(v) > toolPolicyMaxAddressLen || !toolPolicyAddressRE.MatchString(v) || strings.IndexFunc(v, unicode.IsSpace) >= 0 {
		return "is not an email address"
	}
	return ""
}

// checkProgram is check_program: a canonical absolute path or, when allowed, a
// bare name. Calls are compared as exact strings and never normalised, so a
// non-canonical path could never match anything.
func checkProgram(v string, allowBareName bool) string {
	if msg := checkRuleString(v); msg != "" {
		return msg
	}
	if strings.IndexFunc(v, unicode.IsSpace) >= 0 {
		return "must not contain whitespace"
	}
	if strings.HasPrefix(v, "/") {
		if !isCanonicalAbsolutePath(v) {
			return "is not a canonical absolute path (no '.', '..', '//' or trailing '/')"
		}
		return ""
	}
	if allowBareName && !strings.Contains(v, "/") && v != "." && v != ".." {
		return ""
	}
	if allowBareName {
		return "must be an absolute path or a bare name"
	}
	return "must be an absolute path"
}

func isCanonicalAbsolutePath(p string) bool {
	if !strings.HasPrefix(p, "/") || p == "/" {
		return false
	}
	for _, seg := range strings.Split(p[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func checkForbiddenFlag(v string) string {
	if msg := checkRuleString(v); msg != "" {
		return msg
	}
	if !strings.HasPrefix(v, "-") || v == "-" || v == "--" || strings.Contains(v, "=") {
		return "must start with '-', not be a bare '-' or '--', and have no '=value'"
	}
	return ""
}

func checkEnvName(v string) string {
	if !toolPolicyEnvNameRE.MatchString(v) {
		return "is not an environment variable name (letters, digits and '_', not starting with a digit, " +
			"at most 128 characters)"
	}
	return ""
}

// policyValueCheck adapts a check function to a framework string validator. It is
// used directly and, through setvalidator/listvalidator.ValueStringsAre, on
// every element of a collection.
type policyValueCheck struct {
	desc  string
	check func(string) string
}

var _ validator.String = policyValueCheck{}

func (s policyValueCheck) Description(_ context.Context) string         { return s.desc }
func (s policyValueCheck) MarkdownDescription(_ context.Context) string { return s.desc }

func (s policyValueCheck) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	v := req.ConfigValue.ValueString()
	if msg := s.check(v); msg != "" {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid tool policy value", fmt.Sprintf("%q %s.", v, msg))
	}
}

var (
	ruleStringValidator     = policyValueCheck{"1 to 1024 characters with no NUL byte", checkRuleString}
	policyDomainValidator   = policyValueCheck{"a lower-case domain", checkPolicyDomain}
	policyAddressValidator  = policyValueCheck{"a lower-case email address", checkPolicyAddress}
	sudoProgramValidator    = policyValueCheck{"an absolute path or a bare program name", func(v string) string { return checkProgram(v, true) }}
	processProgramValidator = policyValueCheck{"a canonical absolute path", func(v string) string { return checkProgram(v, false) }}
	forbiddenFlagValidator  = policyValueCheck{"a flag such as --force or -f", checkForbiddenFlag}
	envNameValidator        = policyValueCheck{"an environment variable name", checkEnvName}
)
