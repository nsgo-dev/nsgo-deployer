#!/usr/bin/env bash
# Prints VERSION=x.y.z: the pushed tag's, or for a trial run the one in nsgo.yaml. A tag that does not match nsgo.yaml stops the release.
set -euo pipefail
file=$(sed -n 's/^version: *//p' apps/deployer/nsgo.yaml)
version=$file
if [[ ${GITHUB_REF:-} == refs/tags/v* ]]; then
  version=${GITHUB_REF#refs/tags/v}
fi
if [[ $version != "$file" ]]; then
  echo "tag v$version, but apps/deployer/nsgo.yaml says $file" >&2
  exit 1
fi
echo "VERSION=$version"
