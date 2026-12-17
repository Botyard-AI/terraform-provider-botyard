# A person must still approve each request. To turn requests off, change this
# to false and apply before removing the resource. Destroy only forgets it.
resource "botyard_bot_tool_policy_settings" "assistant" {
  bot_slug                = botyard_bot.assistant.slug
  policy_requests_enabled = true
}
