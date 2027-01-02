#!/usr/bin/env bash
# Sourced by e2e.sh on a three-worker IPv4 cluster.
# shellcheck disable=SC2154

egress_network() {
    local third
    third=$(node_ip "$cluster-worker3")
    kubectl create --dry-run=client -f examples/network.yaml -o json |
        jq -s --arg first "$first" --arg second "$second" --arg worker "$cluster-worker2" \
            --arg stack "$stack" -f test/e2e.jq |
        jq --arg third "$third" --arg node "$cluster-worker3" '
            (.items[] | select(.kind == "FabricProfile") | .spec) |= (
              .peers[0] as $two | .overrides[0].peers[0] as $one |
              ($one + {address: $third}) as $three |
              .peers += [$three] | .overrides[0].peers += [$three] |
              .overrides += [{nodeName: $node, peers: [$one,$two]}])' |
        kubectl create -f -
}

wan() {
    local node=$1 index=$2
    local host=(docker exec "$node" ip)
    local peer=(docker exec "$node" ip -n internet)
    docker exec "$node" sysctl -w net.ipv4.ip_forward=1 net.ipv4.conf.all.rp_filter=0
    external_peer "$node" wan internet
    "${host[@]}" addr add "203.0.113.$index/24" dev wan
    "${host[@]}" addr add "203.0.113.1$index/24" dev wan
    "${host[@]}" addr add "203.0.113.2$index/24" dev wan
    "${peer[@]}" addr add 203.0.113.1/24 dev uplink
    "${peer[@]}" route add 10.40.0.0/16 via "203.0.113.$index"
    "${peer[@]}" route add local 198.18.0.0/24 dev lo
    "${host[@]}" route add 198.18.0.0/16 via 203.0.113.1 dev wan src "203.0.113.1$index"
}

local_egress() {
    local result
    echo "Match source nodes, uplink, preferred route, destinations and TCP port"
    docker exec "$cluster-worker" ip addr add 203.0.113.80/24 dev wan
    kubectl create -f - <<EOF
apiVersion: kubeovn.io/v2alpha1
kind: EgressPolicy
metadata:
  name: local
spec:
  networkRef: cluster
  mode: Local
  snat:
    enabled: true
    backend: Host
    nodePolicies:
      - name: first
        nodeName: $cluster-worker
        priority: 100
        rules:
          - action: Drop
            match:
              protocol: TCP
              destinationPorts:
                - 8081
          - action: Drop
            match:
              sourceNodeSelector:
                matchLabels:
                  kubernetes.io/hostname: $cluster-worker2
          - action: SNAT
            match:
              outputInterface: wan
              sourceNodeSelector:
                matchLabels:
                  kubeovn.io/lan: enabled
              sourceCIDRs:
                - 10.40.0.0/16
              destinationCIDRs:
                - 198.18.0.1/32
              protocol: TCP
              destinationPorts:
                - 8080
            source:
              type: Fixed
              address: 203.0.113.80
          - action: SNAT
            match:
              outputInterface: wan
              destinationCIDRs:
                - 198.18.0.2/32
              route:
                prefix: 198.18.0.0/16
                table: 254
                nextHop: 203.0.113.1
            source:
              type: RoutePreferredSource
          - action: SNAT
            match:
              outputInterface: wan
              destinationCIDRs:
                - 198.18.0.3/32
            source:
              type: Fixed
              address: 203.0.113.254
            fallbackSources:
              - type: InterfaceAddress
                interface: wan
                addressCIDR: 203.0.113.192/26
          - action: NoSNAT
            match:
              outputInterface: wan
              destinationCIDRs:
                - 198.18.0.4/32
          - action: Drop
            match:
              destinationCIDRs:
                - 198.18.0.5/32
          - action: SNAT
            match:
              outputInterface: wan
            source:
              type: Masquerade
      - name: other
        nodeSelector:
          matchLabels:
            kubeovn.io/runtime: worker
        priority: 10
        rules:
          - action: SNAT
            match:
              outputInterface: wan
            source:
              type: RoutePreferredSource
            fallbackSources:
              - type: Masquerade
EOF
    kubectl patch subnet application --type=merge -p '{"spec":{"egressRef":"local"}}'
    create_pod source application "$cluster-worker"
    create_pod other application "$cluster-worker2"
    eventually check_source source 198.18.0.1 203.0.113.80
    eventually check_source other 198.18.0.1 203.0.113.131
    check_source source 198.18.0.2 203.0.113.130
    check_source source 198.18.0.3 203.0.113.230
    check_source source 198.18.0.4 "$(pod_ip source 4)"
    if result=$("${app[@]}" exec source -- wget -T 3 -O- http://198.18.0.5:8080/ 2>&1); then
        echo "Drop rule leaked a connection: $result" >&2
        return 1
    fi
    [[ $result == *"download timed out"* ]]
    check_source source 198.18.0.6 203.0.113.30
    check_source other 198.18.0.5 203.0.113.131
    eventually reach source other 4
}

ecmp_paths() {
    nbctl "$cluster-worker" --bare --columns=nexthop find Logical_Router_Static_Route 'ip_prefix="0.0.0.0/0"' |
        awk -v count="$1" '/^172\.30\.10\./ { paths[$1]++ } END { exit length(paths) != count }'
}

via_gateways() {
    # Sample fresh five-tuples in one pod exec while both defaults are active.
    "${app[@]}" exec -i source -- sh -se <<'SCRIPT'
        first=0 second=0
        for i in $(seq 1 32); do
            src=$(wget -T 3 -qO- "http://198.18.0.$i:8080/")
            case "$src" in
                203.0.113.31) first=1 ;;
                203.0.113.32) second=1 ;;
                *) echo "Unexpected gateway source $src" >&2; exit 1 ;;
            esac
        done
        echo "Observed gateway sources 203.0.113.31=$first 203.0.113.32=$second"
        [ "$first" = 1 ] && [ "$second" = 1 ]
SCRIPT
}

central_egress() {
    echo "Install two equal-cost defaults and withdraw each gateway in turn"
    kubectl label nodes "$cluster-worker2" "$cluster-worker3" kubeovn.io/gateway=enabled
    kubectl create -f - <<EOF
apiVersion: kubeovn.io/v2alpha1
kind: EgressPolicy
metadata:
  name: gateways
spec:
  networkRef: cluster
  mode: Centralized
  gatewaySelector:
    matchLabels:
      kubeovn.io/gateway: enabled
  ecmp: true
  snat:
    enabled: true
    backend: Host
    nodePolicies:
      - name: wan
        nodeSelector:
          matchLabels:
            kubeovn.io/gateway: enabled
        rules:
          - action: SNAT
            match:
              outputInterface: wan
            source:
              type: InterfaceAddress
              interface: wan
              addressCIDR: 203.0.113.0/26
EOF
    kubectl patch subnet application --type=merge -p '{"spec":{"egressRef":"gateways"}}'
    eventually ecmp_paths 2
    eventually via_gateways
    kubectl label node "$cluster-worker2" kubeovn.io/gateway-
    eventually ecmp_paths 1
    eventually check_source source 198.18.0.1 203.0.113.32
    kubectl label node "$cluster-worker2" kubeovn.io/gateway=enabled
    eventually ecmp_paths 2
    kubectl label node "$cluster-worker3" kubeovn.io/gateway-
    eventually ecmp_paths 1
    eventually check_source source 198.18.0.1 203.0.113.31
    eventually reach source other 4
}

provider_bridge() {
    local node=$1 mappings
    local vsctl=(dp_exec "$node" ovs-vsctl --db=unix:/run/kubeovn/ovs/ovs.sock --timeout=10)
    external_peer "$node" provider outside
    docker exec "$node" ip -n outside addr add 192.0.2.1/24 dev uplink
    docker exec "$node" ip -n outside addr add 198.19.0.1/32 dev lo
    mappings=$("${vsctl[@]}" get Open_vSwitch . external_ids:ovn-bridge-mappings | tr -d '"')
    "${vsctl[@]}" add-br br-site -- add-port br-site provider -- \
        set Open_vSwitch . "external_ids:ovn-bridge-mappings=\"$mappings,site:br-site\""
}

check_ovn_nat() {
    local node=$1 pod=$2 ip
    ip=$(nbctl "$node" --bare --columns=external_ip find NAT 'logical_ip="10.40.0.0/16"' type=snat) || return 1
    [[ $ip =~ ^192\.0\.2\.2[0-9]$ ]] || return 1
    check_source "$pod" 198.19.0.1 "$ip" || return 1
    echo "$ip" > "$run/nat-$pod"
}

ovn_egress() {
    local node
    echo "Translate through a per-gateway OVN NAT pool on provider bridges"
    for node in "$cluster-worker" "$cluster-worker2" "$cluster-worker3"; do
        provider_bridge "$node"
    done
    kubectl create -f - <<EOF
apiVersion: kubeovn.io/v2alpha1
kind: EgressPolicy
metadata:
  name: provider
spec:
  networkRef: cluster
  mode: Local
  snat:
    enabled: true
    backend: OVN
    pool: 192.0.2.20-192.0.2.29
    ownership: PerGateway
  uplink:
    physnet: site
    nextHop: 192.0.2.1
    cidr: 192.0.2.0/24
EOF
    kubectl patch subnet application --type=merge -p '{"spec":{"egressRef":"provider"}}'
    eventually check_ovn_nat "$cluster-worker" source
    eventually check_ovn_nat "$cluster-worker2" other
    test "$(<"$run/nat-source")" != "$(<"$run/nat-other")"
    eventually reach source other 4
}

egress_cases() {
    wan "$cluster-worker" 30
    wan "$cluster-worker2" 31
    wan "$cluster-worker3" 32
    local_egress
    central_egress
    ovn_egress
}
