#!/bin/bash
set -eux
export PS4='+ $(date "+%Y-%m-%d %H:%M:%S")\011 '

kubectl delete --ignore-not-found -n kube-system ds kube-ovn-pinger
# ensure kube-ovn-pinger has been deleted
while :; do
  if [ $(kubectl get pod -n kube-system -l app=kube-ovn-pinger -o name | wc -l) -eq 0 ]; then
    break
  fi
  sleep 1
done

for gw in $(kubectl get vpc-nat-gateways.kubeovn.io -o name); do
  kubectl delete --ignore-not-found $gw
done

for vd in $(kubectl  get vpc-dnses.kubeovn.io -o name); do
  kubectl delete --ignore-not-found $vd
done

for vip in $(kubectl get vips.kubeovn.io -o name); do
   kubectl delete --ignore-not-found $vip
done

for snat in $(kubectl get iptables-snat-rules.kubeovn.io -o name); do
   kubectl delete --ignore-not-found $snat
done

for dnat in $(kubectl get iptables-dnat-rules.kubeovn.io -o name); do
   kubectl delete --ignore-not-found $dnat
done

for fip in $(kubectl get iptables-fip-rules.kubeovn.io -o name); do
   kubectl delete --ignore-not-found $fip
done

for eip in $(kubectl get iptables-eips.kubeovn.io -o name); do
   kubectl delete --ignore-not-found $eip
done

for odnat in $(kubectl get ovn-dnat-rules.kubeovn.io -o name); do
   kubectl delete --ignore-not-found $odnat
done

for osnat in $(kubectl get ovn-snat-rules.kubeovn.io -o name); do
   kubectl delete --ignore-not-found $osnat
done

for ofip in $(kubectl get ovn-fips.kubeovn.io -o name); do
   kubectl delete --ignore-not-found $ofip
done

for oeip in $(kubectl get ovn-eips.kubeovn.io -o name); do
   kubectl delete --ignore-not-found $oeip
done

for slr in $(kubectl get switch-lb-rules.kubeovn.io -o name); do
   kubectl delete --ignore-not-found $slr
done

for ippool in $(kubectl get ippools.kubeovn.io -o name); do
  kubectl delete --ignore-not-found $ippool
done

for vlan in $(kubectl get vlans.kubeovn.io -o name); do
  kubectl delete --ignore-not-found $vlan
done

for pn in $(kubectl get provider-networks.kubeovn.io -o name); do
  kubectl delete --ignore-not-found $pn
done

# Delete Kube-OVN components
kubectl delete --ignore-not-found -n kube-system deploy kube-ovn-monitor
kubectl delete --ignore-not-found -n kube-system cm ovn-config ovn-ic-config \
  ovn-external-gw-config ovn-vpc-nat-config ovn-vpc-nat-gw-config
kubectl delete --ignore-not-found -n kube-system svc kube-ovn-pinger kube-ovn-controller kube-ovn-cni kube-ovn-monitor
kubectl delete --ignore-not-found -n kube-system deploy kube-ovn-controller
kubectl delete --ignore-not-found -n kube-system deploy ovn-ic-controller
kubectl delete --ignore-not-found -n kube-system deploy ovn-ic-server

# wait for provider-networks to be deleted before deleting kube-ovn-cni
sleep 5
kubectl delete --ignore-not-found -n kube-system ds kube-ovn-cni

# ensure kube-ovn-cni has been deleted
while :; do
  if [ $(kubectl get pod -n kube-system -l app=kube-ovn-cni -o name | wc -l) -eq 0 ]; then
    break
  fi
  sleep 1
done

cleanup_tmp=$(mktemp -d)
barrier_file="$cleanup_tmp/marked-pods"
rollback_failed_file="$cleanup_tmp/rollback-failed-pods"
barrier_active=true
: > "$barrier_file"
: > "$rollback_failed_file"

record_rollback_failure() {
  grep -Fxq "$1" "$rollback_failed_file" || printf '%s\n' "$1" >> "$rollback_failed_file"
}

unmark_ovs_pods() {
  unmark_failed=false
  for pod in "$@"; do
    if ! pod_name=$(kubectl -n kube-system get pod "$pod" --ignore-not-found -o name 2>/dev/null); then
      echo "failed to inspect marked Pod $pod for rollback" >&2
      unmark_failed=true
      record_rollback_failure "$pod"
      continue
    fi
    if [ -z "$pod_name" ]; then
      continue
    fi
    containers=$(kubectl -n kube-system get pod "$pod" -o jsonpath='{range .spec.containers[*]}{.name}{"\n"}{end}') || {
      echo "failed to inspect containers in marked Pod $pod" >&2
      unmark_failed=true
      record_rollback_failure "$pod"
      continue
    }
    if printf '%s\n' "$containers" | grep -Fxq ovs-vswitchd; then
      if ! kubectl exec -n kube-system "$pod" -c ovs-vswitchd -- rm -f /run/kube-ovn-ovs-startup/uninstalling; then
        echo "failed to remove uninstall marker from Pod $pod" >&2
        unmark_failed=true
        record_rollback_failure "$pod"
      fi
    fi
  done
  [ "$unmark_failed" = false ]
}

recover_cleanup_barrier() {
  [ -s "$barrier_file" ] || return 0
  echo "cleanup failed; removing the OVS uninstall barrier" >&2
  : > "$rollback_failed_file"
  if ! unmark_ovs_pods $(cat "$barrier_file"); then
    echo "barrier rollback was incomplete; deleting only Pods whose marker could not be removed" >&2
    for pod in $(cat "$rollback_failed_file"); do
      kubectl delete pod -n kube-system "$pod" --ignore-not-found --wait=false ||
        echo "failed to delete suspended Pod $pod" >&2
    done
  fi
}

cleanup_exit() {
  status=$?
  if [ "$barrier_active" = true ]; then
    recover_cleanup_barrier
  fi
  rm -rf "$cleanup_tmp"
  exit "$status"
}
trap cleanup_exit EXIT

mark_ovs_pods() {
  for pod in "$@"; do
    if ! containers=$(kubectl -n kube-system get pod "$pod" -o jsonpath='{range .spec.containers[*]}{.name}{"\n"}{end}'); then
      echo "failed to inspect OVS Pod $pod while establishing the uninstall barrier" >&2
      return 1
    fi
    if printf '%s\n' "$containers" | grep -Fxq ovs-vswitchd; then
      # Record before the remote command. A lost response does not prove that
      # the marker was not written, so rollback must include this Pod.
      grep -Fxq "$pod" "$barrier_file" || printf '%s\n' "$pod" >> "$barrier_file"
      if ! kubectl exec -n kube-system "$pod" -c ovs-vswitchd -- touch /run/kube-ovn-ovs-startup/uninstalling; then
        echo "failed to establish the uninstall barrier in Pod $pod" >&2
        return 1
      fi
    fi
  done
}

if ! current_ovs_pods=$(kubectl get pod -n kube-system -l app=ovs -o 'jsonpath={.items[?(@.status.phase=="Running")].metadata.name}'); then
  echo "failed to discover running ovs-ovn pods for cleanup" >&2
  exit 1
fi
if ! mark_ovs_pods $current_ovs_pods; then
  echo "failed to establish the uninstall barrier for running ovs-ovn pods" >&2
  exit 1
fi

# Stop the DaemonSet controller from creating replacements after the current
# split components have acknowledged shutdown.
if ! kubectl delete --ignore-not-found -n kube-system ds ovs-ovn --cascade=orphan; then
  exit 1
fi

if ! nonrunning_ovs_pods=$(kubectl get pod -n kube-system -l app=ovs --field-selector=status.phase!=Running -o name); then
  echo "failed to discover non-running ovs-ovn pods for cleanup" >&2
  exit 1
fi
if [ -n "$nonrunning_ovs_pods" ]; then
  kubectl delete -n kube-system $nonrunning_ovs_pods --wait=true
fi
if ! ovs_pods=$(kubectl get pod -n kube-system -l app=ovs -o 'jsonpath={.items[?(@.status.phase=="Running")].metadata.name}'); then
  echo "failed to rediscover running ovs-ovn pods for cleanup" >&2
  exit 1
fi
mark_ovs_pods $ovs_pods

: > "$cleanup_tmp/nodes"
for pod in $ovs_pods; do
  node=$(kubectl -n kube-system get pod "$pod" -o jsonpath='{.spec.nodeName}') || exit 1
  if ! grep -Fxq "$node" "$cleanup_tmp/nodes"; then
    printf '%s\n' "$node" >> "$cleanup_tmp/nodes"
  fi
  if [ -f "$cleanup_tmp/pods-$node" ]; then
    printf '%s\n' "$pod" >> "$cleanup_tmp/pods-$node"
  else
    printf '%s\n' "$pod" > "$cleanup_tmp/pods-$node"
  fi
  containers=$(kubectl -n kube-system get pod "$pod" -o jsonpath='{range .spec.containers[*]}{.name}{"\n"}{end}') || exit 1
  if printf '%s\n' "$containers" | grep -Fxq ovs-vswitchd; then
    printf '%s\n' "$pod" > "$cleanup_tmp/split-$node"
  fi
done

for node in $(cat "$cleanup_tmp/nodes"); do
  if [ -f "$cleanup_tmp/split-$node" ]; then
    cleanup_pod=$(cat "$cleanup_tmp/split-$node")
  else
    cleanup_pod=$(sed -n '1p' "$cleanup_tmp/pods-$node")
  fi
  for peer in $(cat "$cleanup_tmp/pods-$node"); do
    if [ "$peer" = "$cleanup_pod" ]; then
      continue
    fi
    kubectl delete pod -n kube-system "$peer" --wait=true
  done
  if [ -f "$cleanup_tmp/split-$node" ]; then
    kubectl exec -n kube-system "$cleanup_pod" -c ovs-vswitchd -- bash /kube-ovn/uninstall.sh
    kubectl exec -n kube-system "$cleanup_pod" -c ovsdb-server -- sh -c 'rm -rf /etc/openvswitch/*'
  else
    kubectl exec -n kube-system "$cleanup_pod" -- bash /kube-ovn/uninstall.sh
  fi
  kubectl delete pod -n kube-system "$cleanup_pod" --wait=false
done

kubectl delete pod -n kube-system -l app=ovs --wait=false
kubectl delete --ignore-not-found -n kube-system controllerrevision -l app=ovs
barrier_active=false

kubectl delete --ignore-not-found svc ovn-nb ovn-sb ovn-northd -n kube-system
kubectl delete --ignore-not-found deploy ovn-central -n kube-system
kubectl delete --ignore-not-found ds ovs-ovn -n kube-system
kubectl delete --ignore-not-found ds ovs-ovn-dpdk -n kube-system
kubectl delete --ignore-not-found secret kube-ovn-tls -n kube-system

# delete vpc-dns content
kubectl delete --ignore-not-found cm vpc-dns-config -n kube-system
kubectl delete --ignore-not-found clusterrole system:vpc-dns
kubectl delete --ignore-not-found clusterrolebinding vpc-dns
kubectl delete --ignore-not-found sa vpc-dns -n kube-system

# remove finalizers
for resource_type in subnets.kubeovn.io vpcs.kubeovn.io ips.kubeovn.io; do
  for resource in $(kubectl get "$resource_type" -o name); do
    kubectl patch "$resource" --type='json' -p '[{"op": "replace", "path": "/metadata/finalizers", "value": []}]'
  done
done

# Delete CRDs and wait for every custom resource to finish terminating. If this
# blocks, the remaining resource/finalizer must be diagnosed instead of hiding
# the problem with asynchronous deletion.
kubectl delete --ignore-not-found crd \
  security-groups.kubeovn.io \
  ippools.kubeovn.io \
  vpc-nat-gateways.kubeovn.io \
  vpc-egress-gateways.kubeovn.io \
  vlans.kubeovn.io \
  provider-networks.kubeovn.io \
  iptables-dnat-rules.kubeovn.io \
  iptables-snat-rules.kubeovn.io \
  iptables-fip-rules.kubeovn.io \
  iptables-eips.kubeovn.io \
  vips.kubeovn.io \
  switch-lb-rules.kubeovn.io \
  vpc-dnses.kubeovn.io \
  ovn-dnat-rules.kubeovn.io \
  ovn-snat-rules.kubeovn.io \
  ovn-fips.kubeovn.io \
  ovn-eips.kubeovn.io \
  qos-policies.kubeovn.io \
  subnets.kubeovn.io \
  vpcs.kubeovn.io \
  ips.kubeovn.io

# Remove annotations/labels in namespaces and nodes
kubectl annotate node --all ovn.kubernetes.io/cidr-
kubectl annotate node --all ovn.kubernetes.io/gateway-
kubectl annotate node --all ovn.kubernetes.io/ip_address-
kubectl annotate node --all ovn.kubernetes.io/logical_switch-
kubectl annotate node --all ovn.kubernetes.io/mac_address-
kubectl annotate node --all ovn.kubernetes.io/port_name-
kubectl annotate node --all ovn.kubernetes.io/allocated-
kubectl annotate node --all ovn.kubernetes.io/chassis- 
kubectl label node --all kube-ovn/role-

kubectl get node -o name | while read node; do
  kubectl get "$node" -o 'go-template={{ range $k, $v := .metadata.labels }}{{ $k }}{{"\n"}}{{ end }}' | while read label; do
    if echo "$label" | grep -qE '^(.+\.provider-network\.kubernetes\.io/(ready|mtu|interface|exclude))$'; then
      kubectl label "$node" "$label-"
    fi
  done
done

kubectl annotate ns --all ovn.kubernetes.io/cidr-
kubectl annotate ns --all ovn.kubernetes.io/exclude_ips-
kubectl annotate ns --all ovn.kubernetes.io/gateway-
kubectl annotate ns --all ovn.kubernetes.io/logical_switch-
kubectl annotate ns --all ovn.kubernetes.io/private-
kubectl annotate ns --all ovn.kubernetes.io/allow-
kubectl annotate ns --all ovn.kubernetes.io/allocated-

# ensure kube-ovn components have been deleted
while :; do
  sleep 10
  if [ $(kubectl get pod -n kube-system -l component=network -o name | wc -l) -eq 0 ]; then
    break
  fi
  for pod in $(kubectl -n kube-system get pod -l component=network -o name 2>/dev/null); do
    echo "$pod logs:"
    kubectl -n kube-system logs "$pod" --timestamps --tail 50 2>/dev/null || true
  done
done

# wait for all pods to be deleted before deleting serviceaccount/clusterrole/clusterrolebinding
kubectl delete --ignore-not-found sa ovn ovn-ovs kube-ovn-cni kube-ovn-app -n kube-system
kubectl delete --ignore-not-found clusterrole system:ovn system:ovn-ovs system:kube-ovn-cni system:kube-ovn-app
kubectl delete --ignore-not-found clusterrolebinding ovn ovn ovn-ovs kube-ovn-cni kube-ovn-app
kubectl delete --ignore-not-found rolebinding -n kube-system ovn kube-ovn-cni kube-ovn-app

kubectl delete --ignore-not-found -n kube-system lease kube-ovn-controller
kubectl delete --ignore-not-found -n kube-system secret ovn-ipsec-ca

# Remove annotations in all pods of all namespaces
for ns in $(kubectl get ns -o name | awk -F/ '{print $2}'); do
  echo "annotating pods in namespace $ns"
  kubectl annotate pod --all -n $ns ovn.kubernetes.io/cidr-
  kubectl annotate pod --all -n $ns ovn.kubernetes.io/gateway-
  kubectl annotate pod --all -n $ns ovn.kubernetes.io/ip_address-
  kubectl annotate pod --all -n $ns ovn.kubernetes.io/logical_switch-
  kubectl annotate pod --all -n $ns ovn.kubernetes.io/mac_address-
  kubectl annotate pod --all -n $ns ovn.kubernetes.io/port_name-
  kubectl annotate pod --all -n $ns ovn.kubernetes.io/allocated-
  kubectl annotate pod --all -n $ns ovn.kubernetes.io/routed-
  kubectl annotate pod --all -n $ns ovn.kubernetes.io/vlan_id-
  kubectl annotate pod --all -n $ns ovn.kubernetes.io/network_type-
  kubectl annotate pod --all -n $ns ovn.kubernetes.io/provider_network-
done
