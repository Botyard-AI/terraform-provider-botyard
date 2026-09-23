# Terraform Provider for Botyard

[Botyard](https://botyard.io) is a platform for running shared, governed AI
agents ("bots") that belong to the company rather than to one person's laptop.
This provider lets you declare a supported set of Botyard resources in Terraform.
Platform documentation lives at [docs.botyard.io](https://docs.botyard.io); the
[Manage Botyard with Terraform](https://docs.botyard.io/docs/terraform) guide
walks through a first configuration.

- Terraform Registry: [`Botyard-AI/botyard`](https://registry.terraform.io/providers/Botyard-AI/botyard/latest)
- Botyard: [botyard.io](https://botyard.io)
- Docs: [docs.botyard.io](https://docs.botyard.io)

> **Status: early, in active development.** New resources are added
> incrementally. Anything not in the list below is managed in the Botyard app or
> API, not through Terraform.

### Supported resources

| Resource | Manages | Concept docs |
| --- | --- | --- |
| `botyard_bot_soul` | A native bot's complete soul (instructions), hosted or self-hosted, with non-destructive removal | — |
| `botyard_bot` | A bot's identity and configuration overrides | [Getting started](https://docs.botyard.io/docs/getting-started) |
| `botyard_bot_credential_assignment` | Which organization credentials a bot uses, per scope | [Provider credentials](https://docs.botyard.io/docs/provider-credentials) |
| `botyard_bot_skill_assignment` | Which skills are assigned to a bot | — |
| `botyard_bot_tool_assignment` | Which tools are assigned to a bot | — |
| `botyard_bot_tool_policy` | Which `send_email`, `sudo_exec` and `process_start` calls a bot may make (Enterprise) | — |
| `botyard_bot_mcp_tool_policy` | Allowed parameter sets and approval rules for one MCP server tool on a bot | — |
| `botyard_bot_tool_policy_settings` | Whether a bot may request MCP tool policy changes for human approval | — |
| `botyard_bot_workload_identity` | An OIDC workload identity (issuer, subject, audience) a self-hosted bot's runtime authenticates with instead of an enrolled device | — |
| `botyard_skill` | An organization skill and its files | — |
| `botyard_skill_import` | A skill imported from a GitHub repository, pinned to a commit | — |
| `botyard_mcp_server` | An organization MCP server | [MCP setup templates](https://docs.botyard.io/docs/mcp-setup-templates) |
| `botyard_mcp_server_member` | One member of an MCP server's member list | [MCP setup templates](https://docs.botyard.io/docs/mcp-setup-templates) |
| `botyard_vault_secret` | A Runtime Vault secret and its access rules | [Runtime Vault](https://docs.botyard.io/docs/runtime-vault) |

Data sources: `botyard_bot`, `botyard_bot_template`, `botyard_bot_templates`,
`botyard_credentials`, `botyard_mcp_servers`, `botyard_skill`, `botyard_skills`,
`botyard_tool`, `botyard_tools`.

Reference documentation is generated for the Terraform Registry and lives in
[`docs/`](./docs); runnable examples are in [`examples/`](./examples).
[`examples/quickstart`](./examples/quickstart/main.tf) is a runnable
configuration that creates a bot, a skill, the assignment between them and a
Runtime Vault secret, and removes them again on `terraform destroy`.

## Upgrading bot tool policies

Read the [v2 upgrade guide](./docs/guides/upgrading-to-v2.md) before upgrading.
The typed API no longer returns `status` or `fit`. Keep existing addresses and
review the first plan with unchanged rule inputs.

## Usage

```hcl
terraform {
  required_providers {
    botyard = {
      source = "Botyard-AI/botyard"
    }
  }
}

provider "botyard" {
  # endpoint defaults to https://api.botyard.io
  # api_key and org_id are best supplied via environment variables:
  #   BOTYARD_API_KEY, BOTYARD_ORG_ID, BOTYARD_ENDPOINT
}

data "botyard_bot" "example" {
  slug = "my-bot"
}

# A container-image MCP server (Botyard runs it as a pod):
resource "botyard_mcp_server" "search" {
  runtime_kind = "container_image"
  name         = "Web Search"
  image        = "ghcr.io/example/search-mcp:1.2.0"
  port         = 8080
  env_secret_refs = {
    SEARCH_API_KEY = "search.api_key" # vault key-path pointer, not the value
  }
}

# A managed-remote MCP server (Botyard proxies to a vendor endpoint):
resource "botyard_mcp_server" "vendor" {
  runtime_kind = "managed_remote"
  name         = "Vendor MCP"
  endpoint_url = "https://mcp.vendor.example.com"
}

output "bot_id" {
  value = data.botyard_bot.example.id
}
```

### Bot runtimes and upgrades

New hosted `botyard_bot` resources use the Botyard native runtime by default.
Use `native_config` for native configuration. OpenClaw remains supported for
existing or imported bots, including their `config` updates, but cannot be used
for new bots. Upgrading the provider does not change an existing bot's runtime
when `harness` and `hosting_type` are omitted; do not replace a legacy bot to
upgrade. Replacement of an existing OpenClaw bot is refused at plan time,
including immutable-attribute changes, `lifecycle.replace_triggered_by` and
`create_before_destroy`. Ordinary bot updates remain supported.

### Deletion protection

**Every `botyard_bot` is protected from deletion by default.** While the saved
`deletion_protection` is `true` (the default), the provider refuses any plan
that would destroy the bot, before anything is deleted: `terraform destroy`,
removing the resource block, and replacement forced by a change to `name`,
`hosting_type` or `harness`, by `-replace` or by `replace_triggered_by`.
Imported bots, and state written by earlier provider versions, are protected
too.

A **tainted** bot is refused at apply time, not plan time: Terraform hides a
tainted object's saved state from the provider while it plans, so the plan
shows a replacement and the apply then fails when it tries to delete the
original. With the default ordering nothing is created or deleted. With
`lifecycle { create_before_destroy = true }` the replacement bot is created
before the refusal, and the original stays in state as a deposed object.
Neither bot is deleted; decide which one to keep, then delete the other in the
Botyard app or stop managing it with a `removed` block
(`lifecycle { destroy = false }`) and re-import the one you keep.

For an intentional deletion or replacement, set `deletion_protection = false`
and **apply that change on its own first**. Then run the destroy, removal or
replacement as a separate operation. The check reads saved state, so setting the
flag in the same run as the destroy cannot unlock it. If the resource is
tainted, first verify that the existing bot is intact and run `terraform
untaint` before applying the change. A change to `deletion_protection` alone is
saved to state without calling the Botyard API, so no failed or unexpected API
response can leave the bot unprotected. Turning it off together with any other
change to the same bot is refused at plan time: apply the other changes first
with protection still on, or the opt-out first on its own. A bot whose saved
`harness` is missing or unrecognized is never deleted or replaced, even with
`deletion_protection = false`: refresh it with a provider version that
recognizes its runtime first. Setting `deletion_protection = true`, or
removing it, and applying restores protection. To stop managing a bot without
deleting it, use a `removed` block with `lifecycle { destroy = false }`, or
`terraform state rm`.

The flag is provider-only and never sent to the API. Turning it off does not
make OpenClaw bots replaceable or allow creating new ones. `prevent_destroy` may
still be used as additional Terraform configuration protection.

External self-hosted profiles remain separate from the hosted default.

### Authentication

The provider authenticates with an **organization-scoped Botyard API key**
(`byk_...`), created by an org owner. Configure it via the `api_key` provider
attribute or, preferably, the `BOTYARD_API_KEY` environment variable so the key
never lands in Terraform configuration or state. Every resource is scoped to the
organization set in `org_id` (or `BOTYARD_ORG_ID`).

| Setting    | Attribute  | Environment variable | Default                    |
| ---------- | ---------- | -------------------- | -------------------------- |
| API base   | `endpoint` | `BOTYARD_ENDPOINT`   | `https://api.botyard.io`   |
| API key    | `api_key`  | `BOTYARD_API_KEY`    | —                          |
| Org ID     | `org_id`   | `BOTYARD_ORG_ID`     | —                          |

## Development

Requires Go (see `go.mod`), plus `python3` and `node`/`npx` to regenerate the
API client.

```sh
make build      # compile
make test       # unit tests (hermetic)
make fmtcheck   # gofmt check
make vet        # go vet
make docs       # regenerate docs/ from schema + examples (tfplugindocs)
make testacc    # acceptance tests (needs a reachable API; see below)
```

### Documentation

Registry documentation in `docs/` is generated from the provider schema and the
`examples/` directory with
[`tfplugindocs`](https://github.com/hashicorp/terraform-plugin-docs). After
changing a schema `MarkdownDescription` or an example, regenerate and commit:

```sh
make docs       # regenerate docs/
make docs-check # regenerate and fail if docs/ drifted (mirrors CI)
```

CI runs the same drift check, so stale docs fail the build. Requires a
`terraform` binary on `PATH` (or `tfplugindocs` will download one).

### Generated API client

`internal/client/botyard.gen.go` is generated from the vendored public Botyard
OpenAPI spec (`internal/client/openapi.json`) — do not edit it by hand.

```sh
make sync-spec BOTYARD_MONOREPO=~/src/botyard   # refresh the vendored spec
make generate                                   # regenerate the client
```

The generation pipeline (`scripts/generate-client.sh`) normalizes the FastAPI
OpenAPI **3.1** spec to a form oapi-codegen accepts: it fixes 3.1 constructs,
prunes the spec to the covered operation tags, down-converts 3.1 → 3.0, and runs
oapi-codegen. Client coverage grows by widening `KEEP_TAGS` in that script as
resources are added.

### Changelog

User-visible changes are recorded in [`CHANGELOG.md`](./CHANGELOG.md)
([Keep a Changelog](https://keepachangelog.com/en/1.1.0/) format). A PR that
changes provider behaviour adds an entry under `## [Unreleased]` (CI warns, but
does not fail, when a PR changes `internal/` without one). The release workflow
publishes each version's section as the GitHub release notes; see
[`RELEASING.md`](./RELEASING.md#changelog).

### Acceptance tests

Acceptance tests (`TF_ACC=1`) run real `terraform apply/plan/destroy` against a
Botyard API. The recommended setup is a hermetic local API + Postgres stack (no
Kubernetes required — bot records are created without a live provisioner). The
full harness lands in a follow-up task.
For the separately authorized bot-policy upgrade exercise, follow the
[isolated acceptance checklist](testing/policy-upgrade.md).

## Releasing

The provider is published to the Terraform Registry as `Botyard-AI/botyard`.
Releases are cut manually, and the release notes come from `CHANGELOG.md`. See [`RELEASING.md`](./RELEASING.md)
for how to cut the next (bump-based) release, plus the one-time Registry
onboarding — already complete — retained for verification and recovery.

## License

[MPL-2.0](./LICENSE).
