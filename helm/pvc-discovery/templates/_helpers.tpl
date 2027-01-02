{{- define "discovery.image" -}}
docker.io/library/python:3.13-alpine@sha256:2dafa4c95926379dcc636436837cce19e084c7c42cf65f141e011529febca06e
{{- end -}}

{{- define "discovery.script" -}}
{{- $script := required "supply --set-file scanner=helm/pvc-usage/collector.py" .Values.scanner | replace "\r\n" "\n" -}}
{{- $script -}}
{{- end -}}
