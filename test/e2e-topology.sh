#!/usr/bin/env bash
# Sourced by e2e.sh on a dual-stack cluster.
# shellcheck disable=SC2154

check_hosts() {
    local pod=$1 subnet=$2 uid addresses ip
    uid=$(kubectl get subnet "$subnet" -o jsonpath='{.metadata.uid}') || return 1
    addresses=$(kubectl get nodenetworkstates -o json |
        jq -er --arg worker "$worker_uid" --arg subnet "$uid" '
            .items[].spec | select(.nodeUID == $worker) | .subnets[] |
            select(.subnetUID == $subnet) | .hostAddresses |
            select(map(contains(":")) | sort == [false,true]) | .[]') || return 1
    while read -r ip; do
        "${app[@]}" exec "$pod" -- ping -c 1 -W 2 "$ip" || return 1
    done <<< "$addresses"
}

dhcp_exchange() {
    local pod=$1 lease expected
    expected=$(pod_ip "$pod" 4) || return 1
    # Discard the udhcpc configuration callbacks. Only CNI owns the interface.
    lease=$("${app[@]}" exec "$pod" -- udhcpc -f -i eth0 -n -q -t 2 -T 2 -s /bin/true 2>&1) || {
        echo "$lease" >&2
        return 1
    }
    echo "$lease"
    grep -F "lease of $expected obtained" <<< "$lease" || return 1
    "${app[@]}" exec "$pod" -- /tmp/probe dhcp6
}

multicast_delivery() {
    local src=$1 dst=$2 group=$3 pid
    local nonce="$src-$dst-$RANDOM"
    "${app[@]}" exec "$dst" -- /tmp/probe join "$group" "$nonce" > "$run/$nonce" &
    pid=$!
    while kill -0 "$pid" 2>/dev/null; do
        if grep -qx joined "$run/$nonce"; then
            "${app[@]}" exec "$src" -- /tmp/probe send "$group" "$nonce" || break
        fi
        sleep 1
    done
    wait "$pid" || return 1
    grep -Fx "received $nonce" "$run/$nonce"
}

check_snooping() {
    nbctl "$cluster-worker" --bare --columns=other_config list Logical_Switch |
        grep 'mcast_eth_src.*02:00:00:00:60:01' | grep 'mcast_ip6_src.*fe80::ff:fe00:6001' |
        grep 'mcast_snoop.*true'
}

external_lan() {
    local node="$cluster-worker" ns=outside
    echo "Bridge VLAN 106 to an external dual-stack gateway"
    external_peer "$node" e2elan "$ns"
    local outside=(docker exec "$node" ip -n "$ns")
    "${outside[@]}" link add link uplink name lan type vlan id 106
    "${outside[@]}" addr add 10.60.0.1/24 dev lan
    "${outside[@]}" addr add fd60::1/64 dev lan nodad
    "${outside[@]}" link set lan up
    "${outside[@]}" addr add 198.18.0.1/32 dev lo
    "${outside[@]}" addr add 2001:db8:60::1/128 dev lo
    kubectl patch subnet shared --type=merge --patch-file=/dev/stdin <<EOF
spec:
  bridge:
    interface: e2elan
    physnet: outside
    vlan: 106
  gateway:
    mode: External
    address: 10.60.0.1
    secondaryAddress: fd60::1
  dhcp:
    ipv4:
      mode: OVNNative
      serverAddressRange: 10.60.0.100-10.60.0.110
    ipv6:
      mode: OVNNative
  multicast:
    mode: Flood
EOF
    create_pod lan shared "$node"
    create_pod listener shared "$node"
    install_probe lan
    install_probe listener
    eventually check_hosts lan shared
    eventually check_source lan 198.18.0.1 "$(pod_ip lan 4)"
    eventually check_source lan '[2001:db8:60::1]' "$(pod_ip lan 6)"
    eventually dhcp_exchange lan
    echo "Deliver multicast on an L2 flood domain and after enabling IGMP/MLD snooping"
    eventually multicast_delivery lan listener 239.60.0.1
    kubectl patch subnet shared --type=merge --patch-file=/dev/stdin <<EOF
spec:
  ipam:
    excluded:
      - 10.60.0.14-10.60.0.15
      - fd60::13-fd60::15
  multicast:
    mode: Snooping
    querierMAC: "02:00:00:00:60:01"
    querierAddress: 10.60.0.13
EOF
    eventually check_snooping
    eventually multicast_delivery lan listener 239.60.0.2
}

local_router() {
    local family
    echo "Route across L3 subnets on local and remote chassis"
    kubectl create -f - <<EOF
apiVersion: kubeovn.io/v2alpha1
kind: Subnet
metadata:
  name: analytics
spec:
  networkRef: cluster
  type: L3
  transportRef: primary
  mtu: 1350
  cidrs:
    - 10.41.0.0/16
    - fd41::/56
  nodePrefixLength:
    ipv4: 24
    ipv6: 64
  dhcp:
    ipv4:
      mode: OVNNative
      leaseSeconds: 900
    ipv6:
      mode: OVNNative
  multicast:
    mode: LocalRelay
    groupCIDRs:
      - 239.42.0.0/16
    destinationSubnets:
      - application
EOF
    kubectl patch subnet application --type=merge --patch-file=/dev/stdin <<EOF
spec:
  multicast:
    mode: LocalRelay
    groupCIDRs:
      - 239.42.0.0/16
    destinationSubnets:
      - analytics
EOF
    create_pod local-app application "$cluster-worker"
    create_pod remote-app application "$cluster-worker2"
    create_pod analytics analytics "$cluster-worker"
    install_probe analytics
    install_probe local-app
    "${app[@]}" exec analytics -- cat /sys/class/net/eth0/mtu | grep -x 1350
    for family in "${families[@]}"; do
        eventually reach analytics local-app "$family"
        eventually reach remote-app analytics "$family"
    done
    eventually check_hosts analytics analytics
    eventually dhcp_exchange analytics
    echo "Relay multicast across two participating local L3 switches"
    eventually multicast_delivery analytics local-app 239.42.0.1
}

isolated() {
    local url result
    url=$("${app[@]}" get pod "$2" -o json | jq '[.status.podIPs[].ip]' | http_urls "$3" 8080) || return 1
    if result=$("${app[@]}" exec "$1" -- wget -T 3 -O- "$url" 2>&1); then
        return 1
    fi
    [[ $result == *"download timed out"* || $result == *"Host is unreachable"* || $result == *"Network is unreachable"* ]]
}

tenant_vrf() {
    local family network_uid subnet_uid
    echo "Limit a VRF to one worker, override its VTEP and isolate it from main"
    kubectl create -f - <<EOF
apiVersion: kubeovn.io/v2alpha1
kind: Network
metadata:
  name: tenant
spec:
  nodeSelector:
    matchLabels:
      kubeovn.io/tenant: enabled
  allowedNamespaces:
    matchLabels:
      kubernetes.io/metadata.name: research
  hostRouting:
    mode: VRF
    table: 10020
  fabricRef: datacenter
  defaultSubnet: private
  serviceScope: Disabled
  transports:
    - name: tenant
      source:
        interface: eth0
        addressCIDR: $second/32
      overrides:
        - nodeName: $cluster-worker
          source:
            interface: eth0
            address: $first
      transit:
        vni: 21020
        cidr: 172.30.20.0/24
        secondaryCIDR: fd30:20::/64
---
apiVersion: kubeovn.io/v2alpha1
kind: Subnet
metadata:
  name: private
spec:
  type: L3
  networkRef: tenant
  transportRef: tenant
  cidrs:
    - 10.45.0.0/16
    - fd45::/56
  nodePrefixLength:
    ipv4: 24
    ipv6: 64
EOF
    kubectl label node "$cluster-worker" kubeovn.io/tenant=enabled
    network_uid=$(kubectl get network tenant -o jsonpath='{.metadata.uid}')
    subnet_uid=$(kubectl get subnet private -o jsonpath='{.metadata.uid}')
    create_pod private private "" tenant
    "${app[@]}" get pod private -o json | jq -e --arg worker "$cluster-worker" '.spec.nodeName == $worker'
    kubectl get nodenetworkstates -o json |
        jq -e --arg worker "$worker_uid" --arg network "$network_uid" --arg ip "$first" '
          [.items[].spec | select(.networkUID == $network)] |
          length == 1 and .[0].nodeUID == $worker and
          any(.[0].transports[]; .vni == 21020 and .source.address == $ip)'
    docker exec "$cluster-worker" ip -j -d link show type vrf | jq -e 'any(.[]; .linkinfo.info_data.table == 10020)'
    docker exec "$cluster-worker2" ip -j -d link show type vrf | jq -e 'all(.[]; .linkinfo.info_data.table != 10020)'
    docker exec "$cluster-worker" ip route show table 10020 | grep '^10\.45\.'
    docker exec "$cluster-worker" ip route show table main | grep '^10\.40\.'
    eventually check_hosts private private
    vrf_egress
    kubectl label node "$cluster-worker2" kubeovn.io/tenant=enabled
    create_pod private-remote private "$cluster-worker2" tenant
    for family in "${families[@]}"; do
        eventually reach private private-remote "$family"
        eventually reach local-app remote-app "$family"
        isolated private local-app "$family"
        isolated local-app private "$family"
    done

    echo "Retire the tenant and reclaim both VRFs, node blocks and reservations"
    "${app[@]}" delete pod private private-remote --grace-period=1 --timeout=90s
    kubectl delete subnet private --timeout=90s
    kubectl delete network tenant --timeout=90s
    eventually tenant_removed "$network_uid" "$subnet_uid"
    eventually reach local-app remote-app 4
    eventually reach local-app remote-app 6
}

tenant_removed() {
    local worker
    for worker in "$cluster-worker" "$cluster-worker2"; do
        docker exec "$worker" ip -j -d link show type vrf |
            jq -e 'all(.[]; .linkinfo.info_data.table != 10020)' || return 1
    done
    kubectl get nodenetworkstates,nodesubnetblocks,fabricallocations -o json |
        jq -e --arg network "$1" --arg subnet "$2" 'all(.items[];
            .spec.networkUID != $network and .spec.ownerUID != $network and
            all(.metadata.ownerReferences[]?; .uid != $network and .uid != $subnet))'
}

vrf_egress() {
    local node="$cluster-worker" master
    local host=(docker exec "$node" ip)
    local peer=(docker exec "$node" ip -n tenant)
    echo "Select IPv4 and IPv6 SNAT sources in the tenant routing table"
    master=$("${host[@]}" -j -d link show type vrf | jq -er '.[] | select(.linkinfo.info_data.table == 10020) | .ifname')
    external_peer "$node" wan tenant
    docker exec "$node" sysctl -w net.ipv4.ip_forward=1 net.ipv6.conf.all.forwarding=1
    "${host[@]}" link set wan master "$master"
    "${host[@]}" addr add 192.0.2.2/24 dev wan
    "${host[@]}" addr add 2001:db8:2::2/64 dev wan nodad
    "${peer[@]}" addr add 192.0.2.1/24 dev uplink
    "${peer[@]}" addr add 2001:db8:2::1/64 dev uplink nodad
    kubectl create -f - <<EOF
apiVersion: kubeovn.io/v2alpha1
kind: EgressPolicy
metadata:
  name: tenant
spec:
  networkRef: tenant
  mode: Local
  snat:
    enabled: true
    backend: Host
    nodePolicies:
      - name: tenant
        nodeName: $node
        rules:
          - match:
              outputInterface: wan
              route:
                table: 10020
            action: SNAT
            source:
              type: InterfaceAddress
              interface: wan
EOF
    kubectl patch subnet private --type=merge -p '{"spec":{"egressRef":"tenant"}}'
    eventually check_source private 192.0.2.1 192.0.2.2
    eventually check_source private '[2001:db8:2::1]' 2001:db8:2::2
    kubectl patch subnet private --type=merge -p '{"spec":{"egressRef":null}}'
    kubectl delete egresspolicy tenant
}

topology_cases() {
    local node uid worker_uid
    for node in "$cluster-worker" "$cluster-worker2"; do
        uid=$(kubectl get node "$node" -o jsonpath='{.metadata.uid}')
        test "$(dp_exec "$node" ovn-sbctl --db=unix:/run/kubeovn/ovs/sb.sock \
            --bare --columns=name list Chassis)" = "$uid"
    done
    worker_uid=$(kubectl get node "$cluster-worker" -o jsonpath='{.metadata.uid}')
    local_router
    external_lan
    tenant_vrf
}
