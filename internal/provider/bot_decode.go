package provider

import (
	"fmt"

	"github.com/Botyard-AI/terraform-provider-botyard/internal/client"
	"github.com/hashicorp/terraform-plugin-framework/diag"
)

// decodeBotResponse decodes a bot endpoint's raw response body (the typed
// JSON200/JSON201 of the harness union carry nothing readable; see
// client.DecodeBot). Any harness decodes, including one this provider does not
// model. On failure it records a diagnostic naming the action and returns
// ok=false.
func decodeBotResponse(body []byte, action string, diags *diag.Diagnostics) (*client.Bot, bool) {
	bot, err := client.DecodeBot(body)
	if err != nil {
		diags.AddError("Unreadable bot response",
			fmt.Sprintf("%s returned a bot the provider could not decode: %s", action, err))
		return nil, false
	}
	return bot, true
}
