#!/usr/bin/env bash
# Resolve the version the Release workflow publishes, from local git tags.
#
#   scripts/release-version.sh <bump> <explicit-version> <commit>
#
# <bump> is patch | minor | major | rc. <explicit-version> may be empty; when
# set it wins over the bump. <commit> is the dispatched commit (GITHUB_SHA).
# Run inside the repository after `git fetch --tags`.
#
# Prints two lines for $GITHUB_OUTPUT on success:
#   version=vX.Y.Z[-rc.N]
#   resume=true|false
# and explains itself on stderr. Exits 1 (reason on stderr) when the version
# cannot be resolved or is unsafe to release; exit 2 on bad usage.
#
# Versions: stable vMAJOR.MINOR.PATCH, or a release candidate
# vMAJOR.MINOR.PATCH-rc.N (N >= 1). No other pre-release identifiers, no build
# metadata, no leading zeros.
#
# - patch/minor/major bump the latest STABLE tag; release candidates never
#   count as "latest", so v1.0.0-rc.2 existing does not change what `patch`
#   means.
# - rc bumps the newest release candidate (v1.0.0-rc.1 -> v1.0.0-rc.2). It
#   refuses when there is no candidate yet, or when the newest candidate's
#   final version is already tagged: start a line with an explicit version.
# - A release candidate whose final version is already tagged is refused
#   (v0.9.0-rc.1 after v0.9.0).
#
# Re-run safety: when the dispatched commit already carries a tag of the
# requested kind (stable for patch/minor/major, rc for rc), a prior run tagged
# it but did not finish, so that version is resumed instead of bumped past.
# Matching on kind is what lets a commit released as v1.0.0-rc.1 later be
# promoted to v1.0.0 with a plain `major` bump. An existing tag is accepted
# only when it points at the dispatched commit. Whether a GitHub release
# already exists is checked by the workflow, not here (it needs the API).
set -euo pipefail

if [ "$#" -ne 3 ]; then
  echo "usage: $0 <patch|minor|major|rc> <explicit-version-or-empty> <commit>" >&2
  exit 2
fi

bump="$1"
override="$2"
die() { echo "$*" >&2; exit 1; }

sha="$(git rev-parse -q --verify "$3^{commit}")" || die "Unknown commit '$3'."

stable_re='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
rc_re='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)-rc\.[1-9][0-9]*$'

# Newest tag on stdin matching $1. `sort -V` is safe because each call sorts
# only one kind: all stable, or all rc (where it compares rc.10 > rc.9).
newest() { grep -E "$1" | sort -V | tail -n1 || true; }
tag_exists() { git rev-parse -q --verify "refs/tags/$1" >/dev/null; }

case "$bump" in
  patch|minor|major) kind_re="$stable_re" ;;
  rc) kind_re="$rc_re" ;;
  *) die "Unknown bump: $bump" ;;
esac

is_stable() { [[ "$1" =~ $stable_re ]]; }
is_rc() { [[ "$1" =~ $rc_re ]]; }

# Validate the whole explicit version before anything else reads it. Bash's
# =~ anchors ^/$ to the entire string, unlike grep, which matches per line and
# would accept "v1.0.0-rc.1<newline>anything" while the workflow later parses
# only the first output line.
if [ -n "$override" ] && ! is_stable "$override" && ! is_rc "$override"; then
  die "Invalid version (expected vMAJOR.MINOR.PATCH or vMAJOR.MINOR.PATCH-rc.N, no leading zeros, one line)"
fi

tag_on_head="$(git tag --points-at "$sha" | newest "$kind_re")"

if [ -n "$override" ]; then
  next="$override"
elif [ -n "$tag_on_head" ]; then
  next="$tag_on_head"
  echo "Dispatched commit is already tagged $next; resuming that release." >&2
elif [ "$bump" = rc ]; then
  latest_rc="$(git tag -l | newest "$rc_re")"
  [ -n "$latest_rc" ] || die "No release candidate to bump. Start one with an explicit version, e.g. v1.0.0-rc.1."
  base="${latest_rc%-rc.*}"
  n="${latest_rc##*-rc.}"
  if tag_exists "$base"; then
    die "The newest release candidate is $latest_rc, but $base is already tagged. Start the next candidate line with an explicit version, e.g. vX.Y.Z-rc.1."
  fi
  next="$base-rc.$((10#$n + 1))"
else
  latest="$(git tag -l | newest "$stable_re")"
  if [ -z "$latest" ]; then
    next="v0.1.0" # first release
  else
    ver="${latest#v}"
    major="${ver%%.*}"; rest="${ver#*.}"; minor="${rest%%.*}"; patch="${rest#*.}"
    # 10# forces base-10 so a stray leading zero never triggers octal errors.
    case "$bump" in
      major) major=$((10#$major + 1)); minor=0; patch=0 ;;
      minor) minor=$((10#$minor + 1)); patch=0 ;;
      patch) patch=$((10#$patch + 1)) ;;
    esac
    next="v${major}.${minor}.${patch}"
  fi
fi

if is_rc "$next"; then
  base="${next%-rc.*}"
  if tag_exists "$base"; then
    die "$base is already tagged; a release candidate for it would sort below the release."
  fi
elif ! is_stable "$next"; then
  die "Invalid version '$next' (expected vMAJOR.MINOR.PATCH or vMAJOR.MINOR.PATCH-rc.N, no leading zeros)"
fi

# An existing tag is valid only when it points at the dispatched commit.
resume=false
if tag_exists "$next"; then
  existing="$(git rev-list -n1 "refs/tags/$next")"
  if [ "$existing" != "$sha" ]; then
    die "Tag $next already exists on $existing, not the dispatched commit $sha."
  fi
  resume=true
  echo "Tag $next already exists on the dispatched commit; resuming." >&2
fi

echo "version=$next"
echo "resume=$resume"
