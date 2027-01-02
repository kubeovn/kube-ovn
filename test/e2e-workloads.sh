#!/usr/bin/env bash
# Sourced by e2e.sh in the dual-stack cluster.
# shellcheck disable=SC2154

expect_rejection() {
    local reason=$1 output
    shift
    if output=$("$@" 2>&1); then
        echo "Unexpected success, expected '$reason'" >&2
        return 1
    fi
    if [[ $output != *"$reason"* ]]; then
        echo "Expected '$reason', got '$output'" >&2
        return 1
    fi
}

claim_conflict() {
    local pending
    pending=$("${scope[@]}" get pod waiting -o json) || return 1
    jq -e '
      (.spec.schedulingGates | length == 0) and .spec.nodeName == null and
      any(.status.conditions[]?; .type == "PodScheduled" and .status == "False" and
         .reason == "Unschedulable" and (.message | contains("cannot allocate all claims")))' \
        <<<"$pending" || return 1
    "${scope[@]}" get resourceclaim "$(jq -er '.spec.resourceClaims[0].resourceClaimName' <<<"$pending")" -o json |
        jq -e '.status.allocation == null and (.status.reservedFor | length == 0)'
}

namespace_cases() {
    echo "Enforce subnet use permission, private claim ownership and namespace defaults"
    kubectl create namespace scoped
    kubectl annotate namespace scoped kubeovn.io/subnet=scoped kubeovn.io/ip=10.69.0.9,fd69::9
    kubectl create -f - <<EOF
apiVersion: kubeovn.io/v2alpha1
kind: Subnet
metadata:
  name: scoped
spec:
  networkRef: cluster
  type: L2
  vni: 11992
  transportRef: primary
  nodeSelector:
    matchLabels:
      kubernetes.io/hostname: $cluster-worker
  cidrs:
    - 10.69.0.0/24
    - fd69::/64
  serviceRange: 10.69.0.200-10.69.0.239
  secondaryServiceRange: fd69::200-fd69::239
EOF
    "${scope[@]}" create role submit --verb=create --resource=pods
    "${scope[@]}" create rolebinding submit --role=submit --serviceaccount=scoped:default
    expect_rejection "static address requires use on subnet scoped" \
        "${scope[@]}" --as=system:serviceaccount:scoped:default run unauthorized \
        --dry-run=server --image="$busybox"
    expect_rejection "private network claim requires controller identity" \
        "${scope[@]}" create --dry-run=server -f - <<EOF
apiVersion: resource.k8s.io/v1
kind: ResourceClaim
metadata:
  name: private
spec:
  devices:
    requests:
      - name: nic
        exactly:
          deviceClassName: pod-net.kubeovn.io
EOF
    "${scope[@]}" run owner --image="$busybox" --restart=Never --command -- sleep 1800
    "${scope[@]}" wait pod/owner --for=condition=Ready --timeout=150s
    "${scope[@]}" get pod owner -o json | jq -e --arg node "$cluster-worker" '
      .spec.nodeName == $node and ([.status.podIPs[].ip] | sort == ["10.69.0.9", "fd69::9"])'
    expect_rejection "immutable network intent" \
        "${scope[@]}" annotate pod owner --dry-run=server --overwrite kubeovn.io/intent=forged
    echo "Keep the second claim pending until both static addresses are released"
    "${scope[@]}" run waiting --image="$busybox" --restart=Never --command -- sleep 1800
    eventually claim_conflict
}

ethernet_workloads() {
    echo "Select a Deployment through its ReplicaSet and a bare Pod by label"
    kubectl create -f - <<EOF
apiVersion: kubeovn.io/v2alpha1
kind: Subnet
metadata:
  name: ethernet
spec:
  networkRef: cluster
  type: L2
  vni: 11991
  transportRef: primary
  addressMode: MACOnly
  allowedEtherTypes:
    - "0x88b5"
---
apiVersion: kubeovn.io/v2alpha1
kind: NetworkBinding
metadata:
  namespace: research
  name: ethernet
spec:
  podSelector:
    matchLabels:
      app: ethernet
  attachments:
    - interfaceName: eth0
      primary: true
      subnetRef: application
      mac: "02:aa:bb:cc:dd:01"
    - interfaceName: wire
      subnetRef: ethernet
      mac: "02:aa:bb:cc:dd:02"
---
apiVersion: kubeovn.io/v2alpha1
kind: NetworkBinding
metadata:
  namespace: research
  name: automatic
spec:
  priority: 10
  workloadRef:
    apiVersion: apps/v1
    kind: Deployment
    name: remote
  attachments:
    - interfaceName: eth0
      primary: true
      subnetRef: application
    - interfaceName: wire
      subnetRef: ethernet
---
apiVersion: kubeovn.io/v2alpha1
kind: ClusterPodRoutePolicy
metadata:
  name: ethernet
spec:
  priority: 10
  target:
    namespaceSelector:
      matchLabels:
        kubernetes.io/metadata.name: research
    networkRef: cluster
    subnetRef: application
    interfaceName: eth0
    podSelector:
      matchLabels:
        app: ethernet
  routes:
    - action: Add
      dst: 198.18.10.0/24
      via: SubnetGateway
      metric: 40
    - action: Add
      dst: 2001:db8:10::/64
      via: SubnetGateway
      metric: 41
---
apiVersion: kubeovn.io/v2alpha1
kind: PodRoutePolicy
metadata:
  namespace: research
  name: remote
spec:
  priority: 20
  target:
    interfaceName: eth0
    workloadRef:
      apiVersion: apps/v1
      kind: Deployment
      name: remote
    nodeSelector:
      matchLabels:
        kubernetes.io/hostname: $cluster-worker2
  routes:
    - action: Replace
      dst: 198.18.10.0/24
      via: SubnetGateway
      metric: 75
    - action: Replace
      dst: 2001:db8:10::/64
      via: fe80::1
EOF
    expect_rejection "subnet is secondary only" "${app[@]}" run primary \
        --image="$busybox" --dry-run=server --annotations=kubeovn.io/subnet=ethernet
    "${app[@]}" create -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: peer
  labels:
    app: ethernet
    endpoint: local
spec:
  nodeSelector:
    kubernetes.io/hostname: $cluster-worker
  containers:
    - name: http
      image: $busybox
      securityContext:
        capabilities:
          add:
            - NET_RAW
      command:
        - sh
        - -ec
        - echo local > /tmp/index.html && exec httpd -f -p 8080 -h /tmp
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: remote
spec:
  replicas: 1
  selector:
    matchLabels:
      endpoint: remote
  template:
    metadata:
      labels:
        app: ethernet
        endpoint: remote
    spec:
      nodeSelector:
        kubernetes.io/hostname: $cluster-worker2
      containers:
        - name: http
          image: $busybox
          securityContext:
            capabilities:
              add:
                - NET_RAW
          command:
            - sh
            - -ec
            - echo remote > /tmp/index.html && exec httpd -f -p 8080 -h /tmp
EOF
    "${app[@]}" wait pod/peer --for=condition=Ready --timeout=150s
    "${app[@]}" rollout status deployment/remote --timeout=150s
    remote=$("${app[@]}" get pod -l endpoint=remote -o jsonpath='{.items[0].metadata.name}')
    check_pod_ips peer "$cluster-worker"
    check_pod_ips "$remote" "$cluster-worker2"
}

check_ethernet() {
    local pod mac claim policy metric via6 remote_mac sender
    echo "Check MAC-only DRA devices and merged routes in both sandboxes"
    for pod in peer "$remote"; do
        claim=$("${app[@]}" get pod "$pod" -o jsonpath='{.spec.resourceClaims[0].resourceClaimName}')
        mac=$("${app[@]}" exec "$pod" -- cat /sys/class/net/wire/address)
        "${app[@]}" get resourceclaim "$claim" -o json | jq -e --arg mac "$mac" '
          (.status.devices | length == 3) and
          ([.status.devices[].networkData | select(.interfaceName == "wire") |
            [.hardwareAddress, (.ips | length)]] == [[$mac, 0]])'
        if [[ $pod == peer ]]; then
            test "$mac" = 02:aa:bb:cc:dd:02
            test "$("${app[@]}" exec peer -- cat /sys/class/net/eth0/address)" = 02:aa:bb:cc:dd:01
            policy=$(kubectl get clusterpodroutepolicy ethernet -o jsonpath='{.metadata.uid}')
            metric=40
            via6='fd40:[0-9a-f:]+'
        else
            [[ $mac == 02:* && $mac != 02:aa:bb:cc:dd:02 ]]
            remote_mac=$mac
            policy=$("${app[@]}" get podroutepolicy remote -o jsonpath='{.metadata.uid}')
            metric=75
            via6=fe80::1
        fi
        "${app[@]}" get podattachments -o json | jq -e --arg mac "$mac" --arg policy "$policy" '
          [.items[] | select(.spec.addressMode == "MACOnly" and .status.mac == $mac)] as $ports |
          ($ports | length == 1) and $ports[0].status.phase == "Bound" and
          ($ports[0].status.addresses | length == 0) and
          ([.items[] | select(.spec.podUID == $ports[0].spec.podUID and .spec.primary) |
            .status.routes[] | select(.policyUID == $policy) | .dst] |
            sort == ["198.18.10.0/24", "2001:db8:10::/64"])'
        "${app[@]}" exec "$pod" -- ip route |
            grep -E "^198\.18\.10\.0/24 via 10\.40\.[0-9]+\.1 dev eth0 .*metric $metric( |$)"
        "${app[@]}" exec "$pod" -- ip -6 route |
            grep -E "^2001:db8:10::/64 via $via6 dev eth0 .*metric 41( |$)"
        install_probe "$pod"
    done
    echo "Pass 0x88b5 and drop 0x88b6 between the two workers"
    "${app[@]}" exec "$remote" -- /tmp/probe ethernet 02:aa:bb:cc:dd:02 &
    sender=$!
    "${app[@]}" exec peer -- /tmp/probe ethernet "$remote_mac"
    wait "$sender"
    eventually "${app[@]}" exec peer -- /tmp/probe api
    echo "Limit the API server route to its designated TCP port"
    local peer_ip
    peer_ip=$(pod_ip peer 4)
    # Make the reply path viable even without the API-specific SNAT.
    docker exec "$cluster-control-plane" ip route add "$peer_ip/32" via "$first"
    docker exec "$cluster-worker" bash -c "true >/dev/tcp/$control/19444"
    expect_rejection "download timed out" "${app[@]}" exec peer -- wget -T 3 -O- "http://$control:19444/"
    docker exec "$cluster-control-plane" ip route del "$peer_ip/32" via "$first"
}

service_response() {
    local expected=$1 url
    shift
    for url in "${changing[@]}"; do
        "$@" wget -T 3 -qO- "$url" | grep -x "$expected" || return 1
    done
}

service_rejected() {
    local url
    for url in "${changing[@]}"; do
        expect_rejection "Connection refused" "$@" wget -T 3 -O- "$url" || return 1
    done
}

service_cases() {
    local family url changing=()
    local observer=("${scope[@]}" exec owner --)
    echo "Change dual-stack Service endpoints and enforce node-local backends"
    "${app[@]}" create -f - <<EOF
apiVersion: v1
kind: Service
metadata:
  name: changing
spec:
  ipFamilyPolicy: RequireDualStack
  selector:
    endpoint: remote
  ports:
    - name: http
      port: 80
      targetPort: 8080
EOF
    for family in "${families[@]}"; do
        url=$("${app[@]}" get service changing -o json | jq '.spec.clusterIPs' | http_urls "$family" 80)
        changing+=("$url")
    done
    eventually service_response remote "${client[@]}"
    "${app[@]}" patch service changing -p '{"spec":{"internalTrafficPolicy":"Local"}}'
    eventually service_rejected "${client[@]}"
    eventually service_response remote "${app[@]}" exec server --
    "${app[@]}" patch service changing -p '{"spec":{"selector":{"endpoint":"local"}}}'
    eventually service_response local "${client[@]}"
    echo "Restrict L2 clients to their subnet while keeping the local L3 backend available"
    eventually service_response local "${observer[@]}"
    kubectl patch subnet scoped --type=merge -p '{"spec":{"serviceScope":"Subnet"}}'
    eventually service_rejected "${observer[@]}"
    service_response local "${client[@]}"
    kubectl patch subnet scoped --type=merge -p '{"spec":{"serviceScope":"Network"}}'
    eventually service_response local "${observer[@]}"
    "${app[@]}" delete service changing
}

check_policy_traffic() {
    local url
    for url in "${servers[@]}"; do
        eventually "$1" "$url"
    done
}

egress_policy_cases() {
    echo "Exercise native egress isolation and cluster Admin, Pass and Baseline precedence"
    check_policy_traffic fetch
    "${app[@]}" create -f - <<EOF
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: outbound
spec:
  podSelector:
    matchLabels:
      app: dual-homed
  policyTypes:
    - Egress
EOF
    check_policy_traffic denied
    echo "Resolve named egress ports against the destination Pod"
    "${app[@]}" patch networkpolicy outbound --type=merge --patch-file=/dev/stdin <<EOF
spec:
  egress:
    - to:
        - podSelector:
            matchLabels:
              app: server
      ports:
        - protocol: TCP
          port: web
EOF
    check_policy_traffic fetch
    "${app[@]}" patch networkpolicy outbound --type=merge -p '{"spec":{"egress":null}}'
    check_policy_traffic denied
    kubectl create -f - <<EOF
apiVersion: policy.networking.k8s.io/v1beta1
kind: ClusterNetworkPolicy
metadata:
  name: outbound
spec:
  tier: Admin
  priority: 5
  subject:
    pods:
      namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: research
      podSelector:
        matchLabels:
          app: dual-homed
  egress:
    - action: Accept
      to:
        - pods:
            namespaceSelector:
              matchLabels:
                kubernetes.io/metadata.name: research
            podSelector:
              matchLabels:
                app: server
      protocols:
        - tcp:
            destinationPort:
              number: 8080
EOF
    check_policy_traffic fetch
    kubectl patch clusternetworkpolicy outbound --type=json \
        -p '[{"op":"replace","path":"/spec/egress/0/action","value":"Pass"}]'
    check_policy_traffic denied
    "${app[@]}" patch networkpolicy outbound --type=merge -p '
spec:
  egress:
    - to:
        - podSelector:
            matchLabels:
              app: server
      ports:
        - protocol: TCP
          port: 8079
          endPort: 8081'
    check_policy_traffic fetch
    kubectl patch clusternetworkpolicy outbound --type=json \
        -p '[{"op":"replace","path":"/spec/egress/0/action","value":"Deny"}]'
    check_policy_traffic denied
    kubectl patch clusternetworkpolicy outbound --type=merge -p '{"spec":{"tier":"Baseline"}}'
    check_policy_traffic fetch
    "${app[@]}" delete networkpolicy outbound
    check_policy_traffic denied
    kubectl delete clusternetworkpolicy outbound
    check_policy_traffic fetch
}

node_agents_ready() {
    "${fabric[@]}" get pods -l app.kubernetes.io/name=fabric-node -o json |
        jq -e '(.items | length == 2) and all(.items[];
          .metadata.deletionTimestamp == null and
          any(.status.conditions[]?; .type == "Ready" and .status == "True"))'
}

peer_cni() {
    docker exec -i -e CNI_COMMAND="$1" -e CNI_PATH=/opt/cni/bin \
        -e CNI_IFNAME=eth0 -e CNI_CONTAINERID="$sandbox" -e CNI_NETNS="$netns" \
        -e "CNI_ARGS=K8S_POD_NAMESPACE=research;K8S_POD_NAME=peer;K8S_POD_UID=$peer_uid" \
        "$worker" /opt/cni/bin/fabric-cni <<<"${2:-$config}"
}

add_peer() {
    peer_cni ADD | jq -e --arg ns "$netns" '
      [.interfaces[] | select(.sandbox == $ns) | [.name, .mac]] ==
      [["eth0", "02:aa:bb:cc:dd:01"], ["wire", "02:aa:bb:cc:dd:02"]] and
      (.ips | length == 2) and all(.ips[]; .interface == 1)'
}

peer_leases() {
    kubectl get addressleases,macleases -l "kubeovn.io/pod-uid=$peer_uid" -o json |
        jq -ec 'select((.items | length == 4) and all(.items[]; .status.phase == "Bound")) |
            [.items[].metadata.uid] | sort'
}

check_detached() {
    expect_rejection "sandbox not bound" peer_cni CHECK
    docker exec "$worker" nsenter --net="$netns" ip -j link |
        jq -e 'all(.[]; .ifname != "eth0" and .ifname != "wire")'
}

sandbox_cases() {
    local worker="$cluster-worker" sandbox netns config gc leases pid
    echo "Recover bound devices across controller and agent restarts"
    leases=$(peer_leases)
    sandbox=$(docker exec "$worker" crictl pods -o json |
        jq -er --arg uid "$peer_uid" '.items[] | select(.metadata.uid == $uid and .state == "SANDBOX_READY") | .id')
    pid=$(docker exec "$worker" crictl inspectp "$sandbox" | jq -er '.info.pid | select(. > 0)')
    netns=/proc/$pid/ns/net
    config=$(docker exec "$worker" cat /etc/cni/net.d/10-fabric.conflist |
        jq -ec '.plugins[0] + {name, cniVersion} | select(.type == "fabric-cni" and .cniVersion == "1.1.0")')
    "${fabric[@]}" rollout restart deployment/fabric-controller
    "${fabric[@]}" rollout status deployment/fabric-controller --timeout=150s
    "${fabric[@]}" delete pod -l app.kubernetes.io/name=fabric-node \
        --field-selector="spec.nodeName=$worker" --timeout=120s
    eventually node_agents_ready
    peer_cni STATUS
    peer_cni CHECK "$(jq '.cniVersion = "1.0.0"' <<<"$config")"
    expect_rejection "incompatible CNI versions" peer_cni CHECK "$(jq '.cniVersion = "0.4.0"' <<<"$config")"
    peer_cni CHECK
    eventually "${app[@]}" exec peer -- /tmp/probe api

    echo "Detect a missing route with CHECK and repair it with repeated ADD"
    docker exec "$worker" nsenter --net="$netns" ip route del 198.18.10.0/24
    expect_rejection "missing route 198.18.10.0/24" peer_cni CHECK
    eventually add_peer
    add_peer
    peer_cni CHECK

    echo "Collect one sandbox, replay DEL and bind it again without reallocating"
    # Preserve every other sandbox known to the runtime, including those still starting.
    gc=$(docker exec "$worker" crictl pods -o json |
        jq -ec --argjson config "$config" --arg sandbox "$sandbox" '
          select(any(.items[]; .id == $sandbox)) |
          $config + {"cni.dev/valid-attachments": [.items[] | select(.id != $sandbox) |
              {containerID: .id, ifname: "eth0"}]}')
    peer_cni GC "$gc"
    check_detached
    eventually add_peer
    peer_cni CHECK
    peer_cni DEL
    check_detached
    peer_cni DEL
    eventually add_peer
    peer_cni CHECK
    test "$(peer_leases)" = "$leases"
    eventually "${app[@]}" exec peer -- /tmp/probe api
    check_lan
}

workload_cases() {
    local scope=(kubectl -n scoped)
    local remote peer_uid selector url
    namespace_cases
    ethernet_workloads
    peer_uid=$("${app[@]}" get pod peer -o jsonpath='{.metadata.uid}')
    check_ethernet
    service_cases

    echo "Transfer the static address pair to the waiting Pod"
    claim_conflict
    selector="kubeovn.io/pod-uid=$("${scope[@]}" get pod owner -o jsonpath='{.metadata.uid}')"
    "${scope[@]}" delete pod owner --grace-period=1 --timeout=90s
    eventually released "$selector"
    "${scope[@]}" wait pod/waiting --for=condition=Ready --timeout=150s
    "${scope[@]}" get pod waiting -o json |
        jq -e '[.status.podIPs[].ip] | sort == ["10.69.0.9", "fd69::9"]'
    "${scope[@]}" delete pod waiting --grace-period=1 --timeout=90s
    kubectl delete namespace scoped --timeout=90s
    kubectl delete subnet scoped

    egress_policy_cases
    sandbox_cases
    "${app[@]}" delete deployment remote --cascade=foreground --timeout=90s
    "${app[@]}" delete pod peer --grace-period=1 --timeout=90s
    selector="kubeovn.io/pod-uid=$peer_uid"
    eventually released "$selector"
    "${app[@]}" delete networkbinding ethernet automatic
    "${app[@]}" delete podroutepolicy remote
    kubectl delete clusterpodroutepolicy ethernet
    kubectl delete subnet ethernet
    for url in "${services[@]}"; do
        eventually fetch "$url"
    done
}
