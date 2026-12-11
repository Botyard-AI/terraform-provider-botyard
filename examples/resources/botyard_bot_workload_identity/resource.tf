# A self-hosted bot whose runtime runs on an EKS cluster. The runtime
# authenticates with the cluster's projected service-account token instead of
# an enrollment token, so there is nothing to mint, copy or rotate.
#
# Requirements: the organization must be on Botyard's self-hosted allowlist,
# and the provider's API key needs the Owner role.

data "aws_eks_cluster" "this" {
  name = "my-cluster"
}

resource "botyard_bot" "runtime" {
  name         = "EKS Runtime"
  hosting_type = "self_hosted"
  harness      = "botyard_native"
}

resource "botyard_bot_workload_identity" "runtime" {
  bot_slug = botyard_bot.runtime.slug

  # Compared exactly against the token's `iss` claim. EKS reports it in the
  # same form the tokens carry, so pass it through unchanged.
  issuer = data.aws_eks_cluster.this.identity[0].oidc[0].issuer

  # The Kubernetes service account the runtime runs as:
  # system:serviceaccount:<namespace>:<name>
  subject = "system:serviceaccount:botyard:botyard-runtime"

  # Optional. "botyard" is the default, and the audience the Botyard Helm
  # chart requests for its projected token.
  audience = "botyard"
}

# Hand the bot id to the Helm chart's workloadIdentity.botId.
output "bot_id" {
  value = botyard_bot_workload_identity.runtime.bot_id
}
