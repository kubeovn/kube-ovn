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
rollback_suspended_file="$cleanup_tmp/rollback-suspended-pods"
owned_pods_file="$cleanup_tmp/owned-pods"
revision_hashes_file="$cleanup_tmp/controllerrevision-hashes"
barrier_active=true
owner_orphaned=false
: > "$barrier_file"
: > "$rollback_suspended_file"
: > "$owned_pods_file"
: > "$revision_hashes_file"

record_rollback_suspension() {
  grep -Fxq "$1" "$rollback_suspended_file" || printf '%s\n' "$1" >> "$rollback_suspended_file"
}

running_ovs_container() {
  pod=$1
  if ! container_states=$(kubectl --request-timeout=5s -n kube-system get pod "$pod" \
    -o jsonpath='{range .status.containerStatuses[*]}{.name}{"|"}{.state.running.startedAt}{"\n"}{end}'); then
    return 2
  fi
  for running_candidate in ovs-vswitchd ovsdb-server ovn-controller; do
    if printf '%s\n' "$container_states" | grep -Eq "^${running_candidate}\\|.+"; then
      echo "$running_candidate"
      return 0
    fi
  done
  return 1
}

unmark_ovs_pods() {
  marker_suspended=false
  for pod in "$@"; do
    container_status=0
    marker_container=$(running_ovs_container "$pod") || container_status=$?
    if [ "$container_status" -eq 1 ]; then
      continue
    elif [ "$container_status" -ne 0 ]; then
      echo "could not find a running container in Pod $pod for rollback; preserving it" >&2
      continue
    fi
    if ! kubectl --request-timeout=5s exec -n kube-system "$pod" -c "$marker_container" -- \
      rm -f /run/kube-ovn-ovs-startup/uninstalling; then
      container_status=0
      marker_container=$(running_ovs_container "$pod") || container_status=$?
      if [ "$container_status" -ne 0 ]; then
        echo "could not verify whether Pod $pod is suspended; preserving it" >&2
        continue
      fi
    fi
    marker_state=$(kubectl --request-timeout=5s exec -n kube-system "$pod" -c "$marker_container" -- \
      sh -c 'if [ -e /run/kube-ovn-ovs-startup/uninstalling ]; then echo present; else echo absent; fi' \
      2>/dev/null) || marker_state=unknown
    case "$marker_state" in
      present)
        echo "uninstall marker remains in Pod $pod" >&2
        marker_suspended=true
        record_rollback_suspension "$pod"
        ;;
      absent) ;;
      *)
        # An API or exec failure does not prove that this Pod is suspended.
        # Preserve it so a cleanup rerun can recover without losing a node.
        echo "could not verify whether Pod $pod is suspended; preserving it" >&2
        ;;
    esac
  done
  [ "$marker_suspended" = false ]
}

recover_cleanup_barrier() {
  [ -s "$barrier_file" ] || return 0
  echo "cleanup failed; removing the OVS uninstall barrier" >&2
  : > "$rollback_suspended_file"
  if ! unmark_ovs_pods $(cat "$barrier_file"); then
    preserve_suspended=true
    if [ "$owner_orphaned" != true ] && [ -n "$ds_uid" ]; then
      ds_state=$(kubectl --request-timeout=5s -n kube-system get ds ovs-ovn --ignore-not-found \
        -o jsonpath='{.metadata.uid}{"|"}{.metadata.deletionTimestamp}') || ds_state=
      if [ "$ds_state" = "$ds_uid|" ]; then
        preserve_suspended=false
      fi
    fi
    if [ "$preserve_suspended" = true ]; then
      echo "barrier rollback was incomplete; preserving suspended Pods so cleanup can be retried" >&2
    else
      echo "barrier rollback was incomplete; deleting only Pods with a confirmed uninstall marker" >&2
      for pod in $(cat "$rollback_suspended_file"); do
        kubectl delete pod -n kube-system "$pod" --ignore-not-found --wait=false ||
          echo "failed to delete suspended Pod $pod" >&2
      done
    fi
  fi
}

ds_uid=
list_ovs_pods() {
  requested_phase=$1
  if ! pod_rows=$(kubectl --request-timeout=5s get pod -n kube-system -l app=ovs \
    -o jsonpath='{range .items[*]}{.metadata.name}{"|"}{.status.phase}{"|"}{range .metadata.ownerReferences[*]}{.kind}{"/"}{.name}{"/"}{.uid}{","}{end}{"\n"}{end}'); then
    return 1
  fi
  printf '%s\n' "$pod_rows" | while IFS='|' read -r pod pod_phase owner_refs; do
    [ -n "$pod" ] || continue
    case "$requested_phase" in
      running) [ "$pod_phase" = Running ] || continue ;;
      nonrunning) [ "$pod_phase" != Running ] || continue ;;
    esac
    pod_owned=false
    if [ -n "$ds_uid" ]; then
      case ",$owner_refs" in
        *,"DaemonSet/ovs-ovn/$ds_uid",*) pod_owned=true ;;
      esac
    else
      # A rerun after the DaemonSet was orphaned has no UID to compare, but
      # the controller name still identifies its retained dependents.
      case ",$owner_refs" in
        *,DaemonSet/ovs-ovn/*,) pod_owned=true ;;
      esac
    fi
    [ "$pod_owned" = true ] && printf '%s\n' "$pod"
  done
  if ! pod_rows=$(kubectl --request-timeout=5s get pod -n kube-system \
    -l app=ovs,kube-ovn.io/cleanup=ovs-ovn \
    -o jsonpath='{range .items[*]}{.metadata.name}{"|"}{.status.phase}{"|"}{"\n"}{end}'); then
    return 1
  fi
  printf '%s\n' "$pod_rows" | while IFS='|' read -r pod pod_phase _; do
    [ -n "$pod" ] || continue
    case "$requested_phase" in
      running) [ "$pod_phase" = Running ] && printf '%s\n' "$pod" ;;
      nonrunning) [ "$pod_phase" != Running ] && printf '%s\n' "$pod" ;;
      all) printf '%s\n' "$pod" ;;
    esac
  done
  return 0
}

list_captured_ovs_entries() {
  requested_phase=$1
  if ! pod_rows=$(kubectl --request-timeout=5s get pod -n kube-system -l app=ovs \
    -o jsonpath='{range .items[*]}{.metadata.name}{"|"}{.status.phase}{"|"}{"\n"}{end}'); then
    return 1
  fi
  printf '%s\n' "$pod_rows" | while IFS='|' read -r pod pod_phase _; do
    [ -n "$pod" ] && grep -Fxq "$pod" "$owned_pods_file" || continue
    case "$requested_phase" in
      running) [ "$pod_phase" = Running ] && printf '%s\n' "$pod|$pod_phase" ;;
      nonrunning) [ "$pod_phase" != Running ] && printf '%s\n' "$pod|$pod_phase" ;;
      all) printf '%s\n' "$pod|$pod_phase" ;;
    esac
  done
  return 0
}

pod_cleanup_component() {
  pod=$1
  pod_phase=$2
  if ! deletion_timestamp=$(kubectl --request-timeout=5s -n kube-system get pod "$pod" \
    -o jsonpath='{.metadata.deletionTimestamp}'); then
    return 2
  fi
  if [ -n "$deletion_timestamp" ]; then
    return 1
  fi
  containers=$(kubectl --request-timeout=5s -n kube-system get pod "$pod" \
    -o jsonpath='{range .spec.containers[*]}{.name}{"\n"}{end}') || return 2
  if ! container_states=$(kubectl --request-timeout=5s -n kube-system get pod "$pod" \
    -o jsonpath='{range .status.containerStatuses[*]}{.name}{"|"}{.state.running.startedAt}{"\n"}{end}'); then
    return 2
  fi
  if printf '%s\n' "$containers" | grep -Fxq ovs-vswitchd &&
    printf '%s\n' "$container_states" | grep -Eq '^ovs-vswitchd\|.+'; then
    echo ovs-vswitchd
    return 0
  fi
  if printf '%s\n' "$containers" | grep -Fxq ovsdb-server &&
    printf '%s\n' "$container_states" | grep -Eq '^ovsdb-server\|.+'; then
    echo ovsdb-server
    return 0
  fi
  if printf '%s\n' "$containers" | grep -Fxq openvswitch &&
    printf '%s\n' "$container_states" | grep -Eq '^openvswitch\|.+'; then
    echo openvswitch
    return 0
  fi
  return 1
}

list_template_ovs_pods() {
  requested_phase=$1
  if ! pod_rows=$(kubectl --request-timeout=5s get pod -n kube-system \
    -l app=ovs,component=network,type=infra \
    -o jsonpath='{range .items[*]}{.metadata.name}{"|"}{.status.phase}{"|"}{.metadata.labels.controller-revision-hash}{"|"}{range .metadata.ownerReferences[*]}{.kind}{"/"}{.name}{"/"}{.uid}{","}{end}{"|"}{range .spec.containers[*]}{.name}{","}{end}{"\n"}{end}'); then
    return 1
  fi
  printf '%s\n' "$pod_rows" | while IFS='|' read -r pod pod_phase revision_hash owner_refs container_names; do
    [ -n "$pod" ] && [ -n "$revision_hash" ] || continue
    grep -Fxq "$revision_hash" "$revision_hashes_file" || continue
    pod_owner_ok=false
    if [ -z "$owner_refs" ]; then
      pod_owner_ok=true
    elif [ -n "$ds_uid" ]; then
      case ",$owner_refs" in
        ",DaemonSet/ovs-ovn/$ds_uid,") pod_owner_ok=true ;;
      esac
    fi
    [ "$pod_owner_ok" = true ] || continue
    case ",$container_names" in
      *,ovs-vswitchd,*|*,openvswitch,*) ;;
      *) continue ;;
    esac
    case "$requested_phase" in
      running) [ "$pod_phase" = Running ] && printf '%s\n' "$pod" ;;
      nonrunning) [ "$pod_phase" != Running ] && printf '%s\n' "$pod" ;;
      all) printf '%s\n' "$pod" ;;
    esac
  done
  return 0
}

list_ovs_controllerrevisions() {
  if ! revision_rows=$(kubectl --request-timeout=5s get controllerrevision -n kube-system \
    -o jsonpath='{range .items[*]}{.metadata.name}{"|"}{range .metadata.ownerReferences[*]}{.kind}{"/"}{.name}{"/"}{.uid}{","}{end}{"|"}{.metadata.labels.app}{"|"}{.metadata.labels.component}{"|"}{.metadata.labels.type}{"|"}{.metadata.labels.controller-revision-hash}{"\n"}{end}'); then
    return 1
  fi
  printf '%s\n' "$revision_rows" | while IFS='|' read -r revision owner_refs app_label component_label type_label hash_label; do
    [ -n "$revision" ] || continue
    revision_owned=false
    if [ -n "$ds_uid" ]; then
      case ",$owner_refs" in
        *,"DaemonSet/ovs-ovn/$ds_uid",*) revision_owned=true ;;
      esac
    else
      case ",$owner_refs" in
        *,DaemonSet/ovs-ovn/*,) revision_owned=true ;;
      esac
    fi
    case "$revision" in
      ovs-ovn-*)
        if [ -z "$owner_refs" ] && [ "$app_label" = ovs ] &&
          [ "$component_label" = network ] && [ "$type_label" = infra ] &&
          [ "$hash_label" = "${revision#ovs-ovn-}" ]; then
          revision_owned=true
        fi
        ;;
    esac
    [ "$revision_owned" = true ] && printf '%s\n' "$revision"
  done
  if ! labelled_revisions=$(kubectl --request-timeout=5s get controllerrevision -n kube-system \
    -l kube-ovn.io/cleanup=ovs-ovn -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}'); then
    return 1
  fi
  printf '%s\n' "$labelled_revisions"
  return 0
}

record_ovs_controllerrevisions() {
  if ! discovered_revisions=$(list_ovs_controllerrevisions); then
    return 1
  fi
  for revision in $discovered_revisions; do
    case "$revision" in
      ovs-ovn-*)
        revision_hash=${revision#ovs-ovn-}
        grep -Fxq "$revision_hash" "$revision_hashes_file" ||
          printf '%s\n' "$revision_hash" >> "$revision_hashes_file"
        ;;
    esac
    case " $controllerrevisions " in
      *" $revision "*) ;;
      *) controllerrevisions="${controllerrevisions:+$controllerrevisions }$revision" ;;
    esac
    if ! kubectl --request-timeout=5s label --overwrite -n kube-system controllerrevision "$revision" \
      kube-ovn.io/cleanup=ovs-ovn >/dev/null; then
      return 1
    fi
  done
  return 0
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
      marker_status=0
      marker_container=$(running_ovs_container "$pod") || marker_status=$?
      if [ "$marker_status" -eq 2 ]; then
        echo "failed to inspect running containers in OVS Pod $pod" >&2
        return 1
      elif [ "$marker_status" -ne 0 ]; then
        continue
      fi
      # Record before the remote command. A lost response does not prove that
      # the marker was not written, so rollback must include this Pod.
      grep -Fxq "$pod" "$barrier_file" || printf '%s\n' "$pod" >> "$barrier_file"
      if ! kubectl exec -n kube-system "$pod" -c "$marker_container" -- touch /run/kube-ovn-ovs-startup/uninstalling; then
        echo "failed to establish the uninstall barrier in Pod $pod" >&2
        return 1
      fi
    fi
  done
}

if ! ds_uid=$(kubectl --request-timeout=5s -n kube-system get ds ovs-ovn --ignore-not-found -o jsonpath='{.metadata.uid}'); then
  echo "failed to inspect ovs-ovn DaemonSet ownership for cleanup" >&2
  exit 1
fi
if ! current_ovs_pods=$(list_ovs_pods running); then
  echo "failed to discover running ovs-ovn pods for cleanup" >&2
  exit 1
fi
if ! owned_ovs_pods=$(list_ovs_pods all); then
  echo "failed to discover ovs-ovn pods before orphaning" >&2
  exit 1
fi
controllerrevisions=
if ! record_ovs_controllerrevisions; then
  echo "failed to discover ovs-ovn ControllerRevisions for cleanup" >&2
  exit 1
fi
for pod in $owned_ovs_pods; do
  kubectl --request-timeout=5s label --overwrite -n kube-system pod "$pod" kube-ovn.io/cleanup=ovs-ovn
  grep -Fxq "$pod" "$owned_pods_file" || printf '%s\n' "$pod" >> "$owned_pods_file"
done
if ! mark_ovs_pods $current_ovs_pods; then
  echo "failed to establish the uninstall barrier for running ovs-ovn pods" >&2
  exit 1
fi

# Stop the DaemonSet controller from creating replacements after the current
# split components have acknowledged shutdown.
if ! kubectl delete --ignore-not-found -n kube-system ds ovs-ovn --cascade=orphan; then
  exit 1
fi
owner_orphaned=true

# The DaemonSet controller can create one more revision and Pod while the
# orphan request is in flight. Merge that inventory before destructive cleanup.
if ! record_ovs_controllerrevisions; then
  echo "failed to reconcile ovs-ovn ControllerRevisions after orphaning" >&2
  exit 1
fi

# A DaemonSet can finish creating a replacement while the inventory above is
# being labeled. Once the owner is gone, identify those in-flight Pods by the
# immutable template labels and the controller-revision-hash added by the
# DaemonSet controller, then carry their exact names through the rest of the
# cleanup.
if ! orphaned_ovs_pods=$(list_template_ovs_pods all); then
  echo "failed to discover ovs-ovn replacements after orphaning" >&2
  exit 1
fi
for pod in $orphaned_ovs_pods; do
  if ! pod_name=$(kubectl --request-timeout=5s get pod -n kube-system "$pod" \
    --ignore-not-found -o name); then
    echo "failed to inspect replacement OVS Pod $pod" >&2
    exit 1
  fi
  [ -n "$pod_name" ] || continue
  kubectl --request-timeout=5s label --overwrite -n kube-system pod "$pod" kube-ovn.io/cleanup=ovs-ovn
  grep -Fxq "$pod" "$owned_pods_file" || printf '%s\n' "$pod" >> "$owned_pods_file"
done

if ! captured_entries=$(list_captured_ovs_entries all); then
  echo "failed to discover ovs-ovn pods for cleanup" >&2
  exit 1
fi

: > "$cleanup_tmp/nodes"
all_controlled_pods=
printf '%s\n' "$captured_entries" > "$cleanup_tmp/captured-pods"
while IFS='|' read -r pod pod_phase; do
  [ -n "$pod" ] || continue
  all_controlled_pods="$all_controlled_pods $pod"
  node=$(kubectl -n kube-system get pod "$pod" -o jsonpath='{.spec.nodeName}') || exit 1
  if [ -z "$node" ]; then
    kubectl delete pod -n kube-system "$pod" --wait=true
    continue
  fi
  if ! grep -Fxq "$node" "$cleanup_tmp/nodes"; then
    printf '%s\n' "$node" >> "$cleanup_tmp/nodes"
  fi
  if [ -f "$cleanup_tmp/pods-$node" ]; then
    printf '%s\n' "$pod" >> "$cleanup_tmp/pods-$node"
  else
    printf '%s\n' "$pod" > "$cleanup_tmp/pods-$node"
  fi
  printf '%s\n' "$pod_phase" > "$cleanup_tmp/phase-$pod"
done < "$cleanup_tmp/captured-pods"

for node in $(cat "$cleanup_tmp/nodes"); do
  cleanup_pod=
  cleanup_component=
  for candidate in $(cat "$cleanup_tmp/pods-$node"); do
    candidate_phase=$(cat "$cleanup_tmp/phase-$candidate")
    component_status=0
    candidate_component=$(pod_cleanup_component "$candidate" "$candidate_phase") || component_status=$?
    if [ "$component_status" -eq 2 ]; then
      echo "failed to inspect OVS containers in Pod $candidate" >&2
      exit 1
    elif [ "$component_status" -ne 0 ]; then
      continue
    fi
    mark_ovs_pods "$candidate" || exit 1
    if [ -z "$cleanup_pod" ] ||
      { [ "$candidate_component" = ovs-vswitchd ] && [ "$cleanup_component" != ovs-vswitchd ]; }; then
      cleanup_pod=$candidate
      cleanup_component=$candidate_component
    fi
  done
  if [ -z "$cleanup_pod" ]; then
    echo "no running cleanup container found on node $node; preserving its OVS Pods" >&2
    exit 1
  fi
  selected_status=0
  selected_component=$(pod_cleanup_component "$cleanup_pod" "$(cat "$cleanup_tmp/phase-$cleanup_pod")") || selected_status=$?
  if [ "$selected_status" -ne 0 ]; then
    echo "cleanup container in Pod $cleanup_pod stopped or became terminating; preserving its OVS Pods" >&2
    exit 1
  fi
  cleanup_component=$selected_component
  bounded_uninstall='ovs_vsctl_bin=$(command -v ovs-vsctl); cleanup_flag=/tmp/kube-ovn-cleanup-ovs-vsctl-failed; rm -f "$cleanup_flag"; export ovs_vsctl_bin cleanup_flag; function ovs-vsctl() { if ! timeout --kill-after=2s 10s "$ovs_vsctl_bin" "$@"; then touch "$cleanup_flag"; return 1; fi; }; export -f ovs-vsctl; bash /kube-ovn/uninstall.sh; uninstall_status=$?; if [ -e "$cleanup_flag" ]; then exit 1; fi; exit "$uninstall_status"'
  if [ "$cleanup_component" != openvswitch ]; then
    kubectl exec -n kube-system "$cleanup_pod" -c "$cleanup_component" -- bash -c "$bounded_uninstall"
  else
    kubectl exec -n kube-system "$cleanup_pod" -- bash -c "$bounded_uninstall"
  fi
  for peer in $(cat "$cleanup_tmp/pods-$node"); do
    if [ "$peer" = "$cleanup_pod" ]; then
      continue
    fi
    kubectl delete pod -n kube-system "$peer" --wait=true
  done
  kubectl delete pod -n kube-system "$cleanup_pod" --wait=false
done

if [ -n "$all_controlled_pods" ]; then
  kubectl delete --ignore-not-found -n kube-system pod $all_controlled_pods --wait=false
fi
if [ -n "$controllerrevisions" ]; then
  kubectl delete --ignore-not-found -n kube-system controllerrevision $controllerrevisions
fi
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
