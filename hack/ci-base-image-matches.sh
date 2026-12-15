#!/usr/bin/env bash
set -euo pipefail

variant=$1
architecture=$2
shift 2

case "$variant" in
  regular)
    paths=(dist/images/Dockerfile.base dist/images/patches/ dist/images/tests/
           'dist/images/OpenBFDD-*.patch' dist/images/go-deps/)
    go_directives=$(awk '/^(go|toolchain) / {print}' go.mod)
    ;;
  dpdk)
    paths=(dist/images/Dockerfile.base-dpdk dist/images/patches/
           dist/images/tests/ovn-localport-neighbor-discovery.py dist/images/tests/ovsdb-raft-rejoin.py)
    ;;
  *)
    echo "Unknown base image variant: $variant" >&2
    exit 2
    ;;
esac

pinned_images=()
for image in "$@"; do
  # Check the platform's source revision. A tag may still point to an older
  # build after a base change merges and before the scheduled build publishes.
  digest=$(docker buildx imagetools inspect --format '{{.Manifest.Digest}}' "$image")
  [[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]]
  pinned_image="$image@$digest"
  revision=$(docker buildx imagetools inspect --format '{{json .Image}}' "$pinned_image" |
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
    image_go_directives=$(git show "$revision:go.mod" | awk '/^(go|toolchain) / {print}')
    [[ "$image_go_directives" == "$go_directives" ]]
  fi
  pinned_images+=("$pinned_image")
done

jq -cn '$ARGS.positional' --args "${pinned_images[@]}"
