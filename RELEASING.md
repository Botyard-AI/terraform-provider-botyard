# Releasing & publishing to the Terraform Registry

This provider is published to the [public Terraform
Registry](https://registry.terraform.io/providers/Botyard-AI/botyard) as
`Botyard-AI/botyard`. Releases are **cut manually** so that several merges batch
into one deliberate, semver-tagged, GPG-signed release that the Registry ingests.

## Current status — bootstrap complete ✅

The one-time Registry onboarding is **done**, and **`v0.1.0` is live** on the
Registry (protocol `6.0`, signed `SHA256SUMS`, all four docs pages). Verified:

- namespace `Botyard-AI` claimed;
- the release signing key registered on the namespace (signature verifies against
  the Registry-served key);
- the provider connected, so the repo's `release` webhook auto-ingests new tags;
- `v0.1.0` published and ingested.

**So the ongoing, actionable path is [cutting subsequent (bump-based)
releases](#cutting-a-release) — you do not re-run the one-time onboarding, and you
do not re-cut `v0.1.0`.** The [onboarding section](#one-time-registry-onboarding-completed--reference--recovery)
below is retained for verification and disaster recovery only.

---

## Cutting a release

Releases are produced by the **Release** workflow
(`.github/workflows/release.yml`), triggered manually.

1. **Merge a changelog PR** that moves the `## [Unreleased]` entries into a new
   `## [X.Y.Z] - YYYY-MM-DD` section for the version you are about to release
   (see [Changelog](#changelog)). The release fails before tagging without it.
2. Ensure `main` is at the commit you want to release and CI is green.
3. GitHub → **Actions → Release → Run workflow**, on `main`:
   - Pick a **bump** — `patch` / `minor` / `major`. The next `vX.Y.Z` is derived
     from the latest **stable** tag (release candidates never count). For
     example, with `v0.6.0` current: `patch → v0.6.1`, `minor → v0.7.0`,
     `major → v1.0.0`. The bump must land on the version the changelog PR
     named. `rc` is for [release candidates](#release-candidates).
   - Leave **version** blank. Only set an explicit version to force a specific
     one — and note that an **already-published version fails closed** by design
     (you cannot re-cut `v0.1.0`; see re-run safety).
4. The workflow:
   - derives/validates the version with `scripts/release-version.sh` (strict
     `vMAJOR.MINOR.PATCH` or `vMAJOR.MINOR.PATCH-rc.N`, no leading zeros, no
     other pre-release identifiers, no build metadata),
   - extracts that version's `CHANGELOG.md` section with
     `scripts/changelog-section.sh` and **fails, before tagging,** if it is
     missing, undated, duplicated or empty, or has no link reference,
   - creates and pushes the annotated tag,
   - imports the GPG key from the `public` Environment,
   - runs **GoReleaser**, which cross-compiles the binaries, packages them as the
     Registry-expected zips, GPG-signs `SHA256SUMS`, and publishes the GitHub
     release with `terraform-registry-manifest.json` attached. The release body
     is the changelog section plus a **Full changes** footer taken from the
     version's link reference in `CHANGELOG.md` (`--release-notes`).
5. The repo's `release` webhook notifies the Registry, which ingests the new
   version (see [Verify a release ingested](#verify-a-release-ingested)).

### Release candidates

A release candidate `vX.Y.Z-rc.N` lets consumers pin a version before it is
final, e.g. `1.0.0-rc.1` for the self-hosted dogfood stack before `1.0.0`. It
goes through the same workflow, signing and Registry ingestion as a release,
with these differences:

- **Version.** Start a candidate line with an explicit **version** such as
  `v1.0.0-rc.1`. Later candidates can use **bump = `rc`**, which increments the
  newest candidate (`v1.0.0-rc.1 → v1.0.0-rc.2`); it fails when there is no
  candidate yet or when that candidate's final version is already tagged. Only
  `-rc.N` (N ≥ 1, no leading zeros) is accepted, and a candidate for an
  already-tagged version (`v0.9.0-rc.1` after `v0.9.0`) is refused.
- **GitHub release.** GoReleaser marks it a **pre-release** (`prerelease: auto`)
  and never the repository's latest release (GoReleaser sets
  `make_latest=false` for pre-releases).
- **Changelog.** A candidate has its **own** section and link reference; it
  never reuses the final version's section, whose compare link would name a
  tag that does not exist yet:

  ```markdown
  ## [Unreleased]

  ## [1.0.0-rc.1] - 2026-12-10

  ### Changed

  - ...

  [Unreleased]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v1.0.0-rc.1...HEAD
  [1.0.0-rc.1]: https://github.com/Botyard-AI/terraform-provider-botyard/compare/v0.9.0...v1.0.0-rc.1
  ```

  The final `## [1.0.0]` section then lists **everything since the last stable
  release** (fold the candidates' entries in, rewritten as needed for readers
  who skipped them), and its link compares against the last stable tag
  (`v0.9.0...v1.0.0`). Keep the candidate sections below it as history.
- **Promotion.** The final release may come from the same commit as the last
  candidate (after its changelog PR, usually a new commit anyway) or a later
  one. Dispatch with a stable bump (`major` for `0.9.0 → 1.0.0`) or an explicit
  `v1.0.0`. Re-run safety only resumes a tag of the requested kind, so the
  commit's existing rc tag never hijacks the stable release, and the workflow
  pins GoReleaser to the resolved tag (`GORELEASER_CURRENT_TAG`), because a
  commit with both `v1.0.0-rc.N` and `v1.0.0` would otherwise build the rc
  ([goreleaser#4134](https://github.com/goreleaser/goreleaser/issues/4134)).
- **Consuming it.** Terraform selects a pre-release only for an **exact** pin
  (`version = "1.0.0-rc.1"`); `>=`, `~>` and other ranges never match one
  ([version constraints](https://developer.hashicorp.com/terraform/language/expressions/version-constraints#specify-a-pre-release-version)).
  Existing `~> 0.9` configurations are unaffected.
- **Registry page.** The Registry supports pre-releases "available if
  explicitly defined but not chosen automatically"
  ([publishing providers](https://developer.hashicorp.com/terraform/registry/providers/publishing#creating-a-github-release)),
  but its version list is strict semver precedence, so the provider page and
  its docs show `1.0.0-rc.1` as the **latest** version until `1.0.0` ships
  ([Registry FAQ](https://developer.hashicorp.com/terraform/registry/faq#can-i-prevent-prereleases-from-being-the-latest-version)).
  It does not change what any range constraint installs.

### Changelog

[`CHANGELOG.md`](CHANGELOG.md) follows [Keep a
Changelog](https://keepachangelog.com/en/1.1.0/). It is the single source of the
release notes; nobody pastes notes into the GitHub release by hand.

- **Every user-visible PR** adds a bullet under `## [Unreleased]`, in the
  matching `### Added` / `Changed` / `Deprecated` / `Removed` / `Fixed` /
  `Security` group, ending with the PR number, e.g. `(#36)`. Breaking changes
  say so in bold and explain the upgrade. CI's `changelog` job warns (it never
  fails) when a PR changes `internal/` without touching `## [Unreleased]`;
  refactors and test-only changes can ignore the warning.
- **Before a release**, a PR renames `## [Unreleased]` to
  `## [X.Y.Z] - YYYY-MM-DD` (no `v`; the date of the planned release), adds a
  fresh empty `## [Unreleased]` above it, and adds the version's link reference
  at the bottom of the file (`[X.Y.Z]: .../compare/vPREV...vX.Y.Z`, and point
  `[Unreleased]` at `vX.Y.Z...HEAD`). The link reference becomes the release's
  **Full changes** footer, and the release fails without it. Review it as the release notes, then merge it and dispatch
  the release from that commit.
- Check the section locally before dispatching:

  ```sh
  scripts/changelog-section.sh --footer v0.6.1   # prints the release body, or fails
  bash scripts/changelog_section_test.sh
  bash scripts/release_version_test.sh
  ```

- **If the release fails because the section is missing**, nothing was tagged:
  merge the changelog PR and dispatch again. A fix to the notes after a release
  is published goes into `CHANGELOG.md` and is copied into the GitHub release by
  hand; the workflow never edits a published release.

### Re-run safety

If a run fails after the tag was pushed, re-dispatch the **same commit** with
the same inputs: the workflow detects and reuses the tag on that commit (a
stable tag for `patch`/`minor`/`major`, an rc tag for `rc`) instead of bumping
past it,
accepts an existing tag only when it points at the dispatched commit, and refuses
to clobber an already-published GitHub release (the version-check step fails
closed unless the releases API confirms 404 — which is also why re-cutting an
already-published version like `v0.1.0` fails).

A resumed run reads the changelog from the dispatched (already tagged) commit, so
it publishes the same notes as the first attempt would have.

### First release (`v0.1.0`) — completed bootstrap evidence

`v0.1.0` was cut with an explicit **version = `v0.1.0`** and is published +
Registry-ingested. It is recorded here as evidence; **do not re-cut it** — use a
bump for the next release.

---

## One-time Registry onboarding (completed — reference & recovery)

These steps were done once and do not need to be repeated. They are documented
for verification and for rebuilding the setup if it is ever lost. A `Botyard-AI`
org owner / GitHub admin is required.

### 1. Register the public GPG signing key

The Registry verifies every release's `SHA256SUMS` signature against a GPG public
key registered on the publishing namespace, and Terraform re-verifies it at
`terraform init`.

- The **ASCII-armored public key** is added at **User Settings → Signing Keys**
  on the Registry (<https://registry.terraform.io/settings/gpg-keys>) — keys can
  be added for your personal namespace or any org where you are an admin
  (`Botyard-AI` here).
- The Registry accepts **RSA or DSA** keys (not the default ECC type); the
  provider's key is RSA-4096. Expected fingerprint:
  `CD5FEE19207E194DDF5AF99BC7E924C8D78CCDDC` (key id `C7E924C8D78CCDDC`) — verify
  the registered key matches.
- The **private** key and passphrase are held only in the Botyard-AI maintainers'
  internal secret escrow; retrieve the public key from there. No key material is
  committed to this repo.

### 2. Configure the release signing secrets

The Release workflow reads two secrets from the repo's **`public` GitHub
Environment** (Settings → Environments → `public`), set by maintainers from the
same escrow as the public key:

- `GPG_PRIVATE_KEY` — the ASCII-armored **private** signing key.
- `PASSPHRASE` — its passphrase.

This makes the signature the Registry verifies chain to the registered public key.

### 3. Connect the provider

- Sign in to <https://registry.terraform.io> with a GitHub account that admins
  `Botyard-AI`. (The account's granted scopes are visible under GitHub
  **Settings → Applications → Authorized OAuth Apps → "Terraform Registry
  Application"**.)
- Top-right **Publish → Provider**, then select the `Botyard-AI` org and the
  `terraform-provider-botyard` repository.
- Publishing installs a **webhook on the GitHub repo subscribed to `release`
  events**, so every future release notifies the Registry for ingestion.
- The repo already satisfies the Registry's structural requirements: the
  `terraform-provider-botyard` name, a valid `terraform-registry-manifest.json`
  (`protocol_versions: ["6.0"]`), and generated `docs/` in the standard layout.

---

## Verify a release ingested

After a release is published:

- Confirm the version appears at
  <https://registry.terraform.io/providers/Botyard-AI/botyard>.
- Smoke-test consumption:

  ```hcl
  terraform {
    required_providers {
      botyard = {
        source  = "Botyard-AI/botyard"
        version = "0.1.0" # or the version you released
      }
    }
  }
  ```

  `terraform init` should download and verify the signed provider.

### Troubleshooting

- **A new release does not appear on the Registry** → the repo's `release`
  webhook may have missed it (ingestion is timing-sensitive: the release, the
  webhook, and the asset uploads race). Recovery: in the GitHub repo, remove any
  existing `registry.terraform.io` webhooks, then click **Resync** on the
  provider's settings page in the Registry to recreate the webhook; check recent
  deliveries under repo **Settings → Webhooks**.
- **Signature verification failed on ingest** → the public key registered under
  the namespace's Signing Keys does not match the `GPG_PRIVATE_KEY` used to sign.
  Re-check onboarding steps 1–2 (same key pair).
- **Docs not showing on the provider page** → `docs/` must be committed in the
  standard layout (`index.md` + `resources/` + `data-sources/`); it is generated
  by `make docs` and enforced by CI's docs-drift check.
