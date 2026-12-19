#!/usr/bin/env bash
set -euo pipefail

component=${1:-}
if [[ -z "$component" ]]; then
  script_dir=$(cd "$(dirname "$0")" && pwd)
  exec bash "$script_dir/start-ovs-legacy.sh" "$@"
fi
startup_dir=/run/kube-ovn-ovs-startup
ovs_ctl=/usr/share/openvswitch/scripts/ovs-ctl
ovn_ctl=/usr/share/ovn/scripts/ovn-ctl
ovs_run_dir=/var/run/openvswitch
ovn_run_dir=/var/run/ovn
HW_OFFLOAD=${HW_OFFLOAD:-false}
ENABLE_SSL=${ENABLE_SSL:-false}
. /kube-ovn/ovn-db-ssl-options.sh
ENABLE_OVN_IPSEC=${ENABLE_OVN_IPSEC:-false}
OVN_DB_IPS=${OVN_DB_IPS:-}
OVN_SB_ADDR=${OVN_SB_ADDR:-}
TUNNEL_TYPE=${TUNNEL_TYPE:-geneve}
FLOW_LIMIT=${FLOW_LIMIT:-10}
DEBUG_WRAPPER=${DEBUG_WRAPPER:-}

case "$component" in
  ovsdb-server|ovs-vswitchd)
    run_dir=$ovs_run_dir
    log_dir=/var/log/openvswitch
    ;;
  ovn-controller)
    run_dir=$ovn_run_dir
    log_dir=/var/log/ovn
    ;;
  *)
    echo "usage: $0 {ovsdb-server|ovs-vswitchd|ovn-controller}" >&2
    exit 2
    ;;
esac

daemon_lock="$run_dir/$component.kube-ovn.lock"
daemonset_name=
latest_revision_name=
latest_revision_hash=
config_owner_key=
case "$component" in
  ovs-vswitchd) config_owner_key=external_ids:kube-ovn-ovs-config-owner ;;
  ovn-controller) config_owner_key=external_ids:kube-ovn-ovn-controller-config-owner ;;
esac

function owns_daemon {
  local pid self_cgroup owner_cgroup
  pid=$(cat "$run_dir/$component.pid" 2>/dev/null) || return 1
  [[ "$pid" =~ ^[1-9][0-9]*$ ]] || return 1
  self_cgroup=$(cat /proc/self/cgroup 2>/dev/null) || return 1
  owner_cgroup=$(cat "/proc/$pid/cgroup" 2>/dev/null) || return 1
  [[ "$self_cgroup" == "$owner_cgroup" ]]
}

function refresh_owner_marker {
  local status=0
  latest_revision || status=$?
  if ((status == 1)); then
    rm -f "$startup_dir/$component.current-owner"
  else
    # Current revisions require ownership; on lookup errors err toward
    # withholding readiness until the revision can be verified.
    touch "$startup_dir/$component.current-owner"
  fi
}

function latest_revision {
  local gen_name hash revision ds_uid rest latest latest_row revision_rows
  local command=(kubectl --request-timeout=5s -n "$POD_NAMESPACE")
  latest_revision_name=
  latest_revision_hash=
  gen_name=$("${command[@]}" get pod "$POD_NAME" -o jsonpath='{.metadata.generateName}') || return 2
  daemonset_name=${gen_name%-}
  hash=$("${command[@]}" get pod "$POD_NAME" -o jsonpath='{.metadata.labels.controller-revision-hash}') || return 2
  ds_uid=$("${command[@]}" get daemonset "$daemonset_name" --ignore-not-found -o jsonpath='{.metadata.uid}') || return 2
  if [[ -z "$ds_uid" ]]; then
    return 1
  fi
  revision_rows=$("${command[@]}" get controllerrevision \
    -o jsonpath='{range .items[*]}{.metadata.name}{"|"}{.metadata.ownerReferences[0].uid}{"|"}{.revision}{"\n"}{end}') || return 2
  latest_row=$(printf '%s\n' "$revision_rows" | awk -F'|' -v uid="$ds_uid" -v expected="${gen_name}${hash}" '
    $2 == uid {
      if ($1 == expected) current = $3
      if ($3 + 0 > max) { max = $3 + 0; name = $1 }
    }
    END {
      if (current == "") exit 1
      if (name == "") exit 1
      print current "|" max "|" name
    }') || return 1
  revision=${latest_row%%|*}
  rest=${latest_row#*|}
  latest=${rest%%|*}
  latest_revision_name=${rest#*|}
  latest_revision_hash=${latest_revision_name#"${daemonset_name}-"}
  if [[ "$latest" == "$revision" ]]; then
    return 0
  fi
  return 1
}

function successor_pod_exists {
  local command=(kubectl --request-timeout=5s -n "$POD_NAMESPACE")
  local node pods name revision phase deleting ready
  if [[ -z "$latest_revision_hash" ]]; then
    return 1
  fi
  node=$("${command[@]}" get pod "$POD_NAME" -o jsonpath='{.spec.nodeName}') || return 2
  pods=$("${command[@]}" get pod -l app=ovs --field-selector "spec.nodeName=$node" \
    -o jsonpath='{range .items[*]}{.metadata.name}{"|"}{.metadata.labels.controller-revision-hash}{"|"}{.status.phase}{"|"}{.metadata.deletionTimestamp}{"|"}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}') || return 2
  while IFS='|' read -r name revision phase deleting ready; do
    if [[ "$name" != "$POD_NAME" && "$revision" == "$latest_revision_hash" && "$phase" == Running && -z "$deleting" && "$ready" == True ]]; then
      return 0
    fi
  done <<< "$pods"
  return 1
}

function quit {
  local status=$?
  trap '' TERM INT
  rm -f "$startup_dir/$component"
  rm -f "$startup_dir/$component.current-owner"
  rm -f "$startup_dir/$component.prepared"
  rm -f "$startup_dir/$component.dependency-ready"
  if [[ -n "${log_follower:-}" ]]; then
    kill "$log_follower" 2>/dev/null || true
  fi
  if [[ -n "${tls_watcher:-}" ]]; then
    kill "$tls_watcher" 2>/dev/null || true
  fi
  if [[ -n "${monitor_sleep:-}" ]]; then
    kill "$monitor_sleep" 2>/dev/null || true
  fi
  if owns_daemon && latest_revision; then
    (
      flock --timeout 10 9 || exit 1
      if owns_daemon; then
        case "$component" in
          ovsdb-server) "$ovs_ctl" --no-ovs-vswitchd stop ;;
          ovs-vswitchd) "$ovs_ctl" --no-ovsdb-server stop ;;
          ovn-controller) /usr/share/ovn/scripts/grace_stop_ovn_controller ;;
        esac
      fi
    ) 9>"$daemon_lock" || echo "failed to stop $component during cleanup" >&2
  fi
  exit "$status"
}

function wait_for_startup {
  local dependency=$1
  local wait_marker="$startup_dir/$component.dependency-wait"
  touch "$wait_marker"
  while true; do
    if [[ -e "$startup_dir/uninstalling" ]]; then
      return 10
    fi
    if [[ -f "$startup_dir/$dependency.dependency-ready" ]] &&
      [[ "$startup_dir/$dependency.dependency-ready" -nt "$wait_marker" ]] &&
      ovs-vsctl --timeout=5 --no-wait get Open_vSwitch . _uuid >/dev/null &&
      ovs-appctl -T 5 -t "$dependency" version >/dev/null; then
      return 0
    fi
    sleep 1
  done
}

function wait_for_dependencies {
  case "$component" in
    ovsdb-server) return 0 ;;
    ovs-vswitchd) wait_for_startup ovsdb-server ;;
    ovn-controller) wait_for_startup ovs-vswitchd ;;
  esac
}

function ipsec_protection_needed {
  local protection_mark
  if ! protection_mark=$(ovs-vsctl --timeout=5 --no-wait --if-exists get Open_vSwitch . external_ids:ovn-ipsec-protection-mark); then
    return 2
  fi
  if [[ "$ENABLE_OVN_IPSEC" == true || "$protection_mark" != '[]' && -n "$protection_mark" || -e /run/kube-ovn-ipsec-protection/required || -L /run/kube-ovn-ipsec-protection/required ]]; then
    return 0
  fi
  return 1
}

function verify_ipsec_protection {
  local status=0 protection_ovs_uuid
  ipsec_protection_needed || status=$?
  if ((status == 1)); then
    return 0
  elif ((status != 0)); then
    return 2
  fi
  protection_ovs_uuid=$(ovs-vsctl --timeout=5 get Open_vSwitch . _uuid) || return 2
  if ! /kube-ovn/kube-ovn-ipsec --check=startup --ovs-uuid="$protection_ovs_uuid"; then
    return 3
  fi
}

function wait_for_ipsec_protection {
  local status=0 protection_ovs_uuid
  ipsec_protection_needed || status=$?
  if ((status == 1)); then
    return 0
  elif ((status != 0)); then
    return 2
  fi
  if ! ovn-controller --version | grep -Fx 'IPsec output protection version 1'; then
    return 2
  fi
  echo 'Waiting for IPsec preparation or live protection before restoring the OVS datapath'
  while true; do
    if [[ -e "$startup_dir/uninstalling" ]]; then
      return 10
    fi
    if protection_ovs_uuid=$(ovs-vsctl --timeout=5 get Open_vSwitch . _uuid) &&
      /kube-ovn/kube-ovn-ipsec --check=startup --ovs-uuid="$protection_ovs_uuid"; then
      return 0
    fi
    # A finite cleanup init may have released protection and exited between
    # our first read and the probe. Recheck the disabled startup condition.
    status=0
    ipsec_protection_needed || status=$?
    if ((status == 1)); then
      return 0
    elif ((status != 0)); then
      return 2
    fi
    sleep 1
  done
}

function check_kernel {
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
}

function run_locked_command {
  if [[ "${KUBE_OVN_DAEMON_LOCK_HELD:-false}" == true ]]; then
    "$@"
  else
    flock --close --timeout 20 "$daemon_lock" "$@"
  fi
}

function component_configuration_owned {
  if [[ -z "$config_owner_key" ]]; then
    return 0
  fi
  local output remote probe_interval openflow_interval
  local -a values
  case "$component" in
    ovs-vswitchd)
      output=$( { ovs-vsctl --timeout=5 --no-wait --if-exists get Open_vSwitch . \
        "$config_owner_key" other_config:hw-offload external_ids:ovn-encap-type &&
        printf '__KUBE_OVN_CONFIG_END__'; } ) || return 2
      mapfile -t values <<< "$output"
      (( ${#values[@]} == 4 )) || return 2
      values=("${values[@]:0:3}")
      values[0]=${values[0]//\"/}
      values[1]=${values[1]//\"/}
      values[2]=${values[2]//\"/}
      [[ "${values[0]}" == "$POD_NAME" &&
        "${values[1]}" == "$HW_OFFLOAD" &&
        "${values[2]}" == "$TUNNEL_TYPE" ]] || return 1
      ;;
    ovn-controller)
      remote=${OVN_SB_ADDR:-}
      if [[ -z "$remote" ]]; then
        remote=$(gen_conn_str "${KUBE_OVN_SB_PORT:-6642}")
      fi
      probe_interval=${OVN_REMOTE_PROBE_INTERVAL:-10000}
      openflow_interval=${OVN_REMOTE_OPENFLOW_INTERVAL:-180}
      output=$( { ovs-vsctl --timeout=5 --no-wait --if-exists get Open_vSwitch . \
        "$config_owner_key" external_ids:ovn-remote external_ids:ovn-remote-probe-interval \
        external_ids:ovn-openflow-probe-interval external_ids:ovn-match-northd-version \
        external_ids:ovn-encap-type external_ids:hostname &&
        printf '__KUBE_OVN_CONFIG_END__'; } ) || return 2
      mapfile -t values <<< "$output"
      (( ${#values[@]} == 8 )) || return 2
      values=("${values[@]:0:7}")
      for i in "${!values[@]}"; do
        values[$i]=${values[$i]//\"/}
      done
      [[ "${values[0]}" == "$POD_NAME" &&
        "${values[1]}" == "$remote" &&
        "${values[2]}" == "$probe_interval" &&
        "${values[3]}" == "$openflow_interval" &&
        "${values[4]}" == true &&
        "${values[5]}" == "$TUNNEL_TYPE" &&
        "${values[6]}" == "$NODE_NAME" ]] || return 1
      ;;
  esac
  return 0
}

function mark_component_configuration {
  if [[ -z "$config_owner_key" ]]; then
    return 0
  fi
  timeout 5 ovs-vsctl --timeout=5 --no-wait set Open_vSwitch . "$config_owner_key=$POD_NAME"
}

function start_ovsdb {
  check_kernel
  # Keep the OVSDB socket group-writable across monitor restarts.
  run_locked_command "$ovs_ctl" restart --no-ovs-vswitchd --system-id=random --ovsdb-server-umask=0007 --ovsdb-server-wrapper="$DEBUG_WRAPPER"

  local pid ctl
  pid=$(cat "$ovs_run_dir/ovsdb-server.pid")
  ctl="$ovs_run_dir/ovsdb-server.$pid.ctl"
  ovs-appctl -t "$ctl" vlog/set jsonrpc:file:err
  ovs-appctl -t "$ctl" vlog/set reconnect:file:err
  chmod 600 /etc/openvswitch/*
}

function handle_underlay_bridges() {
  local bridges br
  bridges=$(timeout 5 ovs-vsctl --timeout=5 --no-heading --columns=name find bridge external-ids:vendor=kube-ovn)
  while IFS= read -r br; do
    [[ -n "$br" ]] || continue
    if ! ip link show "$br" >/dev/null; then
      # the bridge does not exist, leave it to be handled by kube-ovn-cni
      echo "deleting ovs bridge $br"
      timeout 5 ovs-vsctl --timeout=5 --no-wait del-br "$br"
    fi
  done <<< "$bridges"

  bridges=$(timeout 5 ovs-vsctl --timeout=5 --no-heading --columns=name find bridge external-ids:vendor=kube-ovn external-ids:exchange-link-name=true)
  while IFS= read -r br; do
    [[ -n "$br" ]] || continue
    if [[ -z $(ip link show "$br" type openvswitch 2>/dev/null || true) ]]; then
      # the bridge does not exist, leave it to be handled by kube-ovn-cni
      echo "deleting ovs bridge $br"
      timeout 5 ovs-vsctl --timeout=5 --no-wait del-br "$br"
    fi
  done <<< "$bridges"
}

function restoreProviderBridgeDefaultFlow() {
  local mappings br flows restored rc i bridge_ready
  local restore_marker="$startup_dir/ovs-vswitchd.restore-pending"
  touch "$restore_marker" || return 1
  for i in $(seq 1 10); do
    if [[ -e "$startup_dir/uninstalling" ]]; then
      return 0
    fi
    if mappings=$(timeout 5 ovs-vsctl --timeout=5 --if-exists get open . external-ids:ovn-bridge-mappings); then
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
    rm -f "$restore_marker"
    return 0
  fi

  for br in $(echo "$mappings" | tr ',' '\n' | awk -F: 'NF == 2 && $2 != "" {print $2}' | sort -u); do
    if [[ -e "$startup_dir/uninstalling" ]]; then
      return 0
    fi
    if timeout 5 ovs-vsctl --timeout=5 br-exists "$br"; then
      :
    else
      rc=$?
      if [ "$rc" -eq 2 ]; then
        continue
      fi
      echo "failed to check whether bridge $br exists"
      return 1
    fi
    bridge_ready=false
    for i in $(seq 1 6); do
      if timeout 5 ovs-vsctl --timeout=5 wait-until bridge "$br" datapath_id!='[]'; then
        bridge_ready=true
        break
      fi
      if [[ -e "$startup_dir/uninstalling" ]]; then
        return 0
      fi
    done
    if [[ "$bridge_ready" != true ]]; then
      echo "bridge $br is not ready"
      return 1
    fi

    restored=false
    for i in $(seq 1 11); do
      if [[ -e "$startup_dir/uninstalling" ]]; then
        return 0
      fi
      if flows=$(timeout 5 ovs-ofctl dump-flows "$br" table=0); then
        if grep -qE 'priority=0,? actions=NORMAL$' <<< "$flows"; then
          restored=true
          break
        fi
        if [ "$i" -eq 11 ]; then
          break
        fi
        echo "restoring default flow on provider bridge $br"
        timeout 5 ovs-ofctl add-flow "$br" "priority=0,actions=NORMAL" || true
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
  rm -f "$restore_marker"
}

function prepare_vswitchd {
  local HW_OFFLOAD=${HW_OFFLOAD:-false}

  # Mark the shared configuration before the first mutation. If this Pod is
  # replaced or rolled back before takeover, the revision that resumes
  # ownership can detect that another supervisor touched OVSDB.
  mark_component_configuration || return 1

  # Limit the number of threads on hosts with many cores to reduce RSS.
  # https://bugzilla.redhat.com/show_bug.cgi?id=1571379
  if [[ $(nproc) -gt 12 ]]; then
    timeout 5 ovs-vsctl --timeout=5 --no-wait set Open_vSwitch . other_config:n-revalidator-threads=4 other_config:n-handler-threads=10
  fi
  timeout 5 ovs-vsctl --timeout=5 --no-wait set Open_vSwitch . other_config:hw-offload="$HW_OFFLOAD"

  # Select the iptables binaries before opening the Geneve port.
  iptables -V
  handle_underlay_bridges

  # Persisted marked intent also gates a restart when an old deployment has
  # removed the sidecar. Only the coordinated cleanup may remove that intent.
  timeout 5 ovs-vsctl --timeout=5 --no-wait set Open_vSwitch . external-ids:ovn-encap-type="${TUNNEL_TYPE}"
}

function start_vswitchd {
  local ipsec_status=0
  verify_ipsec_protection || ipsec_status=$?
  if ((ipsec_status != 0)); then
    return "$ipsec_status"
  fi

  # Start vswitchd. restart will automatically set/unset flow-restore-wait which is not what we want
  run_locked_command "$ovs_ctl" restart --no-ovsdb-server --system-id=random --no-mlockall --ovs-vswitchd-wrapper="$DEBUG_WRAPPER"
  "$ovs_ctl" --protocol=udp --dport=6081 enable-protocol

  restoreProviderBridgeDefaultFlow
}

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

function start_ovn_controller {
  local ENABLE_SSL=${ENABLE_SSL:-false}
  local OVN_DB_IPS=${OVN_DB_IPS:-}
  local OVN_REMOTE_PROBE_INTERVAL=${OVN_REMOTE_PROBE_INTERVAL:-10000}
  local OVN_REMOTE_OPENFLOW_INTERVAL=${OVN_REMOTE_OPENFLOW_INTERVAL:-180}

  local remote=${OVN_SB_ADDR:-}
  if [[ -z "$remote" ]]; then
    remote=$(gen_conn_str "${KUBE_OVN_SB_PORT:-6642}")
  fi

  local args=(--ovn-controller-wrapper="$DEBUG_WRAPPER")
  if [[ "$ENABLE_SSL" == true ]]; then
    local ssl_groups
    ssl_groups=$(ovn_db_ssl_groups) || return 1
    if [[ -n "$ssl_groups" ]]; then
      args+=(--ovn-controller-ssl-groups="$ssl_groups")
    fi
    args+=(--ovn-controller-ssl-key=/var/run/tls/key
           --ovn-controller-ssl-cert=/var/run/tls/cert
           --ovn-controller-ssl-ca-cert=/var/run/tls/cacert)
  fi

  # Validate component arguments before mutating the shared database. Mark the
  # configuration before the first write so rollback can detect a partial
  # replacement even if this process is killed before restart_controller.
  mark_component_configuration || return 1
  timeout 5 ovs-vsctl --timeout=5 --no-wait set Open_vSwitch . \
    external-ids:ovn-remote="$remote" \
    external-ids:ovn-remote-probe-interval="$OVN_REMOTE_PROBE_INTERVAL" \
    external-ids:ovn-openflow-probe-interval="$OVN_REMOTE_OPENFLOW_INTERVAL" \
    external-ids:ovn-match-northd-version=true \
    external-ids:ovn-encap-type="$TUNNEL_TYPE" \
    external-ids:hostname="$NODE_NAME" || return 1

  run_locked_command "$ovn_ctl" "${args[@]}" restart_controller
}

function ensure_tls_watcher {
  if [[ "$component" != ovn-controller || "$ENABLE_SSL" != true ]]; then
    return 0
  fi
  if [[ -n "${tls_watcher:-}" ]] && kill -0 "$tls_watcher" 2>/dev/null; then
    return 0
  fi
  KUBE_OVN_SPLIT_OVS=true ENABLE_SSL=true bash /kube-ovn/kube-ovn-tls-reload.sh ovs &
  tls_watcher=$!
}

function component_healthy {
  case "$component" in
    ovsdb-server)
      ovsdb-client --timeout=5 list-dbs >/dev/null 2>&1
      ;;
    ovs-vswitchd)
      ovs-appctl -T 5 -t ovs-vswitchd version >/dev/null 2>&1
      ;;
    ovn-controller)
      local pid
      "$ovn_ctl" status_controller >/dev/null 2>&1 || return 1
      pid=$(cat "$ovn_run_dir/ovn-controller.pid" 2>/dev/null) || return 1
      [[ "$pid" =~ ^[1-9][0-9]*$ ]] || return 1
      ovn-appctl -T 5 -t "$ovn_run_dir/ovn-controller.$pid.ctl" version >/dev/null 2>&1
      ;;
  esac
}

function restart_component {
  case "$component" in
    ovsdb-server) start_ovsdb ;;
    ovs-vswitchd) start_vswitchd ;;
    ovn-controller) start_ovn_controller ;;
  esac
}

function prepare_component {
  case "$component" in
    ovs-vswitchd) prepare_vswitchd ;;
  esac
}

function start_locked_component {
  if [[ "$component" == ovn-controller ]]; then
    ensure_tls_watcher
  fi
  while true; do
    local dependency_status=0 prepare_status=0 ipsec_status=0 command_status=0
    wait_for_dependencies || dependency_status=$?
    if ((dependency_status != 0)); then
      return "$dependency_status"
    fi
    if [[ "$component" == ovs-vswitchd ]]; then
      rm -f "$startup_dir/$component.prepared"
      flock --close --timeout 20 "$daemon_lock" bash "$0" "$component" __prepare_component || prepare_status=$?
      if ((prepare_status == 10)); then
        return 10
      elif ((prepare_status != 0)); then
        return "$prepare_status"
      fi
      wait_for_ipsec_protection || ipsec_status=$?
      if ((ipsec_status != 0)); then
        return "$ipsec_status"
      fi
    fi
    flock --close --timeout 20 "$daemon_lock" bash "$0" "$component" __monitor_restart || command_status=$?
    if ((command_status == 3)); then
      continue
    fi
    return "$command_status"
  done
}

function component_needs_restart {
  if [[ -e "$startup_dir/uninstalling" ]]; then
    return 1
  fi
  local status=0
  latest_revision || status=$?
  if ((status == 0)); then
    if [[ -e "$startup_dir/$component.reconcile" ]]; then
      return 0
    fi
    if ! owns_daemon; then
      return 0
    fi
    if ! component_healthy; then
      return 0
    fi
    local config_status=0
    component_configuration_owned || config_status=$?
    if ((config_status == 0)); then
      return 1
    fi
    if ((config_status == 1)); then
      touch "$startup_dir/$component.reconcile"
      return 0
    fi
    return 2
  fi
  if ((status == 1)); then
    rm -f "$startup_dir/$component.reconcile"
  fi
  if ((status == 2)); then
    if ! component_healthy; then
      return 0
    fi
    if owns_daemon; then
      return 1
    fi
    return 2
  fi
  # A superseded Pod remains passive while the shared service is healthy. If
  # the daemon is down, it may recover only when no running successor exists.
  if component_healthy; then
    return 1
  fi
  local successor_status=0
  successor_pod_exists || successor_status=$?
  if ((successor_status == 0)); then
    return 1
  elif ((successor_status == 2)); then
    return 2
  fi
  return 0
}

# Initial startup and the monitor invoke this mode through flock. Rechecking
# under that lock prevents a superseded Pod from overwriting shared
# configuration or taking a daemon back after a replacement restored it.
if [[ "${2:-}" == "__revision_status" ]]; then
  latest_revision
  exit $?
fi

if [[ "${2:-}" == "__configuration_status" ]]; then
  component_configuration_owned
  exit $?
fi

if [[ "${2:-}" == "__prepare_component" ]]; then
  status=0
  component_needs_restart || status=$?
  if ((status == 0)); then
    KUBE_OVN_DAEMON_LOCK_HELD=true prepare_component
    if [[ "$component" == ovs-vswitchd ]]; then
      printf '%s' "${latest_revision_hash:-unverified}" > "$startup_dir/$component.prepared"
    fi
  elif ((status == 1)); then
    exit 10
  elif ((status == 2)); then
    echo "failed to determine the current revision for $component" >&2
    exit 2
  fi
  exit 0
fi

if [[ "${2:-}" == "__monitor_restart" ]]; then
  status=0
  component_needs_restart || status=$?
  if ((status == 0)); then
    if [[ "$component" == ovs-vswitchd ]]; then
      prepared_revision=$(cat "$startup_dir/$component.prepared" 2>/dev/null) || exit 3
      expected_revision=${latest_revision_hash:-unverified}
      if [[ "$prepared_revision" != "$expected_revision" ]] ||
        ! component_configuration_owned; then
        exit 3
      fi
    fi
    KUBE_OVN_DAEMON_LOCK_HELD=true restart_component
    rm -f "$startup_dir/$component.reconcile" "$startup_dir/$component.prepared"
    exit 0
  elif ((status == 1)); then
    rm -f "$startup_dir/$component.prepared"
    exit 0
  elif ((status == 2)); then
    echo "failed to determine the current revision for $component" >&2
    exit 2
  fi
  exit 0
fi

if [[ "$component" == ovn-controller && "$ENABLE_SSL" == true ]]; then
  ENABLE_SSL=true bash /kube-ovn/kube-ovn-tls-reload.sh ovs baseline ||
    { echo "failed to record the initial TLS hash for $component" >&2; exit 1; }
fi

rm -f "$startup_dir/$component"
start_status=0
start_locked_component || start_status=$?
if ((start_status != 0 && start_status != 10)); then
  echo "failed to start component $component" >&2
  exit 1
fi

# Pod-local state distinguishes this startup from a previous Pod's daemons
# that can still be serving on the shared host sockets during a surge update.
trap quit EXIT
trap 'exit 0' TERM INT
if ((start_status == 0)); then
  refresh_owner_marker
  touch "$startup_dir/$component.dependency-ready"
fi
if [[ ! -e "$startup_dir/$component.restore-pending" ]]; then
  touch "$startup_dir/$component"
fi
ensure_tls_watcher
tail --follow=name --retry "$log_dir/$component.log" &
log_follower=$!

# A newer Pod can take over the shared host daemon during a surge update. The
# current revision owns the component, while a superseded Pod leaves a healthy
# daemon alone. Any surviving Pod still restarts the component if its daemon
# exits.
ownership_check_attempt=0
while kill -0 "$log_follower" 2>/dev/null; do
  sleep 2 &
  monitor_sleep=$!
  finished=
  wait -n -p finished "$log_follower" "$monitor_sleep" 2>/dev/null || true
  if [[ "$finished" == "$monitor_sleep" ]]; then
    wait "$monitor_sleep" 2>/dev/null || true
    monitor_sleep=
    if [[ -e "$startup_dir/uninstalling" ]]; then
      ownership_check_attempt=0
      continue
    fi
    if [[ "$component" == ovs-vswitchd && -e "$startup_dir/$component.restore-pending" ]] &&
      component_healthy && owns_daemon; then
      if restoreProviderBridgeDefaultFlow; then
        touch "$startup_dir/$component"
      fi
      if [[ -e "$startup_dir/$component.restore-pending" ]]; then
        ownership_check_attempt=0
        continue
      fi
    fi
    ensure_tls_watcher
    needs_restart=false
    if ! component_healthy; then
      rm -f "$startup_dir/$component.dependency-ready"
      needs_restart=true
    elif owns_daemon; then
      touch "$startup_dir/$component"
      config_status=0
      component_configuration_owned || config_status=$?
      if ((config_status == 0)); then
        touch "$startup_dir/$component.current-owner"
        touch "$startup_dir/$component.dependency-ready"
        rm -f "$startup_dir/$component.reconcile"
        ownership_check_attempt=0
      elif ((config_status == 1)); then
        latest_status=0
        latest_revision || latest_status=$?
        if ((latest_status == 0)); then
          touch "$startup_dir/$component.reconcile"
          rm -f "$startup_dir/$component.dependency-ready"
          needs_restart=true
        elif ((latest_status == 1)); then
          rm -f "$startup_dir/$component.current-owner" "$startup_dir/$component.reconcile"
          rm -f "$startup_dir/$component.dependency-ready"
        else
          rm -f "$startup_dir/$component.dependency-ready"
          touch "$startup_dir/$component.current-owner"
        fi
      else
        rm -f "$startup_dir/$component.dependency-ready"
        touch "$startup_dir/$component.current-owner"
      fi
    else
      rm -f "$startup_dir/$component.dependency-ready"
      ((ownership_check_attempt += 1)) || true
      if ((ownership_check_attempt >= 1)); then
        ownership_check_attempt=0
        latest_status=0
        latest_revision || latest_status=$?
        if ((latest_status == 0 || latest_status == 2)); then
          needs_restart=true
        elif ((latest_status == 1)); then
          rm -f "$startup_dir/$component.current-owner" "$startup_dir/$component.reconcile"
        fi
      fi
    fi
    if [[ "$needs_restart" == true ]]; then
      echo "restarting component $component to restore its current owner"
      rm -f "$startup_dir/$component"
      rm -f "$startup_dir/$component.dependency-ready"
      restart_status=0
      start_locked_component || restart_status=$?
      if ((restart_status == 10)); then
        # A replacement can restore the shared daemon after this supervisor
        # removes its marker. Restore the supervisor marker; readiness still
        # requires this Pod to own the shared daemon and configuration.
        if component_healthy; then
          touch "$startup_dir/$component"
        fi
        ownership_check_attempt=0
        continue
      elif ((restart_status != 0)); then
        echo "failed to restart $component" >&2
        exit 1
      fi
      refresh_owner_marker
      if [[ ! -e "$startup_dir/$component.restore-pending" ]]; then
        touch "$startup_dir/$component"
      fi
      if owns_daemon && component_healthy; then
        touch "$startup_dir/$component.dependency-ready"
      fi
    fi
  else
    kill "$monitor_sleep" 2>/dev/null || true
    wait "$monitor_sleep" 2>/dev/null || true
    monitor_sleep=
    break
  fi
done
wait "$log_follower"
