{{/*
Expand the name of the chart.
*/}}
{{- define "app.labels" -}}
app: {{ .Release.Name }}
type: {{ .Values.labels.type }}
{{- end }}
