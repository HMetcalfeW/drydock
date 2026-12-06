{{/*
The ModelConfigs point here. agentgateway names the data-plane Service after the Gateway.
*/}}
{{- define "drydock.gatewayURL" -}}
http://inference-gateway.{{ .Release.Namespace }}.svc.cluster.local:8080/v1
{{- end }}

{{/*
"true" when at least one model is served by a provider of type mock. A provider that is not declared
counts as not mock; drydock.validate reports it.
*/}}
{{- define "drydock.usesMock" -}}
{{- $found := false -}}
{{- range $name, $model := .Values.models -}}
{{- if eq (dig $model.provider "type" "" $.Values.providers) "mock" -}}
{{- $found = true -}}
{{- end -}}
{{- end -}}
{{- $found -}}
{{- end }}

{{/*
The two cross-references a JSON Schema cannot express. Included once, from inference/gateway.yaml,
which always renders.
*/}}
{{- define "drydock.validate" -}}
{{- range $name, $model := .Values.models -}}
{{- if not (hasKey $.Values.providers $model.provider) -}}
{{- fail (printf "models.%s.provider: %q is not declared under providers" $name $model.provider) -}}
{{- end -}}
{{- end -}}
{{- range $name, $agent := .Values.agents -}}
{{- range $agent.models -}}
{{- if not (hasKey $.Values.models .use) -}}
{{- fail (printf "agents.%s.models: %q is not declared under models" $name .use) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end }}
