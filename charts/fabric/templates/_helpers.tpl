{{- define "fabric.endpoint" -}}
{{- if contains ":" .address -}}[{{ .address }}]:{{ .port }}{{- else -}}{{ .address }}:{{ .port }}{{- end -}}
{{- end -}}

{{- define "fabric.datapathSecurity" -}}
{{- $network := eq . "ovs-vswitchd" -}}
privileged: false
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
seccompProfile:
  type: RuntimeDefault
runAsGroup: 65531
{{- if or $network (eq . "prepare-datapath") }}
runAsUser: 0
{{- else }}
runAsNonRoot: true
runAsUser: 65531
{{- end }}
capabilities:
  drop:
    - ALL
{{- if $network }}
  add:
    - NET_ADMIN
    - NET_RAW
{{- end }}
{{- end -}}

{{- define "fabric.httpProbe" -}}
httpGet:
  host: 127.0.0.1
  port: {{ .port }}
  path: {{ .path }}
  scheme: {{ .scheme | default "HTTP" }}
periodSeconds: {{ .period | default 5 }}
timeoutSeconds: 3
{{- end -}}

{{- define "fabric.daemonProbes" -}}
startupProbe:
  {{- include "fabric.httpProbe" . | nindent 2 }}
  failureThreshold: 60
livenessProbe:
  {{- include "fabric.httpProbe" . | nindent 2 }}
{{- end -}}

{{/* The runtime umask can remove group write from the Unix sockets.
     Set it once before replacing PID 1 with the foreground daemon. */}}
{{- define "fabric.socketDaemon" -}}
command:
  - /bin/sh
  - -ec
  - |
    umask 007
    exec "$@"
  - start-daemon
args:
  - /usr/bin/{{ . }}
{{- end -}}

{{- define "fabric.listenPort" -}}
{{- if eq .listenPort nil -}}
  {{- .port -}}
{{- else -}}
  {{- .listenPort -}}
{{- end -}}
{{- end -}}
