# The bot must already have this server tool. The server listing must match
# the parameter names and types below. A matching ask takes priority.
resource "botyard_bot_mcp_tool_policy" "search" {
  bot_slug      = botyard_bot.assistant.slug
  mcp_server_id = botyard_mcp_server.search.id
  tool_name     = "search"
  fallback      = "block"

  parameter_sets = [{
    parameters = [
      { name = "query", match = { kind = "any" } },
      { name = "limit", required = false, match = { kind = "number_range", minimum = 1, maximum = 20, integer_only = true } },
      { name = "scope", match = { kind = "string_allow_list", values = ["public", "internal"] } },
    ]
  }]

  # Omit ask_rules to preserve remote asks. Use [] to clear them.
  ask_rules = [{
    when = [{ name = "scope", match = { kind = "exact", value_json = jsonencode("internal") } }]
  }]
}
