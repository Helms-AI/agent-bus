#!/usr/bin/env bash
# Exercise the launcher's public default download from an empty user directory.
set -euo pipefail
tag=${1:?expected the verified release tag}
[[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]
launcher="$(pwd -P)/plugins/agent-bus/scripts/bootstrap.mjs"
node_bin=$(node -p 'process.execPath')
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
scratch=$(cd "$scratch" && pwd -P)
mkdir "$scratch/user" "$scratch/project"
cd "$scratch/project"

bootstrap_local() {
  env -i HOME="$scratch/user" PATH=/usr/bin:/bin "$node_bin" "$launcher" --mode local --json "$@"
}

bootstrap_local --force > "$scratch/setup.json"
jq -e --arg version "${tag#v}" --arg bin "$scratch/user/.local/bin/agent-bus" \
  '.ok and .performedSetup and .mode == "local" and .version == $version and .binPath == $bin' \
  "$scratch/setup.json" >/dev/null
bootstrap_local > "$scratch/restart.json"
jq -e --arg version "${tag#v}" \
  '.ok and .alreadyReady and .mode == "local" and .version == $version' "$scratch/restart.json" >/dev/null
echo "Verified first install and restart for $tag"
