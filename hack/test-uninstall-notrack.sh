#!/usr/bin/env bash
set -eu

# Exercise the real deletion helper without running the destructive uninstall.
script=$(dirname "$0")/../dist/images/uninstall.sh
helper=$(mktemp)
trap 'rm -f "$helper"' EXIT
sed -n '/^delete_iptables_rule() {$/,/^}$/p' "$script" > "$helper"
source "$helper"

mock_delete() {
  [[ $* == "-w 5 -t raw -D $chain "* ]] || return 1
  printf '%s\n' "$diagnostic" >&2
  return 2
}

mock_save() {
  [[ $# == 2 && $* == "-t raw" ]] || return 1
  printf '%s\n' "$listing"
  return "$list_status"
}

iptables-legacy() { mock_delete "$@"; }
ip6tables-legacy() { mock_delete "$@"; }
iptables() { mock_delete "$@"; }
ip6tables() { mock_delete "$@"; }
ip6tables-nft() { mock_delete "$@"; }
iptables-legacy-save() { mock_save "$@"; }
ip6tables-legacy-save() { mock_save "$@"; }

cleanup() {
  delete_iptables_rule "$cmd" -t raw -D "$chain" -m set --match-set "${prefix}local-encap-ips" dst -j NOTRACK
}

expect_failure() {
  if cleanup 2>/dev/null; then
    echo "unexpected cleanup success for $cmd $chain: $diagnostic, listing '$listing', status $list_status" >&2
    exit 1
  fi
}

missing_match=$'Warning: Extension set is not supported, missing kernel module?\n'"ip6tables v1.8.11 (legacy): Couldn't load match \`set':No such file or directory"
lock_denied="Fatal: can't open lock file /run/xtables.lock: Permission denied"
list_status=0
for cmd in iptables ip6tables iptables-legacy ip6tables-legacy; do
  prefix=ovn40
  if [[ "$cmd" == ip6tables* ]]; then
    prefix=ovn60
  fi
  for diagnostic in "$missing_match" "$lock_denied"; do
    for chain in PREROUTING OUTPUT; do
      raw=$'*raw\n:PREROUTING ACCEPT [0:0]\n:OUTPUT ACCEPT [0:0]'
      listing="$raw"$'\nCOMMIT'
      cleanup
      other_chain=OUTPUT
      if [[ "$chain" == OUTPUT ]]; then
        other_chain=PREROUTING
      fi
      listing="$raw"$'\n'"-A $other_chain -j NOTRACK"$'\nCOMMIT'
      cleanup
      listing="$raw"$'\n'"-A $chain -j NOTRACK"$'\nCOMMIT'
      expect_failure
      listing=''
      expect_failure
      list_status=1
      listing='ip6tables-save v1.8.11 (legacy): Cannot initialize: Permission denied (you must be root)'
      expect_failure
      listing='ip6tables-save v1.8.11 (legacy): Cannot initialize: Table does not exist (do you need to insmod?)'
      cleanup
      listing='ip6tables-save v1.8.11 (legacy): Cannot initialize: iptables who? (do you need to insmod?)'
      cleanup
      listing='ip6tables-save v1.8.11 (legacy): Cannot initialize: Module is wrong version'
      expect_failure
      list_status=0
    done
  done
done

diagnostic='Permission denied (you must be root)'
expect_failure
diagnostic='xtables lock failed: Resource temporarily unavailable'
expect_failure
cmd=ip6tables-nft
diagnostic="$lock_denied"
expect_failure
