{/*
Expand the name of the chart.
*/}}
{{- define "kubeovn.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "kubeovn.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "kubeovn.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "kubeovn.labels" -}}
helm.sh/chart: {{ include "kubeovn.chart" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}


{{/*
Create the name of the service account to use
*/}}
{{- define "kubeovn.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "kubeovn.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}


{{/*
Get IP-addresses of master nodes. If no nodes are returned, we assume this is
a dry-run/template call and return nothing.
*/}}
{{- define "kubeovn.nodeIPs" -}}
{{- $nodes := lookup "v1" "Node" "" "" -}}
{{- if $nodes -}}
{{- $ips := list -}}
{{- range $node := $nodes.items -}}
  {{- range $label, $value := $.Values.masterNodesLabels -}}
    {{- if and (hasKey $node.metadata.labels $label) (or (eq ($value | toString) "") (eq (index $node.metadata.labels $label) ($value | toString))) -}}
      {{- range $address := $node.status.addresses -}}
        {{- if eq $address.type "InternalIP" -}}
          {{- $ips = append $ips $address.address -}}
          {{- break -}}
        {{- end -}}
      {{- end -}}
      {{- break -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- if and (eq (len $ips) 0) (not $.Values.masterNodes) -}}
  {{- fail (printf "No nodes found with label '%s'. Please check your masterNodesLabels configuration or ensure master nodes are properly labeled." $.Values.masterNodesLabels) -}}
{{- end -}}
{{ join "," $ips }}
{{- end -}}
{{- end -}}

{{- define "kubeovn.metricsTLSMount" -}}
- name: metrics-serving-tls
  mountPath: /var/run/kube-ovn-metrics-tls
  readOnly: true
{{- end -}}

{{- define "kubeovn.metricsTLSVolume" -}}
- name: metrics-serving-tls
  secret:
    secretName: {{ .Values.networking.metricsTLSSecretName | default "kube-ovn-metrics-tls" | quote }}
    items:
      - key: tls.crt
        path: tls.crt
      - key: tls.key
        path: tls.key
{{- end -}}

{{- define "kubeovn.metricsTLSEnv" -}}
- name: KUBE_OVN_METRICS_TLS_CERT_DIR
  value: /var/run/kube-ovn-metrics-tls
{{- end -}}

{{- define "kubeovn.validateServiceMonitorTLS" -}}
{{- if or (empty .tlsConfig) .tlsConfig.insecureSkipVerify (empty .tlsConfig.serverName) (and (empty .tlsConfig.ca) (empty .tlsConfig.caFile)) -}}
{{- fail (printf "%s.serviceMonitor.tlsConfig with certificate verification is required when secure serving is enabled" .component) -}}
{{- end -}}
{{- end -}}

{{- define "kubeovn.serviceMonitorAuthorization" -}}
{{- with .config.authorization -}}
{{- if not $.secureMetrics -}}
{{- fail (printf "%s.serviceMonitor.authorization requires secure metrics serving" $.component) -}}
{{- end -}}
authorization:
  {{- toYaml . | nindent 2 }}
{{- else -}}
bearerTokenFile: /var/run/secrets/kubernetes.io/serviceaccount/token
{{- end -}}
{{- end -}}

{{- define "kubeovn.validateTLSPolicy" -}}
{{- $ovnTLS := .Values.networking.enableSsl -}}
{{- $metricsTLS := and .Values.networking.enableMetrics .Values.features.enableSecureServing -}}
{{- if or $ovnTLS $metricsTLS -}}
{{- $order := dict "TLS10" 10 "TLS 1.0" 10 "1.0" 10 "TLS11" 11 "TLS 1.1" 11 "1.1" 11 "TLS12" 12 "TLS 1.2" 12 "1.2" 12 "TLS13" 13 "TLS 1.3" 13 "1.3" 13 -}}
{{- $min := .Values.networking.tlsMinVersion | default "TLS12" | toString -}}
{{- $max := .Values.networking.tlsMaxVersion | default "TLS13" | toString -}}
{{- if not $ovnTLS -}}
  {{- if has $min (list "auto" "default") }}{{ $min = "TLS12" }}{{ end -}}
  {{- if has $max (list "auto" "default") }}{{ $max = "TLS13" }}{{ end -}}
{{- end -}}
{{- if not (hasKey $order $min) }}{{ fail (printf "unsupported TLS minimum version %q" $min) }}{{ end -}}
{{- if not (hasKey $order $max) }}{{ fail (printf "unsupported TLS maximum version %q" $max) }}{{ end -}}
{{- if gt (index $order $min) (index $order $max) }}{{ fail (printf "TLS minimum version %s is greater than maximum version %s" $min $max) }}{{ end -}}
{{- $supportedGroups := list "CurveP256" "P-256" "prime256v1" "secp256r1" "CurveP384" "P-384" "secp384r1" "CurveP521" "P-521" "secp521r1" "X25519" "X25519MLKEM768" "SecP256r1MLKEM768" "SecP384r1MLKEM1024" "MLKEM1024" -}}
{{- $groups := list -}}
{{- range $group := .Values.networking.tlsCurvePreferences -}}
  {{- $name := trim $group -}}
  {{- if not (has $name $supportedGroups) }}{{ fail (printf "unsupported TLS key exchange group %q" $group) }}{{ end -}}
  {{- $groups = append $groups $name -}}
{{- end -}}
{{- $supportedCiphers := list "TLS_AES_128_GCM_SHA256" "TLS_AES_256_GCM_SHA384" "TLS_CHACHA20_POLY1305_SHA256" "TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA" "TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA" "TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA" "TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA" "TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256" "TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384" "TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256" "TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384" "TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256" "TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256" -}}
{{- range $cipher := .Values.networking.tlsCipherSuites }}{{ if not (has $cipher $supportedCiphers) }}{{ fail (printf "unsupported TLS cipher suite %q" $cipher) }}{{ end }}{{ end -}}
{{- include "kubeovn.validateTLSCompatibility" (dict "minimum" (index $order $min) "maximum" (index $order $max)
    "groups" $groups "ciphers" .Values.networking.tlsCipherSuites
    "metricsTLS" $metricsTLS "ovnTLS" $ovnTLS) -}}
{{- end -}}
{{- end -}}

{{- define "kubeovn.validateTLSCompatibility" -}}
{{- if and .ovnTLS (lt .minimum 12) -}}
  {{- fail "OVN database TLS requires a minimum version of TLS 1.2 or newer" -}}
{{- end -}}
{{- if and (lt .maximum 13) .groups (empty (without .groups "X25519MLKEM768" "SecP256r1MLKEM768" "SecP384r1MLKEM1024" "MLKEM1024")) -}}
  {{- fail "the configured TLS key exchange groups require TLS 1.3" -}}
{{- end -}}
{{- $compatible := empty .ciphers -}}
{{- $compatibleRSA := empty .ciphers -}}
{{- range $cipher := .ciphers -}}
  {{- if not (hasPrefix "TLS_ECDHE_" $cipher) -}}
    {{- if $.metricsTLS }}{{ fail (printf "Go secure metrics serving cannot configure TLS 1.3 cipher suite %s" $cipher) }}{{ end -}}
    {{- if eq $.maximum 13 }}{{ $compatible = true }}{{ end -}}
  {{- else if and (le $.minimum 12) (or (ge $.maximum 12) (contains "_CBC_" $cipher)) -}}
    {{- $compatible = true -}}
    {{- if hasPrefix "TLS_ECDHE_RSA_" $cipher }}{{ $compatibleRSA = true }}{{ end -}}
  {{- end -}}
{{- end -}}
{{- if not $compatible }}{{ fail "no configured TLS cipher suite supports the enabled versions" }}{{ end -}}
{{- if and (or .metricsTLS .ovnTLS) (lt .maximum 13) (not $compatibleRSA) -}}
  {{- fail "TLS requires a cipher suite compatible with the RSA serving certificate" -}}
{{- end -}}
{{- end -}}

{{/*
Build hardcodedRequired list for kube-ovn.affinities.nodeAffinity from masterNodesLabels.
Each label gets its own nodeSelectorTerm so multiple labels use OR semantics
(matching the kubeovn.nodeIPs helper which also uses OR).
Uses Exists operator for empty/nil-value labels and In for specific values.
*/}}
{{- define "kubeovn.masterNodeRequired" -}}
{{- $terms := list -}}
{{- range $key, $value := .Values.masterNodesLabels -}}
  {{- if eq ($value | toString) "" -}}
    {{- $terms = append $terms (dict "matchExpressions" (list (dict "key" $key "operator" "Exists"))) -}}
  {{- else -}}
    {{- $terms = append $terms (dict "matchExpressions" (list (dict "key" $key "operator" "In" "values" (list ($value | toString))))) -}}
  {{- end -}}
{{- end -}}
{{- $terms | toYaml -}}
{{- end -}}

{{/*
Number of master nodes
*/}}
{{- define "kubeovn.nodeCount" -}}
  {{- len (split "," ((join "," .Values.masterNodes) | default (include "kubeovn.nodeIPs" .))) }}
{{- end -}}

{{/*
Get IPs of master nodes from values
*/}}
{{- define "kubeovn.masterNodes" -}}
  {{- join "," .Values.masterNodes }}
{{- end -}}

{{/*
Environment variables used by the OVN NB/SB database server TLS setup.
*/}}
{{- define "kubeovn.ovnCentralTLSEnv" -}}
- name: ENABLE_SSL
  value: {{ .Values.networking.enableSsl | quote }}
- name: TLS_MIN_VERSION
  value: {{ .Values.networking.tlsMinVersion | quote }}
- name: TLS_MAX_VERSION
  value: {{ .Values.networking.tlsMaxVersion | quote }}
- name: TLS_CIPHER_SUITES
  value: {{ join "," .Values.networking.tlsCipherSuites | quote }}
- name: TLS_CURVE_PREFERENCES
  value: {{ join "," .Values.networking.tlsCurvePreferences | quote }}
{{- end -}}

{{/*
TLS arguments for kube-ovn components that expose HTTPS endpoints.
*/}}
{{- define "kubeovn.componentTLSArgs" -}}
{{- if .Values.networking.tlsMinVersion }}
- --tls-min-version={{ .Values.networking.tlsMinVersion }}
{{- end }}
{{- if .Values.networking.tlsMaxVersion }}
- --tls-max-version={{ .Values.networking.tlsMaxVersion }}
{{- end }}
{{- if .Values.networking.tlsCipherSuites }}
{{- range .Values.networking.tlsCipherSuites }}
- --tls-cipher-suites={{ . }}
{{- end }}
{{- end }}
{{- if .Values.networking.tlsCurvePreferences }}
- --tls-curve-preferences={{ join "," .Values.networking.tlsCurvePreferences }}
{{- end }}
{{- end -}}

{{- define "kubeovn.centralNamespace" -}}
{{- if .Values.central.hcp.enabled -}}
{{- default .Values.namespace .Values.central.hcp.namespace -}}
{{- else -}}
{{- .Values.namespace -}}
{{- end -}}
{{- end -}}

{{- define "kubeovn.centralReplicas" -}}
{{- if .Values.central.hcp.enabled -}}
{{- .Values.central.hcp.replicas -}}
{{- else -}}
{{- include "kubeovn.nodeCount" . -}}
{{- end -}}
{{- end -}}

{{- define "kubeovn.centralRaftAddresses" -}}
{{- $namespace := include "kubeovn.centralNamespace" . -}}
{{- $addresses := list -}}
{{- range $i := until (int .Values.central.hcp.replicas) -}}
{{- $addresses = append $addresses (printf "ovn-central-%d.ovn-central.%s.svc" $i $namespace) -}}
{{- end -}}
{{- join "," $addresses -}}
{{- end -}}

{{- define "kubeovn.ovnDbAddresses" -}}
{{- include "kubeovn.masterNodes" . | default (include "kubeovn.nodeIPs" .) -}}
{{- end -}}

{{- define "kubeovn.ovnNbAddress" -}}
{{- if not .Values.central.hcp.nbAddress -}}
{{- fail "central.hcp.nbAddress must be set when central.hcp.enabled is true" -}}
{{- end -}}
{{- .Values.central.hcp.nbAddress -}}
{{- end -}}

{{- define "kubeovn.ovnSbAddress" -}}
{{- if not .Values.central.hcp.sbAddress -}}
{{- fail "central.hcp.sbAddress must be set when central.hcp.enabled is true" -}}
{{- end -}}
{{- .Values.central.hcp.sbAddress -}}
{{- end -}}

{{- define "kubeovn.ovs-ovn.updateStrategy" -}}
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
    {{- $.Values.ovsOvn.updateStrategy.type -}}
  {{- end -}}
{{- end -}}


{{- define "kubeovn.runAsUser" -}}
  65534
{{- end -}}

{{- define "kubeovn.imageSpec" -}}
  {{- $root := .root -}}
  {{- $image := .image | default dict -}}
  {{- $address := get $image "registry" | default $root.Values.global.registry.address -}}
  {{- $repository := .defaultRepository | default $root.Values.global.images.kubeovn.repository -}}
  {{- $tag := .defaultTag | default $root.Values.global.images.kubeovn.tag -}}
  {{- $prefix := "" -}}
  {{- if $address -}}
    {{- $prefix = printf "%s/" $address -}}
  {{- end -}}
  {{- dict
      "address" $address
      "prefix" $prefix
      "repository" (get $image "repository" | default $repository)
      "tag" (get $image "tag" | default $tag)
      "pullPolicy" (get $image "pullPolicy" | default $root.Values.image.pullPolicy)
    | toYaml -}}
{{- end -}}

{{/*
Merge hardcoded node affinity expressions with user-provided values.
Usage: include "kube-ovn.affinities.nodeAffinity" (dict "hardcodedPreferred" $hardcodedPreferred "hardcodedRequired" $hardcodedRequired "userPreferred" .Values.component.nodeAffinity.preferredDuringSchedulingIgnoredDuringExecution "userRequired" .Values.component.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution)
*/}}
{{- define "kube-ovn.affinities.nodeAffinity" -}}
{{- $hardcodedPreferred := .hardcodedPreferred | default list -}}
{{- $hardcodedRequired := .hardcodedRequired | default list -}}
{{- $userPreferred := .userPreferred | default list -}}
{{- $userRequired := .userRequired | default list -}}
{{- $mergedPreferred := concat $hardcodedPreferred $userPreferred -}}
{{- $mergedRequired := concat $hardcodedRequired $userRequired -}}
{{- if or $mergedPreferred $mergedRequired -}}
nodeAffinity:
  {{- if $mergedPreferred }}
  preferredDuringSchedulingIgnoredDuringExecution:
    {{- range $mergedPreferred }}
    - preference:
        matchExpressions:
          {{- toYaml .matchExpressions | nindent 10 }}
      weight: {{ .weight | default 100 }}
    {{- end }}
  {{- end }}
  {{- if $mergedRequired }}
  requiredDuringSchedulingIgnoredDuringExecution:
    nodeSelectorTerms:
      {{- range $mergedRequired }}
      - matchExpressions:
          {{- toYaml .matchExpressions | nindent 8 }}
      {{- end }}
  {{- end }}
{{- end -}}
{{- end -}}
