#!/usr/bin/env bash
# Sourced by e2e.sh for the GoBGP and FRR-K8s kind clusters.
# shellcheck disable=SC2154

routing_setup() {
    local module worker
    # Keep the kind address for EVPN. Reuse its host bits on a second
    # underlay so concurrent clusters on the kind bridge have unique peers.
    native1=198.18.${first#*.*.}
    native2=198.18.${second#*.*.}
    docker exec "$cluster-worker" ip addr add "$native1/16" dev eth0
    docker exec "$cluster-worker2" ip addr add "$native2/16" dev eth0
    for worker in "$cluster-worker" "$cluster-worker2"; do
        docker exec "$worker" sysctl -w net.ipv4.ip_forward=1 net.ipv4.conf.all.rp_filter=0
    done
    if [[ $suite == routing ]]; then
        peer_port=1179
        route_protocol=197
        openssl rand -hex 16 | tr -d '\n' |
            "${fabric[@]}" create secret generic native-peer --from-file=password=/dev/stdin
        chart+=(--set 'bgp.gobgp.authSecrets[0]=native-peer')
        chart+=(--set "bgp.peerPort=$peer_port,bgp.gobgp.listenPort=$peer_port,bgp.gobgp.ribSyncSeconds=5")
        return
    fi

    peer_port=179
    route_protocol=186 # RTPROT_BGP
    # The upstream chart and CRDs ship in the pinned Go module. Allow the
    # host-network webhook to run while the workers still lack a CNI.
    module=$(go mod download -json github.com/metallb/frr-k8s | jq -er .Dir)
    helm install frr-k8s "$module/charts/frr-k8s" -n frr-k8s-system --create-namespace \
        --set 'frrk8s.nodeSelector.kubeovn\.io/runtime=worker' \
        --set 'frrk8s.tolerations[0].operator=Exists' \
        --set frrk8s.frr.acceptIncomingBGPConnections=true,frrk8s.frrStatus.pollInterval=3s
    kubectl wait --for=condition=Established --timeout=60s \
        crd/frrconfigurations.frrk8s.metallb.io crd/frrnodestates.frrk8s.metallb.io \
        crd/bgpsessionstates.frrk8s.metallb.io
    kubectl -n frr-k8s-system rollout status deployment/frr-k8s-statuscleaner --timeout=180s
    kubectl -n frr-k8s-system rollout status daemonset/frr-k8s --timeout=180s
}

routing_network() {
    kubectl create --dry-run=client -f examples/route.yaml -f examples/network.yaml -o json |
        jq -s --arg first "$first" --arg second "$second" --arg worker "$cluster-worker" \
            --arg worker2 "$cluster-worker2" --arg native1 "$native1" --arg native2 "$native2" \
            --arg backend "$backend" --argjson port "$peer_port" -f test/e2e-routing.jq | kubectl create -f -
}

routing_ready() {
    kubectl get nodenetworkstates -o json | jq -e '
        (.items | length == 2) and all(.items[];
            .status.phase == "Schedulable" and .status.observedGeneration == .metadata.generation and
            .status.appliedRevision == .spec.revision and (.spec.subnets | length == 2) and
            all(.spec.subnets[]; .blockUID != null) and .spec.transports[0].vni == 21001)'
}

reject_unsupported_peer() {
    local patch expected output
    if [[ $suite == frr ]]; then
        patch='[{"op":"replace","path":"/spec/routeProfiles/0/nodes/0/peers/0/remotePort","value":16385}]'
        expected="FRR-K8s neighbor port exceeds 16384"
    else
        patch='[{"op":"add","path":"/spec/routeProfiles/0/nodes/0/peers/0/bfdProfile","value":"fast"}]'
        expected="GoBGP has no BFD profile provider"
    fi
    if output=$(kubectl patch network default --dry-run=server --type=json -p "$patch" 2>&1); then
        return 1
    fi
    [[ $output == *"$expected"* ]]
}

pod_block() {
    local ip uid
    ip=$(pod_ip "$1" 4) || return 1
    uid=$(kubectl get node "$2" -o jsonpath='{.metadata.uid}') || return 1
    kubectl get nodesubnetblocks -o json | jq -er --arg uid "$uid" --arg block "${ip%.*}.0/24" '
        .items[] | select(.spec.nodeUID == $uid and .status.phase == "Committed" and
            .spec.cidrs == [$block]) | .spec.cidrs[0]'
}

learned_route() {
    local node=$1 block=$2 hop=$3
    docker exec "$node" ip -j -4 route show table main proto "$route_protocol" exact "$block" |
        jq -e --arg block "$block" 'length == 1 and .[0].dst == $block' || return 1
    # A route in the RIB is insufficient if a kernel guard still wins.
    docker exec "$node" ip -j -4 route get "${block%.*}.3" |
        jq -e --arg hop "$hop" '.[0].gateway == $hop and .[0].dev == "eth0"' || return 1
    if [[ $suite == routing ]]; then
        docker exec "$node" cat /var/lib/kubeovn/state/gobgp-forwarding |
            jq -e --arg dst "$block" --arg hop "$hop" '
                any(.Entries[]; .Table == 254 and .Destination == $dst and .Hop == $hop)'
    fi
}

withdrawn_route() {
    local node=$1 block=$2
    docker exec "$node" ip -j -4 route show table main exact "$block" |
        jq -e --arg block "$block" 'length == 1 and .[0].dst == $block and .[0].type == "unreachable"' || return 1
    if [[ $suite == routing ]]; then
        docker exec "$node" cat /var/lib/kubeovn/state/gobgp-forwarding |
            jq -e --arg dst "$block" 'all(.Entries[]; .Destination != $dst)'
    fi
}

frr_peer() {
    local node=$1 source=$2 peer=$3 evpn=$4 block=$5 uid
    local frr=(kubectl -n frr-k8s-system)
    uid=$(kubectl get node "$node" -o jsonpath='{.metadata.uid}') || return 1
    "${frr[@]}" get frrconfiguration "kubeovn-$uid" -o json |
        jq -e --arg uid "$uid" --arg src "$source" --arg peer "$peer" --arg block "$block" '
            .metadata.ownerReferences[0].uid == $uid and .spec.nodeSelector.matchLabels["kubeovn.io/node-uid"] == $uid and
            (.spec.bgp.routers[0] | (.prefixes | index($block) != null) and
                any(.neighbors[]; .address == $peer and .sourceaddress == $src and .addressFamilies == ["unicast"] and
                    .holdTime == "30s" and .keepaliveTime == "10s" and .ebgpMultiHop and
                    .toAdvertise.nextHop.ipv4 == $src and (.toAdvertise.allowed.prefixes | index($block) != null)))' || return 1
    kubectl get frrnodestate "$node" -o json |
        jq -e --arg block "$block" '.status | .lastConversionResult == "success" and .lastReloadResult == "success" and
            (.runningConfig | contains("network " + $block))' || return 1
    "${frr[@]}" get bgpsessionstates -o json |
        jq -e --arg node "$node" --arg peer "$peer" --arg evpn "$evpn" '
            [.items[].status | select(.node == $node and (.bgpStatus | ascii_downcase) == "established") | .peer] |
            sort == ([$peer, $evpn] | sort)'
}

native_unreachable() {
    local output
    if output=$("${app[@]}" exec native-a -- wget -T 3 -O- "http://$1:8080/" 2>&1); then
        return 1
    fi
    [[ $output == *"wget:"* && ( $output == *"timed out"* || $output == *"unreachable"* || $output == *"No route to host"* ) ]]
}

native_policy() {
    echo "Apply workload ingress policy to traffic arriving via the host port"
    "${app[@]}" create -f - <<EOF
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: native-ingress
spec:
  podSelector:
    matchLabels:
      app: native-b
  policyTypes:
    - Ingress
EOF
    eventually native_unreachable "$1"
    learned_route "$a" "$right" "$native2"
    eventually reach native-b native-a 4
    "${app[@]}" delete networkpolicy native-ingress
    eventually reach native-a native-b 4
}

selective_withdrawal() {
    routing_ready &&
        learned_route "$a" "$overlay" "$native2" &&
        learned_route "$b" "$left" "$native1" &&
        withdrawn_route "$a" "$right"
}

routing_cases() {
    local a=$cluster-worker b=$cluster-worker2 left right overlay target
    kubectl annotate namespace research kubeovn.io/network=default
    eventually routing_ready
    eventually reject_unsupported_peer
    create_pod native-a compute "$a" default
    create_pod native-b compute "$b" default
    create_pod overlay-a application "$a" default
    create_pod overlay-b application "$b" default
    left=$(pod_block native-a "$a")
    right=$(pod_block native-b "$b")
    overlay=$(pod_block overlay-b "$b")
    target=$(pod_ip native-b 4)
    [[ $left == 10.42.* && $right == 10.42.* && $left != "$right" && $overlay == 10.40.* ]]

    echo "Check the learned node blocks and bidirectional native, VXLAN and mixed traffic"
    eventually learned_route "$a" "$right" "$native2"
    eventually learned_route "$b" "$left" "$native1"
    eventually learned_route "$a" "$overlay" "$native2"
    eventually reach native-a native-b 4
    eventually reach native-b native-a 4
    eventually reach native-a overlay-b 4
    eventually reach overlay-a native-b 4
    eventually reach overlay-a overlay-b 4
    native_policy "$target"
    if [[ $suite == frr ]]; then
        eventually frr_peer "$a" "$native1" "$native2" "$second" "$left"
        eventually frr_peer "$b" "$native2" "$native1" "$first" "$right"
    else
        echo "Repair a lost GoBGP route on periodic RIB synchronization"
        docker exec "$a" ip -4 route del "$right" proto "$route_protocol" metric 120
        eventually learned_route "$a" "$right" "$native2"
        eventually reach native-a native-b 4
    fi

    echo "Check selective withdrawal after the BGP sessions reconverge"
    kubectl patch network default --type=json -p='[
        {"op":"add","path":"/spec/routeProfiles/0/nodes/1/peers/0/exportPrefixes","value":["10.40.0.0/16"]}
    ]'
    eventually selective_withdrawal
    eventually reach native-a overlay-b 4
    eventually reach overlay-a overlay-b 4
    eventually reach overlay-b native-b 4
    eventually native_unreachable "$target"
    selective_withdrawal

    echo "Restore the export and verify the original Pods recover"
    kubectl patch network default --type=json -p='[
        {"op":"remove","path":"/spec/routeProfiles/0/nodes/1/peers/0/exportPrefixes"}
    ]'
    eventually learned_route "$a" "$right" "$native2"
    eventually routing_ready
    eventually reach native-a native-b 4
    eventually reach overlay-a native-b 4
}
