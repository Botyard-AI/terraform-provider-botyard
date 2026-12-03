# A self-hosted bot's enrolled machines, whether its machine is connected now,
# and the host policy each machine reported enforcing.
data "botyard_bot_devices" "runner" {
  bot_slug = "eks-runner"
}

# Warn on every plan and apply unless two independent observations both hold:
# the bot's machine is connected now, and some active device last reported exec
# as enabled. They are separate reads and need not be the same machine: a device
# replaced between them can satisfy both. The policy is reported by the machine
# itself and never verified. This checks the operator's setup; it is not a
# security control and does not prove which machine runs the bot's turns.
check "runner_connected_and_a_device_reports_exec" {
  assert {
    condition = data.botyard_bot_devices.runner.presence == "connected" && anytrue([
      for d in data.botyard_bot_devices.runner.devices :
      d.status == "active" && try(contains(d.reported_local_host_policy.enabled_operations, "exec"), false)
    ])
    error_message = "eks-runner's machine is not connected, or no active device reports exec as enabled."
  }
}
