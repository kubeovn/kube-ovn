#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
INSTALL_SCRIPT="$SCRIPT_DIR/install.sh"

grep -Fxq 'MAC_LEARNING_FALLBACK=${MAC_LEARNING_FALLBACK:-true}' "$INSTALL_SCRIPT"

extract_cni_arg() {
  local fallback=$1
  awk -v fallback="$fallback" '
    /^      - name: cni-server$/ { in_cni_server = 1 }
    in_cni_server && /^        env:$/ { exit }
    in_cni_server && /--mac-learning-fallback=\$MAC_LEARNING_FALLBACK$/ {
      sub(/\$MAC_LEARNING_FALLBACK$/, fallback)
      print
    }
  ' "$INSTALL_SCRIPT"
}

default_arg=$(extract_cni_arg true)
grep -Fxq -- '          - --mac-learning-fallback=true' <<<"$default_arg"

disabled_arg=$(extract_cni_arg false)
grep -Fxq -- '          - --mac-learning-fallback=false' <<<"$disabled_arg"

echo 'install.sh MAC learning fallback tests passed'
