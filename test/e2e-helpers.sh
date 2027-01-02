#!/usr/bin/env bash
# Shared by the kind suites in e2e.sh.
# shellcheck disable=SC2154

create_pod() {
    local name=$1 subnet=$2 node=$3 network=${4:-cluster}
    local selector=
    if [[ -n $node ]]; then
        selector="  nodeSelector:
    kubernetes.io/hostname: $node"
    fi
    "${app[@]}" create -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: $name
  labels:
    app: $name
  annotations:
    kubeovn.io/network: $network
    kubeovn.io/subnet: $subnet
spec:
$selector
  containers:
    - name: http
      image: $busybox
      command:
        - sh
        - -ec
        - echo $name > /tmp/index.html && exec httpd -f -p 8080 -h /tmp
EOF
    "${app[@]}" wait "pod/$name" --for=condition=Ready --timeout=150s
}

pod_ip() {
    "${app[@]}" get pod "$1" -o json | jq -er --arg family "$2" '
        .status.podIPs[].ip | select(contains(":") == ($family == "6"))'
}

reach() {
    local url
    url=$("${app[@]}" get pod "$2" -o json | jq '[.status.podIPs[].ip]' | http_urls "$3" 8080) || return 1
    "${app[@]}" exec "$1" -- wget -T 3 -qO- "$url" | grep -Fx "$2"
}

dp_exec() {
    local pod
    pod=$("${fabric[@]}" get pods -l app.kubernetes.io/name=fabric-datapath \
        --field-selector "spec.nodeName=$1" -o json | jq -er '.items | select(length == 1) | .[0].metadata.name') || return 1
    shift
    "${fabric[@]}" exec "$pod" -c ovn-controller -- "$@"
}

nbctl() {
    local node=$1
    shift
    dp_exec "$node" ovn-nbctl --db=unix:/run/kubeovn/ovs/nb.sock "$@"
}

# A separate namespace makes the packet cross the node uplink. The HTTP server
# reports the source seen on the wire, including any address translation.
external_peer() {
    local node=$1 nic=$2 ns=$3
    docker exec "$node" ip netns add "$ns"
    docker exec "$node" ip link add "$nic" type veth peer name uplink netns "$ns"
    docker exec "$node" ip link set "$nic" up
    docker exec "$node" ip -n "$ns" link set lo up
    docker exec "$node" ip -n "$ns" link set uplink up
    docker cp "$run/probe" "$node:/usr/local/bin/probe-$ns"
    docker exec "$node" ip netns exec "$ns" "/usr/local/bin/probe-$ns" source &
    local pid=$!
    eventually docker exec "$node" ip netns exec "$ns" bash -c 'true >/dev/tcp/127.0.0.1/8080'
    kill -0 "$pid"
}

check_source() {
    local pod=$1 dst=$2 expected=$3 actual
    actual=$("${app[@]}" exec "$pod" -- wget -T 3 -qO- "http://$dst:8080/") || return 1
    if [[ $actual != "$expected" ]]; then
        echo "$pod -> $dst: expected source $expected, got $actual" >&2
        return 1
    fi
}
