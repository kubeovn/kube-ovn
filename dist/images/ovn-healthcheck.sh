#!/bin/bash
set -euo pipefail
shopt -s expand_aliases

alias ovn-ctl='/usr/share/ovn/scripts/ovn-ctl'

ENABLE_SSL=${ENABLE_SSL:-false}
component=${OVN_CENTRAL_COMPONENT:-all}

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
        echo "${db_name} health check failed: stuck in joining state"
        return 1
    fi
}

case "$component" in
nb)
    if ovsdb-tool db-is-standalone /etc/ovn/ovnnb_db.db; then
        storage=$(ovn-appctl -t /var/run/ovn/ovnnb_db.ctl ovsdb-server/get-db-storage-status OVN_Northbound)
        if [[ -z "$storage" || "$storage" == *inconsistent* ]]; then
            echo "nb health check failed: inconsistent storage"
            exit 1
        fi
    else
        check_cluster_status OVN_Northbound /var/run/ovn/ovnnb_db.ctl
    fi
    exit
    ;;
sb)
    if ovsdb-tool db-is-standalone /etc/ovn/ovnsb_db.db; then
        storage=$(ovn-appctl -t /var/run/ovn/ovnsb_db.ctl ovsdb-server/get-db-storage-status OVN_Southbound)
        if [[ -z "$storage" || "$storage" == *inconsistent* ]]; then
            echo "sb health check failed: inconsistent storage"
            exit 1
        fi
    else
        check_cluster_status OVN_Southbound /var/run/ovn/ovnsb_db.ctl
    fi
    exit
    ;;
northd)
    ovn-ctl status_northd
    ovn-ctl status_ovnnb
    ovn-ctl status_ovnsb
    exit
    ;;
manager)
    # The manager is the container's foreground process. Its liveness is
    # supervised by the container runtime; database readiness is reported by
    # the NB, SB, and northd probes independently.
    exit 0
    ;;
esac

ovn-ctl status_northd
ovn-ctl status_ovnnb | grep -q '^running'
ovn-ctl status_ovnsb | grep -q '^running'

# Standalone databases have no raft cluster, so `cluster/status` is not
# applicable. Determine the mode from the database files because this script
# runs as a separate probe process and cannot observe start-db.sh's normalized
# NODE_IPS value.
if ovsdb-tool db-is-standalone /etc/ovn/ovnnb_db.db &&
    ovsdb-tool db-is-standalone /etc/ovn/ovnsb_db.db; then
    nb_storage=$(ovn-appctl -t /var/run/ovn/ovnnb_db.ctl ovsdb-server/get-db-storage-status OVN_Northbound)
    sb_storage=$(ovn-appctl -t /var/run/ovn/ovnsb_db.ctl ovsdb-server/get-db-storage-status OVN_Southbound)
    if echo "${nb_storage}" | grep -q "inconsistent"; then
        echo "nb health check failed: ${nb_storage}"
        exit 1
    fi
    if echo "${sb_storage}" | grep -q "inconsistent"; then
        echo "sb health check failed: ${sb_storage}"
        exit 1
    fi
    exit 0
fi

# A running process can remain responsive after an ENOSPC write failure while
# its on-disk Raft log has a semantic gap.  Make that state fail both probes so
# kubelet restarts the member and the startup recovery path rebuilds it from a
# reachable majority.
for db in nb sb; do
    db_file="/etc/ovn/ovn${db}_db.db"
    if ! python3 /kube-ovn/ovn-db-check.py "$db_file"; then
        echo "${db} persistent Raft log validation failed"
        exit 1
    fi
done

nb_status=$(ovn-appctl -t /var/run/ovn/ovnnb_db.ctl cluster/status OVN_Northbound | grep Status)
sb_status=$(ovn-appctl -t /var/run/ovn/ovnsb_db.ctl cluster/status OVN_Southbound | grep Status)
nb_role=$(ovn-appctl -t /var/run/ovn/ovnnb_db.ctl cluster/status OVN_Northbound | grep Role)
sb_role=$(ovn-appctl -t /var/run/ovn/ovnsb_db.ctl cluster/status OVN_Southbound | grep Role)

if ! echo "${nb_status}" | grep -v "failed"; then
    echo "nb health check failed"
    exit 1
fi
if ! echo "${sb_status}" | grep -v "failed"; then
    echo "sb health check failed"
    exit 1
fi

if echo "${nb_status}" | grep "disconnected" && echo "${nb_role}" | grep "candidate"; then
    echo "nb health check failed"
    exit 1
fi
if echo "${sb_status}" | grep "disconnected" && echo "${sb_role}" | grep "candidate"; then
    echo "sb health check failed"
    exit 1
fi

if echo "${nb_status}" | grep -q "joining"; then
    echo "nb health check failed: stuck in joining state"
    exit 1
fi
if echo "${sb_status}" | grep -q "joining"; then
    echo "sb health check failed: stuck in joining state"
    exit 1
fi
