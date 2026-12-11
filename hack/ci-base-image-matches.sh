#!/usr/bin/env bash
set -euo pipefail

variant=$1
architecture=$2
shift 2

case "$variant" in
  regular)
    paths=(dist/images/Dockerfile.base dist/images/patches/ dist/images/tests/
           'dist/images/OpenBFDD-*.patch' dist/images/go-deps/)
    go_version=$(awk '/^go / {print $2; exit}' go.mod)
    ;;
  dpdk)
    paths=(dist/images/Dockerfile.base-dpdk dist/images/patches/ dist/images/tests/ovsdb-raft-rejoin.py)
    ;;
  *)
    echo "Unknown base image variant: $variant" >&2
    exit 2
    ;;
esac

for image in "$@"; do
  # Check the platform's source revision. A tag may still point to an older
  # build after a base change merges and before the scheduled build publishes.
  revision=$(docker buildx imagetools inspect --format '{{json .Image}}' "$image" |
    jq -er --arg arch "$architecture" '
      [if has("architecture") then . else .[] end
       | select(.os == "linux" and .architecture == $arch)
       | .config.Labels["org.opencontainers.image.revision"]]
      | first
      | select(type == "string" and test("^[0-9a-f]{40}$"))')
  if ! git cat-file -e "$revision^{commit}" 2>/dev/null; then
    git fetch --no-tags --depth=1 origin "$revision"
  fi
  git diff --quiet "$revision" HEAD -- "${paths[@]}"
  if [[ "$variant" == regular ]]; then
    image_go_version=$(git show "$revision:go.mod" | awk '/^go / {print $2; exit}')
    [[ "$image_go_version" == "$go_version" ]]
  fi
done
