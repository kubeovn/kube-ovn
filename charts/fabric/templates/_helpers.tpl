{{- define "fabric.endpoint" -}}
{{- if contains ":" .address -}}[{{ .address }}]:{{ .port }}{{- else -}}{{ .address }}:{{ .port }}{{- end -}}
{{- end -}}

{{- define "fabric.datapathSecurity" -}}
{{- $network := or (eq .name "ovs-vswitchd") (eq .name "ovn-controller") -}}
privileged: false
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
seccompProfile:
  type: RuntimeDefault
runAsGroup: {{ .root.Values.security.datapathGID }}
{{- if or $network (eq .name "prepare-datapath") }}
runAsUser: 0
{{- else }}
runAsNonRoot: true
runAsUser: {{ .root.Values.security.datapathUID }}
{{- end }}
capabilities:
  drop:
    - ALL
{{- if $network }}
  add:
    - NET_ADMIN
{{- if eq .name "ovs-vswitchd" }}
    - NET_RAW
{{- end }}
{{- end }}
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
