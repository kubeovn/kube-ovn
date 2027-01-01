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

{{- define "fabric.daemonProbe" -}}
exec:
  command:
    - /usr/bin/ovs-appctl
    - -t
    - {{ . | quote }}
    - version
periodSeconds: 5
timeoutSeconds: 3
{{- end -}}

{{- define "fabric.listenPort" -}}
{{- if eq .listenPort nil -}}
  {{- .port -}}
{{- else -}}
  {{- .listenPort -}}
{{- end -}}
{{- end -}}
