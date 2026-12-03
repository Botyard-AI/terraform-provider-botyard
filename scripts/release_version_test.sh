#!/usr/bin/env bash
# Tests for scripts/release-version.sh. Run from anywhere:
#   bash scripts/release_version_test.sh
#
# Each case builds a throwaway git repository with three commits (C1 < C2 <
# C3, the dispatched commit is C3 unless a case says otherwise), adds tags, and
# checks the resolved version/resume or the failure message.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
script="$here/release-version.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

pass=0
failures=0
ok() { pass=$((pass + 1)); }
bad() { echo "FAIL: $*" >&2; failures=$((failures + 1)); }

g() { git -C "$repo" -c user.name=t -c user.email=t@t "$@"; }

# fresh: new repository with commits C1, C2, C3; tags are added per case.
n=0
fresh() {
  n=$((n + 1))
  repo="$tmp/r$n"
  mkdir -p "$repo"
  g init -q
  for i in 1 2 3; do
    echo "$i" > "$repo/f"
    g add f
    g commit -qm "c$i"
    eval "C$i=\"\$(g rev-parse HEAD)\""
  done
}
# tag <name> <commit>: annotated, like the release workflow's tags.
tag() { g tag -a "$1" -m "Release $1" "$2"; }

# expect_ok <name> <want-version> <want-resume> <bump> <override> [commit]
expect_ok() {
  local name="$1" want_v="$2" want_r="$3" bump="$4" override="$5" sha="${6:-$C3}" out
  if ! out="$(cd "$repo" && bash "$script" "$bump" "$override" "$sha" 2>"$tmp/err")"; then
    bad "$name: exited non-zero: $(cat "$tmp/err")"; return
  fi
  local want
  want="$(printf 'version=%s\nresume=%s' "$want_v" "$want_r")"
  if [ "$out" != "$want" ]; then
    bad "$name: got '$(printf '%s' "$out" | tr '\n' ' ')', want '$(printf '%s' "$want" | tr '\n' ' ')'"; return
  fi
  ok
}

# expect_fail <name> <stderr-substring> <bump> <override> [commit]
expect_fail() {
  local name="$1" want="$2" bump="$3" override="$4" sha="${5:-$C3}"
  if (cd "$repo" && bash "$script" "$bump" "$override" "$sha" >"$tmp/out" 2>"$tmp/err"); then
    bad "$name: expected failure, got: $(tr '\n' ' ' < "$tmp/out")"; return
  fi
  if ! grep -qF -- "$want" "$tmp/err"; then
    bad "$name: stderr missing '$want': $(cat "$tmp/err")"; return
  fi
  if [ -s "$tmp/out" ]; then
    bad "$name: printed to stdout on failure: $(cat "$tmp/out")"; return
  fi
  ok
}

# --- Stable bumps (unchanged behaviour) -------------------------------------
fresh
expect_ok "first release" v0.1.0 false patch ""

fresh
tag v0.9.0 "$C1"
expect_ok "patch" v0.9.1 false patch ""
expect_ok "minor" v0.10.0 false minor ""
expect_ok "major" v1.0.0 false major ""
expect_ok "explicit stable" v0.9.5 false patch v0.9.5
expect_fail "explicit tag on another commit" "already exists on" patch v0.9.0

fresh
tag v0.9.0 "$C1"
tag v0.9.1 "$C3"
expect_ok "stable resume reuses the head's tag" v0.9.1 true patch ""
expect_ok "explicit version on the head's tag resumes" v0.9.1 true minor v0.9.1

# --- Release candidates never count as the latest stable --------------------
fresh
tag v0.9.0 "$C1"
tag v1.0.0-rc.1 "$C2"
tag v1.0.0-rc.2 "$C2"
expect_ok "rc tags ignored by patch" v0.9.1 false patch ""
expect_ok "rc tags ignored by major" v1.0.0 false major ""

# --- Explicit release candidates -------------------------------------------
fresh
tag v0.9.0 "$C1"
expect_ok "explicit first rc" v1.0.0-rc.1 false patch v1.0.0-rc.1
expect_ok "explicit rc ignores bump=rc" v1.0.0-rc.1 false rc v1.0.0-rc.1
expect_fail "rc of an already released version" "v0.9.0 is already tagged" patch v0.9.0-rc.1
for v in v1.0.0-rc1 v1.0.0-rc.0 v1.0.0-rc.01 v1.0.0-beta.1 v1.0.0-RC.1 v1.0.0-rc.1.1 \
  v1.0.0+meta v1.0.0-rc.1+meta v1.09.0 1.0.0 v1.0; do
  expect_fail "invalid explicit $v" "Invalid version" patch "$v"
done
# Multiline input: a valid first line must not smuggle a second one through
# (grep would match per line, and the workflow reads only version=/resume=).
nl=$'\n'
for v in "v1.0.0-rc.1${nl}v0.9.9" "v0.9.5${nl}resume=true" "junk${nl}v0.9.5" "v0.9.5${nl}"; do
  expect_fail "multiline explicit $(printf '%s' "$v" | tr '\n' '|')" "Invalid version" patch "$v"
done

# --- bump=rc ----------------------------------------------------------------
fresh
tag v0.9.0 "$C1"
expect_fail "rc bump with no candidate" "No release candidate to bump" rc ""
tag v1.0.0-rc.1 "$C1"
expect_ok "rc bump" v1.0.0-rc.2 false rc ""
tag v1.0.0-rc.9 "$C2"
tag v1.0.0-rc.10 "$C2"
expect_ok "rc bump compares numerically (rc.10 > rc.9)" v1.0.0-rc.11 false rc ""
tag v1.1.0-rc.1 "$C2"
expect_ok "rc bump follows the newest candidate line" v1.1.0-rc.2 false rc ""

fresh
tag v0.9.0 "$C1"
tag v1.0.0-rc.3 "$C1"
tag v1.0.0 "$C2"
expect_fail "rc bump after the final is tagged" "v1.0.0 is already tagged" rc ""

# --- Resume and promotion of a release-candidate commit ---------------------
fresh
tag v0.9.0 "$C1"
tag v1.0.0-rc.1 "$C3"
expect_ok "rc resume reuses the head's rc tag" v1.0.0-rc.1 true rc ""
expect_ok "rc commit promotes with a stable bump" v1.0.0 false major ""
expect_ok "rc commit promotes with an explicit version" v1.0.0 false patch v1.0.0
tag v1.0.0 "$C3"
expect_ok "promotion resume" v1.0.0 true major ""
expect_fail "rc resume after the final is tagged" "v1.0.0 is already tagged" rc ""

# --- Usage ------------------------------------------------------------------
fresh
expect_fail "unknown bump" "Unknown bump: prerelease" prerelease ""
expect_fail "unknown commit" "Unknown commit" patch "" 0000000000000000000000000000000000000000
rc=0
(cd "$repo" && bash "$script" patch "" >/dev/null 2>&1) || rc=$?
if [ "$rc" = 2 ]; then ok; else bad "missing argument: expected exit 2, got $rc"; fi

echo "release-version: $pass passed, $failures failed"
[ "$failures" -eq 0 ]
