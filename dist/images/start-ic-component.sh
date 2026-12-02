#!/bin/bash
set -eo pipefail

component=${OVN_IC_COMPONENT:?OVN_IC_COMPONENT must be set}
case "$component" in
nb|sb|manager) ;;
*) echo "unsupported OVN_IC_COMPONENT: $component" >&2; exit 2 ;;
esac

# Reuse IC recovery helpers without running the legacy all-in-one entrypoint.
# shellcheck disable=SC1091
source /kube-ovn/start-ic-db.sh

ovn_ctl=/usr/share/ovn/scripts/ovn-ctl

function component_ssl_args {
    if [[ "$ENABLE_SSL" == "true" ]]; then
        printf '%s\n' \
            "--ovn-ic-nb-db-ssl-key=/var/run/tls/key" \
            "--ovn-ic-nb-db-ssl-cert=/var/run/tls/cert" \
            "--ovn-ic-nb-db-ssl-ca-cert=/var/run/tls/cacert" \
            "--ovn-ic-sb-db-ssl-key=/var/run/tls/key" \
            "--ovn-ic-sb-db-ssl-cert=/var/run/tls/cert" \
            "--ovn-ic-sb-db-ssl-ca-cert=/var/run/tls/cacert"
    fi
}

function query_ic_leader {
    local db_type="$1"
    local address="$2"
    local db port query
    case "$db_type" in
    nb) db=OVN_IC_Northbound; port=6645 ;;
    sb) db=OVN_IC_Southbound; port=6646 ;;
    *) echo "invalid IC database: $db_type" >&2; return 2 ;;
    esac
    query='["_Server",{"table":"Database","where":[["name","==","'$db'"]],"columns":["leader"],"op":"select"}]'
    if [[ "$ENABLE_SSL" == "true" ]]; then
        ovsdb-client -p /var/run/tls/key -c /var/run/tls/cert -C /var/run/tls/cacert \
            query "$(gen_conn_addr "$address" "$port")" "$query"
    else
        ovsdb-client query "$(gen_conn_addr "$address" "$port")" "$query"
    fi
}

function find_ic_leader {
    local db_type="$1"
    local node leader
    for node in ${NODE_IPS//,/ }; do
        leader=$(query_ic_leader "$db_type" "$node" 2>/dev/null || true)
        if [[ "$leader" =~ true ]]; then
            echo "$node"
            return 0
        fi
    done
    return 1
}

function start_ic_database {
    local db_type="$1"
    local args
    local client_port cluster_port
    if [[ "$db_type" == "nb" ]]; then
        client_port=6645
        cluster_port=6647
    else
        client_port=6646
        cluster_port=6648
    fi
    args=""
    local extra_args=()
    if [[ "$ENABLE_SSL" == "false" ]]; then
        args="--db-ic-nb-create-insecure-remote=yes --db-ic-sb-create-insecure-remote=yes"
    else
        extra_args=(-- "--remote=pssl:${client_port}:$(format_ovsdb_addr "$DB_ADDR")")
    fi
    args+=" --db-ic-nb-addr=$(format_ovsdb_addr "$DB_ADDR")"
    args+=" --db-ic-sb-addr=$(format_ovsdb_addr "$DB_ADDR")"
    args+=" $(component_ssl_args)"

    if [[ -n "$NODE_IPS" ]]; then
        if [[ "$ENABLE_SSL" == "true" ]]; then
            args+=" --db-ic-nb-cluster-local-proto=ssl"
            args+=" --db-ic-sb-cluster-local-proto=ssl"
            args+=" --db-ic-nb-cluster-remote-proto=ssl"
            args+=" --db-ic-sb-cluster-remote-proto=ssl"
        fi
        args+=" --db-ic-nb-cluster-local-addr=$(format_ovsdb_addr "$LOCAL_IP")"
        args+=" --db-ic-sb-cluster-local-addr=$(format_ovsdb_addr "$LOCAL_IP")"
        args+=" --ovn-ic-nb-db=$(gen_conn_str 6647)"
        args+=" --ovn-ic-sb-db=$(gen_conn_str 6648)"

        local leader
        if [[ "$db_type" == "nb" ]]; then
            leader=$(find_ic_leader nb 2>/dev/null || true)
        else
            leader=$(find_ic_leader sb 2>/dev/null || true)
        fi
        if [[ -z "$leader" ]]; then
            leader=$(get_leader_addr)
        fi
        if [[ -n "$leader" && "$leader" != "$POD_IP" && "$leader" != "$LOCAL_IP" ]]; then
            args+=" --db-ic-${db_type}-cluster-remote-addr=$(format_ovsdb_addr "$leader")"
            args+=" --db-ic-${db_type}-cluster-remote-port=${cluster_port}"
        fi
    fi

    # Remove a previous instance before binding the shared client and cluster
    # ports. This matters during a component-only restart because all pod
    # containers share the process namespace.
    local stop_command="stop_ic_${db_type}_ovsdb"
    "$ovn_ctl" "$stop_command" >/dev/null 2>&1 || true

    echo "starting IC ${db_type} database with component-local lifecycle"
    # shellcheck disable=SC2086
    "$ovn_ctl" $args "start_ic_${db_type}_ovsdb" "${extra_args[@]}"
}

function ic_database_is_running {
    "$ovn_ctl" "status_ic_$1" | grep -Eq '^running(/|$)'
}

function wait_for_local_process {
    local db_type="$1"
    for _ in {1..60}; do
        if ic_database_is_running "$db_type"; then
            break
        fi
        sleep 1
    done
    if ! ic_database_is_running "$db_type"; then
        echo "${component} process did not become ready" >&2
        exit 1
    fi
    while ic_database_is_running "$db_type"; do
        sleep 5
    done
    echo "${component} process exited" >&2
    exit 1
}

case "$component" in
nb)
    ovn_db_pre_start ic_nb
    start_ic_database nb
    chmod 600 /etc/ovn/* 2>/dev/null || true
    wait_for_local_process nb
    ;;
sb)
    ovn_db_pre_start ic_sb
    start_ic_database sb
    chmod 600 /etc/ovn/* 2>/dev/null || true
    wait_for_local_process sb
    ;;
manager)
    chmod 600 /etc/ovn/* 2>/dev/null || true
    if [[ "$ENABLE_OVN_LEADER_CHECK" == "true" ]]; then
        exec /kube-ovn/kube-ovn-leader-checker \
            --probeInterval="${OVN_LEADER_PROBE_INTERVAL}" \
            --remoteAddresses="${NODE_IPS}" \
            --isICDBServer=true
    fi

    for _ in {1..60}; do
        if ic_database_is_running nb; then
            break
        fi
        sleep 1
    done
    ic_database_is_running nb || {
        echo "IC NB did not become ready for compatibility initialization" >&2
        exit 1
    }

    TS_NAME=${TS_NAME:-ts}
    PROTOCOL=${PROTOCOL:-ipv4}
    if [[ "$PROTOCOL" == "ipv4" ]]; then
        TS_CIDR=${TS_CIDR:-169.254.100.0/24}
    elif [[ "$PROTOCOL" == "ipv6" ]]; then
        TS_CIDR=${TS_CIDR:-fe80:a9fe:64::/112}
    elif [[ "$PROTOCOL" == "dual" ]]; then
        TS_CIDR=${TS_CIDR:-169.254.100.0/24,fe80:a9fe:64::/112}
    fi
    ic_nbctl_args=()
    if [[ "$ENABLE_SSL" == "true" ]]; then
        ic_nbctl_args+=(--private-key=/var/run/tls/key --certificate=/var/run/tls/cert --ca-cert=/var/run/tls/cacert)
    fi
    ts_ready=false
    for _ in {1..60}; do
        # A running ovsdb-server may still be initializing its Unix socket or
        # waiting for a Raft leader. Retry the transaction before treating the
        # compatibility initialization as a permanent failure.
        if ovn-ic-nbctl "${ic_nbctl_args[@]}" --may-exist ts-add "$TS_NAME" -- \
            set Transit_Switch "$TS_NAME" external_ids:subnet="$TS_CIDR" external_ids:vendor=kube-ovn; then
            ts_ready=true
            break
        fi
        sleep 1
    done
    if [[ "$ts_ready" != true ]]; then
        echo "IC NB compatibility initialization did not become ready" >&2
        exit 1
    fi
    exec tail --follow=name --retry /var/log/ovn/ovsdb-server-ic-nb.log
    ;;
esac
