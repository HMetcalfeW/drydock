{{/*
The ModelConfigs point here. agentgateway names the data-plane Service after the Gateway.
*/}}
{{- define "drydock.gatewayURL" -}}
{{ include "drydock.gatewayOrigin" . }}/v1
{{- end }}

{{/*
The inference gateway with no path. A build agent's ModelConfig names it: its Claude Code adds /v1/messages
itself, and the origin is the audience of the identity token it sends.
*/}}
{{- define "drydock.gatewayOrigin" -}}
http://inference-gateway.{{ .Release.Namespace }}.svc.cluster.local:8080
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
The image of the mock model server: mock.image, or with no such key the image make image-load puts into
kind. drydock.validate holds it to that image or to a reference pinned by digest.
*/}}
{{- define "drydock.mockImage" -}}
{{- $mock := .Values.mock | default dict -}}
{{- if hasKey $mock "image" -}}
{{- toString $mock.image -}}
{{- else -}}
drydock/mock-llm:dev
{{- end -}}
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
The overlay on the pinned agentgateway's model catalog, as JSON, or nothing when no model needs one.

The gateway turns reasoning_effort into adaptive thinking only for an upstream model id that its catalog
tags adaptive_thinking. For any other id it sends thinking: enabled with a token budget, which the models
in $shipped refuse with a 400. On Bedrock the tags also decide what it does with a client's thinking: disabled,
which it drops for always_on_thinking and sends as between_tools for between_tools_thinking. So $shipped gives
each name the thinking tags that the built-in catalog gives that model. They restate the pinned catalog's: check
them, and $untagged, on a bump (AGENTS.md, "Versions"). $untagged lists the names that catalog lacks under every
id: drop one once it has it. It is empty while the catalog has them all, and then only a bedrock model can need
an entry.

An entry is keyed by the id the gateway sends upstream: the name itself for anthropic, the provider's modelIds
value for bedrock. The gateway looks that id up whole and then by the part after its last dot. Neither finds an
application inference profile's ARN, or an id with a suffix the catalog lacks. So a bedrock model gets an entry
when its id contains a name in $shipped, under any key (a variant), with that name's tags. An ARN that names no
Claude model, such as an application inference profile's, gets one when its key is in $shipped, with the key's
tags. An entry the catalog has already changes nothing. An id that names another Claude model gets none, because
an older one needs the budget; the exception is a key in $untagged, whose id always gets one. No other provider
type turns a request into Messages thinking.
*/}}
{{- define "drydock.modelCatalog" -}}
{{- $untagged := list -}}
{{- $shipped := dict "claude-opus-5-6" (list "adaptive_thinking" "always_on_thinking") "claude-sonnet-5-5" (list "adaptive_thinking" "between_tools_thinking") "claude-haiku-5-5" (list "adaptive_thinking") -}}
{{- $providers := dict -}}
{{- range $name, $model := .Values.models -}}
{{- if kindIs "map" $model -}}
{{- $provider := toString (default "" $model.provider) -}}
{{- $type := dig $provider "type" "" $.Values.providers -}}
{{- $catalog := get (dict "anthropic" "anthropic" "bedrock" "aws.bedrock") $type -}}
{{- if $catalog -}}
{{- $id := $name -}}
{{- $lacks := has $name $untagged -}}
{{- $tags := get $shipped $name -}}
{{- if eq $type "bedrock" -}}
{{- $id = toString (dig $provider "modelIds" $name "" $.Values.providers) -}}
{{- $lacks = or $lacks (and (hasKey $shipped $name) (hasPrefix "arn:" $id) (not (contains "anthropic.claude" $id))) -}}
{{- range $known, $knownTags := $shipped -}}
{{- if contains $known $id -}}
{{- $lacks = true -}}
{{- $tags = $knownTags -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if $lacks -}}
{{- if not (hasKey $providers $catalog) -}}
{{- $_ := set $providers $catalog (dict "models" (dict)) -}}
{{- end -}}
{{- $_ := set (get (get $providers $catalog) "models") $id (dict "tags" $tags) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if $providers -}}
{{- dict "providers" $providers | toJson -}}
{{- end -}}
{{- end }}

{{/*
The field assignments every request to an OpenRouter model leaves the gateway with, for a context
of {slug, hosts, maxEffort}: six that every such model carries, and a seventh, reasoning, only when
maxEffort is true, which it is for the <model>.max object that exists while an agent sets that level:
kagent's ModelConfig cannot carry max, and OpenRouter documents it in the reasoning object. The six are
the model slug, the fixed routing object, and an empty value for the four keys a caller must not set.
The gateway writes all four keys into every outgoing body and the CRD offers no way to
remove a key, so each key carries a value: null for models, route and preset, and an empty list for
plugins, because OpenRouter refuses "plugins": null with a 400. The same list goes under transformations
(before format conversion) and finalTransformations (after it), because the gateway also accepts Anthropic
Messages and OpenAI Responses requests and the CRD does not say which list sees a field set on a body
that is then converted. drydock.validate has checked slug and hosts by the time the render is used, so
nothing here can close a CEL string literal. allow_fallbacks lets OpenRouter try another host when one
refuses a request. It stays inside only, so the host list is the limit, and data_collection and zdr apply to
every host it tries.
*/}}
{{- define "drydock.openrouterFields" -}}
{{- /* A hosts value that is not a list renders nothing here; drydock.validate refuses it. */ -}}
{{- $hosts := ternary .hosts (list) (kindIs "slice" .hosts) -}}
- field: model
  expression: '"{{ .slug }}"'
- field: provider
  expression: '{"only":[{{ range $i, $host := $hosts }}{{ if $i }},{{ end }}"{{ $host }}"{{ end }}],"allow_fallbacks":true,"data_collection":"deny","zdr":true}'
- field: models
  expression: 'null'
- field: route
  expression: 'null'
- field: plugins
  expression: '[]'
- field: preset
  expression: 'null'
{{- if .maxEffort }}
- field: reasoning
  expression: '{"effort":"max"}'
{{- end }}
{{- end }}

{{/*
The ModelConfig an agent's AgentTemplate names: <model>, or <model>.<level> when the agent sets
reasoningEffort on its model. A model key is a DNS label, so no key can hold the dot.
*/}}
{{- define "drydock.agentModelConfig" -}}
{{- $binding := index .models 0 -}}
{{- $binding.use -}}
{{- with $binding.reasoningEffort -}}.{{ . }}{{- end -}}
{{- end }}

{{/*
JSON list of the levels an agent lists in allowedEfforts, in the order written: the levels a caller may
choose for a repository run. Each is an AgentTemplate "<agent>.<level>". Read it with fromJsonArray.
drydock.validate refuses a bad value, and may run after this: anything that is not a string is left out.
*/}}
{{- define "drydock.allowedEfforts" -}}
{{- $levels := list -}}
{{- if and (kindIs "map" .) (kindIs "slice" .models) -}}
{{- $binding := index .models 0 -}}
{{- if kindIs "slice" $binding.allowedEfforts -}}
{{- range $binding.allowedEfforts -}}
{{- if kindIs "string" . -}}
{{- $levels = append $levels . -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- toJson $levels -}}
{{- end }}

{{/*
JSON of {"<model>.<level>": {"model": ..., "level": ...}}, one entry for each distinct pair the agents set
or allow, however many agents share it. Read it with fromJson; range visits the keys in order. drydock.validate
refuses a bad value, and may run after this: anything that is not a string is left out here.
*/}}
{{- define "drydock.agentLevels" -}}
{{- $pairs := dict -}}
{{- range $_, $agent := .Values.agents -}}
{{- if and (kindIs "map" $agent) (kindIs "slice" $agent.models) -}}
{{- $binding := index $agent.models 0 -}}
{{- if and (kindIs "string" $binding.reasoningEffort) $binding.reasoningEffort -}}
{{- $_ := set $pairs (include "drydock.agentModelConfig" $agent) (dict "model" $binding.use "level" $binding.reasoningEffort) -}}
{{- end -}}
{{- range include "drydock.allowedEfforts" $agent | fromJsonArray -}}
{{- $_ := set $pairs (printf "%s.%s" $binding.use .) (dict "model" $binding.use "level" .) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- toJson $pairs -}}
{{- end }}

{{/*
JSON list of the agents that take a repository (agents.<name>.workspace: true), sorted: range visits the keys
of a map in order. Only the boolean true counts, so a value that a skipped schema lets through takes none.
*/}}
{{- define "drydock.workspaceAgents" -}}
{{- $names := list -}}
{{- range $name, $agent := .Values.agents -}}
{{- if and (kindIs "map" $agent) (kindIs "bool" $agent.workspace) -}}
{{- if $agent.workspace -}}
{{- $names = append $names $name -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- toJson $names -}}
{{- end }}

{{/*
JSON list of the AgentTemplates a per-request Agent may reference, sorted: for each of drydock.workspaceAgents
its own, and "<agent>.<level>" for each level of its allowedEfforts. "[]" when there is none.
*/}}
{{- define "drydock.workspaceTemplates" -}}
{{- $templates := list -}}
{{- range $name := include "drydock.workspaceAgents" . | fromJsonArray -}}
{{- $templates = append $templates $name -}}
{{- range include "drydock.allowedEfforts" (get $.Values.agents $name) | fromJsonArray -}}
{{- $templates = append $templates (printf "%s.%s" $name .) -}}
{{- end -}}
{{- end -}}
{{- toJson (sortAlpha $templates) -}}
{{- end }}

{{/*
JSON list of the agents declared with harness: build, sorted. Each has one AgentTemplate, of its own name,
because a build agent takes no reasoning level. "[]" when there is none.
*/}}
{{- define "drydock.buildAgents" -}}
{{- $names := list -}}
{{- range $name, $agent := .Values.agents -}}
{{- if and (kindIs "map" $agent) (eq (toString $agent.harness) "build") -}}
{{- $names = append $names $name -}}
{{- end -}}
{{- end -}}
{{- toJson $names -}}
{{- end }}

{{/*
JSON list of the agents a caller may invoke through the orchestration gateway: the names of
orchestration.allowedAgents in the order written, then every agent the values declare that the list does not
hold, sorted (range visits the keys of a map in order). An agent set to null is removed and counts for
nothing. subscription-probe is not a key of agents, so only the list admits it. Read it with fromJsonArray.
drydock.validate checks how many there are.
*/}}
{{- define "drydock.callableAgents" -}}
{{- $names := list -}}
{{- range .Values.orchestration.allowedAgents -}}
{{- $names = append $names . -}}
{{- end -}}
{{- range $name, $agent := .Values.agents -}}
{{- if and (not (kindIs "invalid" $agent)) (not (has $name $names)) -}}
{{- $names = append $names $name -}}
{{- end -}}
{{- end -}}
{{- toJson $names -}}
{{- end }}

{{/*
The listed private repositories (orchestration.privateRepositories) as the object the filter and the
per-request policy both read, {"https://github.com/<owner>/<repo>": "<secretName>"}, sorted by URL; "{}" when
none is listed. It is JSON for the filter and a CEL map literal for the policy.
*/}}
{{- define "drydock.privateRepositories" -}}
{{- $repositories := dict -}}
{{- range $name, $entry := .Values.orchestration.privateRepositories -}}
{{- /* drydock.validate refuses any other entry, with its own message. */ -}}
{{- if kindIs "map" $entry -}}
{{- $_ := set $repositories (printf "https://github.com/%s" $name) $entry.secretName -}}
{{- end -}}
{{- end -}}
{{- toJson $repositories -}}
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
{{- if .Values.build.enabled -}}
{{- $image := toString (default "" .Values.build.image) -}}
{{- if not (regexMatch "^[^\\s@]+@sha256:[a-f0-9]{64}$" $image) -}}
{{- fail (printf "build.image: %q must be a reference pinned by sha256 digest" $image) -}}
{{- end -}}
{{- end -}}
{{- /* The schema's image rule for the mock again, only while the mock is served. */ -}}
{{- if eq (include "drydock.usesMock" .) "true" -}}
{{- $image := include "drydock.mockImage" . -}}
{{- if not (regexMatch "^(drydock/mock-llm:dev|[a-z0-9][a-z0-9._:/-]*@sha256:[a-f0-9]{64})$" $image) -}}
{{- fail (printf "mock.image: %q must be drydock/mock-llm:dev or a reference pinned by sha256 digest" $image) -}}
{{- end -}}
{{- end -}}
{{- /* The subscription objects have fixed names; a user object of the same kind and name would be rendered twice. */ -}}
{{- if hasKey .Values.models "claude-subscription" -}}
{{- fail "models.claude-subscription: the name is reserved for the subscription ModelConfig" -}}
{{- end -}}
{{- if hasKey .Values.agents "subscription-probe" -}}
{{- fail "agents.subscription-probe: the name is reserved for the subscription Agent" -}}
{{- end -}}
{{- /* The selfhosted rules hold for every declared provider, as the schema's do, so a skipped schema cannot let one through: modelIds lands in a CEL string literal and baseURL receives the prompt and the key. Messages name the key and never echo the value. */ -}}
{{- range $name, $provider := .Values.providers -}}
{{- if kindIs "map" $provider -}}
{{- if ne (toString $provider.type) "selfhosted" -}}
{{- if hasKey $provider "allowPlainHTTP" -}}
{{- fail (printf "providers.%s.allowPlainHTTP: only a selfhosted provider takes it" $name) -}}
{{- end -}}
{{- else -}}
{{- range list "region" "hosts" -}}
{{- if hasKey $provider . -}}
{{- fail (printf "providers.%s.%s: a selfhosted provider does not take it" $name .) -}}
{{- end -}}
{{- end -}}
{{- range $key, $_ := $provider -}}
{{- if not (has $key (list "type" "baseURL" "allowPlainHTTP" "modelIds" "secretRef")) -}}
{{- fail (printf "providers.%s: a selfhosted provider takes only type, baseURL, allowPlainHTTP, modelIds and secretRef" $name) -}}
{{- end -}}
{{- end -}}
{{- if and (hasKey $provider "allowPlainHTTP") (not (kindIs "bool" $provider.allowPlainHTTP)) -}}
{{- fail (printf "providers.%s.allowPlainHTTP: must be true or false" $name) -}}
{{- end -}}
{{- $url := "" -}}
{{- if kindIs "string" $provider.baseURL -}}
{{- $url = $provider.baseURL -}}
{{- end -}}
{{- if or (gt (len $url) 512) (not (regexMatch `^https?://[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)+(:([1-9][0-9]{0,3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5]))?(/[A-Za-z0-9_-][A-Za-z0-9._-]*)*/v1$` $url)) -}}
{{- fail (printf "providers.%s.baseURL: a selfhosted provider needs an http or https URL of at most 512 characters that ends in /v1, with a lowercase host that holds a dot, a port of at most 65535 and no user information, query or fragment" $name) -}}
{{- end -}}
{{- if and (hasPrefix "http://" $url) (not (and (kindIs "bool" $provider.allowPlainHTTP) $provider.allowPlainHTTP)) -}}
{{- fail (printf "providers.%s.allowPlainHTTP: must be true for an http baseURL, which sends the prompt and any key unencrypted" $name) -}}
{{- end -}}
{{- /* These guard against mistakes, not against the operator: an address gets past the Service rule. The one URL let through is the release's own mock, which CI uses. */ -}}
{{- $host := regexReplaceAll `^https?://([^/:]+).*$` $url "${1}" -}}
{{- /* One or more labels before the namespace: a Service, a headless Service's pod, or a pod address. */ -}}
{{- $reserved := printf `^([^.]+\.)+(kagent|ate-system|agentgateway-system|kube-system|%s)(\.(svc|pod)(\.cluster\.local)?)?$` $.Release.Namespace -}}
{{- if and (regexMatch $reserved $host) (ne $url (printf "http://mock-llm.%s.svc.cluster.local:8080/v1" $.Release.Namespace)) -}}
{{- fail (printf "providers.%s.baseURL: must not name a Service or pod in kagent, ate-system, agentgateway-system, kube-system or the release namespace" $name) -}}
{{- end -}}
{{- /* OpenRouter through this type would skip the zero-retention routing its own type sets. */ -}}
{{- if regexMatch `(^|\.)openrouter\.ai$` $host -}}
{{- fail (printf "providers.%s.baseURL: must not be OpenRouter; use a provider of type openrouter" $name) -}}
{{- end -}}
{{- if or (hasSuffix ".localhost" $host) (regexMatch `^(0|127|169\.254)(\.[0-9]+)+$` $host) -}}
{{- fail (printf "providers.%s.baseURL: must not be a loopback or link-local address" $name) -}}
{{- end -}}
{{- if not (and (kindIs "map" $provider.modelIds) $provider.modelIds) -}}
{{- fail (printf "providers.%s.modelIds: a selfhosted provider needs, for each model, the name its server uses" $name) -}}
{{- end -}}
{{- range $key, $id := $provider.modelIds -}}
{{- if or (gt (len $key) 63) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" $key)) -}}
{{- fail (printf "providers.%s.modelIds: each key must be a drydock model name" $name) -}}
{{- end -}}
{{- if or (not (kindIs "string" $id)) (not (regexMatch "^[A-Za-z0-9._:/-]+$" (toString $id))) -}}
{{- fail (printf "providers.%s.modelIds.%s: not a valid model name" $name $key) -}}
{{- end -}}
{{- /* A signed-in Ollama serves a cloud model by sending the prompt to Ollama's cloud. */ -}}
{{- if regexMatch "(?i)[:-]cloud$" $id -}}
{{- fail (printf "providers.%s.modelIds.%s: a name ending in :cloud or -cloud is a cloud model, not one your server runs" $name $key) -}}
{{- end -}}
{{- end -}}
{{- if hasKey $provider "secretRef" -}}
{{- $ref := $provider.secretRef -}}
{{- $secret := "" -}}
{{- if and (kindIs "map" $ref) (kindIs "string" $ref.name) -}}
{{- $secret = $ref.name -}}
{{- end -}}
{{- if or (gt (len $secret) 253) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" $secret)) -}}
{{- fail (printf "providers.%s.secretRef.name: must be the name of a Secret" $name) -}}
{{- end -}}
{{- /*
A selfhosted server receives the key of the Secret it names, so it must not name one that holds another
provider's key. Helm merges maps, so a file that changes a shipped provider to selfhosted keeps its secretRef.
drydock's own names are the secretRef.name of each file in profiles/ that has one; hack/profile.sh passes the
same names to profiles/secrets/k8s/put-secret.sh and put-aws-secret.sh, which write those Secrets. They are
refused whatever the other providers are, because switching a selection never deletes a Secret.
*/ -}}
{{- if has $secret (list "anthropic-api-key" "openrouter-api-key" "bedrock-credentials") -}}
{{- fail (printf "providers.%s.secretRef.name: names a Secret of drydock's own provider keys; create a Secret of its own for your server. If your files set no secretRef, a profile file set it: give your server a provider with a new name" $name) -}}
{{- end -}}
{{- range $other, $spec := $.Values.providers -}}
{{- if and (kindIs "map" $spec) (ne (toString $spec.type) "selfhosted") (kindIs "map" $spec.secretRef) -}}
{{- if eq (toString $spec.secretRef.name) $secret -}}
{{- fail (printf "providers.%s.secretRef.name: providers.%s, of another type, names the same Secret; create a Secret of its own for your server. If your files set no secretRef, an earlier file set it: give your server a provider with a new name" $name $other) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if ne (len $ref) 1 -}}
{{- fail (printf "providers.%s.secretRef: takes only name" $name) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- /* A model set to null is removed: Helm keeps a null for a key the chart does not default, so every loop over models skips it. */ -}}
{{- range $name, $model := .Values.models -}}
{{- if not (kindIs "invalid" $model) -}}
{{- if hasSuffix ".build" $name -}}
{{- fail (printf "models.%s: the name is reserved for a build agent's ModelConfig" $name) -}}
{{- end -}}
{{- if not (hasKey $.Values.providers $model.provider) -}}
{{- fail (printf "models.%s.provider: %q is not declared under providers" $name $model.provider) -}}
{{- end -}}
{{- /* reasoningEffort is rendered into a ModelConfig, so the schema's list is enforced again: a skipped schema must not let a string into the YAML. sprig get returns "" for a missing key, hence hasKey. Messages never echo the value. */ -}}
{{- if and (hasKey $model "reasoningEffort") (not (kindIs "invalid" $model.reasoningEffort)) -}}
{{- if eq (dig "api" "" $model) "decisions" -}}
{{- fail (printf "models.%s.reasoningEffort: a decision model has no ModelConfig to carry it; set it on a chat model" $name) -}}
{{- end -}}
{{- $efforts := list "none" "minimal" "low" "medium" "high" "xhigh" -}}
{{- if not (and (kindIs "string" $model.reasoningEffort) (has $model.reasoningEffort $efforts)) -}}
{{- fail (printf "models.%s.reasoningEffort: must be one of %s" $name (join ", " $efforts)) -}}
{{- end -}}
{{- end -}}
{{- /* maxOutputTokens is rendered into a ModelConfig too, so the schema's type and range are enforced again. */ -}}
{{- if and (hasKey $model "maxOutputTokens") (not (kindIs "invalid" $model.maxOutputTokens)) -}}
{{- if eq (dig "api" "" $model) "decisions" -}}
{{- fail (printf "models.%s.maxOutputTokens: a decision model has no ModelConfig to carry it; set it on a chat model" $name) -}}
{{- end -}}
{{- $limit := $model.maxOutputTokens -}}
{{- if not (and (or (kindIs "float64" $limit) (kindIs "int64" $limit)) (eq (float64 $limit) (floor $limit)) (ge (float64 $limit) 1024.0) (le (float64 $limit) 128000.0)) -}}
{{- fail (printf "models.%s.maxOutputTokens: must be an integer from 1024 to 128000" $name) -}}
{{- end -}}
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
{{- /* The gateway sends the prompt and the session token to baseURL, so plain http is for the in-cluster mock only. */ -}}
{{- if and $provider.baseURL (not (hasPrefix "https://" (toString $provider.baseURL))) (ne (toString $provider.baseURL) (printf "http://mock-llm.%s.svc.cluster.local:8080" $.Release.Namespace)) -}}
{{- fail (printf "providers.%s.baseURL: a bedrock provider accepts an https URL or the in-cluster mock endpoint" $model.provider) -}}
{{- end -}}
{{- if not (regexMatch "^[a-z0-9-]{1,63}$" (toString (default "" $provider.region))) -}}
{{- fail (printf "providers.%s.region: not a valid AWS Region name" $model.provider) -}}
{{- end -}}
{{- end -}}
{{- /* The provider's own rules are checked above; each model on it also needs its entry. */ -}}
{{- if eq (dig $model.provider "type" "" $.Values.providers) "selfhosted" -}}
{{- if not (dig "modelIds" $name "" (get $.Values.providers $model.provider)) -}}
{{- fail (printf "models.%s: provider %q has no modelIds entry for it; add the name its server uses" $name $model.provider) -}}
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
{{- /* The level names a ModelConfig and is placed in it, so the schema's list is enforced again. kagent's levels, and max, which the gateway sets. Messages never echo the value. */ -}}
{{- if and (hasKey . "reasoningEffort") (not (kindIs "invalid" .reasoningEffort)) -}}
{{- $levels := list "none" "minimal" "low" "medium" "high" "xhigh" "max" -}}
{{- if not (and (kindIs "string" .reasoningEffort) (has .reasoningEffort $levels)) -}}
{{- fail (printf "agents.%s.models: reasoningEffort must be one of %s" $name (join ", " $levels)) -}}
{{- end -}}
{{- if and (eq .reasoningEffort "max") (ne (dig "type" "" (get $.Values.providers (get $.Values.models .use).provider)) "openrouter") -}}
{{- fail (printf "agents.%s.models: reasoningEffort max is set by the gateway, and only for an OpenRouter model" $name) -}}
{{- end -}}
{{- end -}}
{{- /* Each allowed level names an AgentTemplate, a ModelConfig and a place in the admission list, so the schema's rules are enforced again. Messages never echo a value. */ -}}
{{- if hasKey . "allowedEfforts" -}}
{{- $binding := . -}}
{{- $levels := list "none" "minimal" "low" "medium" "high" "xhigh" "max" -}}
{{- $invalid := printf "agents.%s.models: allowedEfforts must be a list of one or more of %s" $name (join ", " $levels) -}}
{{- $allowed := .allowedEfforts -}}
{{- if not (and (kindIs "slice" $allowed) $allowed) -}}
{{- fail $invalid -}}
{{- end -}}
{{- range $allowed -}}
{{- if not (and (kindIs "string" .) (has . $levels)) -}}
{{- fail $invalid -}}
{{- end -}}
{{- if gt (len (printf "%s.%s" $name .)) 63 -}}
{{- fail (printf "agents.%s.models: allowedEfforts makes an AgentTemplate name longer than 63 characters" $name) -}}
{{- end -}}
{{- end -}}
{{- if ne (len (uniq $allowed)) (len $allowed) -}}
{{- fail (printf "agents.%s.models: allowedEfforts lists a level twice" $name) -}}
{{- end -}}
{{- $default := $binding.reasoningEffort | default (get $.Values.models $binding.use).reasoningEffort -}}
{{- if and $default (has $default $allowed) -}}
{{- fail (printf "agents.%s.models: allowedEfforts lists the level a run without effort already uses; leave it out" $name) -}}
{{- end -}}
{{- if and (has "max" $allowed) (ne (dig "type" "" (get $.Values.providers (get $.Values.models $binding.use).provider)) "openrouter") -}}
{{- fail (printf "agents.%s.models: allowedEfforts max is set by the gateway, and only for an OpenRouter model" $name) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if hasKey $agent "outputSchemaJSON" -}}
{{- $_ := include "drydock.renderOutputSchema" (dict "name" $name "raw" $agent.outputSchemaJSON) -}}
{{- end -}}
{{- include "drydock.validateOutputSchemaStrict" (dict "name" $name "agent" $agent) -}}
{{- if and (kindIs "map" $agent) (eq (toString $agent.harness) "build") -}}
{{- if not $.Values.build.enabled -}}
{{- fail (printf "agents.%s.harness: build needs build.enabled: true" $name) -}}
{{- end -}}
{{- /* A build agent has no Agent of its own: only a per-request Agent runs it, and the policy admits one only for an agent that takes a repository. */ -}}
{{- if not (and (kindIs "bool" $agent.workspace) $agent.workspace) -}}
{{- fail (printf "agents.%s: a build agent needs workspace: true" $name) -}}
{{- end -}}
{{- /* Claude Code speaks Anthropic Messages, and only these providers' models admit or understand it. */ -}}
{{- range $agent.models -}}
{{- $type := dig "type" "" (get $.Values.providers (get $.Values.models .use).provider) -}}
{{- if not (has $type (list "anthropic" "bedrock" "mock")) -}}
{{- fail (printf "agents.%s: a build agent's model must be served by an anthropic, bedrock or mock provider; %s is on %s" $name .use $type) -}}
{{- end -}}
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
{{- /* The gateway needs an agent to serve, and one HTTPRoute rule holds 64 matches: two for /mcp and two for each agent. */ -}}
{{- if .Values.orchestration.enabled -}}
{{- $callable := include "drydock.callableAgents" . | fromJsonArray -}}
{{- if or (not $callable) (gt (len $callable) 31) -}}
{{- fail (printf "agents and orchestration.allowedAgents must together name 1 to 31 agents for the orchestration gateway; they name %d" (len $callable)) -}}
{{- end -}}
{{- end -}}
{{- /* Both strings of a listed private repository reach the policy's CEL, so the schema's patterns are enforced again. Messages never echo a value. */ -}}
{{- $private := .Values.orchestration.privateRepositories -}}
{{- if not (kindIs "invalid" $private) -}}
{{- if not (kindIs "map" $private) -}}
{{- fail "orchestration.privateRepositories: must be a map" -}}
{{- end -}}
{{- range $name, $entry := $private -}}
{{- if or (not (regexMatch "^[A-Za-z0-9][A-Za-z0-9_.-]{0,38}/[A-Za-z0-9][A-Za-z0-9_.-]{0,99}$" $name)) (hasSuffix ".git" $name) -}}
{{- fail "orchestration.privateRepositories: a key must be <owner>/<repo> of github.com, without .git" -}}
{{- end -}}
{{- $secret := "" -}}
{{- if and (kindIs "map" $entry) (kindIs "string" $entry.secretName) -}}
{{- $secret = $entry.secretName -}}
{{- end -}}
{{- if or (gt (len $secret) 253) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" $secret)) -}}
{{- fail "orchestration.privateRepositories: each entry needs a secretName that is a Kubernetes object name" -}}
{{- end -}}
{{- end -}}
{{- /* The filter cannot tell which of two callers may read which repository. */ -}}
{{- if and $private (gt (len (.Values.orchestration.allowedSubjects | default list)) 1) -}}
{{- fail "private repositories need per-caller identity before a second caller is admitted" -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
Rejects any float64 number outside IEEE-754 exact safe integer bounds
(-(2^53-1)..(2^53-1)) so Helm fromJson and kagent v1.1.1 never silently round
large integers in an inline outputSchema. Messages never echo values.
*/}}
{{- define "drydock.checkOutputSchemaNumbers" -}}
{{- $name := .name -}}
{{- $val := .value -}}
{{- if kindIs "map" $val -}}
{{- range $_, $v := $val -}}
{{- include "drydock.checkOutputSchemaNumbers" (dict "name" $name "value" $v) -}}
{{- end -}}
{{- else if kindIs "slice" $val -}}
{{- range $v := $val -}}
{{- include "drydock.checkOutputSchemaNumbers" (dict "name" $name "value" $v) -}}
{{- end -}}
{{- else if kindIs "float64" $val -}}
{{- if or (ge $val 9007199254740992.0) (le $val -9007199254740992.0) -}}
{{- fail (printf "agents.%s.outputSchemaJSON: numeric values must stay within exact IEEE-754 safe integer bounds (-9007199254740991..9007199254740991)" $name) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
Validates agents.<name>.outputSchemaJSON and emits a canonical, strict-YAML-safe
single-line JSON flow mapping. Called from both drydock.validate and
templates/kagent/agents.yaml so full renders and standalone --show-only renders
enforce identical rules without duplication. Messages never echo raw input.
*/}}
{{- define "drydock.renderOutputSchema" -}}
{{- $name := .name -}}
{{- $raw := .raw -}}
{{- if not (kindIs "string" $raw) -}}
{{- fail (printf "agents.%s.outputSchemaJSON: must be a JSON string" $name) -}}
{{- end -}}
{{- /* JSON Schema maxLength counts Unicode code points, whereas len $raw (matching outputschema.Compile) bounds UTF-8 bytes to <= 32768. */ -}}
{{- if or (lt (len $raw) 3) (gt (len $raw) 32768) -}}
{{- fail (printf "agents.%s.outputSchemaJSON: length must be between 3 and 32768 bytes" $name) -}}
{{- end -}}
{{- /* fromJson returns {"Error": ...} on invalid or non-object JSON and decodes "null" to nil; (not $parsed) also intentionally rejects empty {} (matching minLength: 3) while hasKey $parsed "Error" fail-safely rejects a top-level "Error" key. */ -}}
{{- $parsed := fromJson $raw -}}
{{- if or (not $parsed) (not (kindIs "map" $parsed)) (hasKey $parsed "Error") -}}
{{- fail (printf "agents.%s.outputSchemaJSON: must be a non-empty JSON object without a top-level Error key" $name) -}}
{{- end -}}
{{- include "drydock.checkOutputSchemaNumbers" (dict "name" $name "value" $parsed) -}}
{{- /* mustToJson escapes < (\u003c, protecting <no value>), double-quotes keys (protecting "<<"), normalizes \/ and UTF-16 surrogates, deduplicates keys, and escapes \u2028/\u2029; replace handles YAML 1.1 NEL (\u0085). */ -}}
{{- $rendered := $parsed | mustToJson | replace "\u0085" "\\u0085" -}}
{{- if regexMatch "[\u007f-\u0084\u0086-\u009f\ufffe\uffff]" $rendered -}}
{{- fail (printf "agents.%s.outputSchemaJSON: contains non-YAML-printable Unicode code points" $name) -}}
{{- end -}}
{{- $rendered -}}
{{- end }}

{{/*
Validates agents.<name>.outputSchemaStrict dependency and boolean type.
*/}}
{{- define "drydock.validateOutputSchemaStrict" -}}
{{- $name := .name -}}
{{- $agent := .agent -}}
{{- if hasKey $agent "outputSchemaStrict" -}}
{{- if not (hasKey $agent "outputSchemaJSON") -}}
{{- fail (printf "agents.%s.outputSchemaStrict: requires outputSchemaJSON" $name) -}}
{{- end -}}
{{- if not (kindIs "bool" $agent.outputSchemaStrict) -}}
{{- fail (printf "agents.%s.outputSchemaStrict: must be a boolean" $name) -}}
{{- end -}}
{{- end -}}
{{- end }}
