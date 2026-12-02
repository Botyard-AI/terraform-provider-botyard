# Email: the bot may write to anyone at acme.com (and its subdomains), to the
# organization's own members, and to one partner address. Anything else waits
# for a person to approve it.
resource "botyard_bot_tool_policy" "email" {
  bot_slug = botyard_bot.assistant.slug
  tool     = "send_email"
  fallback = "ask"

  send_email = {
    allow_org_members              = true
    allowed_domains_and_subdomains = ["acme.com"]
    allowed_addresses              = ["jane@partner.io"]
    max_recipients                 = 10
  }
}

# Root commands: restart or inspect services, read one unit's journal, and
# install only nginx packages. Everything else is refused.
resource "botyard_bot_tool_policy" "sudo" {
  bot_slug = botyard_bot.assistant.slug
  tool     = "sudo_exec"
  fallback = "block"

  sudo_exec = {
    commands = [
      {
        program         = "systemctl"
        args            = { kind = "subcommand", subcommands = ["restart", "status"] }
        forbidden_flags = ["--force"]
      },
      {
        program = "/usr/bin/journalctl"
        args    = { kind = "exact", values = ["-u", "nginx", "--no-pager"] }
      },
      {
        program = "apt-get"
        args    = { kind = "subcommand", subcommands = ["install"], then_glob = "nginx*" }
      },
    ]
  }
}

# Processes on a native bot: git and make only, no shell mode, and one
# environment variable a call may set.
resource "botyard_bot_tool_policy" "processes" {
  bot_slug = botyard_bot.assistant.slug
  tool     = "process_start"
  fallback = "block"

  process_start = {
    programs          = ["/usr/bin/git", "/usr/bin/make"]
    allowed_env_names = ["GITHUB_TOKEN"]
  }
}
