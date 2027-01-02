# A skill that follows a branch. Botyard updates it when the branch changes, and
# the bots that use it get the new version. No apply is needed.
resource "botyard_skill_import" "deploy" {
  source = "acme/agent-skills/deploy#main"
}

resource "botyard_bot_skill_assignment" "deploy" {
  bot_slug  = "release-bot"
  skill_ids = [botyard_skill_import.deploy.id]
}

# A skill kept at one commit. Botyard never moves it. Changing the `#ref` updates
# the skill in place: it keeps its id, so bot assignments survive.
resource "botyard_skill_import" "pinned" {
  source = "acme/agent-skills/release-notes#41bbe19d3f0c5a7e8b2d6c9f1e4a7b0d3c6f9e2a"
}

# A named skill in a repository, imported under a different catalogue name to
# avoid a collision with an existing skill. Changing `name` re-imports.
resource "botyard_skill_import" "review" {
  source = "acme/agent-skills@code-review#v2"
  name   = "Code Review (upstream)"
}

# Private repositories need no credential here. The provider's API key must
# belong to an actor holding `skill:private_source.create`, and the org must
# have a GitHub integration connected.
resource "botyard_skill_import" "internal" {
  source = "acme/private-skills/oncall#2026.09"
}

# `force = true` is needed for one apply in two cases, and should be removed
# again afterwards:
#   - `source` moves to a different repository, path or skill name, or drops
#     its `#ref`;
#   - the skill has no source, because it was written in Botyard and adopted
#     with `terraform import`. Its content is replaced by the source's.
# Changing only the `#ref` never needs it.
resource "botyard_skill_import" "triage" {
  source = "acme/agent-skills/triage#v3"
  force  = true
}

output "deploy_commit" {
  value = botyard_skill_import.deploy.commit_sha
}
