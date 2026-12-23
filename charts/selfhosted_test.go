package charts_test

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// selfHostedArgs is the mock profile plus the two synthetic endpoints of testdata/overlay/selfhosted.yaml.
func selfHostedArgs() []string {
	return append(mockArgs(), "-f", fixture("selfhosted"))
}

// selfHostedModels is what selfHostedArgs serves: the three Claude names on the mock and one model on each
// self-hosted provider.
func selfHostedModels() map[string]string {
	m := uniform("mock")
	m["local-coder"] = "selfhosted"
	m["local-reviewer"] = "selfhosted"
	return m
}

// selfHostedSpec is the whole spec of a self-hosted model, written out here and not taken from the
// template. An empty secret means a server with no key, so the caller's Authorization header is removed.
func selfHostedSpec(baseURL, secret, upstream string) object {
	policies := object{
		"authorization":   openrouterAuthorization,
		"transformations": []any{object{"field": "model", "expression": `"` + upstream + `"`}},
	}
	if secret == "" {
		policies["headers"] = object{"request": object{"remove": []any{"authorization"}}}
	} else {
		policies["auth"] = object{"secretRef": object{"name": secret}}
	}
	return object{
		"parentRefs": []any{object{
			"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": "inference-gateway", "sectionName": "http",
		}},
		"provider": "Custom",
		"custom":   object{"formats": []any{object{"type": "Completions"}}},
		"baseURL":  baseURL,
		"policies": policies,
	}
}

// selfHostedFixtureSpecs is what each model of the selfhosted overlay must render.
func selfHostedFixtureSpecs() map[string]object {
	return map[string]object{
		"local-coder":    selfHostedSpec("http://models.example.internal:8000/v1", "", "Qwen/Qwen3-Coder-30B-A3B-Instruct"),
		"local-reviewer": selfHostedSpec("https://keyed.example.internal/v1", "local-model-key", "example/reviewer-synthetic:30b"),
	}
}

// selfHostedViolations lists how a self-hosted AgentgatewayModel differs from the fixture's. It compares the
// whole spec, so an extra field is a violation too.
func selfHostedViolations(model object, name string) []string {
	want, ok := selfHostedFixtureSpecs()[name]
	if !ok {
		return []string{name + " is not a self-hosted model of the fixture"}
	}
	if spec, _ := model["spec"].(object); !reflect.DeepEqual(want, spec) {
		return []string{fmt.Sprintf("%s spec is %v, want %v", name, spec, want)}
	}
	return nil
}

func TestSelfHostedModels(t *testing.T) {
	t.Parallel()
	docs := parseDocs(t, renderOK(t, selfHostedArgs()...))

	t.Run("each endpoint renders its whole spec", func(t *testing.T) {
		t.Parallel()
		for name, want := range selfHostedFixtureSpecs() {
			assert.Equal(t, want, at(t, named(t, docs, "AgentgatewayModel", name), "spec"), name)
		}
	})

	t.Run("each has a ModelConfig at the inference gateway", func(t *testing.T) {
		t.Parallel()
		url := "http://inference-gateway.drydock-inference.svc.cluster.local:8080/v1"
		assert.Equal(t,
			object{"provider": "OpenAI", "model": "local-coder", "openAI": object{"baseUrl": url}},
			at(t, named(t, docs, "ModelConfig", "local-coder"), "spec"))
		assert.Equal(t,
			object{"provider": "OpenAI", "model": "local-reviewer", "openAI": object{"baseUrl": url, "reasoningEffort": "high"}},
			at(t, named(t, docs, "ModelConfig", "local-reviewer"), "spec"))
		assert.Equal(t, "local-coder", at(t, named(t, docs, "AgentTemplate", "sample"), "spec", "modelConfig", "name"))
	})

	t.Run("no self-hosted model marks the mock", func(t *testing.T) {
		t.Parallel()
		for name := range selfHostedFixtureSpecs() {
			assert.NotContains(t, collectStrings(named(t, docs, "AgentgatewayModel", name)), "x-drydock-via", name)
		}
	})

	t.Run("a chart render with the schema skipped is the same", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, renderOK(t, selfHostedArgs()...),
			renderOK(t, append([]string{"--skip-schema-validation"}, selfHostedArgs()...)...))
	})
}

func TestSelfHostedBesideOtherBackends(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args func() []string
	}{
		{"beside openrouter", openrouterArgs},
		{"beside anthropic", func() []string { return []string{"-f", overlay("anthropic")} }},
		{"beside anthropic and openrouter", combinationArgs},
		{"beside bedrock", bedrockArgs},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			alone := parseDocs(t, renderOK(t, tt.args()...))
			both := parseDocs(t, renderOK(t, append(tt.args(), "-f", fixture("selfhosted"))...))
			for name, want := range selfHostedFixtureSpecs() {
				assert.Equal(t, want, at(t, named(t, both, "AgentgatewayModel", name), "spec"), name)
			}
			others := ofKind(alone, "AgentgatewayModel")
			require.NotEmpty(t, others)
			assert.Len(t, ofKind(both, "AgentgatewayModel"), len(others)+len(selfHostedFixtureSpecs()))
			for _, m := range others {
				name := str(m.obj, "metadata", "name")
				assert.Equal(t, m.obj, named(t, both, "AgentgatewayModel", name), "%s is unchanged", name)
			}
		})
	}
}

func TestSelfHostedInvariantsDetectViolations(t *testing.T) {
	t.Parallel()
	c := caseNamed(t, "selfhosted")
	good := parseDocs(t, renderOK(t, c.args()...))
	require.Empty(t, violations(t, good, c, releaseNS))

	spec := func(docs []rendered, name string) object {
		s, ok := find(docs, "AgentgatewayModel", name)["spec"].(object)
		require.True(t, ok)
		return s
	}
	policies := func(docs []rendered, name string) object {
		p, ok := spec(docs, name)["policies"].(object)
		require.True(t, ok)
		return p
	}
	removeAuthorization := object{"request": object{"remove": []any{"authorization"}}}
	tests := []struct {
		name   string
		model  string
		mutate func(docs []rendered)
	}{
		{"the header removal is dropped", "local-coder", func(d []rendered) { delete(policies(d, "local-coder"), "headers") }},
		{"the removal names another header", "local-coder", func(d []rendered) {
			policies(d, "local-coder")["headers"] = object{"request": object{"remove": []any{"x-api-key"}}}
		}},
		{"a key gains the header removal, which would strip it", "local-reviewer", func(d []rendered) {
			policies(d, "local-reviewer")["headers"] = removeAuthorization
		}},
		{"a keyed model loses its key", "local-reviewer", func(d []rendered) { delete(policies(d, "local-reviewer"), "auth") }},
		{"a keyless model reads another Secret", "local-coder", func(d []rendered) {
			policies(d, "local-coder")["auth"] = object{"secretRef": object{"name": "openrouter-api-key"}}
		}},
		{"the allow policy is dropped", "local-coder", func(d []rendered) { delete(policies(d, "local-coder"), "authorization") }},
		{"the allow policy admits another path", "local-reviewer", func(d []rendered) {
			policies(d, "local-reviewer")["authorization"] = object{
				"action": "Allow", "policy": object{"matchExpressions": []any{`request.method == "POST"`}},
			}
		}},
		{"the model keeps the drydock name", "local-coder", func(d []rendered) { delete(policies(d, "local-coder"), "transformations") }},
		{"the provider has a default host", "local-coder", func(d []rendered) { spec(d, "local-coder")["provider"] = "OpenAI" }},
		{"the URL is lost", "local-coder", func(d []rendered) { delete(spec(d, "local-coder"), "baseURL") }},
		{"the URL is another", "local-coder", func(d []rendered) { spec(d, "local-coder")["baseURL"] = "http://other.example.internal/v1" }},
		{"a second format", "local-coder", func(d []rendered) {
			spec(d, "local-coder")["custom"] = object{"formats": []any{object{"type": "Completions"}, object{"type": "Messages"}}}
		}},
		{"an extra field", "local-coder", func(d []rendered) { policies(d, "local-coder")["tls"] = object{"insecureSkipVerify": "All"} }},
		{"a second listener", "local-reviewer", func(d []rendered) {
			spec(d, "local-reviewer")["parentRefs"].([]any)[0].(object)["sectionName"] = "decisions"
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			docs := clone(t, good)
			tt.mutate(docs)
			bad := violations(t, docs, c, releaseNS)
			require.NotEmpty(t, bad)
			assert.Contains(t, strings.Join(bad, "\n"), tt.model+" spec is")
		})
	}
}

// selfHostedValues is one selfhosted provider, "local", and the model on it, as the pieces a case varies.
// Each piece is YAML; an empty one leaves its key out.
type selfHostedValues struct {
	baseURL, allowPlainHTTP, modelID, secretRef string
	// extra is appended under the provider and more to the file, both as written.
	extra, more string
}

func goodSelfHosted() selfHostedValues {
	return selfHostedValues{baseURL: "https://models.example.internal/v1", modelID: "example/coder:30b"}
}

func (v selfHostedValues) render() string {
	out := "providers:\n  local:\n    type: selfhosted\n"
	if v.baseURL != "" {
		out += "    baseURL: " + v.baseURL + "\n"
	}
	if v.allowPlainHTTP != "" {
		out += "    allowPlainHTTP: " + v.allowPlainHTTP + "\n"
	}
	if v.secretRef != "" {
		out += "    secretRef: " + v.secretRef + "\n"
	}
	if v.modelID != "" {
		out += "    modelIds:\n      local-coder: " + v.modelID + "\n"
	}
	return out + v.extra + "models:\n  local-coder:\n    provider: local\n" + v.more
}

func selfHosted(change func(*selfHostedValues)) string {
	v := goodSelfHosted()
	change(&v)
	return v.render()
}

// renderSelfHosted renders the file with the schema and again with it skipped, requires both to succeed and
// agree, and returns the objects.
func renderSelfHosted(t *testing.T, values string) []rendered {
	t.Helper()
	file := valuesFile(t, values)
	with := renderOK(t, "-f", file)
	assert.Equal(t, with, renderOK(t, "--skip-schema-validation", "-f", file))
	return parseDocs(t, with)
}

func TestSelfHostedURLs(t *testing.T) {
	t.Parallel()
	// The longest URL accepted: 512 characters.
	longest := "https://models.example.internal/" + strings.Repeat("a", 512-len("https://models.example.internal//v1")) + "/v1"
	require.Len(t, longest, 512)
	tests := []struct {
		name  string
		url   string
		plain string
	}{
		{"an https host with a dot", "https://models.example.internal/v1", ""},
		{"an https URL with the switch set", "https://models.example.internal/v1", "true"},
		{"an https URL with the switch off", "https://models.example.internal/v1", "false"},
		{"a port", "http://models.example.internal:8000/v1", "true"},
		{"the highest five digit port", "https://models.example.internal:65535/v1", ""},
		{"an IPv4 host", "http://192.0.2.10:11434/v1", "true"},
		{"a private IPv4 host", "https://10.1.2.3/v1", ""},
		{"a path before v1", "https://models.example.internal/openai/deployments_1.x-y/v1", ""},
		{"a Service in another namespace", "http://vllm.models.svc.cluster.local:8000/v1", "true"},
		{"the svc form of a Service in another namespace", "http://vllm.models.svc:8000/v1", "true"},
		{"a namespace that only starts like a reserved one", "http://vllm.kagent-models.svc.cluster.local/v1", "true"},
		{"a Service named like a reserved namespace", "http://kagent.models.svc.cluster.local/v1", "true"},
		{"a host that only ends like openrouter.ai", "https://notopenrouter.ai.example.internal/v1", ""},
		{"a host name that starts with 127", "https://127.example.internal/v1", ""},
		{"an IPv4 host that starts with 100", "https://100.64.0.1/v1", ""},
		{"the release's own mock", fixtureMockURL + "/v1", "true"},
		{"512 characters", longest, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			docs := renderSelfHosted(t, selfHosted(func(v *selfHostedValues) {
				v.baseURL, v.allowPlainHTTP = `"`+tt.url+`"`, tt.plain
			}))
			assert.Equal(t, selfHostedSpec(tt.url, "", "example/coder:30b"),
				at(t, named(t, docs, "AgentgatewayModel", "local-coder"), "spec"))
		})
	}
}

// TestSelfHostedReleaseNamespace: the mock exception and the reserved release namespace both follow the
// namespace the release is installed in.
func TestSelfHostedReleaseNamespace(t *testing.T) {
	t.Parallel()
	file := func(url string) string {
		return valuesFile(t, selfHosted(func(v *selfHostedValues) { v.baseURL, v.allowPlainHTTP = url, "true" }))
	}
	mock := "http://mock-llm.other.svc.cluster.local:8080/v1"
	got := renderOK(t, "--namespace", "other", "-f", file(mock))
	assert.Contains(t, got, `baseURL: "`+mock+`"`)

	res := helmTemplate(t, "--namespace", "other", "-f", file("http://vllm.other.svc:8000/v1"))
	assert.NotEqual(t, 0, res.exit)
	assert.Contains(t, res.stderr, "providers.local.baseURL")

	// drydock-inference is an ordinary namespace when the release is elsewhere.
	renderOK(t, "--namespace", "other", "-f", file("http://vllm.drydock-inference.svc:8000/v1"))
}

func TestSelfHostedReasoningLevels(t *testing.T) {
	t.Parallel()
	for _, level := range []string{"none", "minimal", "low", "medium", "high", "xhigh"} {
		t.Run("a model at "+level, func(t *testing.T) {
			t.Parallel()
			docs := renderSelfHosted(t, selfHosted(func(v *selfHostedValues) { v.more = "    reasoningEffort: " + level + "\n" }))
			assert.Equal(t, level, at(t, named(t, docs, "ModelConfig", "local-coder"), "spec", "openAI", "reasoningEffort"))
		})
	}
	t.Run("an agent's own level and the levels a caller may choose", func(t *testing.T) {
		t.Parallel()
		docs := renderSelfHosted(t, selfHosted(func(v *selfHostedValues) {
			v.more = "agents:\n  sample:\n    models:\n      - use: local-coder\n        reasoningEffort: xhigh\n        allowedEfforts: [low, high]\n"
		}))
		assert.Equal(t, "local-coder.xhigh", at(t, named(t, docs, "AgentTemplate", "sample"), "spec", "modelConfig", "name"))
		for _, level := range []string{"xhigh", "low", "high"} {
			spec := at(t, named(t, docs, "ModelConfig", "local-coder."+level), "spec")
			assert.Equal(t, "local-coder", at(t, spec, "model"), level)
			assert.Equal(t, level, at(t, spec, "openAI", "reasoningEffort"))
		}
		for _, level := range []string{"low", "high"} {
			require.NotNil(t, find(docs, "AgentTemplate", "sample."+level), level)
		}
		// Only the gateway sets max, and only for OpenRouter: no second AgentgatewayModel exists here.
		assert.Nil(t, find(docs, "AgentgatewayModel", "local-coder.max"))
	})
}

func TestSelfHostedRejections(t *testing.T) {
	t.Parallel()
	const canary = "canary"
	type rejection struct {
		name   string
		values string
		// schema is what Helm's schema message must hold; empty means the schema cannot express the rule,
		// so drydock.validate refuses it even with the schema on.
		schema string
		// validation is what drydock's own message must hold with the schema skipped.
		validation string
	}
	url := func(name, baseURL string) rejection {
		return rejection{
			name:       name,
			values:     selfHosted(func(v *selfHostedValues) { v.baseURL, v.allowPlainHTTP = baseURL, "true" }),
			schema:     "baseURL",
			validation: "providers.local.baseURL",
		}
	}
	// Refused by drydock.validate alone: the schema cannot know the release namespace.
	host := func(name, baseURL, validation string) rejection {
		r := url(name, baseURL)
		r.schema, r.validation = "", "providers.local.baseURL: "+validation
		return r
	}
	modelID := func(name, id string) rejection {
		return rejection{name, selfHosted(func(v *selfHostedValues) { v.modelID = id }), "modelIds", "providers.local.modelIds.local-coder"}
	}
	with := func(name string, change func(*selfHostedValues), schema, validation string) rejection {
		return rejection{name, selfHosted(change), schema, validation}
	}
	other := func(name, provider string) rejection {
		return rejection{
			name:       "the switch on a " + name + " provider",
			values:     "providers:\n  x:\n" + provider + "    allowPlainHTTP: true\n",
			schema:     "/providers/x",
			validation: "providers.x.allowPlainHTTP",
		}
	}

	tests := []rejection{
		with("no baseURL", func(v *selfHostedValues) { v.baseURL = "" }, "baseURL", "providers.local.baseURL"),
		with("no modelIds", func(v *selfHostedValues) { v.modelID = "" }, "modelIds", "providers.local.modelIds"),
		with("empty modelIds", func(v *selfHostedValues) { v.modelID, v.extra = "", "    modelIds: {}\n" }, "modelIds", "providers.local.modelIds"),
		with("a modelIds key that is no model name", func(v *selfHostedValues) {
			v.modelID, v.extra = "", "    modelIds:\n      Local_Coder: a\n"
		}, "Local_Coder", "providers.local.modelIds"),
		with("a region", func(v *selfHostedValues) { v.extra = "    region: us-east-1\n" }, "/providers/local", "providers.local.region"),
		with("hosts", func(v *selfHostedValues) { v.extra = "    hosts: [a]\n" }, "/providers/local", "providers.local.hosts"),
		with("an unknown key", func(v *selfHostedValues) { v.extra = "    apiKey: " + canary + "\n" }, "apiKey", "takes only type, baseURL"),
		with("a secretRef with no name", func(v *selfHostedValues) { v.secretRef = "{}" }, "secretRef", "providers.local.secretRef.name"),
		// models.yaml reads the name of a secretRef that is no map and stops there, naming the key.
		with("a null secretRef", func(v *selfHostedValues) { v.secretRef = "null" }, "secretRef", `"secretRef"`),
		with("a secretRef that is a string", func(v *selfHostedValues) { v.secretRef = canary }, "secretRef", `"secretRef"`),
		{"a null secretRef on a provider no model uses", goodSelfHosted().render() +
			"providers:\n  local:\n    type: selfhosted\n    baseURL: https://models.example.internal/v1\n    modelIds:\n      local-coder: a\n  spare:\n    type: selfhosted\n    baseURL: https://spare.example.internal/v1\n    secretRef: null\n    modelIds:\n      x: a\n",
			"secretRef", "providers.spare.secretRef.name"},
		with("a secretRef name with uppercase", func(v *selfHostedValues) { v.secretRef = "{name: CANARY}" }, "secretRef", "providers.local.secretRef.name"),
		with("a secretRef holding a value", func(v *selfHostedValues) { v.secretRef = "{name: s, value: " + canary + "}" }, "value", "providers.local.secretRef: takes only name"),

		with("http without the switch", func(v *selfHostedValues) { v.baseURL = "http://models.example.internal/v1" },
			"allowPlainHTTP", "providers.local.allowPlainHTTP: must be true"),
		with("http with the switch off", func(v *selfHostedValues) {
			v.baseURL, v.allowPlainHTTP = "http://models.example.internal/v1", "false"
		}, "allowPlainHTTP", "providers.local.allowPlainHTTP: must be true"),
		with("the switch as a string", func(v *selfHostedValues) {
			v.baseURL, v.allowPlainHTTP = "http://models.example.internal/v1", `"true"`
		}, "allowPlainHTTP", "providers.local.allowPlainHTTP: must be true or false"),
		other("mock", "    type: mock\n"),
		other("anthropic", "    type: anthropic\n    secretRef:\n      name: s\n"),
		other("bedrock", "    type: bedrock\n    secretRef:\n      name: s\n    region: us-east-1\n    modelIds:\n      a: b\n"),
		other("openrouter", "    type: openrouter\n    secretRef:\n      name: s\n    hosts: [a]\n    modelIds:\n      a: b/c\n"),

		url("user information", "https://user:"+canary+"@models.example.internal/v1"),
		url("a query", "https://models.example.internal/v1?key="+canary),
		url("a query before v1", "https://models.example.internal/?"+canary+"/v1"),
		url("a fragment", "https://models.example.internal/v1#"+canary),
		url("a quote", `'https://models.example.internal/`+canary+`"/v1'`),
		url("a space", `"https://models.example.internal/`+canary+` x/v1"`),
		url("a trailing newline", `"https://`+canary+`.example.internal/v1\n"`),
		url("a trailing slash", "https://"+canary+".example.internal/v1/"),
		url("a trailing dot on the host", "https://"+canary+".example.internal./v1"),
		url("a trailing dot after v1", "https://"+canary+".example.internal/v1."),
		url("no v1", "https://"+canary+".example.internal"),
		url("another version", "https://"+canary+".example.internal/v2"),
		url("v1 not last", "https://"+canary+".example.internal/v1/chat"),
		url("a dot segment", "https://"+canary+".example.internal/../v1"),
		url("an IPv6 host", `"https://[2001:db8::1]/v1"`),
		url("one label", "https://"+canary+"/v1"),
		url("localhost", "https://localhost/v1"),
		url("port 0", "https://"+canary+".example.internal:0/v1"),
		url("a port with a leading zero", "https://"+canary+".example.internal:080/v1"),
		url("an uppercase host", "https://CANARY.example.internal/v1"),
		url("another scheme", "ftp://"+canary+".example.internal/v1"),
		url("no scheme", canary+".example.internal/v1"),
		url("513 characters", "https://"+canary+".example.internal/"+strings.Repeat("a", 513-len("https://"+canary+".example.internal//v1"))+"/v1"),
		url("a list", "["+canary+"]"),
		url("a number", "1"),
	}

	for _, ns := range []string{"kagent", "ate-system", "agentgateway-system", "kube-system", releaseNS} {
		for _, suffix := range []string{"", ".svc", ".svc.cluster.local"} {
			tests = append(tests, host("the Service form "+ns+suffix,
				"http://"+canary+"."+ns+suffix+":8080/v1", "must not name a Service"))
		}
	}
	tests = append(tests,
		host("the mock on another port", "http://mock-llm."+releaseNS+".svc.cluster.local:9090/v1", "must not name a Service"),
		host("the mock with another path", fixtureMockURL+"/"+canary+"/v1", "must not name a Service"),
		host("the mock's short form", "http://mock-llm."+releaseNS+".svc:8080/v1", "must not name a Service"),
		host("the mock over https", "https://mock-llm."+releaseNS+".svc.cluster.local:8080/v1", "must not name a Service"),
		host("openrouter.ai", "https://openrouter.ai/api/v1", "must not be OpenRouter"),
		host("a subdomain of openrouter.ai", "https://"+canary+".openrouter.ai/api/v1", "must not be OpenRouter"),
		host("a localhost name", "http://"+canary+".localhost:8000/v1", "must not be a loopback"),
		host("a loopback address", "http://127.0.0.1:8000/v1", "must not be a loopback"),
		host("another loopback address", "http://127.8.9.10/v1", "must not be a loopback"),
		host("a short loopback address", "http://127.1:8000/v1", "must not be a loopback"),
		host("an unspecified address", "http://0.0.0.0:8000/v1", "must not be a loopback"),
		host("a link-local address", "http://169.254.169.254/latest/v1", "must not be a loopback"),

		modelID("a model ID with a quote", `'`+canary+`"x'`),
		modelID("a model ID with a backslash", `'`+canary+`\x'`),
		modelID("a model ID with a space", `"`+canary+` x"`),
		modelID("a model ID with a newline", `"`+canary+`\n"`),
		modelID("an empty model ID", `""`),
		modelID("a model ID that is a number", "7"),
		modelID("a :cloud model", canary+":cloud"),
		modelID("a -cloud model", canary+":120b-cloud"),
		modelID("a -cloud name with no tag", canary+"-cloud"),
		modelID("a :cloud model in capitals", canary+":CLOUD"),

		rejection{"a model with no entry", goodSelfHosted().render() + "  other-model:\n    provider: local\n",
			"", "models.other-model: provider \"local\" has no modelIds entry"},
		rejection{"a decision model", selfHosted(func(v *selfHostedValues) { v.more = "    api: decisions\n" }),
			"", "models.local-coder.api"},
		with("max on the model", func(v *selfHostedValues) { v.more = "    reasoningEffort: max\n" },
			"/models/local-coder", "models.local-coder.reasoningEffort"),
		rejection{"max on the agent", selfHosted(func(v *selfHostedValues) {
			v.more = "agents:\n  sample:\n    models:\n      - use: local-coder\n        reasoningEffort: max\n"
		}), "", "agents.sample.models: reasoningEffort max"},
		rejection{"max among the agent's allowed levels", selfHosted(func(v *selfHostedValues) {
			v.more = "agents:\n  sample:\n    models:\n      - use: local-coder\n        allowedEfforts: [max]\n"
		}), "", "agents.sample.models: allowedEfforts max"},
		rejection{"a bad provider no model uses", goodSelfHosted().render() +
			"providers:\n  local:\n    type: selfhosted\n    baseURL: https://models.example.internal/v1\n    modelIds:\n      local-coder: a\n  spare:\n    type: selfhosted\n    baseURL: https://" + canary + "\n    modelIds:\n      x: a\n",
			"baseURL", "providers.spare.baseURL"},
	)

	names := map[string]int{}
	for _, tt := range tests {
		names[tt.name]++
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		require.Equal(t, 1, names[name], "case name %q is used once", name)
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			file := valuesFile(t, tt.values)
			refused := func(res helmResult, want string) {
				assert.NotEqual(t, 0, res.exit, "must be rejected")
				assert.Empty(t, res.stdout, "nothing renders")
				assert.Contains(t, res.stderr, want)
			}

			// Helm's own schema message may quote a rejected value, so only drydock's is checked for one.
			want := tt.schema
			if want == "" {
				want = tt.validation
			}
			refused(helmTemplate(t, "-f", file), want)

			res := helmTemplate(t, "--skip-schema-validation", "-f", file)
			refused(res, tt.validation)
			assert.NotContains(t, strings.ToLower(res.stderr), canary, "drydock never echoes a refused value")
		})
	}

	t.Run("the unchanged values render", func(t *testing.T) {
		t.Parallel()
		renderSelfHosted(t, goodSelfHosted().render())
		renderSelfHosted(t, selfHosted(func(v *selfHostedValues) { v.secretRef = "{name: local-model-key}" }))
		renderSelfHosted(t, selfHosted(func(v *selfHostedValues) { v.modelID = "cloud-model:cloudy" }))
	})
}
