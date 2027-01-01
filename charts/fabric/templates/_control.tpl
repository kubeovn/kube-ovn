{{- define "fabric.control" -}}
{{- $root := .root -}}
{{- $v := $root.Values -}}
{{- $cfg := index $v .role -}}
{{- $name := printf "fabric-%s" .role -}}
{{- $controller := eq .role "controller" -}}
{{- $listenPort := include "fabric.listenPort" $cfg -}}
{{- $bind := dict "address" (default "" $cfg.listenAddress) "port" $listenPort -}}
{{- $container := dict "root" $root "name" .role -}}
apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ $name }}
  namespace: {{ $root.Release.Namespace }}
  {{- include "fabric.metadata" . | nindent 2 }}
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: {{ $name }}
  replicas: {{ $cfg.replicas }}
  minReadySeconds: {{ $cfg.minReadySeconds }}
  revisionHistoryLimit: {{ $cfg.revisionHistoryLimit }}
  progressDeadlineSeconds: {{ $cfg.progressDeadlineSeconds }}
  strategy:
    type: {{ $cfg.strategy.type }}
    {{- if eq $cfg.strategy.type "RollingUpdate" }}
    rollingUpdate:
      {{- toYaml $cfg.strategy.rollingUpdate | nindent 6 }}
    {{- end }}
  template:
    {{- include "fabric.podTemplate" . | nindent 4 }}
      containers:
        - name: {{ .role }}
          {{- include "fabric.container" $container | nindent 10 }}
          command:
            - /fabric
          args:
            - {{ .role }}
            {{- if $controller }}
            - --window={{ $cfg.window }}
            - --health-port={{ $cfg.healthPort }}
            {{- if eq $v.bgp.backend "frr-k8s" }}
            - --frr-namespace={{ $v.bgp.frrNamespace }}
            {{- end }}
            {{- end }}
            - --namespace={{ $root.Release.Namespace }}
            - --bgp-backend={{ $v.bgp.backend }}
            - --bgp-peer-port={{ $v.bgp.peerPort }}
            - --cluster-network-policy={{ $v.clusterNetworkPolicy }}
            - --client-qps={{ $cfg.clientQPS }}
            - --client-burst={{ $cfg.clientBurst }}
            - --listen={{ include "fabric.endpoint" $bind }}
            - --tls-dir=/etc/fabric/tls
          securityContext:
            privileged: false
            runAsNonRoot: true
            runAsUser: {{ $v.security.controlUID }}
            runAsGroup: {{ $v.security.controlGID }}
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop:
                - ALL
              {{- if or (lt (int $listenPort) 1024) (and $controller (lt (int $cfg.healthPort) 1024)) }}
              add:
                - NET_BIND_SERVICE
              {{- end }}
            seccompProfile:
              type: RuntimeDefault
          volumeMounts:
            - name: api
              mountPath: /var/run/secrets/kubernetes.io/serviceaccount
              readOnly: true
            - name: tls
              mountPath: /etc/fabric/tls
              readOnly: true
            {{- include "fabric.extraMounts" $container }}
          {{- if $controller }}
          {{- include "fabric.probes" (dict "root" $root "name" .role "port" $cfg.healthPort "path" "/healthz" "readyPath" "/readyz") | trim | nindent 10 }}
          {{- else }}
          {{- $host := default "" $cfg.listenAddress }}
          {{- if eq $host "0.0.0.0" }}{{ $host = "127.0.0.1" }}{{ end }}
          {{- if eq $host "::" }}{{ $host = "::1" }}{{ end }}
          {{- include "fabric.probes" (dict "root" $root "name" .role "port" $listenPort "path" "/healthz" "readyPath" "/healthz" "scheme" "HTTPS" "host" $host) | trim | nindent 10 }}
          {{- end }}
      volumes:
        - name: api
          projected:
            defaultMode: 0440
            sources:
              - serviceAccountToken:
                  path: token
                  expirationSeconds: {{ $v.api.tokenExpirationSeconds }}
              - configMap:
                  name: {{ $v.api.caConfigMap | quote }}
                  items:
                    - key: {{ $v.api.caKey | quote }}
                      path: ca.crt
        - name: tls
          secret:
            defaultMode: 0440
            secretName: {{ $cfg.tlsSecret | quote }}
            items:
              - key: {{ $cfg.tlsCertKey | quote }}
                path: tls.crt
              - key: {{ $cfg.tlsPrivateKey | quote }}
                path: tls.key
        {{- with $cfg.extraVolumes }}
        {{- toYaml . | nindent 8 }}
        {{- end }}
{{- if $cfg.pdb.enabled }}
---
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: {{ $name }}
  namespace: {{ $root.Release.Namespace }}
  {{- include "fabric.metadata" . | nindent 2 }}
spec:
  {{- if ne $cfg.pdb.maxUnavailable nil }}
  maxUnavailable: {{ $cfg.pdb.maxUnavailable }}
  {{- else }}
  minAvailable: {{ $cfg.pdb.minAvailable }}
  {{- end }}
  {{- with $cfg.pdb.unhealthyPodEvictionPolicy }}
  unhealthyPodEvictionPolicy: {{ . }}
  {{- end }}
  selector:
    matchLabels:
      app.kubernetes.io/name: {{ $name }}
{{- end }}
{{- end -}}
