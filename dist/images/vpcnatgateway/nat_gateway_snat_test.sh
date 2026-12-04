#!/usr/bin/env bash
set -Eeuo pipefail

# Focused regression test for SNAT rule deletion. It uses fake iptables and
# conntrack commands so it can run without CAP_NET_ADMIN.

script="$(cd "$(dirname "$0")" && pwd)/nat-gateway.sh"
tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

# Keep the script from reading an interface file left behind on the host.
export NAT_GW_ENV_FILE="$tmp_dir/nat-gateway.env"

# Load definitions without executing the command dispatcher at the end.
eval "$(sed '/^opt=\$1$/,$d' "$script")"

eip=172.18.0.10
cmd_log="$tmp_dir/cmd.log"
rules="$tmp_dir/rules"
flows="$tmp_dir/flows"

fake_iptables_save() {
  cat "$rules"
}
fake_iptables() {
  printf 'iptables %s\n' "$*" >>"$cmd_log"
}
# Fake conntrack backed by a flow table, one entry per line in the format of
# "conntrack -L": original tuple first, then the reply tuple. Only the filters
# used by del_snat are supported; an unexpected call fails the test.
conntrack() {
  printf 'conntrack %s\n' "$*" >>"$cmd_log"
  local op=$1 orig_src="" reply_dst=""
  shift
  while [ $# -gt 0 ]; do
    case $1 in
      --orig-src) orig_src=$2; shift 2 ;;
      --reply-dst) reply_dst=$2; shift 2 ;;
      *) echo "FAIL: unexpected conntrack argument: $1" >&2; return 1 ;;
    esac
  done
  local line src rdst matched=() kept=()
  while read -r line; do
    src=$(echo "$line" | awk '{print $2}'); src=${src#src=}
    rdst=$(echo "$line" | awk '{print $5}'); rdst=${rdst#dst=}
    if [ "$rdst" = "$reply_dst" ] && in_cidr "$src" "$orig_src"; then
      matched+=("$line")
    else
      kept+=("$line")
    fi
  done <"$flows"
  case $op in
    -L) [ ${#matched[@]} -eq 0 ] || printf '%s\n' "${matched[@]}" ;;
    -D)
      if [ ${#kept[@]} -eq 0 ]; then : >"$flows"; else printf '%s\n' "${kept[@]}" >"$flows"; fi
      # Like the real tool, report "no entries" as a failure.
      [ ${#matched[@]} -gt 0 ] || return 1
      ;;
    *) echo "FAIL: unexpected conntrack operation: $op" >&2; return 1 ;;
  esac
}
ip_to_int() {
  local IFS=.
  # shellcheck disable=SC2086
  set -- $1
  echo $(( ($1 << 24) + ($2 << 16) + ($3 << 8) + $4 ))
}
in_cidr() {
  local ip=$1 net=${2%/*} len=32
  [[ $2 == */* ]] && len=${2#*/}
  local mask=$(( len == 0 ? 0 : (0xffffffff << (32 - len)) & 0xffffffff ))
  [ $(( $(ip_to_int "$ip") & mask )) -eq $(( $(ip_to_int "$net") & mask )) ]
}
iptables_save_cmd=fake_iptables_save
iptables_cmd=fake_iptables

reset_state() {
  : >"$cmd_log"
  printf -- '-A SNAT_FILTER -j SHARED_SNAT\n' >"$rules"
  # SNAT flows of 10.0.1.0/24 and 10.0.2.0/24, both on the EIP.
  cat >"$flows" <<EOF
icmp src=10.0.1.5 dst=8.8.8.8 src=8.8.8.8 dst=$eip type=0 code=0 id=1
tcp src=10.0.1.6 dst=1.1.1.1 src=1.1.1.1 dst=$eip sport=443 dport=40000
icmp src=10.0.2.5 dst=8.8.8.8 src=8.8.8.8 dst=$eip type=0 code=0 id=2
EOF
}
fail() {
  echo "FAIL: $*" >&2
  exit 1
}
has_flow() {
  grep -q -- "src=$1 " "$flows"
}

# Case 1: deleting the rule removes it and the flows it translated, and leaves
# the rule and flows of another CIDR on the same EIP alone.
reset_state
cat >>"$rules" <<EOF
-A SHARED_SNAT -s 10.0.1.0/24 -o net1 -j SNAT --to-source $eip --random-fully
-A SHARED_SNAT -s 10.0.2.0/24 -o net1 -j SNAT --to-source $eip --random-fully
EOF
del_snat "$eip,10.0.1.0/24" >/dev/null
grep -q -- "iptables -t nat -D SHARED_SNAT -s 10.0.1.0/24 -o net1 -j SNAT --to-source $eip --random-fully" "$cmd_log" ||
  fail 'case 1: the SHARED_SNAT rule was not deleted'
if grep -q -- 'iptables .*10.0.2.0/24' "$cmd_log"; then fail 'case 1: the rule of another CIDR was touched'; fi
if has_flow 10.0.1.5 || has_flow 10.0.1.6; then fail 'case 1: flows of the deleted rule were kept'; fi
has_flow 10.0.2.5 || fail 'case 1: a flow of another CIDR was deleted'

# Case 2: a FIP whose internal IP is inside the CIDR shares the EIP. Its
# outbound flow has the same original source and reply destination, but it
# belongs to the FIP and must survive the deletion of the SNAT rule.
reset_state
cat >>"$rules" <<EOF
-A EXCLUSIVE_DNAT -d $eip/32 -j DNAT --to-destination 10.0.1.6
-A EXCLUSIVE_SNAT -s 10.0.1.6/32 -j SNAT --to-source $eip
-A SHARED_SNAT -s 10.0.1.0/24 -o net1 -j SNAT --to-source $eip --random-fully
EOF
del_snat "$eip,10.0.1.0/24" >/dev/null
grep -q -- "iptables -t nat -D SHARED_SNAT -s 10.0.1.0/24" "$cmd_log" ||
  fail 'case 2: the SHARED_SNAT rule was not deleted'
if has_flow 10.0.1.5; then fail 'case 2: the SNAT flow was kept'; fi
has_flow 10.0.1.6 || fail 'case 2: the outbound flow of the FIP sharing the EIP was deleted'
has_flow 10.0.2.5 || fail 'case 2: a flow of another CIDR was deleted'

# Case 3: the rule is already gone (for example, a retried deletion). There is
# nothing to delete from iptables, but the leftover flows are still flushed.
reset_state
del_snat "$eip,10.0.1.0/24" >/dev/null
if grep -q -- '^iptables ' "$cmd_log"; then fail 'case 3: iptables was called for a missing rule'; fi
if has_flow 10.0.1.5 || has_flow 10.0.1.6; then fail 'case 3: leftover flows were kept'; fi
has_flow 10.0.2.5 || fail 'case 3: a flow of another CIDR was deleted'

# Case 4: no flow to flush. conntrack reports a failure, which del_snat ignores.
reset_state
: >"$flows"
printf -- "-A SHARED_SNAT -s 10.0.1.0/24 -o net1 -j SNAT --to-source $eip --random-fully\n" >>"$rules"
del_snat "$eip,10.0.1.0/24" >/dev/null

echo 'PASS: del_snat removes the rule and flushes only the conntrack entries it translated'
