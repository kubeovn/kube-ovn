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

    local remote_leader=""
    local clustered=false
    local initialize_globals=false
    if [[ -n "$NODE_IPS" && -e "$db_file" ]] && ovsdb-tool db-is-clustered "$db_file"; then
        clustered=true
    fi
    if [[ -n "$NODE_IPS" && "$clustered" == true ]]; then
        local node leader
        for node in ${NODE_IPS//,/ }; do
            leader=$(ovndb_query_leader "$db_type" "$node" 2>/dev/null || true)
            if [[ "$leader" =~ true ]]; then
                remote_leader="$node"
                break
            fi
        done
        remote_leader=${remote_leader:-$(get_leader_addr)}
        if [[ "$remote_leader" != "$DB_CLUSTER_ADDR" ]]; then
            args+=" --db-${db_type}-cluster-remote-addr=$(format_ovsdb_addr "$remote_leader")"
            args+=" --db-${db_type}-cluster-remote-port=${cluster_port}"
        fi
    elif [[ -n "$NODE_IPS" && "$DB_CLUSTER_ADDR" != "$(get_leader_addr)" ]]; then
        # A new member must join the first configured node even when no peer is
        # answering yet. The ovsdb-server will keep retrying the remote address.
        remote_leader=$(get_leader_addr)
        args+=" --db-${db_type}-cluster-remote-addr=$(format_ovsdb_addr "$remote_leader")"
        args+=" --db-${db_type}-cluster-remote-port=${cluster_port}"
    fi
    if [[ -z "$NODE_IPS" || ( "$clustered" != true && "$DB_CLUSTER_ADDR" == "$(get_leader_addr)" ) ]]; then
        initialize_globals=true
    fi

    # A component container can be restarted while the shared process
    # namespace still contains the previous ovsdb-server. Stop that instance
    # before creating a new listener, otherwise a stale plaintext listener can
    # occupy the client port and make the configured TLS listener fail.
    local stop_command="stop_${db_type}_ovsdb"
    "$ovn_ctl" "$stop_command" >/dev/null 2>&1 || true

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
    local status_command="$1"
    echo "waiting for ${component} process"
    for _ in {1..60}; do
        if "$ovn_ctl" "$status_command" >/dev/null 2>&1; then
            break
        fi
        sleep 1
    done
    if ! "$ovn_ctl" "$status_command" >/dev/null 2>&1; then
        echo "${component} process did not become ready" >&2
        exit 1
    fi
    while "$ovn_ctl" "$status_command" >/dev/null 2>&1; do
        sleep 5
    done
    echo "${component} process exited" >&2
    exit 1
}

function wait_for_databases {
    local nb_connection sb_connection
    nb_connection=$(gen_conn_addr "$DB_CLUSTER_ADDR" "$NB_PORT")
    sb_connection=$(gen_conn_addr "$DB_CLUSTER_ADDR" "$SB_PORT")
    # shellcheck disable=SC2086
    until ovn-nbctl --no-leader-only $SSL_OPTIONS --db="$nb_connection" show >/dev/null 2>&1 && \
          ovn-sbctl --no-leader-only $SSL_OPTIONS --db="$sb_connection" show >/dev/null 2>&1; do
        echo "waiting for local NB and SB before starting northd"
        sleep 5
    done
}

case "$component" in
nb)
    ovn_db_pre_start nb
    start_database nb
    chmod 600 /etc/ovn/* 2>/dev/null || true
    ovn-appctl -t /var/run/ovn/ovnnb_db.ctl ovsdb-server/memory-trim-on-compaction on || true
    wait_for_local_process status_ovnnb
    ;;
sb)
    ovn_db_pre_start sb
    start_database sb
    chmod 600 /etc/ovn/* 2>/dev/null || true
    ovn-appctl -t /var/run/ovn/ovnsb_db.ctl ovsdb-server/memory-trim-on-compaction on || true
    wait_for_local_process status_ovnsb
    ;;
northd)
    wait_for_databases
    northd_args="${DEBUG_OPT} $(component_ssl_args)"
    northd_args+=" --ovn-manage-ovsdb=no --ovn-northd-n-threads=${OVN_NORTHD_N_THREADS}"
    if [[ -n "$NODE_IPS" ]]; then
        northd_args+=" --ovn-northd-nb-db=$(gen_conn_str "$NB_PORT")"
        northd_args+=" --ovn-northd-sb-db=$(gen_conn_str "$SB_PORT")"
    else
        northd_args+=" --ovn-northd-nb-db=$(gen_conn_addr "$DB_CLUSTER_ADDR" "$NB_PORT")"
        northd_args+=" --ovn-northd-sb-db=$(gen_conn_addr "$DB_CLUSTER_ADDR" "$SB_PORT")"
    fi
    # shellcheck disable=SC2086
    "$ovn_ctl" $northd_args start_northd
    wait_for_local_process status_northd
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
