# A self-hosted bot's enrolled machines, whether its machine is connected now,
# and the host policy each machine reported enforcing.
data "botyard_bot_devices" "runner" {
  bot_slug = "eks-runner"
}

# Warn on every plan and apply unless the bot's machine is connected and an
# active device reports that it admits exec. The policy is reported by the
# machine itself and never verified; this checks the operator's setup, it is
# not a security control.
check "runner_connected_and_allows_exec" {
  assert {
    condition = data.botyard_bot_devices.runner.presence == "connected" && anytrue([
      for d in data.botyard_bot_devices.runner.devices :
      d.status == "active" && try(contains(d.reported_local_host_policy.enabled_operations, "exec"), false)
    ])
    error_message = "eks-runner is not connected, or its machine does not report exec as enabled."
  }
}
