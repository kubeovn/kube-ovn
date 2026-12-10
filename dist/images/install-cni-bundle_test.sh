#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
INSTALL_SCRIPT="$SCRIPT_DIR/install-cni-bundle.sh"

work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

printf '#!/bin/sh\nexit 0\n' > "$work/kube-ovn"
chmod +x "$work/kube-ovn"
mkdir "$work/bin"
target="$work/bin/kube-ovn"
# An installation from before the bundles has a plain binary here.
cp "$work/kube-ovn" "$target"

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

bundles() {
  find "$work/bin/.kube-ovn-bundles" -mindepth 1 -maxdepth 1 | wc -l
}

links=()
for _ in 1 2 3 4; do
  bash "$INSTALL_SCRIPT" "$work/kube-ovn" "$target"
  links+=("$(readlink "$target")")
done

count=$(bundles)
[ "$count" -eq 2 ] || fail "4 installs left $count bundles, want the current one and the one before it"
[ -x "$work/bin/${links[3]}" ] || fail "the link points at ${links[3]}, which does not exist"
[ -x "$work/bin/${links[2]}" ] || fail "the bundle the last install replaced, ${links[2]}, was removed"

if bash "$INSTALL_SCRIPT" "$work/missing" "$target" 2> /dev/null; then
  fail "an install from a missing binary succeeded"
fi
[ "$(readlink "$target")" = "${links[3]}" ] || fail "a failed install moved the link off ${links[3]}"
[ -x "$target" ] || fail "a failed install removed the active bundle ${links[3]}"
count=$(bundles)
[ "$count" -eq 2 ] || fail "a failed install left $count bundles, want the active one and its own: older ones go before the copy"
bash "$INSTALL_SCRIPT" "$work/kube-ovn" "$target"
count=$(bundles)
[ "$count" -eq 2 ] || fail "an install after a failed one left $count bundles, want 2"

mkdir "$work/shim"
printf '#!/bin/sh\nexit 1\n' > "$work/shim/rm"
chmod +x "$work/shim/rm"
before=$(readlink "$target")
PATH="$work/shim:$PATH" bash "$INSTALL_SCRIPT" "$work/kube-ovn" "$target" 2> "$work/stderr" ||
  fail "an install whose cleanup could not remove a bundle failed"
grep -q "failed to remove" "$work/stderr" || fail "the install did not report the bundle it could not remove"
[ "$(readlink "$target")" != "$before" ] || fail "an install whose cleanup failed did not publish a new bundle"
