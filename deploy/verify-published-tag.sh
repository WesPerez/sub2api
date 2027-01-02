#!/usr/bin/env bash
# GHCR can return "not found" immediately after a successful tag write.
# Inspect only. A visible tag with the wrong digest must fail immediately.
set -euo pipefail

ref="${1:?expected a published image tag}"
expected="${2:?expected an image digest}"
[[ "$expected" =~ ^sha256:[0-9a-f]{64}$ ]] || exit 1
for delay in 0 1 2 4 8; do
  if (( delay )); then sleep "$delay"; fi
  if manifest=$(timeout 30s docker buildx imagetools inspect "$ref" --format '{{json .}}' 2>&1); then
    actual=$(jq -er '.manifest.digest' <<< "$manifest")
    if [[ "$actual" != "$expected" ]]; then
      echo "::error::After write, $ref digest $actual != $expected" >&2
      exit 1
    fi
    echo "Verified $ref @ $actual"
    exit 0
  fi
  if ! grep -Eqi 'not found|manifest unknown|name unknown' <<< "$manifest"; then
    echo "::error::Cannot inspect $ref after publication" >&2
    exit 1
  fi
done
echo "::error::Published tag $ref is still missing" >&2
exit 1
