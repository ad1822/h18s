{{- define "app.labels" -}}
app: {{ .Release.Name }}
type: {{ .Values.labels.type }}
{{- end }}

{{- define "annotation.default-container" -}}
annotations:
  kubectl.kubernetes.io/default-container: app
{{- end }}
