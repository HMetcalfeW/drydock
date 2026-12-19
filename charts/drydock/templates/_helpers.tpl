{{/*
The ModelConfigs point here. agentgateway names the data-plane Service after the Gateway.
*/}}
{{- define "drydock.gatewayURL" -}}
http://inference-gateway.{{ .Release.Namespace }}.svc.cluster.local:8080/v1
{{- end }}

{{/*
"true" when at least one model is served by a provider of type mock. A provider that is not declared
counts as not mock; drydock.validate reports it. A model set to null is removed and counts for nothing.
*/}}
{{- define "drydock.usesMock" -}}
{{- $found := false -}}
{{- range $name, $model := .Values.models -}}
{{- if and (not (kindIs "invalid" $model)) (eq (dig $model.provider "type" "" $.Values.providers) "mock") -}}
{{- $found = true -}}
{{- end -}}
{{- end -}}
{{- $found -}}
{{- end }}

{{/*
"true" when at least one model that is not null has api: decisions. Such a model attaches only to the
gateway's decisions listener, which renders only then.
*/}}
{{- define "drydock.usesDecisions" -}}
{{- $found := false -}}
{{- range $name, $model := .Values.models -}}
{{- if and (not (kindIs "invalid" $model)) (eq (dig "api" "" $model) "decisions") -}}
{{- $found = true -}}
{{- end -}}
{{- end -}}
{{- $found -}}
{{- end }}

{{/*
The six field assignments every request to an OpenRouter model leaves the gateway with, for a context
of {slug, hosts}: the model slug, the fixed routing object, and an empty value for the four keys a caller
must not set. The gateway writes all four keys into every outgoing body and the CRD offers no way to
remove a key, so each key carries a value: null for models, route and preset, and an empty list for
plugins, because OpenRouter refuses "plugins": null with a 400. The same list goes under transformations
(before format conversion) and finalTransformations (after it), because the gateway also accepts Anthropic
Messages and OpenAI Responses requests and the CRD does not say which list sees a field set on a body
that is then converted. drydock.validate has checked slug and hosts by the time the render is used, so
nothing here can close a CEL string literal.
*/}}
{{- define "drydock.openrouterFields" -}}
{{- /* A hosts value that is not a list renders nothing here; drydock.validate refuses it. */ -}}
{{- $hosts := ternary .hosts (list) (kindIs "slice" .hosts) -}}
- field: model
  expression: '"{{ .slug }}"'
- field: provider
  expression: '{"only":[{{ range $i, $host := $hosts }}{{ if $i }},{{ end }}"{{ $host }}"{{ end }}],"allow_fallbacks":false,"data_collection":"deny","zdr":true}'
- field: models
  expression: 'null'
- field: route
  expression: 'null'
- field: plugins
  expression: '[]'
- field: preset
  expression: 'null'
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
{{- /* A model set to null is removed: Helm keeps a null for a key the chart does not default, so every loop over models skips it. */ -}}
{{- range $name, $model := .Values.models -}}
{{- if not (kindIs "invalid" $model) -}}
{{- if not (hasKey $.Values.providers $model.provider) -}}
{{- fail (printf "models.%s.provider: %q is not declared under providers" $name $model.provider) -}}
{{- end -}}
{{- /* A decision model is served by the mock or by OpenRouter; no other provider type has a decisions endpoint. */ -}}
{{- if and (eq (dig "api" "" $model) "decisions") (not (has (dig $model.provider "type" "" $.Values.providers) (list "mock" "openrouter"))) -}}
{{- fail (printf "models.%s.api: decisions needs a provider of type mock or openrouter" $name) -}}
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
{{- if eq (dig $model.provider "type" "" $.Values.providers) "openrouter" -}}
{{- $provider := get $.Values.providers $model.provider -}}
{{- $slug := toString (dig "modelIds" $name "" $provider) -}}
{{- if not $slug -}}
{{- fail (printf "models.%s: provider %q has no modelIds entry for it; add its OpenRouter model slug (docs/openrouter.md)" $name $model.provider) -}}
{{- end -}}
{{- /* The slug and every host are placed inside CEL string literals, so the schema's rules are enforced again. Messages never echo a value. */ -}}
{{- if or (gt (len $slug) 128) (not (regexMatch `^[a-z0-9][a-z0-9-]*/[a-z0-9][a-z0-9._-]*$` $slug)) -}}
{{- fail (printf "providers.%s.modelIds.%s: not a valid OpenRouter model slug" $model.provider $name) -}}
{{- end -}}
{{- $hosts := $provider.hosts -}}
{{- if or (not (kindIs "slice" $hosts)) (lt (len $hosts) 1) (gt (len $hosts) 32) -}}
{{- fail (printf "providers.%s.hosts: must list 1 to 32 OpenRouter provider slugs or endpoint tags" $model.provider) -}}
{{- end -}}
{{- range $hosts -}}
{{- if or (not (kindIs "string" .)) (gt (len .) 64) (not (regexMatch `^[a-z0-9][a-z0-9-]*(/[a-z0-9][a-z0-9.-]*)*$` .)) -}}
{{- fail (printf "providers.%s.hosts: must list 1 to 32 OpenRouter provider slugs or endpoint tags" $model.provider) -}}
{{- end -}}
{{- end -}}
{{- /* The schema's uniqueItems rule again: a repeated host is a mistake the routing object would carry silently. Every item is a string here, so uniq compares them whole. */ -}}
{{- if ne (len (uniq $hosts)) (len $hosts) -}}
{{- fail (printf "providers.%s.hosts: must not list a host more than once" $model.provider) -}}
{{- end -}}
{{- /* baseURL exists only so the end-to-end test can point the provider at the in-cluster mock; any other value would send the key elsewhere. */ -}}
{{- if and $provider.baseURL (ne (toString $provider.baseURL) (printf "http://mock-llm.%s.svc.cluster.local:8080/api/v1" $.Release.Namespace)) -}}
{{- fail (printf "providers.%s.baseURL: an openrouter provider accepts only the in-cluster mock endpoint" $model.provider) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- range $name, $agent := .Values.agents -}}
{{- range $agent.models -}}
{{- if or (not (hasKey $.Values.models .use)) (kindIs "invalid" (get $.Values.models .use)) -}}
{{- fail (printf "agents.%s.models: %q is not declared under models" $name .use) -}}
{{- end -}}
{{- if eq (dig "api" "" (get $.Values.models .use)) "decisions" -}}
{{- fail (printf "agents.%s.models: %q is a decision model; an agent needs a chat model" $name .use) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- /* The orchestration filter asks this model for advice; a null, a chat model or an undeclared name has nothing to ask. */ -}}
{{- $decisionModel := .Values.orchestration.decisionModel -}}
{{- if not (kindIs "invalid" $decisionModel) -}}
{{- $target := get .Values.models (toString $decisionModel) -}}
{{- if or (not (kindIs "map" $target)) (ne (dig "api" "" $target) "decisions") -}}
{{- fail (printf "orchestration.decisionModel: %q is not a declared decision model" (toString $decisionModel)) -}}
{{- end -}}
{{- end -}}
{{- end }}
