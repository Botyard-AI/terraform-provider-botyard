# Email: the bot may write to anyone at acme.com (and its subdomains), to the
# organization's own members, and to one partner address. Anything else waits
# for a person to approve it. The finance mailbox always asks, even though
# its domain is allowed. Set ask_rules = [] to clear; omit to preserve.
resource "botyard_bot_tool_policy" "email" {
  bot_slug = botyard_bot.assistant.slug
  tool     = "send_email"
  fallback = "ask"

  send_email = {
    allow_org_members              = true
    allowed_domains_and_subdomains = ["acme.com"]
    allowed_addresses              = ["jane@partner.io"]
    ask_rules                      = [{ kind = "address", address = "finance@acme.com" }]
    max_recipients                 = 10
  }
}

# Root commands: ask before restarts, allow status, read one unit's journal, and
# install only nginx packages. Everything else is refused.
resource "botyard_bot_tool_policy" "sudo" {
  bot_slug = botyard_bot.assistant.slug
  tool     = "sudo_exec"
  fallback = "block"

  sudo_exec = {
    ask_commands = [{ program = "systemctl", args = { kind = "subcommand", subcommands = ["restart"] } }]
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
    ask_programs      = ["make"] # Ask even for the allowed path below.
    programs          = ["/usr/bin/git", "/usr/bin/make"]
    allowed_env_names = ["GITHUB_TOKEN"]
  }
}
