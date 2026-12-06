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
The checks a JSON Schema cannot express, plus the schema's image rule again so that
--skip-schema-validation cannot render an unpinned subscription image. Included once, from
inference/gateway.yaml, which always renders.
*/}}
{{- define "drydock.validate" -}}
{{- if .Values.subscription.enabled -}}
{{- $image := toString (default "" .Values.subscription.image) -}}
{{- if not (regexMatch "^[^\\s@]+@sha256:[a-f0-9]{64}$" $image) -}}
{{- fail (printf "subscription.image: %q must be a reference pinned by sha256 digest" $image) -}}
{{- end -}}
{{- end -}}
{{- /* The subscription objects have fixed names; a user object of the same kind and name would be rendered twice. */ -}}
{{- if hasKey .Values.models "claude-subscription" -}}
{{- fail "models.claude-subscription: the name is reserved for the subscription ModelConfig" -}}
{{- end -}}
{{- if hasKey .Values.agents "subscription-probe" -}}
{{- fail "agents.subscription-probe: the name is reserved for the subscription Agent" -}}
{{- end -}}
{{- range $name, $model := .Values.models -}}
{{- if not (hasKey $.Values.providers $model.provider) -}}
{{- fail (printf "models.%s.provider: %q is not declared under providers" $name $model.provider) -}}
{{- end -}}
{{- if eq (dig $model.provider "type" "" $.Values.providers) "bedrock" -}}
{{- $provider := get $.Values.providers $model.provider -}}
{{- $id := toString (dig "modelIds" $name "" $provider) -}}
{{- if not $id -}}
{{- fail (printf "models.%s: provider %q has no modelIds entry for it; add one to the private values file (docs/bedrock.md)" $name $model.provider) -}}
{{- end -}}
{{- /* The ID is placed inside a CEL string literal, so the schema's character rule is enforced again. */ -}}
{{- if not (regexMatch "^[A-Za-z0-9._:/-]+$" $id) -}}
{{- fail (printf "providers.%s.modelIds.%s: not a valid Bedrock model or inference-profile ID" $model.provider $name) -}}
{{- end -}}
{{- /* A baseURL with userinfo, a query or a fragment could carry a credential into the rendered model and the release record. The message never echoes it. */ -}}
{{- if and $provider.baseURL (not (regexMatch `^https?://[^\s"\\@?#]+$` (toString $provider.baseURL))) -}}
{{- fail (printf "providers.%s.baseURL: must be an http or https URL with no user information, query or fragment" $model.provider) -}}
{{- end -}}
{{- if not (regexMatch "^[a-z0-9-]{1,63}$" (toString (default "" $provider.region))) -}}
{{- fail (printf "providers.%s.region: not a valid AWS Region name" $model.provider) -}}
{{- end -}}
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
