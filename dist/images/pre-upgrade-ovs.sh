#!/bin/bash

set -euo pipefail

POD_NAMESPACE=${POD_NAMESPACE:-kube-system}

if ! pod_list=$(kubectl -n "${POD_NAMESPACE}" get pod -l app=ovs -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}'); then
    echo "failed to list ovs-ovn pods in namespace ${POD_NAMESPACE}" >&2
    exit 1
fi

if [ -z "${pod_list}" ]; then
    echo "no ovs-ovn pods found in namespace ${POD_NAMESPACE}, skip pre-upgrade ovn-match-northd-version setup"
    exit 0
fi

mapfile -t ovs_pods <<< "${pod_list}"

for pod in "${ovs_pods[@]}"; do
    echo "setting ovn-match-northd-version=true in pod ${pod}"
    if ! containers=$(kubectl -n "${POD_NAMESPACE}" get pod "${pod}" -o jsonpath='{range .spec.containers[*]}{.name}{"\n"}{end}') ||
        ! container_states=$(kubectl -n "${POD_NAMESPACE}" get pod "${pod}" -o jsonpath='{range .status.containerStatuses[*]}{.name}{"|"}{.state.running.startedAt}{"\n"}{end}'); then
        echo "failed to inspect containers in pod ${pod}" >&2
        exit 1
    fi
    container=
    for candidate in ovs-vswitchd ovsdb-server openvswitch; do
        if grep -Fxq "${candidate}" <<< "${containers}" &&
            grep -Eq "^${candidate}\\|.+" <<< "${container_states}"; then
            container=${candidate}
            break
        fi
    done
    if [[ -z "${container}" ]]; then
        echo "no running OVS configuration container found in pod ${pod}" >&2
        exit 1
    fi
    kubectl -n "${POD_NAMESPACE}" exec "${pod}" -c "${container}" -- \
        ovs-vsctl --timeout=10 set open . external-ids:ovn-match-northd-version=true
done
