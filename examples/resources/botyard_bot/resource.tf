# A bot's core identity. Creating this persists the bot's desired-state record
# and triggers provisioner reconciliation. The slug is derived from the name and
# is exported as a computed attribute.
resource "botyard_bot" "support" {
  name        = "Support Assistant"
  description = "Answers customer questions in the help center."

  # Hide skill and tool suggestions for this bot.
  suggestions_opt_out = true

  # Accept messages only from bots that are members of this bot. Other bots
  # can still reply once to a message this bot sent them with reply_to.
  inbound_bot_messaging = "member_bots"

  # Bots are protected from deletion and replacement by default. To destroy
  # or recreate this one, set deletion_protection = false and apply that on
  # its own first.
  # deletion_protection = false
}

# Hosted bots use the native runtime by default. Declare native_config for
# runtime-specific overrides; omitted fields keep their server defaults.
# A bot's model is derived from its LLM credential assignments, not this block.
resource "botyard_bot" "researcher" {
  name        = "Research Assistant"
  description = "Runs deep research tasks."

  native_config = {
    tool_search = {
      mode = "auto"
    }
  }

  # Changing compute overrides restarts the bot.
  resources = {
    cpu_limit    = "2"
    memory_limit = "4Gi"
  }
}

# A self-hosted native bot can request a host policy for its own machine.
# The platform stores the request; it is not applied until Botyard enables its
# requested-policy check, and until then the machine's local policy (the Helm
# chart's `hostPolicy` value) alone decides. Once the check is on, Botyard
# refuses a policy-gated host call the request does not enable, and a bot with
# no requested policy is refused every such call. It never covers a harness
# using the runtime's local relay on the same machine.
# Plan-time checks cover the API's schema and three daemon rules (browser owner,
# absolute paths, display match); the daemon checks more when it loads a policy.
# Remove `host_policy` (or set it to null) to clear it.
resource "botyard_bot" "workstation" {
  name         = "Workstation Assistant"
  hosting_type = "self_hosted"

  native_config = {
    host_policy = {
      service_owner = "native"
      enabled       = ["read", "write", "exec", "process_status", "service_status", "service_logs"]
      root          = "/srv/bot"

      browser = {
        executable = "/opt/google/chrome/chrome"
        helper = {
          node   = "/usr/bin/node"
          script = "/opt/botyard/browser-helper/index.js"
        }
      }
    }
  }
}

# Existing OpenClaw bots remain manageable after import. Keep their existing
# `config` block; do not change the immutable runtime merely to upgrade the
# provider. OpenClaw cannot be selected when creating a new bot.

# A bot created from a Bot Pack. The pack is installed when the bot is
# created; removing the `pack` block later uninstalls it and keeps the bot.
# `settings` and `connections` apply at creation only. Connection ids are the
# pack version's `pack_version_connection_id`s, as shown by the API's
# connections preview (`POST /v1/orgs/{org_id}/packs/connections/preview`).
data "botyard_pack_version" "crm" {
  slug = "crm-assistant"
}

resource "botyard_mcp_server" "crm" {
  # ... an org MCP server for the pack's CRM connection
}

resource "botyard_bot" "crm" {
  name = "CRM Assistant"

  pack = {
    pack_version_id = data.botyard_pack_version.crm.pack_version_id

    settings = [
      { path = "tool_search", choice = "custom", custom = { value = jsonencode({ mode = "auto" }) } },
    ]

    connections = [
      # Bind a Terraform-managed server...
      {
        pack_version_connection_id = "00000000-0000-0000-0000-000000000001"
        choice                     = "use_server"
        use_server                 = { mcp_server_id = botyard_mcp_server.crm.id }
      },
      # ...connect a new account with Runtime Vault references (not OAuth:
      # connect those in the app first, then use `use_server`)...
      {
        pack_version_connection_id = "00000000-0000-0000-0000-000000000002"
        choice                     = "create"
        create = {
          accept_metered = true
          setup = {
            kind            = "credential_form"
            credential_form = { vault_entry_refs = { api_key = "00000000-0000-0000-0000-0000000000aa" } }
          }
        }
      },
      # ...or leave one for later.
      {
        pack_version_connection_id = "00000000-0000-0000-0000-000000000003"
        choice                     = "leave_pending"
      },
    ]
  }
}

# Runtime placement (runtime_class, runtime_privilege_mode) and control-plane
# state are exported for reference.
output "support_bot_slug" {
  value = botyard_bot.support.slug
}

# ---------------------------------------------------------------------------
# A hosted-native bot.
#
# Native bots run on Botyard's own agent loop and are the default. The explicit
# hosting pair below is optional and pins the same new-bot selection: `hosting_type = "hosted"` + `harness =
# "botyard_native"`. Native bots use the
# `native_config` block — declaring both `config` and `native_config`, or
# pairing a block with the wrong harness, fails at plan time.
#
# `harness` and `hosting_type` are immutable: changing either forces a new bot.
resource "botyard_bot" "triage" {
  name        = "Triage Agent"
  description = "Triages inbound reports on the native runtime."

  hosting_type = "hosted"
  harness      = "botyard_native"

  # A native bot's instructions (its soul) live in its bot files, not here.
  # Manage them with botyard_bot_soul and content = file("${path.module}/SOUL.md").
  native_config = {
    tool_search = {
      mode                   = "auto"
      auto_threshold_percent = 40
    }

    # Declared, this block owns all three fields: one you leave out is reset
    # to the platform default.
    tool_images = {
      max_dimension_px = 1568
      default_detail   = "high"
    }

    # Memory budgets per conversation and per person. `balanced` (the default)
    # is the fleet rule; a knob left out uses the fleet default. `off` removes
    # the per-conversation and per-person caps and takes no knobs. Removing
    # this block resets the bot to `balanced` with the fleet defaults.
    resource_budgets = {
      mode                                = "balanced"
      conversation_memory_percent         = 30
      conversation_memory_ceiling_percent = 80
    }
  }
}

# The model a native bot runs on is NOT set on the bot: the platform derives it
# from the bot's LLM credential links, so you set it here and read it back from
# `native_config.model_name`.
resource "botyard_bot_credential_assignment" "triage" {
  bot_slug = botyard_bot.triage.slug

  credentials = [
    {
      credential_id = "cred_anthropic_primary"
      scope         = "llm"
      ordinal       = 0
      default_model = "claude-opus-4-8"
    },
  ]
}

resource "botyard_bot_skill_assignment" "triage" {
  bot_slug = botyard_bot.triage.slug

  skill_ids = [
    "b1a7c0de-0000-4000-8000-000000000001",
  ]
}

# Read-only projections of the platform-owned fields: the model comes from the
# credential assignment above, and the host policy is normalized by the API.
output "triage_model" {
  value = botyard_bot.triage.native_config.model_name
}

output "triage_host_policy" {
  value = botyard_bot.triage.native_config.host_policy_json
}
