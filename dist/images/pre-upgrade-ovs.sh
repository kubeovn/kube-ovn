#!/bin/bash

set -euo pipefail

POD_NAMESPACE=${POD_NAMESPACE:-kube-system}

if ! pod_rows=$(kubectl -n "${POD_NAMESPACE}" get pod -l app=ovs \
    -o jsonpath='{range .items[*]}{.metadata.name}{"|"}{.spec.nodeName}{"|"}{.metadata.deletionTimestamp}{"\n"}{end}'); then
    echo "failed to list ovs-ovn pods in namespace ${POD_NAMESPACE}" >&2
    exit 1
fi

if [ -z "${pod_rows}" ]; then
    echo "no ovs-ovn pods found in namespace ${POD_NAMESPACE}, skip pre-upgrade ovn-match-northd-version setup"
    exit 0
fi

mapfile -t ovs_pod_rows <<< "${pod_rows}"
nodes=()
for pod_row in "${ovs_pod_rows[@]}"; do
    IFS='|' read -r pod node deletion_timestamp <<< "${pod_row}"
    [ -n "${node}" ] && [ -z "${deletion_timestamp}" ] || continue
    node_seen=false
    for seen_node in "${nodes[@]}"; do
        if [ "${seen_node}" = "${node}" ]; then
            node_seen=true
            break
        fi
    done
    [ "${node_seen}" = true ] || nodes+=("${node}")
done

if [ "${#nodes[@]}" -eq 0 ]; then
    echo "no scheduled non-terminating ovs-ovn pods found, skip pre-upgrade ovn-match-northd-version setup"
    exit 0
fi

for node in "${nodes[@]}"; do
    configured=false
    for pod_row in "${ovs_pod_rows[@]}"; do
        IFS='|' read -r pod pod_node deletion_timestamp <<< "${pod_row}"
        [ "${pod_node}" = "${node}" ] && [ -z "${deletion_timestamp}" ] || continue
        if ! containers=$(kubectl -n "${POD_NAMESPACE}" get pod "${pod}" --ignore-not-found \
            -o jsonpath='{range .spec.containers[*]}{.name}{"\n"}{end}'); then
            echo "failed to inspect containers in pod ${pod}" >&2
            exit 1
        fi
        [ -n "${containers}" ] || continue
        if ! container_states=$(kubectl -n "${POD_NAMESPACE}" get pod "${pod}" --ignore-not-found \
            -o jsonpath='{range .status.containerStatuses[*]}{.name}{"|"}{.state.running.startedAt}{"\n"}{end}'); then
            echo "failed to inspect container state in pod ${pod}" >&2
            exit 1
        fi
        [ -n "${container_states}" ] || continue
        candidates=()
        for candidate in ovs-vswitchd ovsdb-server openvswitch; do
            if grep -Fxq "${candidate}" <<< "${containers}" &&
                grep -Eq "^${candidate}\\|.+" <<< "${container_states}"; then
                candidates+=("${candidate}")
            fi
        done
        for container in "${candidates[@]}"; do
            if kubectl -n "${POD_NAMESPACE}" exec "${pod}" -c "${container}" -- \
                ovs-vsctl --timeout=10 --no-wait set Open_vSwitch . \
                    external-ids:ovn-match-northd-version=true; then
                value=$(kubectl -n "${POD_NAMESPACE}" exec "${pod}" -c "${container}" -- \
                    ovs-vsctl --timeout=10 get Open_vSwitch . external-ids:ovn-match-northd-version 2>/dev/null) || value=
                value=${value//\"/}
                if [ "${value}" = true ]; then
                    echo "configured ovn-match-northd-version on node ${node} through pod ${pod} container ${container}"
                    configured=true
                    break
                fi
            fi
            echo "failed to configure ovn-match-northd-version through pod ${pod} container ${container}" >&2
        done
        if [ "${configured}" = true ]; then
            break
        fi
    done
    if [ "${configured}" != true ]; then
        echo "no usable OVS configuration container found on node ${node}" >&2
        exit 1
    fi
done
