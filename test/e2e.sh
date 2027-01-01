#!/usr/bin/env bash
# Run with make test-e2e after building the runtime image.
set -euo pipefail
umask 077
image=${1:?runtime image required}
node_image=kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5
busybox=busybox:1.37.0@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028
run=$(mktemp -d)
cluster="fabric-${run##*.}"
cluster=${cluster,,}
export KUBECONFIG="$run/config"
fabric=(kubectl -n fabric-system)
app=(kubectl -n research)

dump_network() {
    local pod cmd
    for pod in server client; do
        "${app[@]}" exec "$pod" -- ip route
        "${app[@]}" exec "$pod" -- ip neigh
    done
    for pod in $("${fabric[@]}" get pods -l app.kubernetes.io/name=fabric-datapath -o name); do
        local inspect=("${fabric[@]}" exec "$pod" -c ovn-controller --)
        echo "Datapath on $pod"
        "${inspect[@]}" ovn-nbctl --db=unix:/run/kubeovn/ovs/nb.sock show
        "${inspect[@]}" ovn-nbctl --db=unix:/run/kubeovn/ovs/nb.sock list Logical_Router_Static_Route
        "${inspect[@]}" ovn-sbctl --db=unix:/run/kubeovn/ovs/sb.sock list MAC_Binding
        for cmd in remote-vtep-list vtep-binding-list vtep-fdb-list vtep-arp-list; do
            "${inspect[@]}" ovs-appctl -t /run/kubeovn/ovs/controller.ctl "evpn/$cmd"
        done
        "${inspect[@]}" ovs-ofctl dump-ports br-int
        "${inspect[@]}" ovs-appctl -t /run/kubeovn/ovs/vswitchd.ctl dpctl/dump-flows |
            grep -E '10\.40\.|172\.30\.10\.|tun_id' | head -40
    done
}

cleanup() {
    result=$?
    set +e
    if (( result != 0 )) && [[ -s $KUBECONFIG ]]; then
        kubectl get nodes,pods -A -o wide
        kubectl get nodenetworkstates,resourceslices,resourceclaims,podattachments,addressleases,macleases -A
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
        for worker in "$cluster-worker" "$cluster-worker2"; do
            docker exec "$worker" journalctl -u kubelet --no-pager -n 12
        done
    fi
    kind delete cluster --name "$cluster" || result=1
    rm -rf -- "$run"
    exit "$result"
}
trap cleanup EXIT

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
    kubectl get node "$1" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}'
}

docker image inspect "$image" >/dev/null
kind create cluster --name "$cluster" --image "$node_image" --config=- <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking:
  disableDefaultCNI: true
  kubeProxyMode: none
  podSubnet: 10.40.0.0/16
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
EOF
# These add-ons would otherwise create unmanaged Pods before webhook registration.
kubectl -n kube-system scale deployment coredns --replicas=0
kubectl -n local-path-storage scale deployment local-path-provisioner --replicas=0
kind load docker-image "$image" --name "$cluster"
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
    --set "controller.replicas=1,admission.replicas=1,bgp.backend=gobgp")
helm install "${chart[@]}"

# Use the workers as each other's EVPN peers on kind's Docker bridge.
kubectl create --dry-run=client -f examples/network.yaml -o json |
    jq -s --arg first "$first" --arg second "$second" --arg worker "$cluster-worker2" '
      {apiVersion: "v1", kind: "List", items: [
      (.[] | if .kind == "List" then .items[] else . end) |
      if .kind == "FabricProfile" then
        .spec.peers[0].address = $second |
        .spec.overrides = [{nodeName: $worker, peers: [.spec.peers[0] + {address: $first}]}]
      elif .kind == "Network" then
        .spec.transports[0].source = {interface: "eth0", family: "IPv4"}
      else . end]}' | kubectl create -f -

for component in deployment/fabric-admission deployment/fabric-controller; do
    "${fabric[@]}" rollout status "$component" --timeout=120s
done
for component in fabric-datapath fabric-node; do
    "${fabric[@]}" wait pod -l "app.kubernetes.io/name=$component" --for=condition=Ready --timeout=150s
done
kubectl wait nodes -l kubeovn.io/runtime=worker --for=condition=Ready --timeout=60s
helm upgrade "${chart[@]}" --set admission.register=true --set-file admission.caPEM="$run/admission.crt"
kubectl create namespace research
kubectl annotate namespace research kubeovn.io/network=cluster
kubectl create -f examples/workload.yaml

echo "Admission must reject an excluded L2 address"
reject_excluded() {
    local output
    if output=$("${app[@]}" run excluded --image="$busybox" --dry-run=server \
        --annotations=kubeovn.io/subnet=shared --annotations=kubeovn.io/ip=10.60.0.13 2>&1); then
        return 1
    fi
    [[ $output == *"invalid static IP"* && $output == *10.60.0.13* ]]
}
eventually reject_excluded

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
      command:
        - sh
        - -ec
        - echo fabric-server > /tmp/index.html && exec httpd -f -p 8080 -h /tmp
EOF
"${app[@]}" expose pod server --port=80 --target-port=8080
create_client() {
    "${app[@]}" run client --labels=app=dual-homed --image="$busybox" --restart=Never --command -- sleep 1800
    "${app[@]}" wait pod/client --for=condition=Ready --timeout=150s
    "${app[@]}" get pod client -o json | jq -e --arg node "$cluster-worker" '
      .spec.nodeName == $node and (.spec.resourceClaims | length == 1) and
      (.status.podIP | startswith("10.40."))'
}
create_client
"${app[@]}" wait pod/server --for=condition=Ready --timeout=90s
client=("${app[@]}" exec client --)
"${client[@]}" ip -4 addr show dev net1 | tee "$run/net1"
grep -q 'inet 10\.60\.0\.8/24 ' "$run/net1"
test "$(grep -c 'inet 10\.60\.0\.' "$run/net1")" -eq 2
"${client[@]}" ip route | grep -E '^198\.51\.100\.0/24 via 10\.60\.0\.13 dev net1 .*metric 50'
uid=$("${app[@]}" get pod client -o jsonpath='{.metadata.uid}')
claim=$("${app[@]}" get pod client -o jsonpath='{.spec.resourceClaims[0].resourceClaimName}')
"${app[@]}" get resourceclaim "$claim" -o json | jq -e --arg uid "$uid" '
    any(.status.reservedFor[]; .uid == $uid) and
    ([.status.devices[].networkData.interfaceName] | sort == ["eth0", "net1", "net1"]) and
    all(.status.devices[]; .driver == "net.kubeovn.io" and (.networkData.ips | length == 1))'
selector="kubeovn.io/pod-uid=$uid"
kubectl get addressleases -l "$selector" -o json | jq -e '
    (.items | length == 3) and all(.items[]; .status.phase == "Bound") and
    ([.items[].spec.address | select(startswith("10.60.0.")) | split(".")[-1] | tonumber
      | select(. >= 8 and . <= 15)] == [8])'
kubectl get macleases -l "$selector" -o json |
    jq -e '(.items | length == 2) and all(.items[]; .status.phase == "Bound")'

echo "Verify cross-node HTTP and the OVN Service load balancer"
server=$("${app[@]}" get pod server -o jsonpath='{.status.podIP}')
service=$("${app[@]}" get service server -o jsonpath='{.spec.clusterIP}')
fetch() {
    "${client[@]}" wget -T 3 -qO- "http://$1/" | grep -x fabric-server
}
eventually fetch "$server:8080"
eventually fetch "$service"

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
    if output=$("${client[@]}" wget -T 3 -O- "http://$server:8080/" 2>&1); then
        return 1
    fi
    [[ $output == *"wget: download timed out"* ]] || return 1
    "${app[@]}" exec server -- wget -T 3 -qO- http://127.0.0.1:8080/ | grep -x fabric-server
}
eventually denied
"${app[@]}" delete networkpolicy isolate
eventually fetch "$server:8080"

echo "Release the sandbox and reacquire the reserved address"
"${app[@]}" delete pod client --grace-period=1 --timeout=90s
released() {
    kubectl get addressleases,macleases,fabricallocations -l "$selector" -o json | jq -e '.items | length == 0'
}
eventually released
"${app[@]}" wait --for=delete "resourceclaim/$claim" --timeout=90s
create_client
"${client[@]}" ip -4 addr show dev net1 | grep 'inet 10\.60\.0\.8/24 '
eventually fetch "$service"
echo "Fabric multi-node E2E passed"
