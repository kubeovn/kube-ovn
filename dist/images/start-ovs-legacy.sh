#!/bin/bash
set -euo pipefail

# Compatibility entrypoint for DaemonSets rendered before ovs-ovn was split
# into separate component containers. Those manifests invoke start-ovs.sh with
# no arguments, so keep their single-container lifecycle intact.

HW_OFFLOAD=${HW_OFFLOAD:-false}
ENABLE_SSL=${ENABLE_SSL:-false}

function invalidate_ovs_configuration_owner {
  local owner="legacy-${POD_NAME:-legacy}"
  command ovs-vsctl --timeout=5 --no-wait set Open_vSwitch . \
    external_ids:kube-ovn-ovs-config-owner="$owner" \
    external_ids:kube-ovn-ovn-controller-config-owner="$owner" \
    >/dev/null 2>&1 || true
}
. /kube-ovn/ovn-db-ssl-options.sh
ENABLE_OVN_IPSEC=${ENABLE_OVN_IPSEC:-false}
OVN_DB_IPS=${OVN_DB_IPS:-}
OVN_SB_ADDR=${OVN_SB_ADDR:-}
TUNNEL_TYPE=${TUNNEL_TYPE:-geneve}
FLOW_LIMIT=${FLOW_LIMIT:-10}
DEBUG_WRAPPER=${DEBUG_WRAPPER:-}
OVN_REMOTE_PROBE_INTERVAL=${OVN_REMOTE_PROBE_INTERVAL:-10000}
OVN_REMOTE_OPENFLOW_INTERVAL=${OVN_REMOTE_OPENFLOW_INTERVAL:-180}

echo "OVN_REMOTE_PROBE_INTERVAL is set to $OVN_REMOTE_PROBE_INTERVAL"
echo "OVN_REMOTE_OPENFLOW_INTERVAL is set to $OVN_REMOTE_OPENFLOW_INTERVAL"

# https://bugs.launchpad.net/neutron/+bug/1776778
if grep -q "3.10.0-862" /proc/version
then
    echo "kernel version 3.10.0-862 has a nat related bug that will affect ovs function, please update to a version greater than 3.10.0-898"
    exit 1
fi

# https://bugs.launchpad.net/ubuntu/+source/linux/+bug/1794232
if [ ! -f "/proc/net/if_inet6" ] && grep -q "3.10" /proc/version ; then
    echo "geneve requires ipv6, please add ipv6.disable=0 to kernel follow the instruction below:"
    echo "
vi /etc/default/grub
find GRUB_CMDLINE_LINUX=  and change ipv6.disable=1 to ipv6.disable=0
grub2-mkconfig -o /boot/grub2/grub.cfg
reboot
cat /proc/cmdline"
    exit 1
fi

function cgroup_match {
  if [ $1 -le 0 ]; then
    return 1
  fi
  [ "$(cat "/proc/$1/cgroup" 2>/dev/null)" = "$(cat /proc/self/cgroup 2>/dev/null)" ]
}

function shared_daemons_healthy {
  local controller_pid
  ovsdb-client --timeout=5 list-dbs >/dev/null 2>&1 || return 1
  ovs-appctl -T 5 -t ovs-vswitchd version >/dev/null 2>&1 || return 1
  /usr/share/ovn/scripts/ovn-ctl status_controller >/dev/null 2>&1 || return 1
  controller_pid=$(cat /var/run/ovn/ovn-controller.pid 2>/dev/null) || return 1
  [[ "$controller_pid" =~ ^[1-9][0-9]*$ ]] || return 1
  ovn-appctl -T 5 -t "/var/run/ovn/ovn-controller.$controller_pid.ctl" version >/dev/null 2>&1
}

function current_revision_status {
  local status=0
  timeout 4s bash /kube-ovn/start-ovs.sh ovs-vswitchd __revision_status || status=$?
  return "$status"
}

function legacy_startup_should_stay_passive {
  local status=0
  current_revision_status || status=$?
  ((status == 1)) && shared_daemons_healthy
}

function quit {
  set -x
  gen_name=$(kubectl -n "${POD_NAMESPACE}" get pod "${POD_NAME}" -o jsonpath='{.metadata.generateName}')
  revision_hash=$(kubectl -n "${POD_NAMESPACE}" get pod "${POD_NAME}" -o jsonpath='{.metadata.labels.controller-revision-hash}')
  revision=$(kubectl -n "${POD_NAMESPACE}" get controllerrevision "${gen_name}${revision_hash}" --ignore-not-found -o jsonpath='{.revision}')
  ds_name=${gen_name%-}
  latest_revision=$(kubectl -n "${POD_NAMESPACE}" get controllerrevision --no-headers | awk '$2 == "daemonset.apps/'$ds_name'" {print $3}' | sort -nr | head -n1)
  if [ "x$revision" = "x" -o "x$latest_revision" = "x$revision" ]; then
    # stop ovn-controller/ovs only when the processes are in the same cgroup
    pid=$( (/usr/share/ovn/scripts/ovn-ctl status_controller || printf '\n0') | tail -n1 | awk '{print $NF}')
    if cgroup_match "${pid}" self; then
      /usr/share/ovn/scripts/grace_stop_ovn_controller
    fi
    pid=$( (/usr/share/openvswitch/scripts/ovs-ctl status || printf '\novsdb-server 0') | grep ovsdb-server | tail -n1 | awk '{print $NF}')
    if cgroup_match "${pid}" self; then
      /usr/share/openvswitch/scripts/ovs-ctl --no-ovs-vswitchd stop
    fi
    pid=$( (/usr/share/openvswitch/scripts/ovs-ctl status || printf '\novs-vswitchd 0') | grep ovs-vswitchd | tail -n1 | awk '{print $NF}')
    if cgroup_match "${pid}" self; then
      /usr/share/openvswitch/scripts/ovs-ctl --no-ovsdb-server stop
    fi
  fi

  exit 0
}
trap quit EXIT

# A replacement may already own the shared daemons while this legacy container
# is starting. Do not undo that takeover when the Pod is superseded.
if legacy_startup_should_stay_passive; then
  echo "legacy supervisor is superseded by a healthy replacement; staying passive"
  while true; do
    sleep 60
  done
fi

# update links to point to the iptables binaries
iptables -V

# Keep OVSDB sockets group-writable for the non-root TProxy helper, including
# after monitor restarts. bind() applies the umask even after OVS sets FD mode 0770.
/usr/share/openvswitch/scripts/ovs-ctl restart --no-ovs-vswitchd --system-id=random --ovsdb-server-umask=0007 --ovsdb-server-wrapper="${DEBUG_WRAPPER}"
invalidate_ovs_configuration_owner
# Restrict the number of pthreads ovs-vswitchd creates to reduce the
# amount of RSS it uses on hosts with many cores
# https://bugzilla.redhat.com/show_bug.cgi?id=1571379
# https://bugzilla.redhat.com/show_bug.cgi?id=1572797
if [[ $(nproc) -gt 12 ]]; then
    ovs-vsctl --no-wait set Open_vSwitch . other_config:n-revalidator-threads=4
    ovs-vsctl --no-wait set Open_vSwitch . other_config:n-handler-threads=10
fi

if [ "$HW_OFFLOAD" = "true" ]; then
  ovs-vsctl --no-wait set open_vswitch . other_config:hw-offload=true
else
  ovs-vsctl --no-wait set open_vswitch . other_config:hw-offload=false
fi

# avoid warnings caused by ovs-vsctl
ovsdb_server_ctl="/var/run/openvswitch/ovsdb-server.$(cat /var/run/openvswitch/ovsdb-server.pid).ctl"
ovs-appctl -t "$ovsdb_server_ctl" vlog/set jsonrpc:file:err
ovs-appctl -t "$ovsdb_server_ctl" vlog/set reconnect:file:err

function handle_underlay_bridges() {
  bridges=($(ovs-vsctl --no-heading --columns=name find bridge external-ids:vendor=kube-ovn))
  for br in "${bridges[@]}"; do
    if ! ip link show "$br" >/dev/null; then
      # the bridge does not exist, leave it to be handled by kube-ovn-cni
      echo "deleting ovs bridge $br"
      ovs-vsctl --no-wait del-br "$br"
    fi
  done

  bridges=($(ovs-vsctl --no-heading --columns=name find bridge external-ids:vendor=kube-ovn external-ids:exchange-link-name=true))
  for br in "${bridges[@]}"; do
    if [ -z $(ip link show $br type openvswitch 2>/dev/null || true) ]; then
      # the bridge does not exist, leave it to be handled by kube-ovn-cni
      echo "deleting ovs bridge $br"
      ovs-vsctl --no-wait del-br "$br"
    fi
  done
}

function restoreProviderBridgeDefaultFlow() {
  local mappings br flows restored rc i
  for i in $(seq 1 10); do
    if mappings=$(ovs-vsctl --if-exists get open . external-ids:ovn-bridge-mappings); then
      break
    fi
    if [ "$i" -eq 10 ]; then
      echo "failed to get ovn-bridge-mappings"
      return 1
    fi
    echo "failed to get ovn-bridge-mappings, retrying"
    sleep 1
  done

  mappings=$(echo "$mappings" | tr -d '"')
  if [ -z "$mappings" ]; then
    echo "no provider bridge mapping found, skip restoring default flows"
    return 0
  fi

  for br in $(echo "$mappings" | tr ',' '\n' | awk -F: 'NF == 2 && $2 != "" {print $2}' | sort -u); do
    if ovs-vsctl br-exists "$br"; then
      :
    else
      rc=$?
      if [ "$rc" -eq 2 ]; then
        continue
      fi
      echo "failed to check whether bridge $br exists"
      return 1
    fi
    if ! ovs-vsctl --timeout=30 wait-until bridge "$br" datapath_id!='[]'; then
      echo "bridge $br is not ready"
      return 1
    fi

    restored=false
    for i in $(seq 1 11); do
      if flows=$(ovs-ofctl dump-flows "$br" table=0); then
        if echo "$flows" | grep -qE 'priority=0,? actions=NORMAL$'; then
          restored=true
          break
        fi
        if [ "$i" -eq 11 ]; then
          break
        fi
        echo "restoring default flow on provider bridge $br"
        ovs-ofctl add-flow "$br" "priority=0,actions=NORMAL" || true
      else
        echo "failed to dump flows of bridge $br, retrying"
      fi
      sleep 1
    done
    if [ "$restored" != true ]; then
      echo "failed to restore default flow on bridge $br"
      return 1
    fi
  done
}

handle_underlay_bridges

# Persisted marked intent also gates a restart when an old deployment has
# removed the sidecar. Only the coordinated cleanup may remove that intent.
ovs-vsctl --no-wait set Open_vSwitch . external-ids:ovn-encap-type="${TUNNEL_TYPE}"
protection_mark=$(ovs-vsctl --if-exists get Open_vSwitch . external_ids:ovn-ipsec-protection-mark)
if [[ "$ENABLE_OVN_IPSEC" == true || "$protection_mark" != '[]' && -n "$protection_mark" || -e /run/kube-ovn-ipsec-protection/required || -L /run/kube-ovn-ipsec-protection/required ]]; then
  ovn-controller --version | grep -Fx 'IPsec output protection version 1'
  echo 'Waiting for IPsec preparation or live protection before restoring the OVS datapath'
  while true; do
    protection_ovs_uuid=$(ovs-vsctl get Open_vSwitch . _uuid)
    if /kube-ovn/kube-ovn-ipsec --check=startup --ovs-uuid="$protection_ovs_uuid"; then
      break
    fi
    # A finite cleanup init may have released protection and exited between
    # our first read and the probe. Recheck the disabled startup condition.
    if [[ "$ENABLE_OVN_IPSEC" != true && ! -e /run/kube-ovn-ipsec-protection/required && ! -L /run/kube-ovn-ipsec-protection/required ]]; then
      protection_mark=$(ovs-vsctl --if-exists get Open_vSwitch . external_ids:ovn-ipsec-protection-mark)
      if [[ "$protection_mark" == '[]' || -z "$protection_mark" ]]; then
        break
      fi
    fi
    sleep 1
  done
fi

# Start vswitchd. restart will automatically set/unset flow-restore-wait which is not what we want
/usr/share/openvswitch/scripts/ovs-ctl restart --no-ovsdb-server --system-id=random --no-mlockall --ovs-vswitchd-wrapper="$DEBUG_WRAPPER"
/usr/share/openvswitch/scripts/ovs-ctl --protocol=udp --dport=6081 enable-protocol

restoreProviderBridgeDefaultFlow

function gen_conn_str {
  if [[ -z "${OVN_DB_IPS}" ]]; then
    if [[ "$ENABLE_SSL" == "false" ]]; then
      x="tcp:[${OVN_SB_SERVICE_HOST}]:${OVN_SB_SERVICE_PORT}"
    else
      x="ssl:[${OVN_SB_SERVICE_HOST}]:${OVN_SB_SERVICE_PORT}"
    fi
  else
    t=$(echo -n "${OVN_DB_IPS}" | sed 's/[[:space:]]//g' | sed 's/,/ /g')
    local port=${1:-${KUBE_OVN_SB_PORT:-6642}}
    if [[ "$ENABLE_SSL" == "false" ]]; then
      x=$(for i in ${t}; do echo -n "tcp:[$i]:${port}",; done| sed 's/,$//')
    else
      x=$(for i in ${t}; do echo -n "ssl:[$i]:${port}",; done| sed 's/,$//')
    fi
  fi
  echo "$x"
}
# Set remote ovn-sb for ovn-controller to connect to
invalidate_ovs_configuration_owner
ovs-vsctl set open . external-ids:ovn-remote="${OVN_SB_ADDR:-$(gen_conn_str "${KUBE_OVN_SB_PORT:-6642}")}"
ovs-vsctl set open . external-ids:ovn-remote-probe-interval="${OVN_REMOTE_PROBE_INTERVAL}"
ovs-vsctl set open . external-ids:ovn-openflow-probe-interval="${OVN_REMOTE_OPENFLOW_INTERVAL}"

ovs-vsctl set open . external-ids:ovn-match-northd-version="true"
ovs-vsctl set open . external-ids:ovn-encap-type="${TUNNEL_TYPE}"
ovs-vsctl set open . external-ids:hostname="${NODE_NAME}"

# Start ovn-controller
if [[ "$ENABLE_SSL" == "false" ]]; then
  /usr/share/ovn/scripts/ovn-ctl --ovn-controller-wrapper="$DEBUG_WRAPPER" restart_controller
else
  ovn_controller_ssl_groups=()
  ssl_groups=$(ovn_db_ssl_groups) || exit 1
  if [[ -n "$ssl_groups" ]]; then
    ovn_controller_ssl_groups+=(--ovn-controller-ssl-groups="$ssl_groups")
  fi
  /usr/share/ovn/scripts/ovn-ctl --ovn-controller-ssl-key=/var/run/tls/key --ovn-controller-ssl-cert=/var/run/tls/cert --ovn-controller-ssl-ca-cert=/var/run/tls/cacert "${ovn_controller_ssl_groups[@]}" --ovn-controller-wrapper="$DEBUG_WRAPPER" restart_controller
  KUBE_OVN_SPLIT_OVS=true bash /kube-ovn/kube-ovn-tls-reload.sh ovs &
fi

chmod 600 /etc/openvswitch/*
tail --follow=name --retry /var/log/ovn/ovn-controller.log
