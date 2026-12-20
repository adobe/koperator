#!/usr/bin/env bash
# Fail unless the docs version and latest_version name the same published,
# non-prerelease GitHub release. Run from the repository root; needs gh auth.
set -euo pipefail

CONFIG=config/_default/config.toml
REPOSITORY="${GITHUB_REPOSITORY:-adobe/koperator}"

read_param() {
  sed -n "s/^[[:space:]]*$1[[:space:]]*=[[:space:]]*\"\([^\"]*\)\".*/\1/p" "$CONFIG" | head -n 1
}

VERSION=$(read_param version)
LATEST=$(read_param latest_version)

if [ -z "$VERSION" ] || [ "$VERSION" != "$LATEST" ]; then
  echo "::error file=$CONFIG::params.version ('$VERSION') and params.latest_version ('$LATEST') must name the same release." >&2
  exit 1
fi

if ! FLAGS=$(gh release view "$VERSION" --repo "$REPOSITORY" \
  --json isDraft,isPrerelease --jq '.isDraft or .isPrerelease'); then
  echo "::error file=$CONFIG::$VERSION is not a GitHub release of $REPOSITORY." >&2
  exit 1
fi

if [ "$FLAGS" != "false" ]; then
  echo "::error file=$CONFIG::Docs require a published, non-prerelease GitHub release; $VERSION is a draft or prerelease." >&2
  exit 1
fi

echo "Validated published release $VERSION of $REPOSITORY"
