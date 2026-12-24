package charts_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// decisionListeners returns the names of the inference Gateway's listeners.
func decisionListeners(t *testing.T, docs []rendered) []string {
	t.Helper()
	var names []string
	for _, l := range at(t, named(t, docs, "Gateway", "inference-gateway"), "spec", "listeners").([]any) {
		names = append(names, str(l.(object), "name"))
	}
	return names
}

// gatewayPolicySpec is the spec of the inference-gateway NetworkPolicy.
func gatewayPolicySpec(t *testing.T, docs []rendered) any {
	t.Helper()
	return at(t, named(t, docs, "NetworkPolicy", "inference-gateway"), "spec")
}

func envOf(t *testing.T, docs []rendered) map[string]string {
	t.Helper()
	env := map[string]string{}
	deployment := named(t, docs, "Deployment", "orchestration-filter")
	for _, e := range at(t, deployment, "spec", "template", "spec", "containers", 0, "env").([]any) {
		entry := e.(object)
		env[str(entry, "name")] = str(entry, "value")
	}
	return env
}

func TestDecisionModelRendering(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		args      []string
		decisions bool
	}{
		{"defaults", nil, false},
		{"mock profile", mockArgs(), true},
		{"openrouter profile with the example", openrouterArgs(), true},
		{"openrouter profile with the example and the mock endpoint", append(openrouterArgs(), "-f", fixture("openrouter-mock-endpoint")), true},
		{"anthropic profile", []string{"-f", overlay("anthropic")}, false},
		{"bedrock profile", bedrockArgs(), false},
		// The Claude backends' files say nothing of the decision model, so under a combination the example's
		// OpenRouter decision model stays.
		{"openrouter with anthropic", combinationArgs(), true},
		{"openrouter with bedrock", append(append([]string{"-f", overlay("openrouter")}, bedrockArgs()...), "-f", exampleDeploymentPath()), true},
		{"bedrock then openrouter as CI applies it", bedrockCombinationArgs(), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			docs := parseDocs(t, renderOK(t, tt.args...))
			wantListeners := []string{"http"}
			if tt.decisions {
				wantListeners = append(wantListeners, "decisions")
			}
			assert.Equal(t, wantListeners, decisionListeners(t, docs), "the decisions listener renders only with a decision model")

			for _, m := range ofKind(docs, "AgentgatewayModel") {
				name := str(m.obj, "metadata", "name")
				refs := at(t, m.obj, "spec", "parentRefs").([]any)
				require.Len(t, refs, 1, name)
				want := "http"
				if name == "jev-1-14" {
					want = "decisions"
				}
				assert.Equal(t, want, str(refs[0].(object), "sectionName"), name)
			}
			assert.Equal(t, tt.decisions, find(docs, "AgentgatewayModel", "jev-1-14") != nil)
			assert.Nil(t, find(docs, "ModelConfig", "jev-1-14"), "a decision model has no ModelConfig")
		})
	}

	t.Run("api chat renders the same as no api", func(t *testing.T) {
		t.Parallel()
		plain := renderOK(t)
		explicit := renderOK(t, "--set", "models.claude-opus-5-6.api=chat")
		assert.Equal(t, plain, explicit)
	})

	t.Run("a decision model alone keeps mock-llm deployed", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, "-f", overlay("anthropic"),
			"--set", "models.jev-2-0.provider=mock", "--set", "models.jev-2-0.api=decisions"))
		assert.Len(t, ofKind(docs, "Deployment"), 1)
		assert.NotNil(t, find(docs, "AgentgatewayModel", "jev-2-0"))
	})

	// A decision model is served exactly when the selection includes mock or openrouter. The anthropic and
	// bedrock files say nothing of it, so a combination keeps the OpenRouter one, with its listener, its
	// 8081 rule and the filter's environment.
	t.Run("a combination keeps the OpenRouter decision model", func(t *testing.T) {
		t.Parallel()
		for name, args := range map[string][]string{
			"anthropic,openrouter": combinationArgs(),
			"bedrock,openrouter":   append(append([]string{"-f", overlay("openrouter")}, bedrockArgs()...), "-f", exampleDeploymentPath()),
		} {
			docs := parseDocs(t, renderOK(t, append(args, orchestrationArgs()...)...))
			model := named(t, docs, "AgentgatewayModel", "jev-1-14")
			assert.Equal(t, "Custom", at(t, model, "spec", "provider"), name)
			assert.Equal(t, "openrouter-api-key", at(t, model, "spec", "policies", "auth", "secretRef", "name"), name)
			assert.Equal(t, []string{"http", "decisions"}, decisionListeners(t, docs), name)
			assert.Contains(t, envOf(t, docs), "DRYDOCK_DECISIONS_MODEL", name)
			assert.Equal(t, "jev-1-14", envOf(t, docs)["DRYDOCK_DECISIONS_MODEL"], name)
			assert.NotEqual(t, mustParse(wantGatewayPolicy), gatewayPolicySpec(t, docs), name+": the 8081 rule is rendered")
		}
	})

	// A Claude backend's file does not name the decision model, so a deployment that wants none sets the
	// two nulls below after the files that declare it, and this is what the release renders then.
	t.Run("two nulls remove a decision model a file declared", func(t *testing.T) {
		t.Parallel()
		removal := []string{"--set", "models.jev-1-14=null", "--set", "orchestration.decisionModel=null"}
		for first, firstArgs := range map[string][]string{"mock": mockArgs(), "openrouter": openrouterArgs()} {
			for name, second := range map[string][]string{
				"anthropic": {"-f", overlay("anthropic")},
				"bedrock":   bedrockArgs(),
			} {
				args := append(slices.Clone(firstArgs), second...)
				args = append(args, orchestrationArgs()...)
				args = append(args, removal...)
				docs := parseDocs(t, renderOK(t, args...))
				label := first + " with " + name
				assert.Nil(t, find(docs, "AgentgatewayModel", "jev-1-14"), label)
				assert.Equal(t, []string{"http"}, decisionListeners(t, docs), label)
				assert.Equal(t, mustParse(wantGatewayPolicy), gatewayPolicySpec(t, docs), label+": no 8081 rule")
				assert.NotContains(t, envOf(t, docs), "DRYDOCK_DECISIONS_MODEL", label)
				for _, d := range ofKind(docs, "Deployment") {
					assert.NotEqual(t, "mock-llm", str(d.obj, "metadata", "name"), label+": nothing keeps the mock deployed")
				}
			}
		}
	})

	t.Run("removing the model without the decision model name is refused", func(t *testing.T) {
		t.Parallel()
		res := helmTemplate(t, append(slices.Concat(combinationArgs(), orchestrationArgs()), "--set", "models.jev-1-14=null")...)
		assert.NotEqual(t, 0, res.exit, "orchestration.decisionModel would name a model that is gone")
		assert.Empty(t, res.stdout)
		assert.Contains(t, res.stderr, "jev-1-14")
	})

	t.Run("a null decision model passes the schema and renders nothing", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, "-f", overlay("mock"), "-f", valuesFile(t, "models:\n  jev-1-14: null\norchestration:\n  decisionModel: null\n")))
		assert.Nil(t, find(docs, "AgentgatewayModel", "jev-1-14"))
		assert.Equal(t, []string{"http"}, decisionListeners(t, docs))
	})
}

func TestDecisionModelRejections(t *testing.T) {
	t.Parallel()
	const anthropicProvider = "providers:\n  anthropic:\n    type: anthropic\n    secretRef:\n      name: anthropic-api-key\n"
	tests := []struct {
		name    string
		args    []string
		values  string
		wantErr string
	}{
		{"api that is neither chat nor decisions", nil, "models:\n  claude-opus-5-6:\n    provider: mock\n    api: stream\n", "/models/claude-opus-5-6/api"},
		{"api that is a boolean", nil, "models:\n  claude-opus-5-6:\n    provider: mock\n    api: true\n", "/models/claude-opus-5-6/api"},
		{
			"decisions on an anthropic provider", nil,
			anthropicProvider + "models:\n  jev-1-14:\n    provider: anthropic\n    api: decisions\n",
			"models.jev-1-14.api: decisions needs a provider of type mock or openrouter",
		},
		{
			"decisions on a bedrock provider", bedrockArgs(),
			"models:\n  jev-1-14:\n    provider: bedrock\n    api: decisions\n",
			"models.jev-1-14.api: decisions needs a provider of type mock or openrouter",
		},
		{
			"an agent using the mock decision model", mockArgs(),
			"agents:\n  sample:\n    models:\n      - use: jev-1-14\n",
			`agents.sample.models: "jev-1-14" is a decision model; an agent needs a chat model`,
		},
		{
			"an agent using the openrouter decision model", openrouterArgs(),
			"agents:\n  sample:\n    models:\n      - use: jev-1-14\n",
			`agents.sample.models: "jev-1-14" is a decision model; an agent needs a chat model`,
		},
		{
			"a decision model naming a chat model", nil,
			"orchestration:\n  decisionModel: claude-opus-5-6\n",
			`orchestration.decisionModel: "claude-opus-5-6" is not a declared decision model`,
		},
		{
			"a decision model that is not declared", nil,
			"orchestration:\n  decisionModel: nope\n",
			`orchestration.decisionModel: "nope" is not a declared decision model`,
		},
		{
			"a decision model that is null", mockArgs(),
			"models:\n  jev-1-14: null\n",
			`orchestration.decisionModel: "jev-1-14" is not a declared decision model`,
		},
		{"a decision model that is not a DNS label", nil, "orchestration:\n  decisionModel: Bad_Name\n", "/orchestration/decisionModel"},
		{"a decision model that is empty", nil, "orchestration:\n  decisionModel: \"\"\n", "/orchestration/decisionModel"},
		{"a decision model that is a number", nil, "orchestration:\n  decisionModel: 5\n", "/orchestration/decisionModel"},
		{"a decision model that is a list", nil, "orchestration:\n  decisionModel: [jev-1-14]\n", "/orchestration/decisionModel"},
		{"an unknown key next to the decision model", mockArgs(), "orchestration:\n  decisionModels: [jev-1-14]\n", "decisionModels"},
		{
			"an openrouter decision model with no slug", openrouterArgs(),
			"models:\n  jev-2-0:\n    provider: openrouter\n    api: decisions\n",
			`models.jev-2-0: provider "openrouter" has no modelIds entry for it`,
		},
		{
			"an openrouter decision model with a hostile slug", openrouterArgs(),
			"providers:\n  openrouter:\n    modelIds:\n      jev-1-14: typesafe/jev:online\n",
			"/providers/openrouter/modelIds",
		},
		{
			"an openrouter decision model pointed at OpenRouter itself", openrouterArgs(),
			"providers:\n  openrouter:\n    baseURL: https://openrouter.ai/api/v1\n",
			"baseURL",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			args := append(slices.Clone(tt.args), "-f", valuesFile(t, tt.values))
			res := helmTemplate(t, args...)
			assert.NotEqual(t, 0, res.exit, "must be rejected")
			assert.Empty(t, res.stdout, "nothing renders")
			assert.Contains(t, res.stderr, tt.wantErr)
		})
	}

	t.Run("a null decision model is allowed", func(t *testing.T) {
		t.Parallel()
		out := renderOK(t, append(decisionOrchestrationArgs(), "--set", "orchestration.decisionModel=null")...)
		docs := parseDocs(t, out)
		assert.NotContains(t, envOf(t, docs), "DRYDOCK_DECISIONS_MODEL")
		assert.NotContains(t, envOf(t, docs), "DRYDOCK_DECISIONS_URL")
	})
}

// TestDecisionModelTemplateValidation covers the same rules with the schema bypassed, so
// --skip-schema-validation cannot render a decision model on the wrong provider, an agent on it, or a
// filter pointed at a model that is not one.
func TestDecisionModelTemplateValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		args    []string
		values  string
		wantErr string
	}{
		{
			"decisions on an anthropic provider", nil,
			"providers:\n  anthropic:\n    type: anthropic\n    secretRef:\n      name: anthropic-api-key\nmodels:\n  jev-1-14:\n    provider: anthropic\n    api: decisions\n",
			"models.jev-1-14.api: decisions needs a provider of type mock or openrouter",
		},
		{
			"an agent using a decision model", mockArgs(),
			"agents:\n  sample:\n    models:\n      - use: jev-1-14\n",
			`agents.sample.models: "jev-1-14" is a decision model; an agent needs a chat model`,
		},
		{
			"a decision model naming a chat model", nil,
			"orchestration:\n  decisionModel: claude-opus-5-6\n",
			`orchestration.decisionModel: "claude-opus-5-6" is not a declared decision model`,
		},
		{
			"a decision model that is not declared", nil,
			"orchestration:\n  decisionModel: nope\n",
			`orchestration.decisionModel: "nope" is not a declared decision model`,
		},
		{
			"an empty decision model", nil,
			"orchestration:\n  decisionModel: \"\"\n",
			`orchestration.decisionModel: "" is not a declared decision model`,
		},
		{
			"a null decision model target", mockArgs(),
			"models:\n  jev-1-14: null\n",
			`orchestration.decisionModel: "jev-1-14" is not a declared decision model`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			args := append(slices.Clone(tt.args), "--skip-schema-validation", "-f", valuesFile(t, tt.values))
			res := helmTemplate(t, args...)
			assert.NotEqual(t, 0, res.exit, "must be rejected")
			assert.Empty(t, res.stdout, "nothing renders")
			assert.Contains(t, res.stderr, tt.wantErr)
		})
	}

	t.Run("the valid profiles render the same with the schema skipped", func(t *testing.T) {
		t.Parallel()
		for profile, args := range map[string][]string{"mock": mockArgs(), "openrouter": openrouterArgs()} {
			assert.Equal(t, renderOK(t, args...), renderOK(t, append([]string{"--skip-schema-validation"}, args...)...), profile)
		}
	})
}

func TestDecisionsFilterEnvironment(t *testing.T) {
	t.Parallel()
	wantURL := "http://inference-gateway." + releaseNS + ".svc.cluster.local:8081/v1/decisions"

	t.Run("set with the mock profile", func(t *testing.T) {
		t.Parallel()
		env := envOf(t, parseDocs(t, renderOK(t, decisionOrchestrationArgs()...)))
		assert.Equal(t, "jev-1-14", env["DRYDOCK_DECISIONS_MODEL"])
		assert.Equal(t, wantURL, env["DRYDOCK_DECISIONS_URL"])
	})
	t.Run("set with the openrouter profile", func(t *testing.T) {
		t.Parallel()
		args := append(openrouterArgs(), orchestrationArgs()...)
		env := envOf(t, parseDocs(t, renderOK(t, args...)))
		assert.Equal(t, "jev-1-14", env["DRYDOCK_DECISIONS_MODEL"])
		assert.Equal(t, wantURL, env["DRYDOCK_DECISIONS_URL"])
	})
	t.Run("the URL follows the release namespace", func(t *testing.T) {
		t.Parallel()
		env := envOf(t, parseDocs(t, renderOK(t, append(decisionOrchestrationArgs(), "--namespace", "other")...)))
		assert.Equal(t, "http://inference-gateway.other.svc.cluster.local:8081/v1/decisions", env["DRYDOCK_DECISIONS_URL"])
	})
	t.Run("both are set or neither is", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name string
			args []string
		}{
			{"the defaults", orchestrationArgs()},
			{"the anthropic profile", append([]string{"-f", overlay("anthropic")}, orchestrationArgs()...)},
			{"a null decision model", append(decisionOrchestrationArgs(), "--set", "orchestration.decisionModel=null")},
		}
		for _, tt := range tests {
			env := envOf(t, parseDocs(t, renderOK(t, tt.args...)))
			assert.NotContains(t, env, "DRYDOCK_DECISIONS_MODEL", tt.name)
			assert.NotContains(t, env, "DRYDOCK_DECISIONS_URL", tt.name)
		}
	})
	t.Run("nothing renders without orchestration", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, mockArgs()...))
		assert.Nil(t, find(docs, "Deployment", "orchestration-filter"))
	})
}

// TestDecisionsListenerPolicy pins the one rule that admits a caller to the decisions listener: the
// orchestration filter pod, from the kagent namespace, on 8081 only, and only while orchestration is on
// with a decision model set. A sandbox, an unlabelled pod or any other port gets nothing.
func TestDecisionsListenerPolicy(t *testing.T) {
	t.Parallel()
	wantBase := mustParse(wantGatewayPolicy)
	wantFilter := mustParse(wantGatewayPolicyFilter)

	t.Run("orchestration on with a decision model adds the filter rule", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, decisionOrchestrationArgs()...))
		assert.Equal(t, wantFilter, gatewayPolicySpec(t, docs))
	})
	t.Run("the 8080 rule is unchanged and the filter reaches no other port", func(t *testing.T) {
		t.Parallel()
		spec := gatewayPolicySpec(t, parseDocs(t, renderOK(t, decisionOrchestrationArgs()...))).(object)
		rules := spec["ingress"].([]any)
		require.Len(t, rules, 2)
		assert.Equal(t, mustParse(wantGatewayPolicy).(object)["ingress"].([]any)[0], rules[0])
		ports := rules[1].(object)["ports"].([]any)
		assert.Equal(t, []any{object{"protocol": "TCP", "port": float64(8081)}}, ports)
		assert.False(t, emptySelector(rules[1]))
		assert.False(t, hasKey(rules[1], "ipBlock"))
	})
	t.Run("no rule without a decision model or without orchestration", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name string
			args []string
		}{
			{"orchestration with the defaults", orchestrationArgs()},
			{"orchestration with a null decision model", append(decisionOrchestrationArgs(), "--set", "orchestration.decisionModel=null")},
			{"the mock profile alone", mockArgs()},
			{"the openrouter profile with the example", openrouterArgs()},
			{"the anthropic profile with orchestration", append([]string{"-f", overlay("anthropic")}, orchestrationArgs()...)},
			{"the defaults", nil},
		}
		for _, tt := range tests {
			docs := parseDocs(t, renderOK(t, tt.args...))
			assert.Equal(t, wantBase, gatewayPolicySpec(t, docs), tt.name)
		}
	})
	t.Run("the check refuses a widened rule", func(t *testing.T) {
		t.Parallel()
		good := parseDocs(t, renderOK(t, decisionOrchestrationArgs()...))
		mutations := []struct {
			name   string
			mutate func(rule object)
		}{
			{"the 8080 port", func(r object) { r["ports"].([]any)[0].(object)["port"] = float64(8080) }},
			{"a second port", func(r object) {
				r["ports"] = append(r["ports"].([]any), object{"protocol": "TCP", "port": float64(8080)})
			}},
			{"any pod in kagent", func(r object) { delete(r["from"].([]any)[0].(object), "podSelector") }},
			{"the sandbox namespace", func(r object) {
				r["from"].([]any)[0].(object)["namespaceSelector"] = object{"matchLabels": object{"kubernetes.io/metadata.name": "ate-system"}}
			}},
			{"an empty pod selector", func(r object) { r["from"].([]any)[0].(object)["podSelector"] = object{} }},
			{"an ipBlock", func(r object) { r["from"] = []any{object{"ipBlock": object{"cidr": "0.0.0.0/0"}}} }},
		}
		for _, m := range mutations {
			docs := clone(t, good)
			spec := gatewayPolicySpec(t, docs).(object)
			m.mutate(spec["ingress"].([]any)[1].(object))
			assert.False(t, reflect.DeepEqual(wantFilter, spec), m.name)
		}
	})
}

// TestDecisionInvariantsDetectViolations feeds the invariants a decision model that differs from the
// pinned shape in one way at a time.
func TestDecisionInvariantsDetectViolations(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"mock", "openrouter-mock-endpoint"} {
		c := caseNamed(t, name)
		good := parseDocs(t, renderOK(t, c.args()...))
		require.Empty(t, violations(t, good, c, releaseNS), name)

		spec := func(docs []rendered) object {
			s, _ := find(docs, "AgentgatewayModel", "jev-1-14")["spec"].(object)
			return s
		}
		policies := func(docs []rendered) object {
			p, _ := spec(docs)["policies"].(object)
			return p
		}
		tests := []struct {
			name   string
			mutate func(docs []rendered)
		}{
			{"it attaches to the chat listener", func(d []rendered) {
				spec(d)["parentRefs"].([]any)[0].(object)["sectionName"] = "http"
			}},
			{"it attaches to both listeners", func(d []rendered) {
				spec(d)["parentRefs"] = append(spec(d)["parentRefs"].([]any), object{"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": "inference-gateway", "sectionName": "http"})
			}},
			{"it is a chat provider", func(d []rendered) { spec(d)["provider"] = "OpenAI" }},
			{"it also takes SystemOne", func(d []rendered) {
				spec(d)["custom"] = object{"formats": []any{object{"type": "Decisions"}, object{"type": "SystemOne"}}}
			}},
			{"its format is dropped", func(d []rendered) { delete(spec(d), "custom") }},
			{"authorization is dropped", func(d []rendered) { delete(policies(d), "authorization") }},
			{"authorization admits chat", func(d []rendered) {
				policies(d)["authorization"] = openrouterAuthorization
			}},
			{"authorization admits a prefix", func(d []rendered) {
				policies(d)["authorization"].(object)["policy"] = object{"matchExpressions": []any{`request.path.startsWith("/v1/")`}}
			}},
			{"the baseURL is dropped", func(d []rendered) { delete(spec(d), "baseURL") }},
			{"the baseURL points elsewhere", func(d []rendered) { spec(d)["baseURL"] = "https://example.test/v1" }},
		}
		for _, tt := range tests {
			t.Run(name+" "+tt.name, func(t *testing.T) {
				t.Parallel()
				docs := clone(t, good)
				tt.mutate(docs)
				assert.NotEmpty(t, violations(t, docs, c, releaseNS))
			})
		}
		t.Run(name+" it has a ModelConfig", func(t *testing.T) {
			t.Parallel()
			docs := append(clone(t, good), rendered{obj: object{
				"apiVersion": "api.kagent.dev/v1alpha3", "kind": "ModelConfig",
				"metadata": object{"name": "jev-1-14", "namespace": "kagent"},
				"spec":     object{"provider": "OpenAI", "model": "jev-1-14", "openAI": object{"baseUrl": "http://inference-gateway." + releaseNS + ".svc.cluster.local:8080/v1"}},
			}})
			assert.NotEmpty(t, violations(t, docs, c, releaseNS))
		})
		if name == "openrouter-mock-endpoint" {
			more := []struct {
				name   string
				mutate func(docs []rendered)
			}{
				{"another Secret", func(d []rendered) { policies(d)["auth"] = object{"secretRef": object{"name": "other"}} }},
				{"the mock marker header", func(d []rendered) {
					policies(d)["headers"] = object{"request": object{"set": []any{object{"name": "x-drydock-via", "value": "agentgateway"}}}}
				}},
				{"the slug changes", func(d []rendered) {
					policies(d)["transformations"].([]any)[0].(object)["expression"] = `"typesafe/other"`
				}},
				{"a host is added to finalTransformations", func(d []rendered) {
					e := policies(d)["finalTransformations"].([]any)[1].(object)
					e["expression"] = strings.Replace(e["expression"].(string), `"only":[`, `"only":["evil-host",`, 1)
				}},
				{"finalTransformations are dropped", func(d []rendered) { delete(policies(d), "finalTransformations") }},
				{"failover between the listed hosts is turned off", func(d []rendered) {
					e := policies(d)["transformations"].([]any)[1].(object)
					e["expression"] = strings.Replace(e["expression"].(string), `"allow_fallbacks":true`, `"allow_fallbacks":false`, 1)
				}},
			}
			for _, tt := range more {
				t.Run(name+" "+tt.name, func(t *testing.T) {
					t.Parallel()
					docs := clone(t, good)
					tt.mutate(docs)
					assert.NotEmpty(t, violations(t, docs, c, releaseNS))
				})
			}
		}
	}

	t.Run("the invariants refuse a decisions listener without a decision model", func(t *testing.T) {
		t.Parallel()
		c := caseNamed(t, "anthropic")
		docs := parseDocs(t, renderOK(t, c.args()...))
		require.Empty(t, violations(t, docs, c, releaseNS))
		gw := find(docs, "Gateway", "inference-gateway")
		spec := gw["spec"].(object)
		spec["listeners"] = append(spec["listeners"].([]any), gatewayListener("decisions", 8081))
		assert.NotEmpty(t, violations(t, docs, c, releaseNS))
	})
}

// agentDescriptions renders the filter with the mock profile, the orchestration fixture and extra values,
// and returns the env DRYDOCK_AGENT_DESCRIPTIONS parsed as JSON, or nil with false when it is not set.
func agentDescriptions(t *testing.T, values string) (map[string]string, bool) {
	t.Helper()
	args := append(decisionOrchestrationArgs(), "-f", valuesFile(t, values))
	env := envOf(t, parseDocs(t, renderOK(t, args...)))
	raw, ok := env["DRYDOCK_AGENT_DESCRIPTIONS"]
	if !ok {
		return nil, false
	}
	var got map[string]string
	require.NoError(t, json.Unmarshal([]byte(raw), &got), raw)
	return got, true
}

func TestAgentDescriptionsEnvironment(t *testing.T) {
	t.Parallel()
	const agents = "agents:\n  zeta:\n    harness: kagent\n    models:\n      - use: claude-opus-5-6\n    prompt:\n      text: hi\n"
	allowed := func(names ...string) string {
		return "orchestration:\n  allowedAgents: [" + strings.Join(names, ", ") + "]\n"
	}

	t.Run("the declared descriptions of the allowed agents, as JSON", func(t *testing.T) {
		t.Parallel()
		got, ok := agentDescriptions(t, "")
		require.True(t, ok)
		assert.Equal(t, map[string]string{"sample": "General-purpose sample assistant.", "review": "Pull request reviewer that reads only the message."}, got)
	})
	both := map[string]string{"sample": "General-purpose sample assistant.", "review": "Pull request reviewer that reads only the message."}
	t.Run("a declared agent the list omits is described too", func(t *testing.T) {
		t.Parallel()
		got, ok := agentDescriptions(t, allowed("sample"))
		require.True(t, ok)
		assert.Equal(t, both, got, "review is declared, so callable")
	})
	t.Run("a listed name that is no longer declared is not described", func(t *testing.T) {
		t.Parallel()
		got, ok := agentDescriptions(t, "agents:\n  sample: null\n"+allowed("sample"))
		require.True(t, ok)
		assert.Equal(t, map[string]string{"review": both["review"]}, got)
	})
	t.Run("a declared agent without a description is absent whether listed or not", func(t *testing.T) {
		t.Parallel()
		for _, names := range [][]string{{"sample", "zeta"}, {"sample"}} {
			got, ok := agentDescriptions(t, agents+allowed(names...))
			require.True(t, ok)
			assert.Equal(t, both, got, "%v", names)
		}
	})
	t.Run("an allowed name that is not declared is left out, not an error", func(t *testing.T) {
		t.Parallel()
		got, ok := agentDescriptions(t, allowed("sample", "ghost"))
		require.True(t, ok)
		assert.Equal(t, both, got)
	})
	t.Run("no variable when no callable agent has a description", func(t *testing.T) {
		t.Parallel()
		// Without the review persona, and with the default sample removed, no callable agent is described.
		args := append(mockArgs(), "-f", fixture("orchestration"),
			"-f", valuesFile(t, "agents:\n  sample: null\n"), "-f", valuesFile(t, agents+allowed("zeta", "ghost")))
		assert.NotContains(t, envOf(t, parseDocs(t, renderOK(t, args...))), "DRYDOCK_AGENT_DESCRIPTIONS")
	})
	t.Run("no variable without a decision model", func(t *testing.T) {
		t.Parallel()
		for _, args := range [][]string{
			append(decisionOrchestrationArgs(), "--set", "orchestration.decisionModel=null"),
			append([]string{"-f", overlay("anthropic")}, orchestrationArgs()...),
			orchestrationArgs(),
		} {
			env := envOf(t, parseDocs(t, renderOK(t, args...)))
			assert.NotContains(t, env, "DRYDOCK_AGENT_DESCRIPTIONS")
		}
	})
	t.Run("a description with quotes and a backslash survives intact", func(t *testing.T) {
		t.Parallel()
		for _, desc := range []string{
			`say "hi" and 'bye', C:\path\n <b>bold</b> & more`,
			`trailing backslash \`,
			`{{ .Values }} # not a comment: x`,
			"caf\u00e9 \U0001F680",
		} {
			data, err := yaml.Marshal(object{"agents": object{"zeta": object{
				"description": desc, "harness": "kagent",
				"models": []any{object{"use": "claude-opus-5-6"}}, "prompt": object{"text": "hi"},
			}}})
			require.NoError(t, err)
			got, ok := agentDescriptions(t, string(data)+allowed("sample", "zeta"))
			require.True(t, ok, desc)
			assert.Equal(t, desc, got["zeta"])
		}
	})
	t.Run("31 entries with the two declared agents the list omits among them", func(t *testing.T) {
		t.Parallel()
		// The release declares sample and review, so 29 more listed names reach the cap of 31.
		names := make([]string, 29)
		var decl strings.Builder
		decl.WriteString("agents:\n")
		for i := range names {
			names[i] = "agent-" + strconv.Itoa(i)
			decl.WriteString("  " + names[i] + ":\n    description: d\n    harness: kagent\n    models:\n      - use: claude-opus-5-6\n    prompt:\n      text: hi\n")
		}
		got, ok := agentDescriptions(t, decl.String()+allowed(names...))
		require.True(t, ok)
		assert.Len(t, got, 31)
		assert.Subset(t, got, both)
	})
}

// TestDecisionModelWithAgentOutputSchema renders a decision model next to an
// agent with outputSchemaJSON: the agent checks run for every agent whatever the
// decision model is, so a bad schema is refused with one declared.
func TestDecisionModelWithAgentOutputSchema(t *testing.T) {
	t.Parallel()
	const schema = `{"type":"object","properties":{"ok":{"type":"boolean"}}}`

	t.Run("a valid schema renders beside the decision model", func(t *testing.T) {
		t.Parallel()
		args := append(decisionOrchestrationArgs(), "-f", valuesFile(t, "agents:\n  sample:\n    outputSchemaJSON: '"+schema+"'\n"))
		docs := parseDocs(t, renderOK(t, args...))
		assert.Contains(t, decisionListeners(t, docs), "decisions")
		assert.Contains(t, renderOK(t, args...), "outputSchema:")
	})

	tests := []struct {
		name    string
		values  string
		wantErr string
	}{
		{"an output schema that is not a JSON object",
			"agents:\n  sample:\n    outputSchemaJSON: '[1]'\n",
			"agents.sample.outputSchemaJSON: must be a non-empty JSON object"},
		{"a strict flag without a schema",
			"agents:\n  sample:\n    outputSchemaStrict: true\n",
			"agents.sample.outputSchemaStrict: requires outputSchemaJSON"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			args := append(decisionOrchestrationArgs(), "--skip-schema-validation", "-f", valuesFile(t, tt.values))
			res := helmTemplate(t, args...)
			assert.NotEqual(t, 0, res.exit, "must be rejected")
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, tt.wantErr)
		})
	}
}
