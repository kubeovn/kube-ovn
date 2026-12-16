#!/usr/bin/env bash

set -euo pipefail

agnhost_image="ghcr.io/kubeovn/agnhost:2.61"
suffix="${GITHUB_RUN_ID:-$$}-${RANDOM}"
namespace="router-port-acl-e2e-${suffix}"
private_subnet="private-${suffix}"
custom_subnet="custom-acl-${suffix}"
client_subnet="client-${suffix}"
subnets=("${private_subnet}" "${custom_subnet}" "${client_subnet}")

cleanup() {
    kubectl delete namespace "${namespace}" --ignore-not-found --wait=false >/dev/null 2>&1 || true
    for subnet in "${subnets[@]}"; do
        kubectl delete subnet "${subnet}" --ignore-not-found --wait=false >/dev/null 2>&1 || true
    done
}
trap cleanup EXIT

create_subnet() {
    local name=$1
    local cidr=$2
    local gateway=$3
    local extra=$4

    kubectl apply -f - <<EOF
apiVersion: kubeovn.io/v1
kind: Subnet
metadata:
  name: ${name}
spec:
  vpc: ${default_vpc}
  provider: ovn
  protocol: IPv4
  cidrBlock: ${cidr}
  gateway: ${gateway}
  namespaces:
    - ${namespace}
${extra}
EOF
}

create_server() {
    local name=$1
    local subnet=$2

    kubectl apply -f - <<EOF >/dev/null
apiVersion: v1
kind: Pod
metadata:
  name: ${name}
  namespace: ${namespace}
  annotations:
    ovn.kubernetes.io/logical_switch: ${subnet}
spec:
  containers:
    - name: server
      image: ${agnhost_image}
      imagePullPolicy: IfNotPresent
      args:
        - netexec
        - --http-port=8080
EOF
    kubectl wait -n "${namespace}" --for=condition=Ready "pod/${name}" --timeout=120s
    server_ip=$(kubectl get pod -n "${namespace}" "${name}" -o jsonpath='{.status.podIP}')
    if [[ -z "${server_ip}" ]]; then
        echo "pod ${name} has no IP" >&2
        return 1
    fi
}

create_client() {
    local name=$1
    local subnet=$2

    kubectl apply -f - <<EOF >/dev/null
apiVersion: v1
kind: Pod
metadata:
  name: ${name}
  namespace: ${namespace}
  annotations:
    ovn.kubernetes.io/logical_switch: ${subnet}
spec:
  restartPolicy: Never
  containers:
    - name: client
      image: ${agnhost_image}
      imagePullPolicy: IfNotPresent
      args:
        - connect
        - --timeout=5s
        - ${server_ip}:8080
EOF
}

wait_for_connection() {
    local name=$1
    local phase

    for _ in {1..90}; do
        phase=$(kubectl get pod -n "${namespace}" "${name}" -o jsonpath='{.status.phase}')
        case "${phase}" in
            Succeeded)
                return 0
                ;;
            Failed)
                kubectl describe pod -n "${namespace}" "${name}" >&2
                kubectl logs -n "${namespace}" "${name}" -c client >&2 || true
                return 1
                ;;
        esac
        sleep 1
    done

    echo "timed out waiting for client pod ${name} to complete (phase ${phase})" >&2
    kubectl describe pod -n "${namespace}" "${name}" >&2
    return 1
}

default_vpc=$(kubectl get subnet ovn-default -o jsonpath='{.spec.vpc}')
if [[ -z "${default_vpc}" ]]; then
    echo "could not determine the default VPC from subnet ovn-default" >&2
    exit 1
fi

kubectl create namespace "${namespace}" >/dev/null

# The private subnet admits the request with an asymmetric exception. Its
# reply does not match that exception and must use inherited conntrack state
# to pass the private subnet's own default drop across the router port.
create_subnet "${client_subnet}" 198.18.30.0/24 198.18.30.1 ""
create_subnet "${private_subnet}" 198.18.10.0/24 198.18.10.1 "  private: true
  acls:
    - direction: to-lport
      priority: 3000
      match: ip4 && ip4.src == 198.18.30.0/24 && tcp.dst == 8080
      action: allow-related"
create_server private-server "${private_subnet}"
create_client private-client "${client_subnet}"
wait_for_connection private-client

# The request matches tcp.dst == 8080, while its reply only matches the lower
# priority drop. The reply is expected to pass through the router port because
# it retains the conntrack state created for the server port.
create_subnet "${custom_subnet}" 198.18.20.0/24 198.18.20.1 "  acls:
    - direction: to-lport
      priority: 3000
      match: ip4 && tcp.dst == 8080
      action: allow-related
    - direction: to-lport
      priority: 2999
      match: ip4
      action: drop"
create_server custom-server "${custom_subnet}"
create_client custom-client "${client_subnet}"
wait_for_connection custom-client

echo "router-port egress ACL scenarios passed for private subnet and custom Subnet ACL"
