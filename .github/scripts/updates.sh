#!/usr/bin/env bash
# Usage: updates.sh PACKAGES MANIFEST...
# Merges the update manifests of the jobs that each built the app for some systems into PACKAGES/releases/nsgo-update.yaml, signs it with NSGO_UPDATES_KEY, and checks it against the packages beside it with the key that is built into the app.
set -euo pipefail
packages=$1
shift
if [[ -z ${NSGO_UPDATES_KEY:-} ]]; then
  echo "::notice::There is no NSGO_UPDATES_KEY, so the update manifest is neither signed nor checked."
  exit 0
fi
releases=$packages/releases
# A manifest names its packages by relative paths, so each has to lie beside them while it is merged.
parts=()
trap 'rm -f ${parts[@]+"${parts[@]}"}' EXIT
for manifest; do
  part=$releases/.part-${#parts[@]}.yaml
  cp "$manifest" "$part"
  parts+=("$part")
done
go tool nsgo sign updates -o "$releases/nsgo-update.yaml" "${parts[@]}"
go tool nsgo publish preflight updates -version "$VERSION" -output "$packages" apps/deployer
