#!/bin/bash

if [[ -d /run/kube-ovn-ovs-startup ]]; then
  if ! touch /run/kube-ovn-ovs-startup/uninstalling; then
    echo "failed to mark OVS components for uninstall" >&2
    exit 1
  fi
fi

for lock in \
  /var/run/openvswitch/ovsdb-server.kube-ovn.lock \
  /var/run/openvswitch/ovs-vswitchd.kube-ovn.lock \
  /var/run/ovn/ovn-controller.kube-ovn.lock; do
  if [[ -d ${lock%/*} ]] && ! flock --timeout 20 "$lock" true; then
    echo "timed out waiting for ${lock##*/}" >&2
    exit 1
  fi
done

# Remove geneve_sys_6081 interface by setting ovn-encap-type to a deprecated value.
# Otherwise we need extra permission to remove the interface.
ovs-vsctl --timeout=5 --no-wait set open . external_ids:ovn-encap-type=stt
/usr/share/openvswitch/scripts/ovs-ctl stop
ovs-dpctl del-dp ovs-system

# Only delete the nft table owned by Kube-OVN.
nft list table ip kube-ovn >/dev/null 2>&1 && nft delete table ip kube-ovn || true
nft list table ip6 kube-ovn >/dev/null 2>&1 && nft delete table ip6 kube-ovn || true

iptables -t nat -D PREROUTING -j OVN-PREROUTING -m comment --comment "kube-ovn prerouting rules"
iptables -t nat -D POSTROUTING -j OVN-POSTROUTING -m comment --comment "kube-ovn postrouting rules"
iptables -t nat -F OVN-PREROUTING
iptables -t nat -X OVN-PREROUTING
iptables -t nat -F OVN-POSTROUTING
iptables -t nat -X OVN-POSTROUTING
iptables -t nat -F OVN-NAT-POLICY
iptables -t nat -X OVN-NAT-POLICY
iptables -t nat -F OVN-MASQUERADE
iptables -t nat -X OVN-MASQUERADE
iptables -t filter -D INPUT -m set --match-set ovn40subnets dst -j ACCEPT
iptables -t filter -D INPUT -m set --match-set ovn40subnets src -j ACCEPT
iptables -t filter -D INPUT -m set --match-set ovn40services dst -j ACCEPT
iptables -t filter -D INPUT -m set --match-set ovn40services src -j ACCEPT
iptables -t filter -D INPUT -p tcp -m mark ! --mark 0x4000/0x4000 -m set --match-set ovn40services dst -m conntrack --ctstate NEW -j REJECT
iptables -t filter -D FORWARD -m set --match-set ovn40subnets dst -j ACCEPT
iptables -t filter -D FORWARD -m set --match-set ovn40subnets src -j ACCEPT
iptables -t filter -D FORWARD -m set --match-set ovn40services dst -j ACCEPT
iptables -t filter -D FORWARD -m set --match-set ovn40services src -j ACCEPT
iptables -t filter -D OUTPUT -p udp -m udp --dport 6081 -j MARK --set-xmark 0x0
iptables -t filter -D OUTPUT -p udp -m udp --dport 4789 -j MARK --set-xmark 0x0
delete_iptables_rule() {
  local cmd="$1"
  shift
  local out rules
  if ! out=$("${cmd}" -w 5 "$@" 2>&1); then
    # Legacy deletion can fail before checking the rule. Use a read-only dump:
    # legacy -S needs /run/xtables.lock, and save without -t reads the root-only
    # /proc/net/{ip,ip6}_tables_names files.
    if [[ "${out}" == *"(legacy): Couldn't load match \`set':No such file or directory"* ||
          "${out}" == *"can't open lock file /run/xtables.lock: Permission denied"* ]]; then
      case "${cmd}" in
        iptables|ip6tables|iptables-legacy|ip6tables-legacy)
          if rules=$("${cmd%-legacy}-legacy-save" -t raw 2>&1); then
            if [[ $'\n'"${rules}" == *$'\n'":$4 "* && $'\n'"${rules}" != *$'\n'"-A $4 "* ]]; then
              return 0
            fi
          else
            # libiptc reports ENOPROTOOPT as "iptables who?" when the legacy kernel interface is unavailable.
            case "${rules}" in
              *"Cannot initialize: Table does not exist"*|*"Cannot initialize: Address family not supported"*|*"Cannot initialize: Protocol not supported"*|*"Cannot initialize: iptables who? (do you need to insmod?)"*)
                return 0
                ;;
            esac
            echo "failed to inspect the legacy raw table for ${cmd} $4: ${rules}" >&2
          fi
          ;;
      esac
    fi
    if [[ "${out}" != *"does a matching rule exist"* && "${out}" != *"No chain/target/match by that name"* && "${out}" != *"does not exist"* && "${out}" != *"doesn't exist"* && "${out}" != *"Table does not exist"* && "${out}" != *"Address family not supported"* && "${out}" != *"Protocol not supported"* ]]; then
      echo "failed to delete rule via ${cmd} $*: ${out}" >&2
      return 1
    fi
  fi
  return 0
}

ret=0
for port in 6081 4789; do
  for cmd in iptables iptables-nft iptables-legacy; do
    if command -v "${cmd}" >/dev/null 2>&1; then
      delete_iptables_rule "${cmd}" -t raw -D PREROUTING -p udp -m udp --dport "${port}" -m set --match-set ovn40tunnel-remote-ips src -m set --match-set ovn40local-encap-ips dst -j NOTRACK || ret=1
      delete_iptables_rule "${cmd}" -t raw -D OUTPUT -p udp -m udp --dport "${port}" -m set --match-set ovn40local-encap-ips src -m set --match-set ovn40tunnel-remote-ips dst -j NOTRACK || ret=1
    fi
  done
done
iptables -t filter -D OUTPUT -p tcp -m mark ! --mark 0x4000/0x4000 -m set --match-set ovn40services dst -m conntrack --ctstate NEW -j REJECT
iptables -t mangle -D PREROUTING -m comment --comment "kube-ovn prerouting rules" -j OVN-PREROUTING
iptables -t mangle -D POSTROUTING -m comment --comment "kube-ovn postrouting rules" -j OVN-POSTROUTING
iptables -t mangle -D OUTPUT -m comment --comment "kube-ovn output rules" -j OVN-OUTPUT
iptables -t mangle -F OVN-PREROUTING
iptables -t mangle -X OVN-PREROUTING
iptables -t mangle -F OVN-OUTPUT
iptables -t mangle -X OVN-OUTPUT
iptables -t mangle -F OVN-POSTROUTING
iptables -t mangle -X OVN-POSTROUTING

sleep 1

ipset destroy ovn40subnets-nat
ipset destroy ovn40subnets
ipset destroy ovn40subnets-distributed-gw
ipset destroy ovn40local-pod-ip-nat
ipset destroy ovn40other-node
ipset destroy ovn40tunnel-remote-ips
ipset destroy ovn40local-encap-ips
ipset destroy ovn40services
ipset destroy ovn40subnets-nat-policy

ip6tables -t nat -D PREROUTING -j OVN-PREROUTING -m comment --comment "kube-ovn prerouting rules"
ip6tables -t nat -D POSTROUTING -j OVN-POSTROUTING -m comment --comment "kube-ovn postrouting rules"
ip6tables -t nat -F OVN-PREROUTING
ip6tables -t nat -X OVN-PREROUTING
ip6tables -t nat -F OVN-POSTROUTING
ip6tables -t nat -X OVN-POSTROUTING
ip6tables -t nat -F OVN-NAT-POLICY
ip6tables -t nat -X OVN-NAT-POLICY
ip6tables -t nat -F OVN-MASQUERADE
ip6tables -t nat -X OVN-MASQUERADE
ip6tables -t filter -D INPUT -m set --match-set ovn60subnets dst -j ACCEPT
ip6tables -t filter -D INPUT -m set --match-set ovn60subnets src -j ACCEPT
ip6tables -t filter -D INPUT -m set --match-set ovn60services dst -j ACCEPT
ip6tables -t filter -D INPUT -m set --match-set ovn60services src -j ACCEPT
ip6tables -t filter -D INPUT -p tcp -m mark ! --mark 0x4000/0x4000 -m set --match-set ovn60services dst -m conntrack --ctstate NEW -j REJECT
ip6tables -t filter -D FORWARD -m set --match-set ovn60subnets dst -j ACCEPT
ip6tables -t filter -D FORWARD -m set --match-set ovn60subnets src -j ACCEPT
ip6tables -t filter -D FORWARD -m set --match-set ovn60services dst -j ACCEPT
ip6tables -t filter -D FORWARD -m set --match-set ovn60services src -j ACCEPT
ip6tables -t filter -D OUTPUT -p udp -m udp --dport 6081 -j MARK --set-xmark 0x0
ip6tables -t filter -D OUTPUT -p udp -m udp --dport 4789 -j MARK --set-xmark 0x0
for port in 6081 4789; do
  for cmd in ip6tables ip6tables-nft ip6tables-legacy; do
    if command -v "${cmd}" >/dev/null 2>&1; then
      delete_iptables_rule "${cmd}" -t raw -D PREROUTING -p udp -m udp --dport "${port}" -m set --match-set ovn60tunnel-remote-ips src -m set --match-set ovn60local-encap-ips dst -j NOTRACK || ret=1
      delete_iptables_rule "${cmd}" -t raw -D OUTPUT -p udp -m udp --dport "${port}" -m set --match-set ovn60local-encap-ips src -m set --match-set ovn60tunnel-remote-ips dst -j NOTRACK || ret=1
    fi
  done
done
ip6tables -t filter -D OUTPUT -p tcp -m mark ! --mark 0x4000/0x4000 -m set --match-set ovn60services dst -m conntrack --ctstate NEW -j REJECT
ip6tables -t mangle -D PREROUTING -m comment --comment "kube-ovn prerouting rules" -j OVN-PREROUTING
ip6tables -t mangle -D POSTROUTING -m comment --comment "kube-ovn postrouting rules" -j OVN-POSTROUTING
ip6tables -t mangle -D OUTPUT -m comment --comment "kube-ovn output rules" -j OVN-OUTPUT
ip6tables -t mangle -F OVN-PREROUTING
ip6tables -t mangle -X OVN-PREROUTING
ip6tables -t mangle -F OVN-OUTPUT
ip6tables -t mangle -X OVN-OUTPUT
ip6tables -t mangle -F OVN-POSTROUTING
ip6tables -t mangle -X OVN-POSTROUTING

sleep 1

ipset destroy ovn60subnets-nat
ipset destroy ovn60subnets
ipset destroy ovn60subnets-distributed-gw
ipset destroy ovn60local-pod-ip-nat
ipset destroy ovn60other-node
ipset destroy ovn60tunnel-remote-ips
ipset destroy ovn60local-encap-ips
ipset destroy ovn60services
ipset destroy ovn60subnets-nat-policy

rm -rf /var/run/openvswitch/*
rm -rf /var/run/ovn/*
rm -rf /etc/openvswitch/*
rm -rf /etc/ovn/*
rm -rf /var/log/openvswitch/*
rm -rf /var/log/ovn/*
rm -rf /etc/ovs_ipsec_keys/*

# default
rm -rf /etc/cni/net.d/00-kube-ovn.conflist
# default
rm -rf /etc/cni/net.d/01-kube-ovn.conflist

if [ "${ret}" -ne 0 ]; then
  exit "${ret}"
fi
