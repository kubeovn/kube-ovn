#!/bin/bash
set -euo pipefail
shopt -s expand_aliases

component=${OVN_IC_COMPONENT:-all}

check_cluster_status() {
    local db_name="$1"
    local ctl_socket="$2"
    local status role
    status=$(ovn-appctl -t "$ctl_socket" cluster/status "$db_name" | grep Status)
    role=$(ovn-appctl -t "$ctl_socket" cluster/status "$db_name" | grep Role)
    if echo "$status" | grep -q "failed"; then
        echo "${db_name} health check failed"
        return 1
    fi
    if echo "$status" | grep -q "disconnected" && echo "$role" | grep -q "candidate"; then
        echo "${db_name} health check failed"
        return 1
    fi
    if echo "$status" | grep -q "joining"; then
        echo "${db_name} health check failed: joining"
        return 1
    fi
}

case "$component" in
nb)
    /usr/share/ovn/scripts/ovn-ctl status_ic_nb_ovsdb
    if [[ -z "${NODE_IPS:-}" ]]; then
        if ovn-appctl -t /var/run/ovn/ovn_ic_nb_db.ctl ovsdb-server/get-db-storage-status OVN_IC_Northbound | grep -q inconsistent; then
            echo "IC NB health check failed: inconsistent storage"
            exit 1
        fi
    else
        python3 /kube-ovn/ovn-db-check.py /etc/ovn/ovn_ic_nb_db.db
        check_cluster_status OVN_IC_Northbound /var/run/ovn/ovn_ic_nb_db.ctl
    fi
    exit
    ;;
sb)
    /usr/share/ovn/scripts/ovn-ctl status_ic_sb_ovsdb
    if [[ -z "${NODE_IPS:-}" ]]; then
        if ovn-appctl -t /var/run/ovn/ovn_ic_sb_db.ctl ovsdb-server/get-db-storage-status OVN_IC_Southbound | grep -q inconsistent; then
            echo "IC SB health check failed: inconsistent storage"
            exit 1
        fi
    else
        python3 /kube-ovn/ovn-db-check.py /etc/ovn/ovn_ic_sb_db.db
        check_cluster_status OVN_IC_Southbound /var/run/ovn/ovn_ic_sb_db.ctl
    fi
    exit
    ;;
manager)
    exit 0
    ;;
esac

for db in ic_nb ic_sb; do
    db_file="/etc/ovn/ovn_${db}_db.db"
    if ! python3 /kube-ovn/ovn-db-check.py "$db_file"; then
        echo "${db} persistent Raft log validation failed"
        exit 1
    fi
done

ic_nb_status=$(ovn-appctl -t /var/run/ovn/ovn_ic_nb_db.ctl cluster/status OVN_IC_Northbound | grep Status)
ic_sb_status=$(ovn-appctl -t /var/run/ovn/ovn_ic_sb_db.ctl cluster/status OVN_IC_Southbound | grep Status)
ic_nb_role=$(ovn-appctl -t /var/run/ovn/ovn_ic_nb_db.ctl cluster/status OVN_IC_Northbound | grep Role)
ic_sb_role=$(ovn-appctl -t /var/run/ovn/ovn_ic_sb_db.ctl cluster/status OVN_IC_Southbound | grep Role)

if ! echo "${ic_nb_status}" | grep -v "failed"; then
    echo "nb health check failed"
    exit 1
fi
if ! echo "${ic_sb_status}" | grep -v "failed"; then
    echo "sb health check failed"
    exit 1
fi

if echo "${ic_nb_status}" | grep "disconnected" && echo "${ic_nb_role}" | grep "candidate"; then
    echo "nb health check failed"
    exit 1
fi
if echo "${ic_sb_status}" | grep "disconnected" && echo "${ic_sb_role}" | grep "candidate"; then
    echo "sb health check failed"
    exit 1
fi
