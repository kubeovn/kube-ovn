{{- define "fabric.endpoint" -}}
{{- if contains ":" .address -}}[{{ .address }}]:{{ .port }}{{- else -}}{{ .address }}:{{ .port }}{{- end -}}
{{- end -}}

{{- define "fabric.listenPort" -}}
{{- if eq .listenPort nil -}}
  {{- .port -}}
{{- else -}}
  {{- .listenPort -}}
{{- end -}}
{{- end -}}
