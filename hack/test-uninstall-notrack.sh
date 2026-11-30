#!/usr/bin/env bash
set -eu

# Exercise the real deletion helper without running the destructive uninstall.
script=$(dirname "$0")/../dist/images/uninstall.sh
source <(sed -n '/^delete_iptables_rule() {$/,/^}$/p' "$script")

mock_iptables() {
  if [[ $* == "-w 5 -t raw -S $chain" ]]; then
    printf '%s\n' "$listing"
    return "$list_status"
  fi
  [[ $* == "-w 5 -t raw -D $chain "* ]] || return 1
  printf '%s\n' "$diagnostic" >&2
  return 2
}

cleanup() {
  delete_iptables_rule mock_iptables -t raw -D "$chain" -m set --match-set ovn60local-encap-ips dst -j NOTRACK
}

expect_failure() {
  if cleanup 2>/dev/null; then
    echo "unexpected cleanup success for $diagnostic, listing '$listing', status $list_status" >&2
    exit 1
  fi
}

diagnostic="ip6tables v1.8.11 (legacy): Couldn't load match \`set':No such file or directory"
list_status=0
for chain in PREROUTING OUTPUT; do
  listing="-P $chain ACCEPT"
  cleanup
  listing+=$'\n'"-A $chain -j NOTRACK"
  expect_failure
done
listing="-P $chain ACCEPT"
list_status=1
expect_failure
list_status=0
diagnostic='Permission denied (you must be root)'
expect_failure
diagnostic='xtables lock failed: Resource temporarily unavailable'
expect_failure
