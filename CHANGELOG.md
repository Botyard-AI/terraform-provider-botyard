# Changelog

All notable changes to the Botyard Terraform provider are recorded here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

The release workflow publishes each version's section below as the body of its
GitHub release, and fails before tagging if the section is missing or empty. See
[RELEASING.md](RELEASING.md#changelog) for how entries move from `Unreleased` into
a version.

## [Unreleased]

## [2.1.0] - 2027-01-02

### Added

- `botyard_skill_import` manages a skill imported from a GitHub repository. Botyard keeps the skill up to date with the branch or tag in `source`, and a plan does not report that as a change. Pin a commit to keep the skill as it is. Changing the `#ref` updates the skill in place, so bot assignments are kept. Pointing it at a different source requires `force = true`. Private repositories work when the organization has a GitHub connection and the API key's role includes `skill:private_source.create`, but Botyard does not update their skills automatically yet. **Requires Botyard 2.0.1709 or later.** (#25)
- The `botyard_skill` data source exposes `source` (repository, path, ref and commit) for a skill imported from GitHub, and `botyard_skills` exposes `source_kind`. (#88)

### Changed

- `botyard_skill` refuses a skill imported from a repository and points to `botyard_skill_import`. Botyard no longer accepts edits to such a skill's files or summary. Skills created by `botyard_skill` are not affected. (#88)

## [2.0.0] - 2026-12-24

### Changed

- **Breaking (major version):** `botyard_bot_tool_policy` and `botyard_bot_mcp_tool_policy` require Botyard 2.0.1079 or later. Existing addresses, import IDs and legacy rule inputs remain supported. Both resources also accept an ordered `document`, and one apply can add and remove rules. Deletes now check the observed revision. Follow the [v2 upgrade guide](https://registry.terraform.io/providers/Botyard-AI/botyard/latest/docs/guides/upgrading-to-v2). (#85, #86)
- The vendored API spec and generated client are re-synced from the Botyard API. (#85)

### Deprecated

- Built-in `status` and MCP `fit` become `null` after refresh. Expressions depending on them will change, so check them before upgrading. (#85)

### Fixed

- Validation and planning now accept unknown `botyard_skill.files`, `botyard_bot.resources`, `botyard_bot.native_config` and `botyard_mcp_server.resources` from module inputs and `for_each` expressions. Known values are still validated. (#83)

## [1.3.0] - 2026-12-18

### Added

- `botyard_bot_mcp_tool_policy` manages allowed parameter sets and approval rules for one MCP server tool on a bot. Decimal matchers that would lose precision are rejected before saving. (#82)
- `botyard_bot_tool_policy_settings` manages policy requests. Destroy leaves the current setting unchanged; apply `policy_requests_enabled = false` before removal to disable requests. (#82)

## [1.2.0] - 2026-12-17

### Added

- `botyard_bot_tool_policy` supports `send_email.ask_rules`, `sudo_exec.ask_commands`, `process_start.ask_programs` and `fallback = "allow"`. An omitted ask list is read but not written; `[]` clears it. Destroy and replacement still remove the whole policy. Requires an API with conditional ask rules. The vendored OpenAPI document and generated client are refreshed. (#80)

## [1.1.0] - 2026-12-16

### Added

- `botyard_bot`: `native_config.resource_budgets` sets how a native bot's daemon caps memory per conversation and per person. `mode` is `balanced` (the default: the fleet rule, which scales with the machine) or `off` (no per-conversation or per-person cap; the bot's session limit and the daemon's reserve still apply). In `balanced` mode four optional knobs tune the rule: `conversation_memory_percent`, `conversation_memory_target_mib`, `conversation_memory_ceiling_percent` and `user_memory_percent`. The setting applies from the bot's next message, without a restart. Once the block is declared it owns every knob: a knob left out is sent as null, which resets it to the fleet default. Removing `resource_budgets` while keeping `native_config` resets the bot to `balanced` with the fleet defaults, so a bot set to `off` does not stay off once the configuration stops saying so. Removing the whole `native_config` block leaves the last applied budgets in place, with a plan warning. These rules fail at plan time: any knob with `mode = "off"`, a ceiling below the conversation percent when both are set, a percent outside 1-100, a target outside 1024-1048576 MiB, and an unknown `mode` (the vocabulary is generated from the vendored spec). Two rules stay with the API and fail at apply time with its 422: the ceiling compared with a fleet default when one of the two is unset, and a target above the bot's pod memory. Only the bot's owner can change the budgets; a bot cannot change its own. **Requires a Botyard API release with resource budgets.** (#78)
- The vendored API spec and generated client are re-synced from the Botyard API. (#78)

## [1.0.0] - 2026-12-14

### Added

- `botyard_bot_workload_identity` registers an OIDC workload identity for a self-hosted bot: an exact `issuer`, `subject` and `audience` (default `botyard`) whose tokens the bot's runtime exchanges for a session instead of enrolling a device. On EKS, pass `aws_eks_cluster.<name>.identity[0].oidc[0].issuer` and the runtime's service account (`system:serviceaccount:<namespace>:<name>`); `bot_id` is exported for the Helm chart's `workloadIdentity.botId`. One identity per resource, at most 4 active per bot. The API has no update, so every argument forces replacement, and destroy revokes the identity. An identity revoked outside Terraform is dropped on refresh and registered again on apply. Import by `workload_identity_id`. A bot that already has an enrolled device is refused with a diagnostic to revoke the device first. Botyard checks the issuer's OIDC discovery document and signing keys on create, so an issuer that is mistyped or not publicly reachable fails at apply with a diagnostic on `issuer`. Requires an organization on Botyard's self-hosted allowlist, a self-hosted Botyard-native bot, a user's API key with the Owner role (Botyard refuses bot principals), and a Botyard API that serves workload identities. No secret is stored in state. (#73)
- `botyard_bot_devices` reads a self-hosted bot's enrolled machines: each device's status, reported custody tier, `enrolled_at`, `last_seen_at` and `revoked_at`, and the local host policy its runtime reported enforcing (`service_owner`, `enabled_operations`, `file_root`, `allow_sudo`, `sudo_executables`, and more) as typed attributes. It also reads the bot's `presence` (`connected`, `held`, `offline` or `unknown`; null when presence does not apply, which is any bot other than a self-hosted `botyard_native` one, including a self-hosted Claude Code bot), so a `check` block can warn when the machine is not connected or no active device reports `exec`. Presence and the device list are two independent reads and need not describe the same machine. Everything a device reports about itself is read-only and never verified. The provider does not mint enrollment tokens or revoke devices. `botyard_bot_hosting_options` reads the `(hosting_type, harness)` combinations the organization may create bots with, and the default, so a configuration can fail at plan time when `self_hosted` with `botyard_native` is not permitted. (#67)
- `botyard_bot`: `native_config.host_policy` sets the host policy a self-hosted native bot requests from its machine (`service_owner`, `enabled`, `root`, `allow_sudo`, `sudo_executables`, `child_oom_score_adj` and the daemon-owned `browser` with its `helper` and `view`), as typed attributes. The platform stores the request as given. **It is not applied until Botyard enables its requested-policy check**; until then, setting or clearing `host_policy` grants or takes away nothing, and the machine's local policy (the Helm chart's `hostPolicy`) alone decides. Once the check is on, Botyard's runtime gateway refuses a policy-gated host call to a self-hosted Botyard-native runtime that the request does not enable, and a bot with no stored `host_policy` is refused every such call. The request only narrows: the local policy must allow the call too. The important-marker, runtime-busy and runtime-maintenance operations never consult either policy, and a same-machine harness using the runtime's local relay is not covered. `root`, `child_oom_score_adj` and the browser's paths are stored but not compared, and once the check is on a non-empty `sudo_executables` admits only absolute paths. The policy is written whole: removing `host_policy`, or setting it to null, clears it, while removing the whole `native_config` block leaves it in place (with a plan warning). Values are checked at plan time against the API's vocabulary, which is generated from the vendored spec, along with three browser rules of the daemon's policy format (a browser requires `service_owner = "native"`, its paths must be absolute, and `browser.display` must match the view's display). The daemon checks more when it loads a policy (for example display syntax), so these checks catch known mistakes early but do not guarantee the daemon accepts the request. Declaring `host_policy` on a hosted bot is a plan-time error: the platform owns that policy, and `host_policy_json` stays the read-only view of it on every bot. Importing a self-hosted bot carries its stored policy into state without taking it over: a configuration that leaves `host_policy` undeclared keeps it on the bot (with a plan warning) until Terraform has written a policy of its own. (#71)
- `botyard_bot`: `inbound_bot_messaging` sets who can message the bot: `any_bot` (every bot in the organization, the default) or `member_bots` (only bots added as members of this bot). It covers bots only; people are governed by `access`. With `member_bots`, any other bot may still reply once into a conversation where this bot asked it to answer (`reply_to`). Omitting the attribute reads the setting and leaves it alone; declaring it writes it only when the bot holds a different value, so a change made in the Botyard app shows as drift. A write counts only when the bot the API returns holds the requested value, and a later response from an API without the field never overrides a confirmed value. Like `suggestions_opt_out`, changing it needs the bot's owner: an API key owns only the bots it created. `data.botyard_bot` reads it too. **Requires a Botyard API release with the setting**; against an older API it reads as `any_bot` (how that API behaves) and declaring `member_bots` fails with an HTTP 404 diagnostic. (#75)

### Changed

- `botyard_bot_soul` now manages the soul of a self-hosted native bot (`harness = "botyard_native"`, `hosting_type = "self_hosted"`) as well as a hosted one. The platform composes a native bot's soul into every turn server-side, so a write takes effect on the self-hosted daemon's next turn with nothing copied to its machine. OpenClaw and Claude Code bots are still refused, as is any hosting type the provider does not recognize. (#64)
- The vendored API spec and generated client are re-synced canonically from the Botyard API. Bot responses are now a union discriminated by `harness`; the provider decodes them through one hand-written reader, so resources and data sources behave as before. A bot on a harness this provider version does not model no longer fails to read: its shared fields (identity, state, hosting) are managed normally, and only a declared `config` / `native_config` block on it errors, naming the harness. Creating a native bot no longer sends the legacy `bot_type` key in its config, which the API already ignored. A success response that carries no bot `id` and `slug` (an empty or problem body) is now an "Unreadable bot response" error instead of being read as an empty bot.
- **Breaking — `botyard_bot`: `deletion_protection` replaces `allow_legacy_deletion`, and every bot is protected by default.** While the saved value is `true` (the default), any plan that would destroy the bot fails before anything is deleted: `terraform destroy`, removing the resource block, and replacement forced by a change to `name`, `hosting_type` or `harness`, by `-replace` or by `replace_triggered_by`. The error names the attribute that forced the replacement. A tainted bot is refused at apply time instead, when Terraform tries to delete it, because Terraform hides tainted state from the provider while planning; with `create_before_destroy` the replacement bot is created before that refusal. The check reads saved state, so set `deletion_protection = false` and apply that change on its own first; setting it in the same run as the destroy still fails. A change to `deletion_protection` alone is saved to state without calling the API, and turning it off together with any other change to the same bot is refused at plan time, so no failed or unexpected API response can leave the bot unprotected. This now covers native and external bots too, which 0.9 deleted without an opt-in, and imported bots. As in 0.9, a bot whose saved `harness` is missing or unrecognized is never deleted or replaced, even with `deletion_protection = false`. The OpenClaw rules are otherwise unchanged: new OpenClaw bots still cannot be created and existing ones still cannot be replaced. The setting is provider-only and never sent to the API. (#70)

  **Upgrading:**
  1. Remove `allow_legacy_deletion` from your configuration. Terraform rejects it as an unsupported argument.
  2. Existing state loads without a migration, and every bot is protected after the upgrade, including OpenClaw bots that had `allow_legacy_deletion = true` saved. An unchanged configuration plans with no changes; only a `-refresh=false` plan shows `deletion_protection` being recorded, until the apply in step 3.
  3. Run one `terraform apply` after upgrading; a no-change apply is enough. It records `deletion_protection = true` in state. Until then, `terraform show -json` fails with `unsupported attribute "allow_legacy_deletion"` for a bot whose state still holds the old attribute.
  4. Automation that destroys or replaces bots, such as ephemeral environments, must apply `deletion_protection = false` first, or set it in the configuration that creates those bots.

### Deprecated

- `botyard_bot`: the OpenClaw `config` block is deprecated and will be removed in provider 2.0. Setting it now shows a deprecation warning at plan time. Its behavior is unchanged: it still manages existing and imported OpenClaw bots. New bots run on the Botyard native runtime and use `native_config`. (#69)

### Removed

- **Breaking — `botyard_bot` and `data.botyard_bot`: internal hosting attributes removed.** `namespace`, `storage_class` and (resource only) `durable_root_owns_home` were details of Botyard's own cluster: the Kubernetes namespace, the workspace volume's storage class and an operator rollout flag. They are not part of the provider's public contract and are dropped before 1.0. Nothing about the bot itself changes. (#68)

  **Upgrading:**
  1. Remove every expression that reads one of these attributes, for example an `output`. Terraform rejects such an expression with "Unsupported attribute".
  2. Existing state loads as before and an unchanged configuration plans with no changes. No state migration is needed.
  3. `terraform show -json` fails with `unsupported attribute "namespace"` for a bot whose state still holds a removed attribute. To repair only the state, review and confirm a `terraform apply -refresh-only` after upgrading; a no-change `terraform apply` works too. `plan` and `apply` are unaffected.

### Security

- The provider is built with Go 1.26.12 and `golang.org/x/net` v0.64.0, which fix three vulnerabilities reachable from its API client and plugin server: GO-2026-7049 (an HTTPS proxy's HTTP/2 connection pooled under the target's authority, `net/http`), GO-2026-7051 (excessive CPU in IDNA processing, `net/http` and `golang.org/x/net`) and GO-2026-7052 (excessive CPU when forwarding many trailers, `net/http` and `golang.org/x/net`). No configuration change is needed. (#74)

## [0.9.0] - 2026-12-02

### Added

- `botyard_bot_tool_policy` manages a bot's tool policy for `send_email`, `sudo_exec` or `process_start`: `enabled`, `fallback` (`block` or `ask`) and typed rules (allowed recipients, root commands with argument matchers and forbidden flags, programs and environment names). Writes are guarded against concurrent edits: create requires that no policy exists yet, and update sends the revision Terraform last read. A policy changed outside Terraform — for example by *Always allow* on an approval card — therefore shows as drift on the next plan, and a racing create or update fails with a conflict instead of overwriting it. Destroy and replacement have no such check: they remove the bot's current policy for the tool, including changes made after the plan, so that policy's restrictions no longer apply until a new one is saved; other tool safeguards are unaffected. Creating a policy that already exists asks for an import. Plans without tool policies get a clear upgrade error, and API keys that do not own the bot get the bot-owner explanation. Import with `<bot_slug>/<tool>`. Requires a plan with tool policies (Enterprise). (#62)
- The vendored API spec gains the bot tool-policies operations and schemas, grafted onto the existing spec rather than re-synced wholesale; the generated client changes are purely additive. (#62)

### Changed

- **Breaking — `botyard_bot`: new hosted bots default to the Botyard native runtime.** Use `native_config` for native settings; creating OpenClaw bots or supplying an OpenClaw-only `config` for a new native bot is refused. Existing and imported OpenClaw bots retain their runtime and `config` management when upgrading. Replacement of existing OpenClaw bots is refused. Legacy deletion is protected by default, including tainted replacement; deliberate deletion requires setting `allow_legacy_deletion = true` and applying it before a separate deletion operation. Native and external deletion is unchanged. Deletion fails closed for absent, unknown, or unrecognized saved harness values, even with the legacy opt-in; refresh to classify older state before intentional deletion. (#57)
- Pack-version reads understand fixed skill pins and skills following latest edits. Latest skills have null computed version fields rather than a fabricated pin; older fixed-reference responses remain readable. The vendored public API and generated client are refreshed canonically. (#57)

### Security

- Release binaries are built with Go 1.26.11, which fixes GO-2026-6859 (an HTTP/1 server crash caused by a `MaxBytesReader` header race in `net/http`). (#61)

## [0.8.0] - 2026-11-01

### Added

- `botyard_bot_soul` manages a hosted native bot's complete soul via the bot-files API. Supports `content = file("${path.module}/SOUL.md")`, drift detection, in-place updates and import by bot slug. Removal preserves the live soul and revision history. Native souls must contain non-whitespace text; blank content is rejected at plan time. (#52)

## [0.7.1] - 2026-10-30

### Added

- **New resource `botyard_bot_schedule`: a recurring schedule on a bot.** Set when it fires with exactly one of `cron`, `interval` or `rrule`, and what it does with exactly one of `prompt` (wake the bot) or `command` (run a command on its runtime, with exit-code classes, a recheck `window` and per-outcome routing). (#48)
  - Switching timing kind or action kind updates the schedule in place. Every update sends only the fields that changed.
  - **Terraform owns `enabled`.** A schedule paused in the app, or auto-paused after `max_consecutive_failures`, shows as drift, and the next apply resumes it.
  - Leaving `conversation_id` out adopts the conversation Botyard creates for the schedule, with no diff.
  - Command schedules need the `schedule:schedule_command.create` / `.update` permission on the API key's role. Without it, apply fails with an error naming the permission. Edits that leave the command unchanged still work without it.
  - The resource manages only the schedule it created or imported (`<bot_slug>/<schedule_id>`). Other schedules on the bot are left alone.
  - The next fire time is not stored in state, because it changes on every read.
- **New data source `botyard_bot_schedules`** lists every recurring schedule on a bot, including ones the bot created itself, with each one's `next_fire_at`. (#48)

### Changed

- **`botyard_bot`: refreshing `suggestions_opt_out` no longer calls the suggestions endpoint.** The flag is now read from the bot itself, so a refresh skips the suggestion computation it never used. Requires Botyard API v1.7.2256 or later; against an older API the provider falls back to the previous read. (#49)
  - The flag is now readable on bots the API key doesn't own (created in the Botyard app or with another key), so refresh and import show the real value instead of keeping the last known one. Changing it on such a bot still fails with "Not the bot's owner".
- **`botyard_bot_skill_assignment` and `botyard_bot_tool_assignment`: the pack-item check uses a lighter read.** It reads only the installed items and skips the Composio connection checks it never used. Warnings are unchanged. (#49)

## [0.7.0] - 2026-10-29

**This release has breaking changes.** See **Removed** for the upgrade steps: delete the removed keys from your configuration, then run one `terraform apply`.

### Removed

- **BREAKING — `botyard_bot`: `config.model` removed.** The block had no effect: the Botyard API no longer accepts `model` on OpenClaw config, and a bot's model chain comes from its LLM credential links. Set the model with `botyard_bot_credential_assignment`. (#39)
- **BREAKING — `botyard_bot`: `native_config.prompt_template` and `native_config.prompt_ref` removed.** The API removed both fields, and v0.5.1 and v0.6.0 already refused them at plan time. Native instructions live in bot files. (#39)

  **Upgrading:**
  1. Delete `config.model`, `native_config.prompt_template` and `native_config.prompt_ref` from your configuration.
  2. A leftover removed key is silently ignored, because Terraform drops undeclared object keys before the provider sees them. An expression that *reads* a removed attribute (for example an output) fails at validate time.
  3. `terraform show -json` fails with `unsupported attribute "prompt_ref"` (or `"model"`) for a bot whose state still holds a removed key. Run one `terraform apply` after upgrading; a no-change apply is enough. `plan` and `apply` are unaffected.

### Added

- **`botyard_bot`: `native_config.tool_images`** controls how images from tool results are passed to the model: `enabled`, `max_dimension_px` (1–8000) and `default_detail` (`auto` / `low` / `high` / `original`). (#39)
  - A declared block owns all three fields. A field you leave out is reset to the platform default, and `tool_images = {}` resets them all.
  - Removing the whole block leaves the current server values unchanged.
- **`botyard_bot`: `config.tool_search`** for OpenClaw bots, with the same `mode` (`always` / `auto` / `off`) and `auto_threshold_percent` as `native_config.tool_search`. Both are validated at plan time. (#39)
  - OpenClaw's tool search has no threshold, so on OpenClaw bots `auto` behaves like `always` and `auto_threshold_percent` is ignored.
- **`botyard_bot`: new `pack` block, to create a bot from a Bot Pack.** The bot is created with the pack installed in the same step, and removing the block later uninstalls the pack and keeps the bot. (#38)
  - Set `pack_version_id`, for example from `data.botyard_pack_version`. Optional `settings` and `connections` choose, per item, what the pack applies at creation. Each choice is a `choice` plus a payload for the variants that carry data, e.g. `use_server = { mcp_server_id = ... }`.
  - `create` connections that would fail mid-apply are refused at plan time: a vendor sign-in (OAuth), an unavailable setup, the wrong setup kind, or a metered connection without `accept_metered = true`.
  - The provider never replaces a bot, which would lose its conversations and memory. So adding `pack` to an existing bot, or changing `pack_version_id`, is a plan-time error until the API supports it. Changing `settings` or `connections` after creation is a warning; they only apply at creation.
  - Leaving `avatar_url` unset keeps the pack's avatar.
  - Import takes `<slug>`, `<slug>:<install_id>` or `<slug>:<pack_slug>`. `<slug>` alone adopts an install only when the bot has exactly one.
  - Bots without `pack` are unchanged and make no extra API calls.
- **`botyard_bot`: `suggestions_opt_out`** turns off skill **and** tool suggestions for a bot (one platform flag covers both). `true` opts out; an explicit `false` turns suggestions back on. Works the same for bots created with `pack`. (#43)
  - Leaving it out reads the current value and never changes it, so existing configurations plan clean after upgrading. Each refresh reads the flag with one extra API call.
  - An API key owns only the bots it created. For a bot created in the Botyard app or with another key, import, refresh and planning are supported, but updates and deletion require the API key that created the bot. The flag is also unreadable on such a bot: Terraform keeps the last value it knew (none after an import), and setting it fails with a "Not the bot's owner" error.
- **`botyard_bot_skill_assignment` and `botyard_bot_tool_assignment` warn before removing a pack's skills or tools.** These resources own the bot's complete set. On a bot with a pack installed, leaving the pack's items out unassigns them on apply, and the pack does not add them back. (#44)
  - The plan names each pack-installed skill or tool that a change, a destroy, or a `bot_slug` change (which replaces the resource and unassigns everything from the previous bot) would remove. It is a warning only; the plan and apply still go ahead.
  - Keep them with `setunion(data.botyard_pack_version.<name>.skill_ids, [...])`, or `tool_ids` for tools. The docs and examples have a "Bots with a pack" section.
  - The check reads the bot and its pack installs. It runs only when `skill_ids` / `tool_ids` or `bot_slug` changes, or the resource is destroyed, so an unchanged plan makes no extra calls. If the read fails, the plan says the check was skipped.
- **`botyard_bot`: runtime settings `auto_suspend_enabled`, `runtime_privilege_mode` (now writable) and a `resources` block.** Works the same for bots created with `pack`. (#46)
  - Each is sent only when the plan changes it: changing `runtime_privilege_mode` or `resources` restarts the bot, so an unrelated apply never resends them.
  - Leaving `auto_suspend_enabled` or `runtime_privilege_mode` out reads the current value and never changes it, so existing configurations plan clean after upgrading.
  - `resources` (`cpu_request`, `cpu_limit`, `memory_request`, `memory_limit`, `storage`) behaves like `botyard_mcp_server.resources`: an omitted block is never managed, a declared block applies only the quantities you set, and removing it resets the bot to the plan defaults. `storage` can only grow.
  - `auto_suspend_enabled = false` and `runtime_privilege_mode = "privileged"` need a plan that includes them; otherwise the API refuses the change with the plan's upgrade message.

### Changed

- **`botyard_bot`: updating or deleting a bot the API key does not own now fails with a "Not the bot's owner" error** that says why and what to do, instead of a generic HTTP 403. An API key owns only the bots it created. A 403 for a missing plan feature keeps the API's own message. (#46)

### Fixed

- **`botyard_mcp_server`: declaring a `resources` block on an existing server no longer fails** with "Provider produced inconsistent result after apply". Quantities you leave out now adopt the server's current values. On v0.6.x, work around it by declaring `resources` when the server is created. (#45)

## [0.6.1] - 2026-10-29

### Fixed

- **`botyard_bot`: adding a nested config block to a bot that already exists failed with "Provider produced inconsistent result after apply".** For example `config.compaction`, `config.heartbeat` or `native_config.tool_search`. Creating a bot with the block was not affected. (#40)
  - Fields you leave unset in the new block now show as `(known after apply)` and take the platform's defaults.
  - Unchanged blocks keep their prior values, so existing plans stay clean.
  - Workaround on v0.6.0: declare the block's fields explicitly, or create the bot with the block.

## [0.6.0] - 2026-10-26

### Added

- **`botyard_mcp_server`: new `resources` block** for `container_image` servers, to manage the pod's compute: `cpu_request`, `cpu_limit`, `memory_request`, `memory_limit` and `storage`. (#32)
  - Only the quantities you set are applied. The rest keep their current server value.
  - Changing unrelated attributes (for example `description`) sends no `resources` key, so **the pod is not restarted**.
  - Removing the whole block resets the server to the platform default. Leaving it out entirely means Terraform doesn't manage compute, and a size set in the Botyard app is left alone.
  - The API's normalised spellings (`2` → `2000m`, `2048Mi` → `2Gi`) are treated as equal, so plans stay clean.
  - Checked at plan time: the quantity format, request ≤ limit, and that the server is not `managed_remote`.
  - Plan maximums and billing limits are enforced by the API.
- **Bot catalogue packs: three new data sources.** (#35)
  - `botyard_packs` reads the pack catalogue, paginated, with an optional `slugs` filter.
  - `botyard_pack` reads one pack by slug, with a summary of its latest version.
  - `botyard_pack_version` reads one version's full contents: skills (with their pinned versions), tools, connections, settings and soul.
    - Look a version up by `pack_version_id`, or by `slug` for the latest.
    - It exposes `skill_ids` and `tool_ids` for use with `setunion` in `botyard_bot_skill_assignment` and `botyard_bot_tool_assignment`. Those resources are exclusive and would otherwise remove a pack's items from a bot.

  ```terraform
  data "botyard_pack_version" "crm" {
    slug = "crm-assistant"
  }

  resource "botyard_bot_skill_assignment" "example" {
    bot_slug  = botyard_bot.example.slug
    skill_ids = setunion(data.botyard_pack_version.crm.skill_ids, [data.botyard_skill.extra.id])
  }
  ```

### Notes

- **Slugs can be ambiguous.** A Botyard pack and one of your organization's own packs can share a slug. A slug lookup that matches more than one pack fails and lists the candidates. Use `botyard_packs` to find the one you want, then pin it with `pack_version_id`.
- An older pack version can only be pinned by `pack_version_id`. The API can't look one up by version number.
- Managing a bot's pack itself (create from a pack, uninstall) is coming in a later release.
- No breaking changes.

## [0.5.1] - 2026-10-26

### Fixed

- **`botyard_bot` with a `native_config` block failed on every create and update with a 422** (`NativeConfigPatch/prompt_ref: Extra inputs are not permitted`). The Botyard API removed the native `prompt_template` and `prompt_ref` fields. v0.5.0 still sent `prompt_ref`. (#33)
  - The provider no longer sends either field.
  - Existing v0.5.0 state that holds the old server value plans as a no-op, so you don't need to change your config unless you set these fields yourself.

### Deprecated

- `botyard_bot` `native_config.prompt_template` and `native_config.prompt_ref`. Setting either one is now a **plan-time error**. A native bot's instructions (its soul) live in its bot files. (#33)

### Changed

- **`botyard_bot` reads its config by `harness` instead of the retired `bot_type` key.** Reads of bots that declare a `config` or `native_config` block keep working after the Botyard API stops returning `bot_type`. This release works against API versions from both before and after that change. **Upgrade before the API change rolls out.** (#29)
- **Generated API client re-synced** to a current Botyard API spec. Provider behaviour is unchanged. (#34)
  - `botyard_mcp_server` (container image) create now sends `"resources": null` when no `resources` block is declared. The Botyard API has treated this the same as leaving the field out since v1.7.1990.
- Built with **Go 1.26**. **Building the provider from source now requires Go 1.26.** (#30)

### Security

- Go 1.26.10 and `golang.org/x/net` v0.60.0 resolve 10 Go standard-library and `x/net` advisories that have no Go 1.25 fix. (#30)

## [0.5.0] - 2026-10-08

### Added

- **`botyard_mcp_server_member` resource** manages one member (bot or user) of an MCP server and its role. It is non-authoritative: members added in the app, the creator's owner row and members derived from tool assignments are left alone. An existing membership is adopted on create. (#27)
- **`access` attribute on `botyard_mcp_server`** (`open` or `restricted`). When omitted, the provider adopts the server's current value. (#27)
- README: what Botyard is, links to the Botyard docs, and a quickstart. (#28)

## [0.4.0] - 2026-09-23

### Added

- **Native bots on `botyard_bot`.** New `hosting_type` and `harness` attributes (immutable) and a `native_config` block, so hosted native (`botyard_native`) bots can be declared on the existing resource. A block that does not match the bot's harness fails at plan time. `model` and `host_policy` are exposed read-only. (#24)

### Changed

- Generated API client re-synced to a current, native-aware Botyard API spec. (#23)

## [0.3.0] - 2026-09-07

### Added

- **Request headers on managed-remote `botyard_mcp_server`:** `static_headers`, `secret_headers` (Runtime Vault key paths, not secret values) and `acknowledged_credential_host`. A remote MCP server that needs a token can now be declared in Terraform. (#21)

### Changed

- Generated API client re-synced to a current Botyard API spec. (#21)

## [0.2.3] - 2026-09-01

### Added

- **`botyard_skill` resource** to manage an organization skill. (#20)

## [0.2.2] - 2026-08-04

### Fixed

- Bot template data sources preserve the template's raw config instead of reshaping it. (#19)

### Security

- Bumped `google.golang.org/grpc` for GO-2026-6061. (#19)

## [0.2.1] - 2026-08-04

### Added

- **Discovery data sources** over the organization's catalogues: `botyard_bot_template`, `botyard_bot_templates`, `botyard_credentials`, `botyard_mcp_servers`, `botyard_skill`, `botyard_skills`, `botyard_tool` and `botyard_tools`. (#18)

## [0.2.0] - 2026-07-22

### Added

- **`botyard_bot` resource** with create, read, update, delete and import. (#12)
- **`config` block on `botyard_bot`** for the OpenClaw bot configuration. (#14)
- **Assignment resources** that manage a bot's full set of skills, tools and credentials: `botyard_bot_skill_assignment` (#15), `botyard_bot_tool_assignment` (#16) and `botyard_bot_credential_assignment` (#17).
- `RELEASING.md` release runbook and Registry submission checklist. (#10)

## [0.1.2] - 2026-07-21

### Fixed

- Deleting a `botyard_mcp_server` or `botyard_vault_secret` no longer reports a false failure (the API's empty 204 response was parsed as JSON), which had broken destroy and replace. (#13)
- Editing a `botyard_mcp_server` no longer forces a replacement, and in-place updates no longer send `"slug": null`. Unconfigured computed attributes keep their prior value. (#13)

## [0.1.1] - 2026-07-21

### Removed

- The deprecated `tier` and the internal `cluster_id` attributes from the `botyard_bot` data source. (#11)

## [0.1.0] - 2026-07-21

### Added

- Initial release: provider configuration (`endpoint`, `api_key`, `org_id`, with `BOTYARD_*` environment fallbacks) and a generated Botyard API client. (#1, #2)
- **`botyard_bot` data source.** (#1)
- **`botyard_mcp_server` resource** for `container_image` and `managed_remote` servers. (#4)
- **`botyard_vault_secret` resource** with a write-only `secret_value` (never stored in state) and `bot_ids`. (#8)
- Registry documentation and examples. (#9)
- GPG-signed releases published to the Terraform Registry. (#3, #5)

### Security

- Bumped `google.golang.org/grpc` (GO-2026-4762) and `golang.org/x/net` (GO-2026-5026), and pinned a patched Go toolchain. (#6)

[Unreleased]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v2.1.0...HEAD
[2.1.0]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v2.0.0...v2.1.0
[2.0.0]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v1.3.0...v2.0.0
[1.3.0]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v1.2.0...v1.3.0
[1.2.0]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v1.1.0...v1.2.0
[1.1.0]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v1.0.0...v1.1.0
[1.0.0]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v0.9.0...v1.0.0
[0.9.0]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v0.7.1...v0.8.0
[0.7.1]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v0.7.0...v0.7.1
[0.7.0]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v0.6.1...v0.7.0
[0.6.1]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v0.6.0...v0.6.1
[0.6.0]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v0.5.1...v0.6.0
[0.5.1]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v0.5.0...v0.5.1
[0.5.0]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v0.2.3...v0.3.0
[0.2.3]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v0.2.2...v0.2.3
[0.2.2]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v0.2.1...v0.2.2
[0.2.1]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v0.1.2...v0.2.0
[0.1.2]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v0.1.1...v0.1.2
[0.1.1]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v0.1.0...v0.1.1
[0.1.0]: https://github.com/Botyard-AI/terraform-provider-botyard/releases/tag/v0.1.0
