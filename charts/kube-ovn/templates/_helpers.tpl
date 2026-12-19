{{/*
Get IP-addresses of master nodes. If no nodes are returned, we assume this is
a dry-run/template call and return nothing.
*/}}
{{- define "kubeovn.nodeIPs" -}}
{{- $nodes := lookup "v1" "Node" "" "" -}}
{{- if $nodes -}}
{{- $ips := list -}}
{{- range $node := $nodes.items -}}
  {{- $label := splitList "=" $.Values.MASTER_NODES_LABEL }}
  {{- $key := index $label 0 }}
  {{- $val := "" }}
  {{- if gt (len $label) 1 }}
  {{- $val = join "=" (rest $label) }}
  {{- end }}
  {{- if and (hasKey $node.metadata.labels $key) (or (eq $val "") (eq (index $node.metadata.labels $key) $val)) -}}
    {{- range $address := $node.status.addresses -}}
      {{- if eq $address.type "InternalIP" -}}
        {{- $ips = append $ips $address.address -}}
        {{- break -}}
      {{- end -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- if and (eq (len $ips) 0) (not $.Values.MASTER_NODES) -}}
  {{- fail (printf "No nodes found with label '%s'. Please check your MASTER_NODES_LABEL configuration or ensure master nodes are properly labeled." $.Values.MASTER_NODES_LABEL) -}}
{{- end -}}
{{ join "," $ips }}
{{- end -}}
{{- end -}}

{{/*
Render nodeAffinity for master node scheduling.
Uses Exists operator when MASTER_NODES_LABEL has no value or empty value
(matches any value), and In operator when a specific value is given.
Handles "key", "key=value", "key=" and "key=val=ue" formats correctly.
*/}}
{{- define "kubeovn.masterNodeAffinity" -}}
{{- $parts := splitList "=" .Values.MASTER_NODES_LABEL -}}
{{- $key := index $parts 0 -}}
{{- $val := "" -}}
{{- if gt (len $parts) 1 -}}
  {{- $val = join "=" (rest $parts) -}}
{{- end -}}
nodeAffinity:
  requiredDuringSchedulingIgnoredDuringExecution:
    nodeSelectorTerms:
      - matchExpressions:
          - key: {{ $key }}
          {{- if ne $val "" }}
            operator: In
            values:
              - {{ $val | quote }}
          {{- else }}
            operator: Exists
          {{- end }}
{{- end -}}

{{/*
Number of master nodes
*/}}
{{- define "kubeovn.nodeCount" -}}
  {{- len (split "," (.Values.MASTER_NODES | default (include "kubeovn.nodeIPs" .))) }}
{{- end -}}

{{/*
Number of Kubernetes nodes, falling back to MASTER_NODES for offline rendering.
*/}}
{{- define "kubeovn.k8sNodeCount" -}}
{{- $nodes := lookup "v1" "Node" "" "" -}}
{{- if and $nodes $nodes.items -}}
{{- len $nodes.items -}}
{{- else -}}
{{- include "kubeovn.nodeCount" . -}}
{{- end -}}
{{- end -}}

{{/*
Replica count for the ovn-central Deployment. Single mode always uses 1;
cluster mode uses one replica per master node.
*/}}
{{- define "kubeovn.ovnCentralReplicas" -}}
{{- if index .Values "ovn-central" "hcp" "enabled" -}}
{{- index .Values "ovn-central" "hcp" "replicas" -}}
{{- else if eq .Values.OVN_CENTRAL_MODE "single" -}}
1
{{- else -}}
{{- include "kubeovn.nodeCount" . -}}
{{- end -}}
{{- end -}}

{{- define "kubeovn.centralNamespace" -}}
{{- if index .Values "ovn-central" "hcp" "enabled" -}}
{{- default .Values.namespace (index .Values "ovn-central" "hcp" "namespace") -}}
{{- else -}}
{{- .Values.namespace -}}
{{- end -}}
{{- end -}}

{{- define "kubeovn.centralRaftAddresses" -}}
{{- $namespace := include "kubeovn.centralNamespace" . -}}
{{- $addresses := list -}}
{{- range $i := until (int (index .Values "ovn-central" "hcp" "replicas")) -}}
{{- $addresses = append $addresses (printf "ovn-central-%d.ovn-central.%s.svc" $i $namespace) -}}
{{- end -}}
{{- join "," $addresses -}}
{{- end -}}

{{/*
Environment variables used by the OVN NB/SB database server TLS setup.
*/}}
{{- define "kubeovn.ovnCentralTLSEnv" -}}
- name: ENABLE_SSL
  value: {{ .Values.networking.ENABLE_SSL | quote }}
- name: TLS_MIN_VERSION
  value: {{ .Values.networking.TLS_MIN_VERSION | quote }}
- name: TLS_MAX_VERSION
  value: {{ .Values.networking.TLS_MAX_VERSION | quote }}
- name: TLS_CIPHER_SUITES
  value: {{ join "," .Values.networking.TLS_CIPHER_SUITES | quote }}
- name: TLS_CURVE_PREFERENCES
  value: {{ join "," .Values.networking.TLS_CURVE_PREFERENCES | quote }}
{{- end -}}

{{/*
TLS arguments for kube-ovn components that expose HTTPS endpoints.
*/}}
{{- define "kubeovn.componentTLSArgs" -}}
{{- if .Values.networking.TLS_MIN_VERSION }}
- --tls-min-version={{ .Values.networking.TLS_MIN_VERSION }}
{{- end }}
{{- if .Values.networking.TLS_MAX_VERSION }}
- --tls-max-version={{ .Values.networking.TLS_MAX_VERSION }}
{{- end }}
{{- if .Values.networking.TLS_CIPHER_SUITES }}
{{- range .Values.networking.TLS_CIPHER_SUITES }}
- --tls-cipher-suites={{ . }}
{{- end }}
{{- end }}
{{- if .Values.networking.TLS_CURVE_PREFERENCES }}
- --tls-curve-preferences={{ join "," .Values.networking.TLS_CURVE_PREFERENCES }}
{{- end }}
{{- end -}}

{{/*
Replica count for the kube-ovn-controller Deployment.
dataPlaneOnly runs against a hosted ovn-central, so cap controller
replicas at two while allowing single-node clusters to run one.
*/}}
{{- define "kubeovn.controllerReplicas" -}}
{{- $override := dig "replicas" nil (index .Values "kube-ovn-controller") -}}
{{- if eq .Values.installMode "dataPlaneOnly" -}}
{{- min 2 (include "kubeovn.k8sNodeCount" . | int) -}}
{{- else if $override -}}
{{ $override }}
{{- else -}}
{{- include "kubeovn.nodeCount" . -}}
{{- end -}}
{{- end -}}

{{/*
Value of the NODE_IPS / OVN_DB_IPS env variable.
  - dataPlaneOnly: invalid; workload components use OVN_NB_ADDR/OVN_SB_ADDR.
  - single (control-plane / full): emit empty so start-db.sh takes the
    standalone path and clients fall back to Service ClusterIP via the
    auto-injected OVN_*_SERVICE_HOST env vars.
  - cluster (default raft): emit comma-separated master node IPs.
*/}}
{{- define "kubeovn.ovnCentralNodeIPs" -}}
{{- if index .Values "ovn-central" "hcp" "enabled" -}}
{{- include "kubeovn.centralRaftAddresses" . -}}
{{- else if eq .Values.installMode "dataPlaneOnly" -}}
{{- fail "installMode=dataPlaneOnly uses OVN_NB_ADDR/OVN_SB_ADDR; do not render OVN_DB_IPS" -}}
{{- else if eq .Values.OVN_CENTRAL_MODE "single" -}}
{{- else -}}
{{ .Values.MASTER_NODES | default (include "kubeovn.nodeIPs" .) }}
{{- end -}}
{{- end -}}

{{- define "kubeovn.externalOvnNbAddress" -}}
{{- $endpoint := required "installMode=dataPlaneOnly requires externalOvnCentral.nbEndpoint" .Values.externalOvnCentral.nbEndpoint -}}
tcp:{{ include "kubeovn.externalOvnHost" $endpoint }}:{{ .Values.externalOvnCentral.nbPort | default 6641 }}
{{- end -}}

{{- define "kubeovn.externalOvnSbAddress" -}}
{{- $endpoint := required "installMode=dataPlaneOnly requires externalOvnCentral.sbEndpoint" .Values.externalOvnCentral.sbEndpoint -}}
tcp:{{ include "kubeovn.externalOvnHost" $endpoint }}:{{ .Values.externalOvnCentral.sbPort | default 6642 }}
{{- end -}}

{{- define "kubeovn.externalOvnHost" -}}
{{- if and (contains ":" .) (not (hasPrefix "[" .)) -}}
[{{ . }}]
{{- else -}}
{{ . }}
{{- end -}}
{{- end -}}

{{- define "kubeovn.ovnNbAddress" -}}
{{- if not (index .Values "ovn-central" "hcp" "nbAddress") -}}
{{- fail "ovn-central.hcp.nbAddress must be set when ovn-central.hcp.enabled is true" -}}
{{- end -}}
{{- index .Values "ovn-central" "hcp" "nbAddress" -}}
{{- end -}}

{{- define "kubeovn.ovnSbAddress" -}}
{{- if not (index .Values "ovn-central" "hcp" "sbAddress") -}}
{{- fail "ovn-central.hcp.sbAddress must be set when ovn-central.hcp.enabled is true" -}}
{{- end -}}
{{- index .Values "ovn-central" "hcp" "sbAddress" -}}
{{- end -}}

{{/*
Validate the ovn-central.service block. Currently the only invariant we
enforce is that LoadBalancer service type must come with an explicit
loadBalancerIP, because ovn-nb / ovn-sb / ovn-northd should land on the same
stable VIP when exposed through that Service type. Without it cloud LBs may
allocate three different IPs unexpectedly. Use {{- include "kubeovn.validateService" . }}
anywhere a Service is rendered so the validation runs on every template.
*/}}
{{- define "kubeovn.validateService" -}}
{{- $svc := index .Values "ovn-central" "service" -}}
{{- if eq $svc.type "LoadBalancer" -}}
{{- if not $svc.loadBalancerIP -}}
{{- fail "ovn-central.service.type=LoadBalancer requires ovn-central.service.loadBalancerIP to be set so ovn-nb / ovn-sb / ovn-northd share a stable VIP. Pick a VIP, configure your LB controller to assign it (MetalLB allow-shared-ip annotation is emitted automatically), then re-run helm." -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Port the agents/controller should use to connect to ovn-nb. In dataPlaneOnly
mode this picks up externalOvnCentral.nbPort so NodePort or non-default
LoadBalancer port mappings work. Other modes use the in-cluster Service port
6641.
*/}}
{{- define "kubeovn.ovnNbPort" -}}
{{- if eq .Values.installMode "dataPlaneOnly" -}}
{{ .Values.externalOvnCentral.nbPort | default 6641 }}
{{- else -}}
6641
{{- end -}}
{{- end -}}

{{/*
Port the agents/controller should use to connect to ovn-sb. Mirror of
kubeovn.ovnNbPort for the southbound DB.
*/}}
{{- define "kubeovn.ovnSbPort" -}}
{{- if eq .Values.installMode "dataPlaneOnly" -}}
{{ .Values.externalOvnCentral.sbPort | default 6642 }}
{{- else -}}
6642
{{- end -}}
{{- end -}}

{{/*
Render gate for control-plane resources (ovn-central + Services + its RBAC).
Emits "true" when this Helm release should render control-plane resources;
empty otherwise. Use with {{- if include "kubeovn.renderControlPlane" . }}.
*/}}
{{- define "kubeovn.renderControlPlane" -}}
{{- if or (eq .Values.installMode "full") (eq .Values.installMode "controlPlaneOnly") -}}
true
{{- end -}}
{{- end -}}

{{/*
Render gate for data-plane resources (CRDs + kube-ovn-controller + ovs-ovn +
kube-ovn-cni + kube-ovn-pinger + kube-ovn-monitor + their RBAC).
*/}}
{{- define "kubeovn.renderDataPlane" -}}
{{- if or (eq .Values.installMode "full") (eq .Values.installMode "dataPlaneOnly") -}}
true
{{- end -}}
{{- end -}}

{{/*
Render gate for components that only make sense in a single-cluster install:
- ovn-dpdk DaemonSet (start-ovs-dpdk-v2.sh still talks to OVN_SB_SERVICE_HOST,
  no externalOvnCentral support yet)
- pre-upgrade-ovs-ovn / upgrade-ovs-ovn hooks (upgrade-ovs.sh checks a local
  deploy/ovn-central, so it fails on tenant-only installs)
Use `kubeovn.renderFullOnly` when the resource is not yet ready for the
split-cluster hosted ovn-central deployment.
*/}}
{{- define "kubeovn.renderFullOnly" -}}
{{- if eq .Values.installMode "full" -}}
true
{{- end -}}
{{- end -}}

{{/*
Kube-OVN TLS is owned by the management cluster in dataPlaneOnly installs.
Disable local rotation there so a tenant cluster cannot replace the shared CA.
*/}}
{{- define "kubeovn.kubeOVNTLSRotationInterval" -}}
{{- if eq .Values.installMode "dataPlaneOnly" -}}
0
{{- else -}}
{{ .Values.networking.KUBE_OVN_TLS_ROTATION_INTERVAL }}
{{- end -}}
{{- end -}}

{{/*
Determine the updateStrategy type for the ovs-ovn DaemonSet.
If ovs-ovn.updateStrategy.type is set, use it directly.
Otherwise, auto-detect based on the currently deployed DaemonSet.
*/}}
{{- define "kubeovn.ovs-ovn.updateStrategy" -}}
  {{- $updateStrategy := index $.Values "ovs-ovn" "updateStrategy" -}}
  {{- $desiredStrategy := "" -}}
  {{- if $updateStrategy -}}
    {{- $desiredStrategy = index $updateStrategy "type" -}}
  {{- end -}}
  {{- if $desiredStrategy -}}
    {{- $desiredStrategy -}}
  {{- else -}}
    {{- $ds := lookup "apps/v1" "DaemonSet" $.Values.namespace "ovs-ovn" -}}
    {{- if $ds -}}
      {{- if eq $ds.spec.updateStrategy.type "RollingUpdate" -}}
        RollingUpdate
      {{- else -}}
        {{- $chartVersion := index $ds.metadata.annotations "chart-version" }}
        {{- $newChartVersion := printf "%s-%s" .Chart.Name .Chart.Version }}
        {{- $imageVersion := (index $ds.spec.template.spec.containers 0).image | splitList ":" | last | trimPrefix "v" -}}
        {{- $versionRegex := `^(?P<major>0|[1-9]\d*)\.(?P<minor>0|[1-9]\d*)\.(?P<patch>0|[1-9]\d*)` -}}
        {{- if and (ne $newChartVersion $chartVersion) (regexMatch $versionRegex $imageVersion) -}}
          {{- if regexFind $versionRegex $imageVersion | semverCompare ">= 1.12.0" -}}
            RollingUpdate
          {{- else -}}
            OnDelete
          {{- end -}}
        {{- else -}}
          OnDelete
        {{- end -}}
      {{- end -}}
    {{- else -}}
      RollingUpdate
    {{- end -}}
  {{- end -}}
{{- end -}}

{{- define "kubeovn.ovn.upgradeNeeded" -}}
  {{- $ds := lookup "apps/v1" "DaemonSet" $.Values.namespace "ovs-ovn" -}}
  {{- if $ds -}}
    {{- $chartVersion := index $ds.metadata.annotations "chart-version" }}
    {{- $newChartVersion := printf "%s-%s" .Chart.Name .Chart.Version }}
    {{- if ne $newChartVersion $chartVersion -}}
      true
    {{- end -}}
  {{- end -}}
{{- end -}}

{{- define "kubeovn.runAsUser" -}}
  65534
{{- end -}}

{{- define "kubeovn.ovsProbeScript" -}}
#!/bin/bash
set -euo pipefail

mode=${1:-readiness}
case "$mode" in
  startup|readiness|liveness) ;;
  *) exit 2 ;;
esac

if [[ -e /run/kube-ovn-ovs-startup/uninstalling ]]; then
  if [[ "$mode" == startup || "$mode" == readiness ]]; then
    exit 1
  fi
  exit 0
fi

if [[ -f /kube-ovn/start-ovs-legacy.sh ]]; then
  if [[ "$mode" == liveness ]]; then
    exec /kube-ovn/ovs-healthcheck.sh "ovs-vswitchd"
  fi
  exec /kube-ovn/ovs-healthcheck.sh "ovs-vswitchd" "$mode"
fi

/kube-ovn/ovs-healthcheck.sh || exit 1

function revision_status {
  local meta hash ds_name ds_uid rows current latest
  meta=$(kubectl --request-timeout=2s -n "$POD_NAMESPACE" get pod "$POD_NAME" \
    -o jsonpath='{.metadata.labels.controller-revision-hash}{"|"}{.metadata.ownerReferences[0].name}{"|"}{.metadata.ownerReferences[0].uid}') || return 2
  IFS='|' read -r hash ds_name ds_uid <<< "$meta"
  [ -n "$hash" ] && [ -n "$ds_name" ] && [ -n "$ds_uid" ] || return 2
  rows=$(kubectl --request-timeout=2s -n "$POD_NAMESPACE" get controllerrevision \
    -o jsonpath='{range .items[*]}{.metadata.name}{"|"}{.metadata.ownerReferences[0].uid}{"|"}{.revision}{"\n"}{end}') || return 2
  current_latest=$(awk -F'|' -v uid="$ds_uid" -v expected="${ds_name}-${hash}" '
    $2 == uid {
      if ($1 == expected) current = $3
      if ($3 + 0 > max) max = $3 + 0
    }
    END {
      if (current == "" || max == 0) exit 1
      print current " " max
    }
  ' <<< "$rows") || return 2
  current=${current_latest%% *}
  latest=${current_latest##* }
  [ "$current" = "$latest" ]
}

self_instance=$(readlink /proc/self/ns/mnt) || exit 1
self_cgroup=$(cat /proc/self/cgroup) || exit 1
all_owned=true
for pid_file in \
  /var/run/openvswitch/ovsdb-server.pid \
  /var/run/openvswitch/ovs-vswitchd.pid \
  /var/run/ovn/ovn-controller.pid; do
  if ! pid=$(cat "$pid_file") || ! daemon_cgroup=$(cat "/proc/$pid/cgroup" 2>/dev/null); then
    all_owned=false
    break
  fi
  [ "$self_cgroup" = "$daemon_cgroup" ] || all_owned=false
done
marker=/run/kube-ovn-ovs-startup/legacy-owner-ready

if [ "$mode" = liveness ]; then
  [ "$all_owned" = true ] && exit 0
  if [ -f "$marker" ] && [ "$(cat "$marker")" = "$self_instance" ]; then
    status=0
    revision_status || status=$?
    [ "$status" -eq 0 ] && exit 1
  fi
  exit 0
fi

if [ "$all_owned" = true ]; then
  printf '%s' "$self_instance" > "$marker" || exit 1
  exit 0
fi
if [ -f "$marker" ] && [ "$(cat "$marker")" = "$self_instance" ]; then
  status=0
  revision_status || status=$?
  [ "$status" -eq 1 ] && exit 0
fi
exit 1
{{- end -}}
