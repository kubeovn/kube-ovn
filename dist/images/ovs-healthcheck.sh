#!/bin/bash
set -euo pipefail

script_dir=$(cd "$(dirname "$0")" && pwd)
checked_pid=
OVN_DB_IPS=${OVN_DB_IPS:-}
ENABLE_SSL=${ENABLE_SSL:-false}

function recover_stale_sb_connection {
  # check if ovn-controller can write to ovn sb db
  local pid=${1:-}
  file="/var/log/ovn/ovn-controller.log"
  if [ -e "$file" ]
  then
    result=$(tail -6 "$file" 2>/dev/null || true)
    if [[ "$result" =~ "clustered database server has stale data" ]]
    then
      echo "check write to ovn sb db, clustered database server has stale data, run sb-cluster-state-reset command to restore"
      if [[ -z "$pid" ]]; then
        pid=$(cat /var/run/ovn/ovn-controller.pid)
      fi
      ovn-appctl -T 5 -t "/var/run/ovn/ovn-controller.$pid.ctl" sb-cluster-state-reset
      echo "finish exec cmd sb-cluster-state-reset"
    else
      echo "check write to ovn sb db success"
    fi
  fi
}

function controller_socket_is_responsive {
  local pid=${1:-}
  if [[ -z "$pid" ]]; then
    pid=$(cat /var/run/ovn/ovn-controller.pid 2>/dev/null) || return 1
  fi
  [[ "$pid" =~ ^[1-9][0-9]*$ ]] || return 1
  ovn-appctl -T 5 -t "/var/run/ovn/ovn-controller.$pid.ctl" version >/dev/null 2>&1
}

function all_daemons_owned_by_self {
  local self_cgroup pid owner_cgroup pid_file
  self_cgroup=$(cat /proc/self/cgroup 2>/dev/null) || return 1
  for pid_file in /var/run/openvswitch/ovsdb-server.pid \
    /var/run/openvswitch/ovs-vswitchd.pid \
    /var/run/ovn/ovn-controller.pid; do
    pid=$(cat "$pid_file" 2>/dev/null) || return 1
    [[ "$pid" =~ ^[1-9][0-9]*$ ]] || return 1
    owner_cgroup=$(cat "/proc/$pid/cgroup" 2>/dev/null) || return 1
    [[ "$self_cgroup" == "$owner_cgroup" ]] || return 1
  done
}

function daemon_owned_by_self {
  local component=$1 pid_file pid self_cgroup owner_cgroup
  case "$component" in
    ovsdb-server) pid_file=/var/run/openvswitch/ovsdb-server.pid ;;
    ovs-vswitchd) pid_file=/var/run/openvswitch/ovs-vswitchd.pid ;;
    ovn-controller) pid_file=/var/run/ovn/ovn-controller.pid ;;
    *) return 1 ;;
  esac
  pid=$(cat "$pid_file" 2>/dev/null) || return 1
  [[ "$pid" =~ ^[1-9][0-9]*$ ]] || return 1
  self_cgroup=$(cat /proc/self/cgroup 2>/dev/null) || return 1
  owner_cgroup=$(cat "/proc/$pid/cgroup" 2>/dev/null) || return 1
  if [[ "$self_cgroup" != "$owner_cgroup" ]]; then
    return 1
  fi
  checked_pid=$pid
}

function revision_requires_ownership {
  local revision_status=0
  timeout 4s bash "$script_dir/start-ovs.sh" "$1" __revision_status || revision_status=$?
  ((revision_status != 1))
}

if [[ $# -gt 0 ]]; then
  if [[ -e /run/kube-ovn-ovs-startup/uninstalling ]]; then
    if [[ "${2:-}" == startup || "${2:-}" == readiness ]]; then
      exit 1
    fi
    exit 0
  fi
  if [[ "$1" == ovs-vswitchd && ( "${2:-}" == startup || "${2:-}" == readiness ) &&
    -e /run/kube-ovn-ovs-startup/ovs-vswitchd.restore-pending ]]; then
    exit 1
  fi
  if [[ "${2:-}" == startup || "${2:-}" == readiness ]]; then
    test -f "/run/kube-ovn-ovs-startup/$1" || exit 1
    if daemon_owned_by_self "$1"; then
      timeout 6 bash "$script_dir/start-ovs.sh" "$1" __configuration_status >/dev/null 2>&1 || exit 1
    else
      if [[ "${2:-}" == readiness ]] || revision_requires_ownership "$1"; then
        exit 1
      fi
    fi
  fi
  case "$1" in
    ovsdb-server)
      ovsdb-client --timeout=5 list-dbs
      ;;
    ovs-vswitchd)
      ovs-appctl -T 5 -t ovs-vswitchd version
      ;;
    ovn-controller)
      /usr/share/ovn/scripts/ovn-ctl status_controller
      if [[ -n "$checked_pid" ]] || daemon_owned_by_self ovn-controller; then
        controller_socket_is_responsive "$checked_pid"
        recover_stale_sb_connection "$checked_pid"
      else
        controller_socket_is_responsive
      fi
      ;;
    *) exit 2 ;;
  esac
  exit 0
fi

# The DPDK and legacy single-container layouts own all three daemons. A
# superseded Pod stays alive without taking them back from its replacement.
if ! all_daemons_owned_by_self; then
  if revision_requires_ownership ovs-vswitchd; then
    exit 1
  fi
fi
. /kube-ovn/ovn-db-ssl-options.sh
SSL_OPTIONS=()
if [[ "$ENABLE_SSL" != "false" ]]; then
  ssl_groups=$(ovn_db_ssl_groups) || exit 1
  SSL_OPTIONS=(-p /var/run/tls/key -c /var/run/tls/cert -C /var/run/tls/cacert)
  if [[ -n "$ssl_groups" ]]; then
    SSL_OPTIONS+=(--ssl-groups="$ssl_groups")
  fi
fi
if [[ "${ENABLE_SSL:-false}" == "false" ]]; then
  ovsdb-client list-dbs
else
  ovsdb-client "${SSL_OPTIONS[@]}" list-dbs
fi
/usr/share/openvswitch/scripts/ovs-ctl status
/usr/share/ovn/scripts/ovn-ctl status_controller
controller_socket_is_responsive
recover_stale_sb_connection
