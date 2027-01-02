#!/usr/bin/env bash
# Run via make test-api. Use a private user and network namespace.
set -euo pipefail
umask 077
run=$(mktemp -d)
pids=()
cleanup() {
    result=$?
    if (( result != 0 )); then
        tail -n 12 "$run"/*.log || true
    fi
    for pid in "${pids[@]}"; do
        kill -KILL "$pid" 2>/dev/null || true
    done
    wait 2>/dev/null || true
    rm -rf -- "$run"
}
trap cleanup EXIT
ip link set lo up
export NO_PROXY=127.0.0.1,localhost
export KUBECONFIG="$run/config"
openssl genrsa -out "$run/sa.key" 2048 2>/dev/null
token=$(openssl rand -hex 32)
printf '%s,lab,1,system:masters\n' "$token" > "$run/auth.csv"
cat > "$KUBECONFIG" <<EOF
apiVersion: v1
kind: Config
clusters:
  - name: lab
    cluster:
      server: https://127.0.0.1:6443
      insecure-skip-tls-verify: true
users:
  - name: lab
    user:
      token: $token
contexts:
  - name: lab
    context:
      cluster: lab
      user: lab
current-context: lab
EOF

etcd --data-dir "$run/data" --log-level error > "$run/etcd.log" 2>&1 &
pids+=("$!")
kube-apiserver --etcd-servers=http://127.0.0.1:2379 --advertise-address=192.0.2.2 \
    --bind-address=127.0.0.1 --secure-port=6443 --cert-dir="$run" \
    --service-cluster-ip-range=10.96.0.0/12 --authorization-mode=RBAC \
    --allow-privileged=false --anonymous-auth=false --token-auth-file="$run/auth.csv" \
    --service-account-issuer=https://kubernetes.default.svc \
    --service-account-key-file="$run/sa.key" --service-account-signing-key-file="$run/sa.key" \
    --disable-admission-plugins=ServiceAccount > "$run/api.log" 2>&1 &
pids+=("$!")
for _ in {1..120}; do
    if kubectl get --raw=/readyz >/dev/null 2>&1; then break; fi
    sleep .25
done
kubectl create namespace research
kubectl create namespace fabric-system
kubectl create -f charts/fabric/crds/network.yaml
kubectl wait --for=condition=Established crd --all --timeout=30s
FABRIC_TEST_KUBECONFIG="$KUBECONFIG" "$1/control.test" -test.v -test.run '^TestCRDValidations$' -test.timeout=90s
chart=(helm template fabric charts/fabric --namespace fabric-system --kube-version 1.37.0 --set bgp.backend=gobgp)
# Exercise template overrides against the actual Kubernetes workload schemas.
"${chart[@]}" -f test/chart-values.yaml \
    -s templates/fabric-controller.yaml -s templates/fabric-admission.yaml \
    -s templates/fabric-node.yaml -s templates/fabric-datapath.yaml |
    kubectl create --dry-run=server -o json -f - |
    jq -es '
      def workload($name): .[] | select(.metadata.name == $name and .spec.template != null);
      def container($name): (.containers[], .initContainers[]?) | select(.name == $name);
      (workload("fabric-controller")) as $ctrl |
      (workload("fabric-admission").spec.template.spec) as $admission |
      (workload("fabric-node")) as $node |
      (workload("fabric-datapath").spec.template.spec) as $dp |
      ($ctrl.spec.template.spec) as $control |
      ($node.spec.template.spec) as $worker |
      ($worker | container("agent")) as $agent |
      ($dp | container("ovsdb-nb")) as $nb |
      ($dp | container("ovn-controller")) as $ovn |
      (length == 5) and
      (all(($control, $admission, $worker, $dp) | (.containers[], .initContainers[]?);
        if .name == "prepare-datapath" or .name == "init-switch" then
          .startupProbe == null and .livenessProbe == null and .readinessProbe == null
        else
          .startupProbe.httpGet != null and .startupProbe.httpGet == .livenessProbe.httpGet and
          .readinessProbe.httpGet.port == .livenessProbe.httpGet.port and
          .readinessProbe.failureThreshold == 1 and
          .readinessProbe.httpGet.path == (
            if .name == "agent" or .name == "installer" or .name == "controller" or .name == "ovn-controller"
            then "/readyz" else .livenessProbe.httpGet.path end
          )
        end)) and
      (all(.[]; .metadata.labels.environment == "staging")) and
      ([.[] | select(.kind == "PodDisruptionBudget") | .spec.maxUnavailable] == ["25%"]) and
      ($ctrl.spec.strategy.type == "Recreate" and $ctrl.spec.strategy.rollingUpdate == null) and
      ($ctrl.spec.template.metadata.annotations.owner == "control") and
      ($control.nodeSelector.pool == "management") and
      ($control.affinity.podAntiAffinity | has("requiredDuringSchedulingIgnoredDuringExecution") and has("preferredDuringSchedulingIgnoredDuringExecution")) and
      ($control.containers[0].args | contains(["--listen=[2001:db8::1]:443", "--client-qps=120", "--client-burst=250"])) and
      ($control.containers[0].securityContext.capabilities.add == ["NET_BIND_SERVICE"]) and
      ($control.securityContext.fsGroup == 20002 and $control.containers[0].securityContext.runAsUser == 20001) and
      ($control.volumes[] | select(.name == "tls") | .secret.items[0].key == "certificate.pem") and
      ($admission.containers[0].readinessProbe.httpGet | .host == "::1" and .port == 9443 and .scheme == "HTTPS") and
      ($node.spec.updateStrategy.rollingUpdate.maxUnavailable == "20%") and
      ($worker.nodeSelector == $dp.nodeSelector and $worker.nodeSelector.pool == "network") and
      ($worker.enableServiceLinks == false and $worker.imagePullSecrets[0].name == "registry") and
      ($worker.volumes[] | select(.name == "identity") | .projected.sources[0].serviceAccountToken.expirationSeconds == 900) and
      ($agent.image == "registry.example.net/custom/agent:test" and $agent.imagePullPolicy == "Always") and
      ($agent.args | contains(["--data=/srv/fabric/state", "--client-qps=30", "--client-burst=50"])) and
      ($agent.securityContext.runAsGroup == 20004 and $nb.securityContext.runAsGroup == 20004) and
      ($agent.envFrom[0].configMapRef.name == "sample") and
      ($agent.env | map(.name) | contains(["NODE_NAME", "GOMAXPROCS"])) and
      ($agent.volumeMounts | map(.name) | contains(["identity", "sample"])) and
      ($agent.startupProbe | .timeoutSeconds == 4 and .failureThreshold == 90) and
      ($dp.terminationGracePeriodSeconds == 120 and $nb.imagePullPolicy == "IfNotPresent") and
      ($nb.args | contains(["--verbose=console:info", "/srv/fabric/ovsdb/nb.db"])) and
      ($nb.volumeMounts | any(.name == "ovsdb-tmp" and .mountPath == "/tmp")) and
      ($ovn.securityContext.capabilities.add == ["NET_ADMIN"] and
       $ovn.securityContext.privileged == false and $ovn.securityContext.readOnlyRootFilesystem and
       $ovn.securityContext.runAsGroup == $nb.securityContext.runAsGroup and
       ($ovn.command[2] | contains("umask 007"))) and
      ($nb.livenessProbe.periodSeconds == 7 and $nb.securityContext.runAsUser == 20003) and
      ($nb.readinessProbe | .periodSeconds == 3 and .successThreshold == 2 and .httpGet.path == "/healthz/nb") and
      ($dp | container("ovsdb-sb") | .livenessProbe.periodSeconds == 2 and .readinessProbe.periodSeconds == 2)
    '
for invalid in node.clientQPS=10 security.datapathUID=0 controller.strategy.rollingUpdate.maxUnavailable=0 \
    admission.timeoutSeconds=31 node.updateStrategy.type=Recreate containers.agent.probes.liveness.periodSeconds=0 \
    containers.init-switch.probes.readiness.periodSeconds=2 containers.prepare-datapath.probes.liveness.periodSeconds=2 \
    containers.agent.extraEnv[0].name=NODE_NAME resources.ovn-northd.limits.memory=0; do
    if "${chart[@]}" --set "$invalid" > /dev/null 2>&1; then
        echo "unexpectedly accepted $invalid" >&2
        exit 1
    fi
done
"${chart[@]}" -s templates/deviceclass.yaml -s templates/rbac.yaml | kubectl create -f -
admission_user=system:serviceaccount:fabric-system:fabric-admission
kubectl auth can-i --as="$admission_user" list networkbindings.kubeovn.io -n research
kubectl auth can-i --as="$admission_user" create subjectaccessreviews.authorization.k8s.io
for resource in pods nodes resourceclaims.resource.k8s.io addressleases.kubeovn.io; do
    if kubectl auth can-i --as="$admission_user" list "$resource" -A; then
        echo "unexpected admission access to $resource" >&2
        exit 1
    fi
done

openssl req -x509 -newkey rsa:2048 -nodes -keyout "$run/tls.key" -out "$run/tls.crt" \
    -subj /CN=localhost -days 1 -addext subjectAltName=IP:127.0.0.1 2>/dev/null
sed '/^      token:/a\      as: system:serviceaccount:fabric-system:fabric-admission' "$KUBECONFIG" > "$run/webhook.conf"
KUBECONFIG="$run/webhook.conf" "$1/fabric" admission --namespace=fabric-system \
    --bgp-backend=gobgp --listen=:20443 --tls-dir="$run" > "$run/admission.log" 2>&1 &
pids+=("$!")
for _ in {1..40}; do
    if curl -fsS --cacert "$run/tls.crt" https://127.0.0.1:20443/healthz >/dev/null 2>&1; then break; fi
    sleep .25
done
curl -fsS --cacert "$run/tls.crt" https://127.0.0.1:20443/healthz
"${chart[@]}" --set admission.register=true --set-file admission.caPEM="$run/tls.crt" \
    --set admission.address=127.0.0.1 -s templates/webhooks.yaml | kubectl create -f -
sleep 1
kubectl create -f examples/network.yaml
kubectl create -f examples/workload.yaml
kubectl create -f examples/egress.yaml
kube-scheduler --kubeconfig="$KUBECONFIG" --leader-elect=false --bind-address=127.0.0.1 \
    --secure-port=0 --authentication-kubeconfig="$KUBECONFIG" \
    --authorization-kubeconfig="$KUBECONFIG" > "$run/scheduler.log" 2>&1 &
pids+=("$!")
FABRIC_TEST_WEBHOOK_NAMESPACE=fabric-system FABRIC_TEST_KUBECONFIG="$KUBECONFIG" \
    "$1/control.test" -test.v -test.run '^TestLifecycle$' -test.timeout=90s
kubectl create --dry-run=server -f examples/route.yaml

# Start the production manager after the in-process scheduling test so only one
# controller writes the test pools. Use a real projected-token audience.
sed '/^      token:/a\      as: system:serviceaccount:fabric-system:fabric-controller' "$KUBECONFIG" > "$run/manager.conf"
KUBECONFIG="$run/manager.conf" "$1/fabric" controller --namespace=fabric-system \
    --bgp-backend=gobgp --listen=:19444 --tls-dir="$run" > "$run/controller.log" 2>&1 &
pids+=("$!")
rpc=(curl --silent --show-error --cacert "$run/tls.crt" --max-time 12)
for _ in {1..60}; do
    if "${rpc[@]}" -f https://127.0.0.1:19444/readyz >/dev/null 2>&1; then break; fi
    sleep .25
done
"${rpc[@]}" -f https://127.0.0.1:19444/readyz
"${chart[@]}" -s templates/fabric-datapath.yaml -s templates/fabric-controller.yaml \
    -s templates/fabric-admission.yaml | kubectl create --dry-run=server -f -
"${chart[@]}" -s templates/fabric-node.yaml | kubectl create -f -
ds_uid=$(kubectl -n fabric-system get ds fabric-node -o jsonpath='{.metadata.uid}')
kubectl create -f - <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: test-agent
  namespace: fabric-system
  ownerReferences:
    - apiVersion: apps/v1
      kind: DaemonSet
      name: fabric-node
      uid: $ds_uid
      controller: true
spec:
  hostNetwork: true
  nodeName: node-a
  serviceAccountName: fabric-node
  containers:
    - name: agent
      image: pause
EOF
kubectl -n fabric-system create token fabric-node --bound-object-kind=Pod \
    --bound-object-name=test-agent --audience=fabric-controller | sed 's/^/Authorization: Bearer /' > "$run/header"
report='{"Backend":"gobgp","Host":{"Name":"node-a","Addresses":{"ens5":["192.0.2.1"]}}}'
url=https://127.0.0.1:19444/plan
test "$("${rpc[@]}" -o /dev/null -w '%{http_code}' -d "$report" "$url")" = 403
"${rpc[@]}" -f -H "@$run/header" -d "$report" "$url" > "$run/plan"
jq -e '.Snapshot.Host.Name == "node-a" and (.Snapshot.Segments | length) == 3 and (.Revision | length) > 0' "$run/plan"
test "$("${rpc[@]}" -H "@$run/header" -o /dev/null -w '%{http_code}' -d "${report/node-a/node-b}" "$url")" = 409
echo "Controller TLS, TokenReview and node identity checks passed"
