#!/usr/bin/env bash
set -uo pipefail

output_dir=${1:?diagnostic output directory is required}
mkdir -p "$output_dir"

capture() {
  local file=$1
  shift
  {
    printf '$'
    printf ' %q' "$@"
    printf '\n'
    "$@"
  } >"$output_dir/$file" 2>&1 || {
    printf '\ncommand exited with status %s\n' "$?" >>"$output_dir/$file"
  }
}

capture_shell() {
  local file=$1
  shift
  {
    printf '$ %s\n' "$*"
    bash -c "$*"
  } >"$output_dir/$file" 2>&1 || {
    printf '\ncommand exited with status %s\n' "$?" >>"$output_dir/$file"
  }
}

capture context kubectl config current-context
capture nodes kubectl get nodes -o wide
capture nodes.yaml kubectl get nodes -o yaml
capture pinger-daemonset.yaml kubectl -n kube-system get daemonset kube-ovn-pinger -o yaml
capture pinger-pods.yaml kubectl -n kube-system get pods -l app=kube-ovn-pinger -o yaml
capture events.yaml kubectl get events -A --sort-by=.lastTimestamp -o yaml

pods=$(kubectl -n kube-system get pods -l app=kube-ovn-pinger \
  -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null || true)

for pod in $pods; do
  safe_pod=${pod//[^a-zA-Z0-9_.-]/_}
  capture "$safe_pod.describe" kubectl -n kube-system describe pod "$pod"
  capture "$safe_pod.logs" kubectl -n kube-system logs "$pod" --all-containers=true --timestamps
  capture "$safe_pod.previous-logs" kubectl -n kube-system logs "$pod" --all-containers=true --previous --timestamps
  capture "$safe_pod.status.json" kubectl -n kube-system get pod "$pod" -o json
  capture "$safe_pod.exec-proc-net-tcp" kubectl -n kube-system exec "$pod" -c pinger -- cat /proc/net/tcp
  capture "$safe_pod.exec-proc-net-tcp6" kubectl -n kube-system exec "$pod" -c pinger -- cat /proc/net/tcp6

  node=$(kubectl -n kube-system get pod "$pod" -o jsonpath='{.spec.nodeName}' 2>/dev/null || true)
  if [[ -n "$node" ]] && docker inspect "$node" >/dev/null 2>&1; then
    capture_shell "$safe_pod.host-state" "timeout 30s docker exec $(printf '%q' "$node") sh -c $(printf '%q' '
      set +e
      date -u
      hostname
      ip -4 addr show
      ip -4 route show
      ip neigh show
      ip -s link show ovn0
      cat /proc/net/tcp
      cat /proc/net/tcp6
      ovs-vsctl show
      ovs-ofctl dump-flows br-int
    ')"
  fi
done
