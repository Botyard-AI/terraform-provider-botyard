package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
)

type mcpMatch struct {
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
		if strings.ContainsAny(v.String(), ".eE") {
			n, err := v.Float64()
			if err != nil {
				return nil, fmt.Errorf("number must be finite")
			}
			text := strconv.FormatFloat(n, 'g', -1, 64)
			if !strings.ContainsAny(text, ".eE") {
				text += ".0"
			}
			return json.RawMessage(text), nil
		}
	}
	return json.Marshal(token)
}

func checkMatchJSON(s string, scalar bool) string {
	key, err := policyJSONKey(s)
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
	FromAnyMatch(client.AnyMatch) error
	FromIntMatch(client.IntMatch) error
	FromExactMatchInput(client.ExactMatchInput) error
	FromEnumMatch(client.EnumMatch) error
	FromNumberRangeMatch(client.NumberRangeMatch) error
	FromStringAllowListMatch(client.StringAllowListMatch) error
}

type mcpMatchDecoder interface {
	Discriminator() (string, error)
	AsExactMatchOutput() (client.ExactMatchOutput, error)
	AsEnumMatch() (client.EnumMatch, error)
	AsNumberRangeMatch() (client.NumberRangeMatch, error)
	AsStringAllowListMatch() (client.StringAllowListMatch, error)
}

func (m mcpMatch) encode(ctx context.Context, dst mcpMatchEncoder, d *diag.Diagnostics) error {
	if err := m.validate(); err != nil {
		return err
	}
	switch m.Kind.ValueString() {
	case "any":
		return dst.FromAnyMatch(client.AnyMatch{})
	case "int":
		return dst.FromIntMatch(client.IntMatch{})
	case "exact":
		var value client.JsonValueInput
		text := m.ValueJSON.ValueString()
		if msg := checkMatchJSON(text, false); msg != "" {
			return fmt.Errorf("exact value %s", msg)
		}
		if err := json.Unmarshal([]byte(text), &value); err != nil {
			return err
		}
		return dst.FromExactMatchInput(client.ExactMatchInput{Value: &value})
	case "enum":
		var values []string
		d.Append(m.ValuesJSON.ElementsAs(ctx, &values, false)...)
		items := make([]client.EnumMatch_Values_Item, len(values))
		for i, v := range values {
			if msg := checkMatchJSON(v, true); msg != "" {
				return fmt.Errorf("enum value %s", msg)
			}
			if err := json.Unmarshal([]byte(v), &items[i]); err != nil {
				return err
			}
		}
		return dst.FromEnumMatch(client.EnumMatch{Values: items})
	case "string_allow_list":
		var values []string
		d.Append(m.Values.ElementsAs(ctx, &values, false)...)
		ignore := m.IgnoreCase.ValueBool()
		return dst.FromStringAllowListMatch(client.StringAllowListMatch{Values: values, IgnoreCase: &ignore})
	case "number_range":
		only := m.IntegerOnly.ValueBool()
		rng := client.NumberRangeMatch{IntegerOnly: &only}
		if !m.Minimum.IsNull() {
			if err := json.Unmarshal(numberText(m.Minimum), &rng.Minimum); err != nil {
				return err
			}
		}
		if !m.Maximum.IsNull() {
			if err := json.Unmarshal(numberText(m.Maximum), &rng.Maximum); err != nil {
				return err
			}
		}
		return dst.FromNumberRangeMatch(rng)
	default:
		return fmt.Errorf("unsupported MCP parameter matcher")
	}
}

// Generated numeric unions offer int and float32 accessors. Use their JSON
// codecs instead to avoid narrowing Terraform numbers on the wire.
func numberText(n types.Number) []byte { return []byte(n.ValueBigFloat().Text('f', -1)) }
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

func matchFromAPI(ctx context.Context, src mcpMatchDecoder, prior mcpMatch, d *diag.Diagnostics) (mcpMatch, error) {
	kind, err := src.Discriminator()
	if err != nil {
		return mcpMatch{}, err
	}
	m := mcpMatch{Kind: types.StringValue(kind), ValuesJSON: types.ListNull(types.StringType), Values: types.ListNull(types.StringType), IgnoreCase: types.BoolValue(false), IntegerOnly: types.BoolValue(false)}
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
	return m, m.validate()
}
