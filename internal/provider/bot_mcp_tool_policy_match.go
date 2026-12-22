package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/policyview"
)

// mcpMatchFields is the flat Terraform layout only. The API boundary uses
// one generated variant per kind, never an all-optional payload.
type mcpMatchFields struct {
	Kind        types.String `tfsdk:"kind"`
	ValueJSON   types.String `tfsdk:"value_json"`
	ValuesJSON  types.List   `tfsdk:"values_json"`
	Values      types.List   `tfsdk:"values"`
	IgnoreCase  types.Bool   `tfsdk:"ignore_case"`
	Minimum     types.Number `tfsdk:"minimum"`
	Maximum     types.Number `tfsdk:"maximum"`
	IntegerOnly types.Bool   `tfsdk:"integer_only"`
}

// JSON is restricted to the two heterogeneous leaves. Tokenize with UseNumber:
// decoding through float64 would collapse 1 and 1.0 and truncate large IDs.
// Sort object keys for equality, reject duplicates, and keep the original
// configured spelling in state when only whitespace or key order changed.
func policyJSONKey(s string) (string, error) {
	if !json.Valid([]byte(s)) {
		return "", fmt.Errorf("invalid JSON")
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	raw, err := policyJSONValue(dec, 0)
	return string(raw), err
}

func policyJSONValue(dec *json.Decoder, depth int) (json.RawMessage, error) {
	if depth > 256 {
		return nil, fmt.Errorf("JSON nesting too deep")
	}
	token, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch v := token.(type) {
	case json.Delim:
		if v == '{' {
			obj := make(map[string]json.RawMessage)
			for dec.More() {
				key, err := dec.Token()
				if err != nil {
					return nil, err
				}
				name := key.(string)
				if _, exists := obj[name]; exists {
					return nil, fmt.Errorf("duplicate object key")
				}
				obj[name], err = policyJSONValue(dec, depth+1)
				if err != nil {
					return nil, err
				}
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
			return json.Marshal(obj)
		}
		list := []json.RawMessage{}
		for dec.More() {
			item, err := policyJSONValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			list = append(list, item)
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		return json.Marshal(list)
	case json.Number:
		if v == "-0" {
			return json.RawMessage("0"), nil
		}
		if strings.ContainsAny(v.String(), ".eE") {
			text, err := apiDecimal(v.String())
			if err != nil {
				return nil, err
			}
			if !strings.ContainsAny(text, ".eE") {
				text += ".0"
			}
			return json.RawMessage(text), nil
		}
	}
	return json.Marshal(token)
}

var errPolicyPrecision = errors.New("would lose precision when stored by the API")

// The API parses fractional/exponent tokens as binary64 and writes their
// shortest decimal form. Compare decimal values exactly, not two rounded
// floats. Accept 0.1 and 1e-1, reject values that would silently change.
// Plain integer tokens never pass through binary64.
func apiDecimal(text string) (string, error) {
	n, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return "", errPolicyPrecision
	}
	shortest := strconv.FormatFloat(n, 'g', -1, 64)
	if text == shortest {
		return shortest, nil
	}
	if n == 0 {
		// Avoid expanding an unbounded exponent for zero or underflow.
		mantissa, _, _ := strings.Cut(strings.ToLower(text), "e")
		if strings.Trim(mantissa, "-0.") != "" {
			return "", errPolicyPrecision
		}
		return shortest, nil
	}
	before, ok := new(big.Rat).SetString(text)
	after, valid := new(big.Rat).SetString(shortest)
	if !ok || !valid || before.Cmp(after) != 0 {
		return "", errPolicyPrecision
	}
	return shortest, nil
}

func checkMatchJSON(s string, scalar bool) string {
	key, err := policyJSONKey(s)
	if errors.Is(err, errPolicyPrecision) {
		return errPolicyPrecision.Error()
	}
	if err != nil || key == "null" {
		return "must be valid non-null JSON with finite numbers and unique object keys"
	}
	if scalar {
		if key[0] == '[' || key[0] == '{' {
			return "must be a JSON string, number or boolean"
		}
		if key[0] == '"' {
			var text string
			if json.Unmarshal([]byte(key), &text) != nil || utf8.RuneCountInString(text) > 1024 || strings.ContainsRune(text, 0) {
				return "must be at most 1024 characters without NUL"
			}
		}
	}
	return ""
}

func preserveJSON(raw json.Marshaler, prior types.String) (types.String, error) {
	b, err := raw.MarshalJSON()
	if err != nil {
		return types.StringNull(), err
	}
	key, err := policyJSONKey(string(b))
	if err != nil || key == "null" {
		return types.StringNull(), fmt.Errorf("invalid JSON matcher value")
	}
	if previous, err := policyJSONKey(prior.ValueString()); err == nil && key == previous {
		return prior, nil
	}
	return types.StringValue(key), nil
}

type mcpMatchEncoder interface {
	FromAnyMatch(policyview.AnyMatch) error
	FromIntMatch(policyview.IntMatch) error
	FromExactMatchInput(policyview.ExactMatchInput) error
	FromEnumMatch(policyview.EnumMatch) error
	FromNumberRangeMatch(policyview.NumberRangeMatch) error
	FromStringAllowListMatch(policyview.StringAllowListMatch) error
}

type mcpMatchDecoder interface {
	Discriminator() (string, error)
	AsExactMatchOutput() (policyview.ExactMatchOutput, error)
	AsEnumMatch() (policyview.EnumMatch, error)
	AsNumberRangeMatch() (policyview.NumberRangeMatch, error)
	AsStringAllowListMatch() (policyview.StringAllowListMatch, error)
}

// A prepared matcher closes over exactly one concrete, validated variant.
// The two generated input unions each supply their own From... methods.
type preparedMatcher func(mcpMatchEncoder) error

func (m mcpMatchFields) prepare(ctx context.Context, d *diag.Diagnostics) (preparedMatcher, error) {
	if err := m.validateShape(false); err != nil {
		return nil, err
	}
	switch m.Kind.ValueString() {
	case "any":
		return func(dst mcpMatchEncoder) error { return dst.FromAnyMatch(policyview.AnyMatch{}) }, nil
	case "int":
		return func(dst mcpMatchEncoder) error { return dst.FromIntMatch(policyview.IntMatch{}) }, nil
	case "exact":
		text := m.ValueJSON.ValueString()
		if msg := checkMatchJSON(text, false); msg != "" {
			return nil, fmt.Errorf("exact value %s", msg)
		}
		var value policyview.JsonValueInput
		if err := json.Unmarshal([]byte(text), &value); err != nil {
			return nil, err
		}
		variant := policyview.ExactMatchInput{Value: &value}
		return func(dst mcpMatchEncoder) error { return dst.FromExactMatchInput(variant) }, nil
	case "enum":
		var values []string
		d.Append(m.ValuesJSON.ElementsAs(ctx, &values, false)...)
		if len(values) == 0 || d.HasError() {
			return nil, fmt.Errorf("expected one or more enum values")
		}
		variant := policyview.EnumMatch{Values: make([]policyview.EnumMatch_Values_Item, len(values))}
		for i, v := range values {
			if msg := checkMatchJSON(v, true); msg != "" {
				return nil, fmt.Errorf("enum value %s", msg)
			}
			if err := json.Unmarshal([]byte(v), &variant.Values[i]); err != nil {
				return nil, err
			}
		}
		return func(dst mcpMatchEncoder) error { return dst.FromEnumMatch(variant) }, nil
	case "string_allow_list":
		var values []string
		d.Append(m.Values.ElementsAs(ctx, &values, false)...)
		if len(values) == 0 || d.HasError() {
			return nil, fmt.Errorf("expected one or more allowed strings")
		}
		ignore := m.IgnoreCase.ValueBool()
		variant := policyview.StringAllowListMatch{Values: values, IgnoreCase: &ignore}
		return func(dst mcpMatchEncoder) error { return dst.FromStringAllowListMatch(variant) }, nil
	case "number_range":
		variant, err := rangeVariant(m.Minimum, m.Maximum, m.IntegerOnly.ValueBool())
		if err != nil {
			return nil, err
		}
		return func(dst mcpMatchEncoder) error { return dst.FromNumberRangeMatch(variant) }, nil
	default:
		return nil, fmt.Errorf("unsupported MCP parameter matcher")
	}
}

func encodeMatcher(ctx context.Context, fields mcpMatchFields, dst mcpMatchEncoder, d *diag.Diagnostics) error {
	emit, err := fields.prepare(ctx, d)
	if err != nil {
		return err
	}
	return emit(dst)
}

// Use JSON codecs rather than the generated int/float32 accessors. Format
// integer bounds exactly; fractional bounds must survive the API round-trip.
func boundText(bound types.Number) ([]byte, error) {
	if bound.IsUnknown() || bound.IsNull() {
		return nil, fmt.Errorf("missing numeric bound")
	}
	n := bound.ValueBigFloat()
	if exp := n.MantExp(nil); exp > 1024 || exp < -1073 {
		return nil, fmt.Errorf("range bounds must be finite API numbers")
	}
	if n.IsInt() {
		return []byte(n.Text('f', 0)), nil
	}
	text, err := apiDecimal(n.Text('f', -1))
	if err != nil {
		return nil, err
	}
	roundTrip, _, err := big.ParseFloat(text, 10, n.Prec(), big.ToNearestEven)
	if err != nil || n.Cmp(roundTrip) != 0 {
		return nil, errPolicyPrecision
	}
	return []byte(text), nil
}

func rangeVariant(minimum, maximum types.Number, integerOnly bool) (policyview.NumberRangeMatch, error) {
	variant := policyview.NumberRangeMatch{IntegerOnly: &integerOnly}
	if minimum.IsNull() && maximum.IsNull() {
		return variant, fmt.Errorf("number_range needs a minimum or maximum")
	}
	if !minimum.IsNull() {
		b, err := boundText(minimum)
		if err != nil {
			return variant, fmt.Errorf("minimum %w", err)
		}
		if err := json.Unmarshal(b, &variant.Minimum); err != nil {
			return variant, err
		}
	}
	if !maximum.IsNull() {
		b, err := boundText(maximum)
		if err != nil {
			return variant, fmt.Errorf("maximum %w", err)
		}
		if err := json.Unmarshal(b, &variant.Maximum); err != nil {
			return variant, err
		}
	}
	if !minimum.IsNull() && !maximum.IsNull() && minimum.ValueBigFloat().Cmp(maximum.ValueBigFloat()) > 0 {
		return variant, fmt.Errorf("minimum must not exceed maximum")
	}
	return variant, nil
}

func readBound(raw json.Marshaler) (types.Number, error) {
	b, err := raw.MarshalJSON()
	if err != nil {
		return types.NumberNull(), err
	}
	v, _, err := big.ParseFloat(string(b), 10, 512, big.ToNearestEven)
	if err != nil || v.IsInf() {
		return types.NumberNull(), fmt.Errorf("invalid numeric bound")
	}
	return types.NumberValue(v), nil
}

func matchFromAPI(ctx context.Context, src mcpMatchDecoder, prior mcpMatchFields, d *diag.Diagnostics) (mcpMatchFields, error) {
	kind, err := src.Discriminator()
	if err != nil {
		return mcpMatchFields{}, err
	}
	m := mcpMatchFields{Kind: types.StringValue(kind), ValuesJSON: types.ListNull(types.StringType), Values: types.ListNull(types.StringType), IgnoreCase: types.BoolValue(false), IntegerOnly: types.BoolValue(false)}
	switch kind {
	case "any", "int":
	case "exact":
		ex, e := src.AsExactMatchOutput()
		if e != nil || ex.Value == nil {
			return m, fmt.Errorf("missing exact value")
		}
		m.ValueJSON, err = preserveJSON(ex.Value, prior.ValueJSON)
	case "enum":
		enum, e := src.AsEnumMatch()
		if e != nil {
			return m, e
		}
		values := make([]types.String, len(enum.Values))
		old := prior.ValuesJSON.Elements()
		for i, item := range enum.Values {
			previous := types.StringNull()
			if i < len(old) {
				previous = old[i].(types.String)
			}
			values[i], err = preserveJSON(item, previous)
			if err != nil {
				return m, err
			}
		}
		list, ds := types.ListValueFrom(ctx, types.StringType, values)
		d.Append(ds...)
		m.ValuesJSON = list
	case "string_allow_list":
		allow, e := src.AsStringAllowListMatch()
		if e != nil {
			return m, e
		}
		list, ds := types.ListValueFrom(ctx, types.StringType, allow.Values)
		d.Append(ds...)
		m.Values = list
		m.IgnoreCase = types.BoolValue(allow.IgnoreCase != nil && *allow.IgnoreCase)
	case "number_range":
		rng, e := src.AsNumberRangeMatch()
		if e != nil {
			return m, e
		}
		m.IntegerOnly = types.BoolValue(rng.IntegerOnly != nil && *rng.IntegerOnly)
		if rng.Minimum != nil {
			m.Minimum, err = readBound(rng.Minimum)
			if err != nil {
				return m, err
			}
		}
		if rng.Maximum != nil {
			m.Maximum, err = readBound(rng.Maximum)
		}
	default:
		return m, fmt.Errorf("unsupported MCP matcher %q; upgrade the provider", kind)
	}
	if err != nil {
		return m, err
	}
	return m, m.validateShape(false)
}
