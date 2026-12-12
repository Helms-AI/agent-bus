#!/usr/bin/env bash
# GoReleaser replaces version.Version at link time. Check the unmodified
# source first so an unrelated tag cannot relabel the launcher or binary.
set -euo pipefail
tag=${1:?expected the release tag}
plugin=$(jq -er '.version' plugins/agent-bus/.claude-plugin/plugin.json)
if [[ ! "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ || "$tag" != "v$plugin" ]]; then
  echo "The release tag must match the marketplace plugin (v$plugin)." >&2
  exit 1
fi
go run ./cmd/agent-bus --version --json |
  jq -e --arg version "$plugin" '.version == $version and .channel == "stable"' >/dev/null || {
    echo "The Go runtime must declare the stable launcher version $plugin." >&2
    exit 1
  }
