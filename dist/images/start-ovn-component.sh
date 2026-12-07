#!/bin/bash
set -eo pipefail

# The shared startup helpers and database recovery policy live in start-db.sh.
# Its legacy all-in-one entrypoint is guarded by OVN_CENTRAL_COMPONENT, so this
# file can reuse the exact same recovery functions without starting another
# component as a side effect.
component=${OVN_CENTRAL_COMPONENT:?OVN_CENTRAL_COMPONENT must be set}
case "$component" in
nb|sb|northd|manager) ;;
*) echo "unsupported OVN_CENTRAL_COMPONENT: $component" >&2; exit 2 ;;
esac

# shellcheck disable=SC1091
source /kube-ovn/start-db.sh

ovn_ctl=/usr/share/ovn/scripts/ovn-ctl
nb_unix_db=unix:/var/run/ovn/ovnnb_db.sock
sb_unix_db=unix:/var/run/ovn/ovnsb_db.sock

function component_ssl_args {
    if [[ "$ENABLE_SSL" == "true" ]]; then
        ovn_db_ssl_args /var/run/tls
    fi
}

function db_name_for {
    case "$1" in
    nb) echo OVN_Northbound ;;
    sb) echo OVN_Southbound ;;
    *) echo "invalid database component: $1" >&2; return 2 ;;
    esac
}

function database_pidfile {
    # ovsdb-server holds a POSIX lock on its pidfile for its lifetime.
    python3 - "$@" <<'PYCODE'
import errno
import fcntl
import os
import sys
import time

path, action = sys.argv[1:]
deadline = time.monotonic() + 5
try:
    while True:
        with open(path, "r+") as pidfile:
            try:
                fcntl.lockf(pidfile, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except OSError as error:
                if error.errno not in (errno.EACCES, errno.EAGAIN):
                    raise
                if action == "running":
                    sys.exit(0)
            else:
                if action == "running":
                    sys.exit(1)
                if os.path.samestat(os.fstat(pidfile.fileno()), os.stat(path)):
                    os.unlink(path)
                    break
        if time.monotonic() >= deadline:
            sys.exit(f"Timed out waiting to clear {path}")
        time.sleep(0.1)
except FileNotFoundError:
    sys.exit(1 if action == "running" else 0)
PYCODE
}

function prepare_database_runtime {
    local socket="$1"
    local pidfile="$2"

    # Only the database behind this role's control socket may be stopped.
    # A numeric PID in a hostPath file can refer to a different pod process.
    if [[ -S "$socket" ]] && ovn-appctl -T 5 -t "$socket" version >/dev/null 2>&1; then
        ovn-appctl -T 5 -t "$socket" exit || return 1
    fi

    # Remove only an unlocked pidfile so ovn-ctl cannot skip startup when its
    # stale PID happens to refer to another ovsdb-server.
    database_pidfile "$pidfile" clear
}

function start_database {
    local db_type="$1"
    local db_name
    db_name=$(db_name_for "$db_type")
    local db_file="/etc/ovn/ovn${db_type}_db.db"
    local local_config="/etc/ovn/ovn${db_type}_local_config.db"
    local db_port cluster_port
    if [[ "$db_type" == "nb" ]]; then
        db_port="$NB_PORT"
        cluster_port="$NB_CLUSTER_PORT"
    else
        db_port="$SB_PORT"
        cluster_port="$SB_CLUSTER_PORT"
    fi

    local args
    args="${DEBUG_OPT} $(component_ssl_args)"
    args+=" --db-${db_type}-addr=[${DB_ADDR}]"
    args+=" --db-${db_type}-port=${db_port}"
    if [[ -n "$NODE_IPS" ]]; then
        if [[ "$ENABLE_SSL" == "true" ]]; then
            args+=" --db-${db_type}-cluster-local-proto=ssl"
            args+=" --db-${db_type}-cluster-remote-proto=ssl"
        fi
        if [[ "$ENABLE_SSL" == "false" ]]; then
            args+=" --db-${db_type}-create-insecure-remote=yes"
        fi
        args+=" --db-${db_type}-cluster-local-addr=$(format_ovsdb_addr "$DB_CLUSTER_ADDR")"
        args+=" --db-${db_type}-cluster-local-port=${cluster_port}"
        args+=" --db-${db_type}-use-remote-in-db=no"
    fi

    local initialize_globals=false
    if [[ -n "$NODE_IPS" ]]; then
        local node member cid peer="" peer_cid="" remote_address=""
        if [[ ! -e "$db_file" ]] || ovsdb-tool db-is-clustered "$db_file"; then
            # A peer can report its cluster ID even while an election is in progress.
            for node in ${NODE_IPS//,/ }; do
                [[ "$node" == "$DB_CLUSTER_ADDR" ]] && continue
                member=$(ovndb_query_database "$db_type" "$node" member 2>/dev/null) || continue
                cid=$(grep -oEm1 "$UUID_RE" <<< "$member") || continue
                is_valid_uuid "$cid" || continue
                cid=${cid,,}
                if [[ -n "$peer_cid" && "$peer_cid" != "$cid" && ! -e "$db_file" ]]; then
                    echo "conflicting live cluster IDs $peer_cid and $cid for $db_type" >&2
                    return 1
                fi
                peer=${peer:-$node}
                peer_cid=${peer_cid:-$cid}
                if [[ "$member" =~ \"leader\"[[:space:]]*:[[:space:]]*true ]]; then
                    remote_address="$node"
                fi
            done
        fi
        remote_address=${remote_address:-${peer:-$(get_leader_addr)}}
        if [[ "$remote_address" != "$DB_CLUSTER_ADDR" ]]; then
            args+=" --db-${db_type}-cluster-remote-addr=$(format_ovsdb_addr "$remote_address")"
            args+=" --db-${db_type}-cluster-remote-port=${cluster_port}"
        elif ! ovsdb-tool db-is-clustered "$db_file" 2>/dev/null; then
            initialize_globals=true
        fi
    else
        initialize_globals=true
    fi

    echo "starting ${db_name} with component-local lifecycle"
    # shellcheck disable=SC2086
    "$ovn_ctl" $args "start_${db_type}_ovsdb" -- \
        --remote=db:Local_Config,Config,connections "$local_config"

    if [[ -z "$NODE_IPS" ]]; then
        local listen_connection
        listen_connection=$(gen_listen_addr "$DB_ADDR" "$db_port")
        if [[ "$db_type" == "nb" ]]; then
            # shellcheck disable=SC2086
            ovn-nbctl --no-leader-only $SSL_OPTIONS set-connection "$listen_connection"
            # shellcheck disable=SC2086
            ovn-nbctl --no-leader-only $SSL_OPTIONS set Connection . inactivity_probe="$PROBE_INTERVAL"
        else
            # shellcheck disable=SC2086
            ovn-sbctl --no-leader-only $SSL_OPTIONS set-connection "$listen_connection"
            # shellcheck disable=SC2086
            ovn-sbctl --no-leader-only $SSL_OPTIONS set Connection . inactivity_probe="$PROBE_INTERVAL"
        fi
    fi
    if [[ "$initialize_globals" == true && "$db_type" == "nb" ]]; then
        # shellcheck disable=SC2086
        ovn-nbctl --no-leader-only $SSL_OPTIONS set NB_Global . options:inactivity_probe="$PROBE_INTERVAL"
        # shellcheck disable=SC2086
        ovn-nbctl --no-leader-only $SSL_OPTIONS set NB_Global . options:northd_probe_interval="$OVN_NORTHD_PROBE_INTERVAL"
        # shellcheck disable=SC2086
        ovn-nbctl --no-leader-only $SSL_OPTIONS set NB_Global . options:use_logical_dp_groups=true
    elif [[ "$initialize_globals" == true ]]; then
        # shellcheck disable=SC2086
        ovn-sbctl --no-leader-only $SSL_OPTIONS set SB_Global . options:inactivity_probe="$PROBE_INTERVAL"
    fi
}

function wait_for_local_process {
    echo "waiting for ${component} process"
    for _ in {1..60}; do
        if "$@" >/dev/null 2>&1; then
            break
        fi
        sleep 1
    done
    if ! "$@" >/dev/null 2>&1; then
        echo "${component} process did not become ready" >&2
        exit 1
    fi
    while "$@" >/dev/null 2>&1; do
        sleep 5
    done
    echo "${component} process exited" >&2
    exit 1
}

function wait_for_databases {
    # The databases share the runtime directory with northd. Use their local
    # sockets so startup does not depend on client listeners or DNS search paths.
    until ovn-nbctl --no-leader-only --db="$nb_unix_db" show >/dev/null 2>&1 && \
          ovn-sbctl --no-leader-only --db="$sb_unix_db" show >/dev/null 2>&1; do
        echo "waiting for local NB and SB before starting northd"
        sleep 5
    done
}

case "$component" in
nb|sb)
    db_socket="/var/run/ovn/ovn${component}_db.ctl"
    db_pidfile="/var/run/ovn/ovn${component}_db.pid"
    prepare_database_runtime "$db_socket" "$db_pidfile"
    ovn_db_pre_start "$component"
    start_database "$component"
    chmod 600 /etc/ovn/* 2>/dev/null || true
    ovn-appctl -t "$db_socket" ovsdb-server/memory-trim-on-compaction on || true
    wait_for_local_process database_pidfile "$db_pidfile" running
    ;;
northd)
    wait_for_databases
    northd_args="${DEBUG_OPT} $(component_ssl_args)"
    northd_args+=" --ovn-manage-ovsdb=no --ovn-northd-n-threads=${OVN_NORTHD_N_THREADS}"
    if [[ -n "$NODE_IPS" ]]; then
        northd_args+=" --ovn-northd-nb-db=$(gen_conn_str "$NB_PORT")"
        northd_args+=" --ovn-northd-sb-db=$(gen_conn_str "$SB_PORT")"
    else
        northd_args+=" --ovn-northd-nb-db=$nb_unix_db"
        northd_args+=" --ovn-northd-sb-db=$sb_unix_db"
    fi
    # shellcheck disable=SC2086
    "$ovn_ctl" $northd_args start_northd
    wait_for_local_process "$ovn_ctl" status_northd
    ;;
manager)
    chmod 600 /etc/ovn/* 2>/dev/null || true
    if [[ "$ENABLE_SSL" == "true" ]]; then
        bash /kube-ovn/kube-ovn-tls-reload.sh ovn-central &
    fi
    exec /kube-ovn/kube-ovn-leader-checker \
        --probeInterval="${OVN_LEADER_PROBE_INTERVAL}" \
        --enableCompact="${ENABLE_COMPACT}" \
        --remoteAddresses="${NODE_IPS}"
    ;;
esac
