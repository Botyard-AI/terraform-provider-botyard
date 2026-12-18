package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// deferredObjects distinguishes a deferred decision from a real removal
// when checking which native settings will be left in place.
type deferredObjects struct {
	nativeConfig bool
	hostPolicy   bool
}

// The CRUD models use pointers for optional objects. They cannot represent
// an unknown object. Decode a read-only view for validation and plan checks,
// deferring just those objects, not known siblings or individual leaf values.
// Never write this view back: the real plan must retain the unknowns and the
// apply and state decoders must stay strict.
func readPlanningInputs[T BotResourceModel | McpServerResourceModel](ctx context.Context, input tfsdk.Config, target *T, diags *diag.Diagnostics) deferredObjects {
	var deferred deferredObjects
	if input.Raw.IsFullyKnown() {
		diags.Append(input.Get(ctx, target)...)
		return deferred
	}
	raw, err := tftypes.Transform(input.Raw, func(p *tftypes.AttributePath, v tftypes.Value) (tftypes.Value, error) {
		if v.IsKnown() {
			return v, nil
		}
		if _, object := v.Type().(tftypes.Object); !object {
			return v, nil
		}
		steps := p.Steps()
		if len(steps) == 0 {
			return v, nil
		}
		switch steps[0] {
		case tftypes.AttributeName("resources"):
			// Both bots and container servers use the same optional object.
		case tftypes.AttributeName("native_config"):
			if len(steps) == 1 {
				deferred.nativeConfig = true
			}
			if len(steps) == 2 && steps[1] == tftypes.AttributeName("host_policy") {
				deferred.hostPolicy = true
			}
		default:
			return v, nil
		}
		return tftypes.NewValue(v.Type(), nil), nil
	})
	if err != nil {
		diags.AddError("Error reading nested inputs", err.Error())
		return deferred
	}
	input.Raw = raw
	diags.Append(input.Get(ctx, target)...)
	return deferred
}
