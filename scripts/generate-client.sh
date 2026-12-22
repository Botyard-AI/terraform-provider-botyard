#!/usr/bin/env bash
# Regenerate internal/client/botyard.gen.go from the vendored OpenAPI spec.
#
# Pipeline (see scripts/openapi-normalize.py for the why):
#   1. normalize+prune the vendored 3.1 spec to the tags the provider covers
#   2. down-convert 3.1 -> 3.0 (openapi-down-convert via npx)
#   3. oapi-codegen -> internal/client/botyard.gen.go
#
# Requirements: python3, node/npx, and Go (go run fetches oapi-codegen).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CLIENT_DIR="$ROOT/internal/client"
SPEC="$CLIENT_DIR/openapi.json"

# Tags the generated client covers. Widen as resources are added.
KEEP_TAGS=(bots mcp-servers secret-policies skills bot-tools credentials tools bot-templates workforces suggestions packs schedules bot-files "Tool policies" bot-tool-policies bot-devices bot-access bot-workload-identities)

# Paths dropped even though their tag is kept:
#   - The MCP catalog endpoints pull in McpCatalogFormField schemas whose inline
#     enums trip an oapi-codegen duplicate-typename bug, and catalog
#     instantiation isn't part of the botyard_mcp_server resource.
#   - The bot-scoped secret-policies endpoints model a bot reading its own
#     variables (a different access pattern); the botyard_vault_secret resource
#     only needs the org-scoped policy CRUD + bot-links endpoints.
#   - The org-scoped /skills and /credentials LIST endpoints (GET) back the
#     read-only botyard_skills / botyard_skill / botyard_credentials discovery
#     data sources, so the exact list paths are KEPT. The /credentials sibling
#     POST create is dropped via EXCLUDE_OPERATIONS below: the credential data
#     sources only read, and create_credentials carries raw api_key/oauth_token
#     in CredentialCreate — keeping the generated client read-only avoids
#     pulling that secret-bearing schema in. The skills authoring surface
#     (POST /skills + /skills/{skill_slug} GET/PATCH/DELETE) IS kept: it backs
#     the botyard_skill managed resource. Still excluded:
#       * /skills/search — the filter-DSL search endpoint; the singular
#         botyard_skill data source filters the plain list by slug instead.
#       * org credential CRUD-by-id + presets/oauth (incl. device sign-in)/test; the secret-bearing
#         bot-private create/delete; reorder; the per-link model PATCH — all out
#         of scope for read-only discovery (see the credential_assignment notes).
# Re-include either when the corresponding (authoring/secret-bearing) surface is
# built.
#   - The schedules tag backs botyard_bot_schedule (CRUD) and the
#     botyard_bot_schedules data source (list). The imperative schedule
#     endpoints — preview, pause/resume, trigger, run history/summaries and the
#     command-run trigger/listing — are actions, not desired state, so they are
#     dropped.
#   - The bot-tool-policies tag backs builtin and MCP policies and settings.
#     Only /try and /replay are imperative checks rather than desired state.
#   - The bot-access tag backs only botyard_bot.inbound_bot_messaging (PUT
#     /inbound-bot-messaging). The bot's people access mode and its member
#     lists share the tag but are not managed by the provider yet, so their
#     paths are dropped.
# Soul management needs only the batch files read/write path; history and
# rollback are imperative, and a singular read is unnecessary.
EXCLUDE_PATHS=(
  "/v1/orgs/{org_id}/bots/{bot_slug}/files/{file_type}"
  "/v1/orgs/{org_id}/bots/{bot_slug}/files/{file_type}/history"
  "/v1/orgs/{org_id}/bots/{bot_slug}/files/{file_type}/rollback"
  "/v1/orgs/{org_id}/mcp-servers/catalog"
  "/v1/orgs/{org_id}/mcp-servers/from-catalog"
  "/v1/orgs/{org_id}/bots/{bot_slug}/secret-policies"
  "/v1/orgs/{org_id}/bots/{bot_slug}/secret-policies/{policy_id}"
  "/v1/orgs/{org_id}/skills/search"
  "/v1/orgs/{org_id}/credentials/presets"
  "/v1/orgs/{org_id}/credentials/{credential_id}"
  "/v1/orgs/{org_id}/credentials/{credential_id}/oauth/start"
  "/v1/orgs/{org_id}/credentials/{credential_id}/oauth/tokens"
  "/v1/orgs/{org_id}/credentials/{credential_id}/oauth/device"
  "/v1/orgs/{org_id}/credentials/{credential_id}/oauth/device/poll"
  "/v1/orgs/{org_id}/credentials/{credential_id}/test"
  "/v1/orgs/{org_id}/bots/{bot_slug}/credentials/private"
  "/v1/orgs/{org_id}/bots/{bot_slug}/credentials/private/{credential_id}"
  "/v1/orgs/{org_id}/bots/{bot_slug}/credentials/reorder"
  "/v1/orgs/{org_id}/bots/{bot_slug}/credentials/{credential_id}/model"
  "/v1/orgs/{org_id}/bots/{bot_slug}/schedules/preview"
  "/v1/orgs/{org_id}/bots/{bot_slug}/schedules/run-history"
  "/v1/orgs/{org_id}/bots/{bot_slug}/schedules/run-summaries"
  "/v1/orgs/{org_id}/bots/{bot_slug}/schedules/command-runs"
  "/v1/orgs/{org_id}/bots/{bot_slug}/schedules/{schedule_id}/pause"
  "/v1/orgs/{org_id}/bots/{bot_slug}/schedules/{schedule_id}/resume"
  "/v1/orgs/{org_id}/bots/{bot_slug}/schedules/{schedule_id}/trigger"
  "/v1/orgs/{org_id}/bots/{bot_slug}/schedules/{schedule_id}/runs"
  "/v1/orgs/{org_id}/bots/{bot_slug}/schedules/{schedule_id}/command-runs"
  "/v1/orgs/{org_id}/bots/{bot_slug}/tool-policies/try"
  "/v1/orgs/{org_id}/bots/{bot_slug}/tool-policies/replay"
  "/v1/orgs/{org_id}/bots/{bot_slug}/members"
  "/v1/orgs/{org_id}/bots/{bot_slug}/members/pending"
  "/v1/orgs/{org_id}/bots/{bot_slug}/member-bots"
  "/v1/orgs/{org_id}/bots/{bot_slug}/audience"
  "/v1/orgs/{org_id}/bots/{bot_slug}/access"
)

# Write operations dropped from an otherwise-kept path: the credential
# discovery data sources read the /credentials list endpoint (GET) but never
# create, so its POST create operation is excluded to keep the generated client
# read-only for that catalog (and to avoid pulling the secret-bearing
# CredentialCreate schema).
#
# The bot-devices tag backs the read-only self-hosted device surface (the
# device list). Its writes are not desired state: minting an enrollment token
# returns a secret, and revoking devices and invalidating tokens are operator
# actions. All three are dropped so the generated client stays read-only for
# devices.
EXCLUDE_OPERATIONS=(
  "create_credentials_v1_orgs__org_id__credentials_post"
  "mint_enrollment_token_v1_orgs__org_id__bots__bot_slug__enrollment_tokens_post"
  "revoke_bot_devices_v1_orgs__org_id__bots__bot_slug__devices_revoke_post"
  "invalidate_enrollment_tokens_v1_orgs__org_id__enrollment_tokens_invalidate_post"
)

# Optional nullable request fields generated as nullable.Nullable[T], so a
# sparse PATCH can omit them, set them, or clear them with null. oapi-codegen
# otherwise renders them as *T without omitempty, which sends null whenever the
# field is left unset. The normalizer fails if a listed field stops being
# optional and nullable.
#   - ScheduleUpdateInput.title: "send null to clear; omit to leave unchanged".
TRISTATE_FIELDS=(
  "ScheduleUpdateInput.title"
)

# New-bot creation does not clear credentials/resources: undeclared values must
# be absent, not JSON null. Metadata nulls retain their existing wire semantics.
OMITEMPTY_FIELDS=("BotCreate.credentials" "BotCreate.resources")

# Integer fields backed by a BIGINT upstream, generated as int64 rather than the
# platform-sized int (32 bits on the 386/arm builds this provider ships).
#   - Tool policy revisions come from a BIGINT sequence and are echoed back as
#     expected_revision on every save.
INT64_FIELDS=(
  "BotBuiltinDelete.expected_revision"
  "BotBuiltinDraft.expected_revision"
  "BotBuiltinEntry.revision"
  "BotMcpDelete.expected_revision"
  "BotMcpDraft.expected_revision"
  "BotMcpEntry.revision"
  "BotMcpSaved.revision"
  "McpServerToolPolicyResponse.revision"
  "OrgToolPolicyResponse.revision"
  "OrgToolPolicySaved.revision"
)

# String enums whose member list is emitted to enums.gen.go (scripts/enum_values.py),
# for plan-time validators that must accept exactly the API's vocabulary.
# oapi-codegen generates the constants but no list of them.
#   - HostPolicy.enabled / service_owner: native_config.host_policy. An unknown
#     operation is a fatal daemon startup (deny_unknown_fields), so the plan
#     must refuse it. CI checks the committed file against the vendored spec.
#   - BotInboundMessagingUpdate.inbound_bot_messaging: botyard_bot's
#     inbound_bot_messaging (any_bot / member_bots).
#   - ResourceBudgetConfigPatch.mode: native_config.resource_budgets.mode
#     (balanced / off).
ENUM_FIELDS=("HostPolicy.enabled" "HostPolicy.service_owner" "BotInboundMessagingUpdate.inbound_bot_messaging" "ResourceBudgetConfigPatch.mode")

# `generate-client.sh --check-enums` only verifies enums.gen.go against the
# vendored spec (no node or network), for CI.
if [[ "${1:-}" == "--check-enums" ]]; then
  exec python3 "$ROOT/scripts/enum_values.py" --check "$SPEC" "$CLIENT_DIR/enums.gen.go" "${ENUM_FIELDS[@]}"
fi

OAPI_CODEGEN_VERSION="v2.4.1"
DOWN_CONVERT_VERSION="0.14.1"

tmp_norm="$(mktemp --suffix=.json)"
tmp_30="$(mktemp --suffix=.json)"
trap 'rm -f "$tmp_norm" "$tmp_30"' EXIT

echo ">> normalize + prune (tags: ${KEEP_TAGS[*]}; exclude paths: ${EXCLUDE_PATHS[*]}; exclude ops: ${EXCLUDE_OPERATIONS[*]})"
python3 "$ROOT/scripts/openapi-normalize.py" "$SPEC" "$tmp_norm" \
  --keep-tags "${KEEP_TAGS[@]}" \
  --exclude-paths "${EXCLUDE_PATHS[@]}" \
  --exclude-operations "${EXCLUDE_OPERATIONS[@]}" \
  --tristate-fields "${TRISTATE_FIELDS[@]}" \
  --omitempty-fields "${OMITEMPTY_FIELDS[@]}" \
  --sparse-schemas NativeConfigPatch OpenClawConfigPatch \
  --int64-fields "${INT64_FIELDS[@]}"

echo ">> down-convert 3.1 -> 3.0"
npx --yes "@apiture/openapi-down-convert@${DOWN_CONVERT_VERSION}" --input "$tmp_norm" --output "$tmp_30"

echo ">> generate client"
( cd "$CLIENT_DIR" && go run "github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@${OAPI_CODEGEN_VERSION}" -config config.yaml "$tmp_30" )

echo ">> enum values (${ENUM_FIELDS[*]})"
python3 "$ROOT/scripts/enum_values.py" "$SPEC" "$CLIENT_DIR/enums.gen.go" "${ENUM_FIELDS[@]}"

echo ">> gofmt"
gofmt -w "$CLIENT_DIR/botyard.gen.go" "$CLIENT_DIR/enums.gen.go"
echo ">> done: $CLIENT_DIR/botyard.gen.go"
