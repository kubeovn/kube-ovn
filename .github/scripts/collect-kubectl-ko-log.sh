#!/usr/bin/env bash
set -euo pipefail

KUBE_OVN_NS=${KUBE_OVN_NS:-kube-system}
ko_binary=dist/images/kubectl-ko
if [[ ! -x "$ko_binary" ]]; then
  ko_binary=$(command -v kubectl-ko || true)
fi
if [[ -z "$ko_binary" ]] || ! "$ko_binary" logs --component all --output-dir kubectl-ko-log; then
  echo "Warning: kubectl-ko log collection failed; continuing with Docker node fallback"
fi

mkdir -p kubectl-ko-log

if command -v kubectl > /dev/null 2>&1 && kubectl -n "$KUBE_OVN_NS" get daemonset kube-ovn-pinger > /dev/null 2>&1; then
  if ! kubectl wait --for=condition=Ready pod -l app=kube-ovn-pinger \
      -n "$KUBE_OVN_NS" --timeout=1s > /dev/null 2>&1; then
    pinger_script="$(dirname "$0")/collect-pinger-diagnostics.sh"
    if [[ -x "$pinger_script" ]]; then
      echo "Collecting kube-ovn-pinger diagnostics because pinger pods are not Ready"
      bash "$pinger_script" "kubectl-ko-log/pinger-diagnostics"
    else
      echo "Warning: pinger diagnostics script $pinger_script was not found"
    fi
  fi
fi

if command -v docker > /dev/null 2>&1; then
  nodes=$(kubectl get pods -n "$KUBE_OVN_NS" -l app=kube-ovn-cni \
    -o jsonpath='{range .items[*]}{.spec.nodeName}{"\n"}{end}' 2>/dev/null || true)
  nodes+=" $(kubectl get pods -n "$KUBE_OVN_NS" -l app=ovs \
    -o jsonpath='{range .items[*]}{.spec.nodeName}{"\n"}{end}' 2>/dev/null || true)"
  if [[ -z "${nodes//[$' \t\r\n']/}" ]]; then
    nodes=$(kubectl get nodes \
      -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null || true)
  fi

  for node in $nodes; do
    [[ -n "$node" ]] || continue
    if ! docker inspect "$node" > /dev/null 2>&1; then
      echo "Warning: Docker node container $node was not found; skipping host log fallback"
      continue
    fi

    for component in kube-ovn ovn openvswitch; do
      destination="kubectl-ko-log/$node/$component"
      if [[ -n "$(find "$destination" -type f -print -quit 2>/dev/null)" ]]; then
        continue
      fi

      mkdir -p "$destination"
      echo "Collecting $component logs from Docker node container $node"
      if ! docker cp "$node:/var/log/$component/." "$destination/" > /dev/null; then
        echo "Warning: failed to collect /var/log/$component from Docker node container $node"
      fi
    done
  done
else
  echo "Warning: Docker is not available; skipping host log fallback"
fi

tar -zcf kubectl-ko-log.tar.gz kubectl-ko-log/
