---
page_title: "Upgrading to v2"
description: |-
  Upgrade existing bot tool policies without replacing resources or losing rules.
---

# Upgrading to v2

This major version changes how `botyard_bot_tool_policy` and
`botyard_bot_mcp_tool_policy` read and write policies. It requires Botyard
2.0.1079 or later. On 2.0.1026 to 2.0.1078, an apply that both adds and
removes rules in a policy fails with HTTP 422. On older versions, the v2
provider cannot manage these resources at all. The v1 provider cannot manage
them on current versions, and there is no fallback to the old format.
`botyard_bot_tool_policy_settings` is separate and does not need migration.

## Before upgrading

- **Remove dependencies on `status` and `fit`.** The built-in policy's `status`
  and the MCP policy's `fit` are deprecated and become **null after refresh**.
  The API no longer supplies them. Expressions depending on them will change,
  including outputs, conditions and resource counts. Check these before
  applying: `enabled` reflects your switch, not whether a policy is effective
  or fits the current tool. There is no equivalent replacement attribute.
- Stop concurrent writers. Securely back up state and configuration. Plans
  and state contain policy values; do not put credentials in rules. Do not
  reuse a saved plan across the upgrade or downgrade a migrated state to v1.
- Keep existing HCL and resource addresses for the first plan. Do **not**
  remove policies from state, re-import managed resources or recreate them.

## Upgrade in place

Once the stable v2 provider is available, update your version constraint:

```hcl
terraform {
  required_providers {
    botyard = {
      source  = "Botyard-AI/botyard"
      version = ">= 2.0.0, < 3.0.0"
    }
  }
}
```

Run `terraform init -upgrade`, verify the selected version and checksums, and
review and commit `.terraform.lock.hcl`. Run `terraform plan -detailed-exitcode`.
Expect exit 0 for unchanged, representable policies without other drift. The
state upgrade itself makes no API calls. Refresh reads only bot-owned policies,
not inherited rules. A normal refresh does not save policies or increment their
revisions. Investigate exit 1 (error) or 2 (changes) before applying, especially
any replacement or deletion. Repeat the plan after any approved changes.

For **unmanaged** existing policies, import IDs remain `<bot_slug>/<tool>` and
`<bot_slug>/<mcp_server_id>/<tool_name>`. Use the server's original tool name,
not the bot-facing prefix. Changing an identity field replaces the policy.

## Choose one view per resource

Keep the original `send_email`, `sudo_exec`, `process_start` or MCP
`parameter_sets` inputs for policies they can express. Omitting the legacy
ask list preserves approvals from the same revision; `[]` explicitly clears
it. Other managed rules added outside Terraform must be added to configuration
if you want to keep them.

For richer policies, **replace** the legacy inputs (including `ask_rules` for
MCP) with `document` on the same resource. Keep `enabled` and `fallback` on the
resource. Copy all owned rules, including any previously unmanaged asks, in
order. The full view manages all three lists. A change of view may show an
in-place state update. An equivalent document needs no policy write. Check
that the next plan is empty. A policy containing labels, block rules or nested
conditions may require the full view even on import. Do not strip that content
just to make an older configuration apply.

```hcl
resource "botyard_bot_tool_policy" "mail" {
  bot_slug = "example"
  tool     = "send_email"
  enabled  = true
  fallback = "block"
  document = {
    controls = { checked_headers = ["to", "cc", "bcc"], max_recipients = 5 }
    block    = []
    ask      = []
    allow = [{
      when = [{
        path = [{ key = "address" }]
        test = { kind = "email", domains = ["example.org"] }
      }]
    }]
  }
}
```

MCP documents omit `controls`. To test a nested value, a rule can use
`path = [{ key = "filters" }, { index = 0 }, { key = "name" }]` and
`test = { kind = "string_in", values = ["public"] }`.
Each key is literal. Conditions in `when` are ANDed. Omit `quant` for the whole
value. Allow uses `all` for lists and `required` or `optional` for presence;
ask and block use `some` and `absent_fails` or `absent_holds`. Only exact
`value_json` and enum `values_json` leaves use JSON text to preserve types.
The server validates tool compatibility. The provider never rewrites content
the server refuses as weaker rules.

## Rule IDs

Every rule has an `id` that Botyard assigns. It is read-only: do not set it.
A rule keeps its ID when you edit it, reorder the list, move it between
`allow`, `ask` and `block`, or add or delete other rules around it. One apply
can add, remove, edit and reorder rules together.

- Changing **one** rule in a list counts as an edit, so it keeps its ID.
- Changing **several** rules in one list replaces them: Botyard removes the old
  rules and gives the new ones new IDs. Activity recorded for an old ID does not
  carry over.
- In `document`, a rule with a unique `label` is matched by that label, so
  labelled rules keep their IDs when you rewrite several at once.

If rules have the same tests or the same label, the provider may be unable to
tell which stored rule each one is. It then stops before saving and nothing
changes. **This error appears during apply, not in the plan.** Remove those
rules in one apply and add the ones you want in the next. In `document`, give
such rules distinct labels when you add them, to keep them apart later.

## Conflicts and recovery

Create expects no existing row. Update and delete check the observed revision.
A stale plan is not retried. Refresh and review a new plan before proceeding.
Destroy and identity replacement remove **the whole policy**, even previously
unmanaged ask rules. If a save cannot be confirmed, check the remote policy
before retrying: the write may have succeeded. For unreadable or unsupported
responses, keep state, check API compatibility and upgrade the provider as
needed. Never work around these errors with destroy and recreate.
