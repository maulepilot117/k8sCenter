{{- define "kc.validate" -}}
{{- if ne .Release.Namespace "kc-access" }}{{ fail "install in namespace kc-access" }}{{ end -}}
{{- if and .Values.guardOnly .Values.agent.enabled }}{{ fail "verify the guard and set guardOnly=false before enabling the agent" }}{{ end -}}
{{- if and .Values.bootstrapOnly (or .Release.IsUpgrade .Values.agent.enabled) }}{{ fail "bootstrapOnly requires template rendering with agent disabled" }}{{ end -}}
{{- if or .Values.clusterScope (not .Values.namespaces) }}{{ fail "pilot requires approved namespaced slots only" }}{{ end -}}
{{- range .Values.namespaces }}
{{- if or (eq . "kc-access") (hasPrefix "kube-" .) }}{{ fail "agent and Kubernetes system namespaces cannot be workload slots" }}{{ end -}}
{{- end }}
{{- end }}

{{- define "kc.metadata" -}}
labels:
  access.k8scenter.io/installation: {{ .Values.installationID | quote }}
  access.k8scenter.io/target: {{ .Values.targetID | quote }}
annotations:
  access.k8scenter.io/generation: {{ .Values.generation | quote }}
{{- end }}

{{- define "kc.agentSubject" -}}
subjects:
  - kind: ServiceAccount
    name: kc-access-agent
    namespace: kc-access
{{- end }}
