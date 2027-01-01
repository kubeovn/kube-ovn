{{- define "fabric.metadata" -}}
{{- $labels := mergeOverwrite (dict) (default dict .root.Values.commonLabels) (default dict .labels) -}}
{{- $annotations := mergeOverwrite (dict) (default dict .root.Values.commonAnnotations) (default dict .annotations) -}}
{{- with $labels }}
labels:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with $annotations }}
annotations:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- end -}}

{{/* Both worker DaemonSets need the same node placement. Control replicas
     bind host ports, so always add hostname anti-affinity to user rules. */}}
{{- define "fabric.podTemplate" -}}
{{- $v := .root.Values -}}
{{- $cfg := index $v .role -}}
{{- $worker := has .role (list "node" "datapath") -}}
{{- $placement := ternary $v.node $cfg $worker -}}
{{- $selector := ternary $v.workerNodeSelector $v.controlNodeSelector $worker -}}
{{- if ne $placement.nodeSelector nil -}}
  {{- $selector = $placement.nodeSelector -}}
{{- end -}}
{{- $tolerations := $v.tolerations -}}
{{- if ne $placement.tolerations nil -}}
  {{- $tolerations = $placement.tolerations -}}
{{- end -}}
{{- $name := printf "fabric-%s" .role -}}
{{- $labels := mergeOverwrite (dict) (default dict $cfg.podLabels) (dict "app.kubernetes.io/name" $name) -}}
{{- $affinity := deepCopy (default dict $placement.affinity) -}}
{{- if not $worker -}}
  {{- $anti := default dict $affinity.podAntiAffinity -}}
  {{- $term := dict "topologyKey" "kubernetes.io/hostname" "labelSelector" (dict "matchLabels" (dict "app.kubernetes.io/name" $name)) -}}
  {{- $_ := set $anti "requiredDuringSchedulingIgnoredDuringExecution" (append (default list $anti.requiredDuringSchedulingIgnoredDuringExecution) $term) -}}
  {{- $_ := set $affinity "podAntiAffinity" $anti -}}
{{- end -}}
metadata:
  {{- include "fabric.metadata" (dict "root" .root "labels" $labels "annotations" $cfg.podAnnotations) | nindent 2 }}
spec:
  hostNetwork: true
  automountServiceAccountToken: false
  {{- if ne .role "datapath" }}
  serviceAccountName: {{ $name }}
  {{- end }}
  {{- if not $worker }}
  securityContext:
    fsGroup: {{ $v.security.controlGID }}
  {{- end }}
  dnsPolicy: {{ $cfg.dnsPolicy }}
  enableServiceLinks: {{ $cfg.enableServiceLinks }}
  terminationGracePeriodSeconds: {{ $cfg.terminationGracePeriodSeconds }}
  {{- with $v.imagePullSecrets }}
  imagePullSecrets:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- with $cfg.priorityClassName }}
  priorityClassName: {{ . | quote }}
  {{- end }}
  {{- with $cfg.runtimeClassName }}
  runtimeClassName: {{ . | quote }}
  {{- end }}
  {{- range $key := list "dnsConfig" "hostAliases" }}
  {{- with index $cfg $key }}
  {{ $key }}:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- end }}
  {{- with $placement.schedulerName }}
  schedulerName: {{ . | quote }}
  {{- end }}
  nodeSelector:
    {{- toYaml (set (deepCopy (default dict $selector)) "kubernetes.io/os" "linux") | nindent 4 }}
  {{- with $tolerations }}
  tolerations:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- with $affinity }}
  affinity:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- with $placement.topologySpreadConstraints }}
  topologySpreadConstraints:
    {{- toYaml . | nindent 4 }}
  {{- end }}
{{- end -}}

{{- define "fabric.daemonStrategy" -}}
minReadySeconds: {{ .minReadySeconds }}
revisionHistoryLimit: {{ .revisionHistoryLimit }}
updateStrategy:
  type: {{ .updateStrategy.type }}
  {{- if eq .updateStrategy.type "RollingUpdate" }}
  rollingUpdate:
    maxUnavailable: {{ .updateStrategy.rollingUpdate.maxUnavailable }}
  {{- end }}
{{- end -}}

{{- define "fabric.container" -}}
{{- $v := .root.Values -}}
{{- $cfg := index (default dict $v.containers) .name | default dict -}}
image: {{ default $v.image $cfg.image | quote }}
{{- with default $v.imagePullPolicy $cfg.imagePullPolicy }}
imagePullPolicy: {{ . }}
{{- end }}
resources:
  {{- toYaml (index $v.resources .name) | nindent 2 }}
{{- $api := has .name (list "controller" "admission" "agent") -}}
{{- $ovs := has .name (list "ovs-vswitchd" "ovn-controller") -}}
{{- $ovn := has .name (list "ovn-northd" "ovn-controller") -}}
{{- with $cfg.extraEnvFrom }}
envFrom:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- if or $api $ovs $ovn $cfg.extraEnv }}
env:
  {{- if $api }}
  - name: KUBERNETES_SERVICE_HOST
    value: {{ $v.api.address | quote }}
  - name: KUBERNETES_SERVICE_PORT
    value: {{ $v.api.port | quote }}
  - name: NODE_NAME
    valueFrom:
      fieldRef:
        fieldPath: spec.nodeName
  {{- end }}
  {{- if $ovn }}
  - name: OVN_RUNDIR
    value: {{ printf "%s/ovs" $v.paths.run | quote }}
  {{- end }}
  {{- if $ovs }}
  - name: OVS_RUNDIR
    value: {{ printf "%s/ovs" $v.paths.run | quote }}
  {{- end }}
  {{- with $cfg.extraEnv }}
  {{- toYaml . | nindent 2 }}
  {{- end }}
{{- end }}
{{- end -}}

{{- define "fabric.extraMounts" -}}
{{- $cfg := index (default dict .root.Values.containers) .name | default dict -}}
{{- with $cfg.extraVolumeMounts }}{{ toYaml . | nindent 12 }}{{ end -}}
{{- end -}}

{{- define "fabric.daemonArgs" -}}
{{- $cfg := index (default dict .root.Values.containers) .name | default dict -}}
{{- range $arg := $cfg.extraArgs }}
            - {{ $arg | quote }}
{{- end -}}
{{- end -}}

{{- define "fabric.probes" -}}
{{- $v := .root.Values -}}
{{- $cfg := index (default dict $v.containers) .name | default dict -}}
{{- $overrides := default dict $cfg.probes -}}
{{- range $kind := list "startup" "liveness" "readiness" -}}
{{- if or (ne $kind "readiness") $.readyPath }}
{{ $kind }}Probe:
  httpGet:
    host: {{ default "127.0.0.1" $.host | quote }}
    port: {{ $.port }}
    path: {{ ternary $.readyPath $.path (eq $kind "readiness") }}
    scheme: {{ default "HTTP" $.scheme }}
  {{- $timing := deepCopy (index $v.probes $kind) }}
  {{- if hasPrefix "ovsdb-" $.name }}
    {{- $_ := set $timing "periodSeconds" $v.probes.databasePeriodSeconds }}
  {{- end }}
  {{- toYaml (mergeOverwrite $timing (default dict (index $overrides $kind))) | nindent 2 }}
{{- end }}
{{- end }}
{{- end -}}
