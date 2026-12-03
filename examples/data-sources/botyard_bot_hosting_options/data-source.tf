# The (hosting_type, harness) combinations this organization may create bots with.
data "botyard_bot_hosting_options" "this" {}

locals {
  self_hosted_native_permitted = anytrue([
    for p in data.botyard_bot_hosting_options.this.pairs :
    p.hosting_type == "self_hosted" && p.harness == "botyard_native"
  ])
}

# Fail at plan time, with a clear message, when the organization cannot create
# a self-hosted native bot, instead of failing on apply.
resource "terraform_data" "require_self_hosted_native" {
  lifecycle {
    precondition {
      condition     = local.self_hosted_native_permitted
      error_message = "This organization may not create self_hosted botyard_native bots."
    }
  }
}
