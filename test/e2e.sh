#!/usr/bin/env bash
# Run with make test-e2e after building the runtime image.
set -Eeuo pipefail
umask 077
image=${1:?runtime image required}
stack=${IP_FAMILY:-ipv4}
suite=${E2E_SUITE:-standard}
case "$suite/$stack" in
    standard/*|topology/dual|egress/ipv4|routing/ipv4|frr/ipv4) ;;
    *) echo "Unsupported E2E suite and stack: $suite/$stack" >&2; exit 2 ;;
esac
service_policy=SingleStack
case "$stack" in
    ipv4)
        families=(4)
        lan_ips=10.60.0.9
        pod_subnet=10.40.0.0/16
        service_subnet=10.96.0.0/16
        ;;
    ipv6)
        families=(6)
        lan_ips=fd60::9
        pod_subnet=fd40::/56
        service_subnet=fd96::/112
        ;;
    dual)
        families=(4 6)
        lan_ips=10.60.0.9,fd60::9
        pod_subnet=10.40.0.0/16,fd40::/56
        service_subnet=10.96.0.0/16,fd96::/112
        service_policy=RequireDualStack
        ;;
    *)
        echo "IP_FAMILY must be ipv4, ipv6 or dual" >&2
        exit 2
        ;;
esac
echo "Running Fabric multi-node E2E ($suite/$stack)"
node_image=kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5
busybox_source=busybox:1.37.0@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028
run=$(mktemp -d)
cluster="fabric-${run##*.}"
cluster=${cluster,,}
busybox="$cluster-busybox:e2e"
export KUBECONFIG="$run/config"
fabric=(kubectl -n fabric-system)
app=(kubectl -n research)

dump_network() {
    local pod cmd
    for pod in $("${app[@]}" get pods --field-selector=status.phase=Running -o name); do
        "${app[@]}" exec "$pod" -- ip addr
        "${app[@]}" exec "$pod" -- ip route
        "${app[@]}" exec "$pod" -- ip -6 route
        "${app[@]}" exec "$pod" -- ip neigh
    done
    for pod in $("${fabric[@]}" get pods -l app.kubernetes.io/name=fabric-datapath -o name); do
        local inspect=("${fabric[@]}" exec "$pod" -c ovn-controller --)
        echo "Datapath on $pod"
        "${inspect[@]}" ovn-nbctl --db=unix:/run/kubeovn/ovs/nb.sock show
        "${inspect[@]}" ovn-nbctl --db=unix:/run/kubeovn/ovs/nb.sock list Logical_Router_Static_Route
        "${inspect[@]}" ovn-nbctl --db=unix:/run/kubeovn/ovs/nb.sock list Logical_Router_Policy
        "${inspect[@]}" ovn-sbctl --db=unix:/run/kubeovn/ovs/sb.sock list MAC_Binding
        for cmd in remote-vtep-list vtep-binding-list vtep-fdb-list vtep-arp-list; do
            "${inspect[@]}" ovs-appctl -t /run/kubeovn/ovs/controller.ctl "evpn/$cmd"
        done
        "${inspect[@]}" ovs-ofctl dump-ports br-int
        "${inspect[@]}" ovs-appctl -t /run/kubeovn/ovs/vswitchd.ctl dpctl/dump-flows |
            grep -E '10\.4[02]\.|172\.3[01]\.|tun_id' | head -40
    done
}

trace_forwarding() {
    local worker pid
    local filter='net 10.42.0.0/16 and (tcp port 8080 or icmp)'
    if [[ $suite == topology ]]; then
        filter='(net 10.45.0.0/16 or net fd45::/56 or host 192.0.2.1 or host 2001:db8:2::1) and tcp port 8080'
        docker exec "$cluster-worker" ip -4 route show table 10020
        docker exec "$cluster-worker" ip -6 route show table 10020
        docker exec "$cluster-worker" nft list table inet kubeovn_egress
        docker exec -i "$cluster-worker" nft -f - <<'EOF'
table inet e2e {
    chain trace {
        type filter hook prerouting priority -311;
        ip saddr { 10.45.0.0/16, 192.0.2.1 } meta nftrace set 1
        ip6 saddr { fd45::/56, 2001:db8:2::1 } meta nftrace set 1
    }
}
EOF
        timeout 10 docker exec "$cluster-worker" nft monitor trace &
    fi
    local -a captures=()
    command -v tcpdump >/dev/null || return
    for worker in "$cluster-worker" "$cluster-worker2"; do
        pid=$(docker inspect -f '{{.State.Pid}}' "$worker") || return
        sudo -n timeout 9 nsenter -t "$pid" -n tcpdump -nn -l -i any -c 50 \
            "$filter" | sed "s/^/$worker /" &
        captures+=("$!")
    done
    sleep 1
    if [[ $suite == topology ]]; then
        check_source private 192.0.2.1 192.0.2.2
        check_source private '[2001:db8:2::1]' 2001:db8:2::2
    else
        reach native-a native-b 4
    fi
    for pid in "${captures[@]}"; do
        wait "$pid"
    done
}

cleanup() {
    result=$?
    trap - ERR
    set +e
    if (( result != 0 )) && [[ -s $KUBECONFIG ]]; then
        if [[ $suite == routing || $suite == frr || $suite == topology ]]; then
            trace_forwarding
        fi
        kubectl get nodes,pods -A -o wide
        kubectl get nodenetworkstates,resourceslices,resourceclaims,podattachments,addressleases,macleases -A
        kubectl get nodenetworkstates -o yaml
        kubectl get events -A --sort-by=.metadata.creationTimestamp | tail -65
        "${fabric[@]}" get pods -o json | jq -r '
          .items[] | .metadata.name as $pod |
          (.status.initContainerStatuses[]?, .status.containerStatuses[]?) |
          select(.state.running or .state.terminated or .lastState.terminated) |
          [$pod, .name] | @tsv' |
        while read -r pod container; do
            "${fabric[@]}" logs "$pod" -c "$container" --prefix --tail=15
        done
        dump_network
        if [[ $suite == frr ]]; then
            kubectl -n frr-k8s-system get frrconfigurations,frrnodestates,bgpsessionstates -o yaml
        fi
        for worker in $(kubectl get nodes -l kubeovn.io/runtime=worker -o jsonpath='{.items[*].metadata.name}'); do
            docker exec "$worker" ip -4 route
            docker exec "$worker" ip -6 route
            if [[ $suite == egress ]]; then
                docker exec "$worker" nft list table inet kubeovn_egress
            fi
            docker exec "$worker" journalctl -u kubelet --no-pager -n 12
        done
    fi
    kind delete cluster --name "$cluster" || result=1
    docker image rm "$busybox" >/dev/null 2>&1
    rm -rf -- "$run"
    exit "$result"
}
trap cleanup EXIT
trap 'echo "E2E failure at ${BASH_SOURCE[0]}:$LINENO" >&2' ERR

eventually() {
    local deadline=$((SECONDS + 90))
    until "$@"; do
        if (( SECONDS >= deadline )); then
            echo "Timed out waiting for $*" >&2
            return 1
        fi
        sleep 2
    done
}

node_ip() {
    kubectl get node "$1" -o json | jq -er --arg stack "$stack" '
        .status.addresses[] | select(.type == "InternalIP") | .address |
        select(contains(":") == ($stack == "ipv6"))'
}

install_probe() {
    "${app[@]}" exec -i "$1" -- sh -ec 'cat > /tmp/probe && chmod +x /tmp/probe' < "$run/probe"
}

CGO_ENABLED=0 go build -trimpath -o "$run/probe" ./test/probe
proxy=none
backend=gobgp
if [[ $suite == frr ]]; then
    proxy=iptables
    backend="frr-k8s"
fi
extra_worker=
if [[ $suite == egress ]]; then
    extra_worker='  - role: worker
    labels:
      kubeovn.io/runtime: worker'
fi
docker image inspect "$image" >/dev/null
kind create cluster --name "$cluster" --image "$node_image" --config=- <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking:
  disableDefaultCNI: true
  kubeProxyMode: $proxy
  ipFamily: $stack
  podSubnet: "$pod_subnet"
  serviceSubnet: "$service_subnet"
nodes:
  - role: control-plane
    labels:
      kubeovn.io/runtime: control
  - role: worker
    labels:
      kubeovn.io/runtime: worker
      kubeovn.io/lan: enabled
  - role: worker
    labels:
      kubeovn.io/runtime: worker
$extra_worker
EOF
# These add-ons would otherwise create unmanaged Pods before webhook registration.
kubectl -n kube-system scale deployment coredns --replicas=0
kubectl -n local-path-storage scale deployment local-path-provisioner --replicas=0
docker pull "$busybox_source"
docker tag "$busybox_source" "$busybox"
kind load docker-image "$image" "$busybox" --name "$cluster"
for worker in $(kubectl get nodes -l kubeovn.io/runtime=worker -o jsonpath='{.items[*].metadata.name}'); do
    docker exec "$worker" sysctl -w net.ipv4.ip_forward=1
    if [[ $stack != ipv4 ]]; then
        docker exec "$worker" sysctl -w net.ipv6.conf.all.forwarding=1
    fi
done
control=$(node_ip "$cluster-control-plane")
first=$(node_ip "$cluster-worker")
second=$(node_ip "$cluster-worker2")
kubectl create namespace fabric-system
for component in controller admission; do
    openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj "/CN=fabric-$component" \
        -addext "subjectAltName=IP:$control" -keyout "$run/$component.key" -out "$run/$component.crt" 2>/dev/null
    "${fabric[@]}" create secret tls "fabric-$component-tls" \
        --cert="$run/$component.crt" --key="$run/$component.key"
done
"${fabric[@]}" create configmap fabric-control-ca --from-file=ca.crt="$run/controller.crt"
chart=(fabric charts/fabric -n fabric-system --set-string "image=$image" --set imagePullPolicy=Never
    --set "api.address=$control,controller.address=$control,admission.address=$control"
    --set "controller.replicas=1,admission.replicas=1,bgp.backend=$backend")
http_urls() {
    jq -er --argjson family "$1" --arg port "$2" '
        .[] | select(contains(":") == ($family == 6)) |
        if $family == 6 then "http://[\(.)]:\($port)/" else "http://\(.):\($port)/" end'
}
# shellcheck source=test/e2e-helpers.sh
source test/e2e-helpers.sh
case "$suite" in
    routing|frr)
        # shellcheck source=test/e2e-routing.sh
        source test/e2e-routing.sh
        routing_setup
        ;;
    egress)
        # shellcheck source=test/e2e-egress.sh
        source test/e2e-egress.sh
        ;;
    topology)
        # shellcheck source=test/e2e-topology.sh
        source test/e2e-topology.sh
        ;;
esac
if [[ $suite == standard && $stack == dual ]]; then
    curl -fsSL --retry 4 -o "$run/policy.yaml" \
        https://raw.githubusercontent.com/kubernetes-sigs/network-policy-api/v0.3.1/config/crd/standard/policy.networking.k8s.io_clusternetworkpolicies.yaml
    echo "865bc83dbc94c9c46e22c3c27657c8a2833812fdd5aa0f765f990ef39912db60  $run/policy.yaml" | sha256sum -c -
    kubectl create -f "$run/policy.yaml"
    kubectl wait crd/clusternetworkpolicies.policy.networking.k8s.io --for=condition=Established --timeout=60s
    chart+=(--set clusterNetworkPolicy=true)
fi
helm install "${chart[@]}"

# Use the workers as each other's EVPN peers on kind's Docker bridge.
apply_example() {
    kubectl create --dry-run=client -f "$1" -o json |
        jq -s --arg first "$first" --arg second "$second" --arg worker "$cluster-worker2" \
            --arg stack "$stack" -f test/e2e.jq | kubectl create -f -
}
case "$suite" in
    routing|frr) routing_network ;;
    egress) egress_network ;;
    *) apply_example examples/network.yaml ;;
esac

for component in deployment/fabric-admission deployment/fabric-controller; do
    "${fabric[@]}" rollout status "$component" --timeout=120s
done
for component in fabric-datapath fabric-node; do
    "${fabric[@]}" wait pod -l "app.kubernetes.io/name=$component" --for=condition=Ready --timeout=150s
done
kubectl wait nodes -l kubeovn.io/runtime=worker --for=condition=Ready --timeout=60s
helm upgrade "${chart[@]}" --set admission.register=true --set-file admission.caPEM="$run/admission.crt"
kubectl create namespace research
case "$suite" in
    routing|frr) routing_cases ;;
    egress) egress_cases ;;
    topology) topology_cases ;;
    standard) kubectl annotate namespace research kubeovn.io/network=cluster ;;
esac
if [[ $suite != standard ]]; then
    echo "Fabric multi-node E2E passed ($suite/$stack)"
    exit 0
fi
apply_example examples/workload.yaml

echo "Admission must reject an excluded L2 address"
reject_excluded() {
    local output excluded=$1
    if output=$("${app[@]}" run excluded --image="$busybox" --dry-run=server \
        --annotations=kubeovn.io/subnet=shared --annotations=kubeovn.io/ip="$excluded" 2>&1); then
        return 1
    fi
    [[ $output == *"invalid static IP"* && $output == *"$excluded"* ]]
}
for family in "${families[@]}"; do
    if [[ $family == 4 ]]; then
        eventually reject_excluded 10.60.0.13
    else
        eventually reject_excluded fd60::13
    fi
done

echo "Schedule a dual-homed client and a remote HTTP server"
"${app[@]}" create -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: server
  labels:
    app: server
spec:
  nodeSelector:
    kubernetes.io/hostname: $cluster-worker2
  containers:
    - name: http
      image: $busybox
      ports:
        - name: web
          containerPort: 8080
      command:
        - sh
        - -ec
        - echo fabric-server > /tmp/index.html && exec httpd -f -p 8080 -h /tmp
EOF
"${app[@]}" create -f - <<EOF
apiVersion: v1
kind: Service
metadata:
  name: server
spec:
  ipFamilyPolicy: $service_policy
  selector:
    app: server
  ports:
    - port: 80
      targetPort: 8080
EOF
check_pod_ips() {
    "${app[@]}" get pod "$1" -o json | jq -e --arg node "$2" --arg stack "$stack" '
      .spec.nodeName == $node and (.spec.resourceClaims | length == 1) and
      ([.status.podIPs[].ip | if startswith("10.40.") then 4 elif startswith("fd40:") then 6 else 0 end] |
        sort == (if $stack == "dual" then [4,6] elif $stack == "ipv6" then [6] else [4] end))'
}
create_client() {
    "${app[@]}" run client --labels=app=dual-homed --image="$busybox" --restart=Never --command -- sleep 1800
    "${app[@]}" wait pod/client --for=condition=Ready --timeout=150s
    check_pod_ips client "$cluster-worker"
}
create_client
"${app[@]}" wait pod/server --for=condition=Ready --timeout=90s
check_pod_ips server "$cluster-worker2"
client=("${app[@]}" exec client --)
check_lan() {
    local family
    for family in "${families[@]}"; do
        "${client[@]}" ip "-$family" addr show dev net1 | tee "$run/net1"
        if [[ $family == 4 ]]; then
            grep -q 'inet 10\.60\.0\.8/24 ' "$run/net1"
            test "$(grep -c 'inet 10\.60\.0\.' "$run/net1")" -eq 2
            "${client[@]}" ip route | grep -E '^198\.51\.100\.0/24 via 10\.60\.0\.13 dev net1 .*metric 50'
        else
            grep -q 'inet6 fd60::8/64 ' "$run/net1"
            test "$(grep -c 'inet6 fd60:' "$run/net1")" -eq 2
            "${client[@]}" ip -6 route | grep -E '^2001:db8:51::/64 via fd60::13 dev net1 .*metric 50'
        fi
    done
}
check_lan
uid=$("${app[@]}" get pod client -o jsonpath='{.metadata.uid}')
claim=$("${app[@]}" get pod client -o jsonpath='{.spec.resourceClaims[0].resourceClaimName}')
"${app[@]}" get resourceclaim "$claim" -o json | jq -e --arg uid "$uid" --argjson count "${#families[@]}" '
    any(.status.reservedFor[]; .uid == $uid) and
    ([.status.devices[].networkData.interfaceName] | sort == ([range($count) | "eth0", "net1", "net1"] | sort)) and
    all(.status.devices[]; .driver == "net.kubeovn.io" and (.networkData.ips | length == 1))'
selector="kubeovn.io/pod-uid=$uid"
kubectl get addressleases -l "$selector" -o json | jq -e --arg stack "$stack" --argjson count "${#families[@]}" '
    (.items | length == 3 * $count) and all(.items[]; .status.phase == "Bound") and
    ([.items[].spec.address | select(startswith("10.60.0.")) | split(".")[-1] | tonumber
      | select(. >= 8 and . <= 15)] == (if $stack == "ipv6" then [] else [8] end)) and
    ([.items[].spec.address | select(test("^fd60::(8|9|[a-f]|1[0-5])$"))] ==
      (if $stack == "ipv4" then [] else ["fd60::8"] end))'
kubectl get macleases -l "$selector" -o json |
    jq -e '(.items | length == 2) and all(.items[]; .status.phase == "Bound")'

echo "Verify cross-node HTTP and the OVN Service load balancer"
servers=()
services=()
for family in "${families[@]}"; do
    url=$("${app[@]}" get pod server -o json | jq '[.status.podIPs[].ip]' | http_urls "$family" 8080)
    servers+=("$url")
    url=$("${app[@]}" get service server -o json | jq '.spec.clusterIPs' | http_urls "$family" 80)
    services+=("$url")
done
fetch() {
    "${client[@]}" wget -T 3 -qO- "$1" | grep -x fabric-server
}
for url in "${servers[@]}" "${services[@]}"; do
    eventually fetch "$url"
done

echo "Enforce and remove an ingress NetworkPolicy"
"${app[@]}" create -f - <<EOF
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: isolate
spec:
  podSelector:
    matchLabels:
      app: server
  policyTypes:
    - Ingress
EOF
# Require the client to time out while the server is still answering locally.
denied() {
    local output
    if output=$("${client[@]}" wget -T 3 -O- "$1" 2>&1); then
        return 1
    fi
    [[ $output == *"wget: download timed out"* ]] || return 1
    "${app[@]}" exec server -- wget -T 3 -qO- http://127.0.0.1:8080/ | grep -x fabric-server
}
for url in "${servers[@]}"; do
    eventually denied "$url"
done
"${app[@]}" delete networkpolicy isolate
for url in "${servers[@]}"; do
    eventually fetch "$url"
done

echo "Release the sandbox and reacquire the reserved address"
"${app[@]}" delete pod client --grace-period=1 --timeout=90s
released() {
    kubectl get addressleases,macleases,fabricallocations -l "$1" -o json | jq -e '.items | length == 0'
}
eventually released "$selector"
"${app[@]}" wait --for=delete "resourceclaim/$claim" --timeout=90s
create_client
check_lan
for url in "${services[@]}"; do
    eventually fetch "$url"
done
echo "Extend the L2 subnet to the second worker and reach static addresses over EVPN"
kubectl label node "$cluster-worker2" kubeovn.io/lan=enabled
"${app[@]}" create -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: lan-server
  annotations:
    kubeovn.io/subnet: shared
    kubeovn.io/ip: "$lan_ips"
spec:
  nodeSelector:
    kubernetes.io/hostname: $cluster-worker2
  containers:
    - name: http
      image: $busybox
      command:
        - sh
        - -ec
        - echo fabric-server > /tmp/index.html && exec httpd -f -p 8080 -h /tmp
EOF
"${app[@]}" wait pod/lan-server --for=condition=Ready --timeout=150s
"${app[@]}" get pod lan-server -o json | jq -e --arg ips "$lan_ips" --arg node "$cluster-worker2" '
    .spec.nodeName == $node and ([.status.podIPs[].ip] | sort) == ($ips | split(",") | sort)'
for family in "${families[@]}"; do
    url=$(jq -n --arg ips "$lan_ips" '$ips | split(",")' | http_urls "$family" 8080)
    eventually fetch "$url"
done

echo "Drain the second worker from the shared subnet and collect its reservations"
worker_uid=$(kubectl get node "$cluster-worker2" -o jsonpath='{.metadata.uid}')
lan_uid=$(kubectl get subnet shared -o jsonpath='{.metadata.uid}')
lan_allocations() {
    kubectl get fabricallocations -o json |
        jq -e --arg worker "$worker_uid" --arg subnet "$lan_uid" --argjson count "$1" '
            [.items[].spec | select(
                (.domain == "NodeVNI" and .purpose == $subnet and (.key | startswith($worker + "/"))) or
                (.domain == "SystemAddress" and .ownerUID == $worker and (.key | split("/")[1] == $subnet))
            )] | length == $count'
}
lan_allocations 3
"${app[@]}" delete pod lan-server --grace-period=1 --timeout=90s
kubectl label node "$cluster-worker2" kubeovn.io/lan-
eventually lan_allocations 0
check_lan
for url in "${services[@]}"; do
    eventually fetch "$url"
done
if [[ $stack == dual ]]; then
    # shellcheck source=test/e2e-workloads.sh
    source test/e2e-workloads.sh
    workload_cases
fi
echo "Fabric multi-node E2E passed ($stack)"
