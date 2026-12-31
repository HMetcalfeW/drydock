package charts_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrivateOrchestrationGateway(t *testing.T) {
	t.Parallel()
	docs := parseDocs(t, renderOK(t, orchestrationArgs()...))
	params := named(t, docs, "AgentgatewayParameters", "orchestration")
	assert.Equal(t, object{"name": "orchestration", "namespace": "kagent"}, params["metadata"])
	assert.Equal(t, wantGatewayImage(t), at2(params, "spec", "image"))
	assert.Equal(t, object{"spec": object{"type": "ClusterIP"}}, at2(params, "spec", "service"))
	assert.Equal(t, wantGatewayDeployment(), at2(params, "spec", "deployment"))
	assert.Empty(t, gatewayHardeningViolations(t, params, "orchestration"))
	spec, ok := params["spec"].(object)
	require.True(t, ok)
	assert.Len(t, spec, 6, "orchestration AgentgatewayParameters spec holds only image, resources, service, deployment, logging and rawConfig")
	assert.Equal(t, "json", at2(params, "spec", "logging", "format"))
	logs := at2(params, "spec", "rawConfig", "frontendPolicies", "accessLog")
	assert.Equal(t, object{
		"remove": []any{"http.path", "url.query"},
		"add": object{
			"drydock_acceptance_id": `"x-drydock-acceptance-id" in request.headers && ` +
				`request.headers["x-drydock-acceptance-id"].matches("^drydock-acceptance-[0-9a-f]{32}$") ` +
				`? request.headers["x-drydock-acceptance-id"] : null`,
			"drydock_path": `request.path in ["/mcp"] || request.path.matches("` + agentPathPattern + `") ` +
				`? request.path : "unmatched"`,
		},
	}, logs)
	gateway := named(t, docs, "Gateway", "orchestration")
	assert.Equal(t, "agentgateway", at2(gateway, "spec", "gatewayClassName"))
	assert.Equal(t, object{"name": "orchestration", "group": "agentgateway.dev", "kind": "AgentgatewayParameters"},
		at2(gateway, "spec", "infrastructure", "parametersRef"))
	assert.Equal(t, []any{object{
		"name": "https", "port": float64(443), "protocol": "HTTPS", "hostname": "orchestration.test",
		"tls": object{"mode": "Terminate", "certificateRefs": []any{object{"name": "orchestration-tls"}}},
		"allowedRoutes": object{
			"namespaces": object{"from": "Same"},
			"kinds":      []any{object{"group": "gateway.networking.k8s.io", "kind": "HTTPRoute"}},
		},
	}}, at2(gateway, "spec", "listeners"))
	for _, obj := range []object{params, gateway} {
		assert.Equal(t, "kagent", at2(obj, "metadata", "namespace"))
	}
	assert.Empty(t, ofKind(docs, "Secret"))
}

func TestOrchestrationRouteReachesOnlyFilter(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		agent string
		paths []string
	}{
		{"sample and review", "", []string{"/agents/kagent/sample", "/agents/kagent/review"}},
		{"only review listed, the declared sample too", "review", []string{"/agents/kagent/review", "/agents/kagent/sample"}},
		{"explicit agent beside the declared ones", "e2e-claude-sonnet-5-5",
			[]string{"/agents/kagent/e2e-claude-sonnet-5-5", "/agents/kagent/review", "/agents/kagent/sample"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args := orchestrationArgs()
			if tc.agent != "" {
				args = append(args, "--set", "orchestration.allowedAgents={"+tc.agent+"}")
			}
			docs := parseDocs(t, renderOK(t, args...))
			route := named(t, docs, "HTTPRoute", "orchestration")
			assert.Equal(t, "kagent", at2(route, "metadata", "namespace"))
			assert.Equal(t, []any{object{"name": "orchestration", "sectionName": "https"}}, at2(route, "spec", "parentRefs"))
			assert.Equal(t, []any{"orchestration.test"}, at2(route, "spec", "hostnames"))
			rules, ok := at2(route, "spec", "rules").([]any)
			require.True(t, ok)
			require.Len(t, rules, 1)
			assert.Equal(t, []any{object{"name": "orchestration-filter", "port": float64(8080)}}, at2(rules[0], "backendRefs"))
			assert.Equal(t, mustParse(`
- type: ResponseHeaderModifier
  responseHeaderModifier:
    set: [{name: X-Drydock-Edge, value: agentgateway}]
`), at2(rules[0], "filters"))
			match := func(method, path string) object {
				return object{"method": method, "path": object{"type": "Exact", "value": path}}
			}
			want := []any{match("POST", "/mcp"), match("GET", "/mcp")}
			for _, path := range tc.paths {
				want = append(want, match("POST", path), match("GET", path+"/.well-known/agent-card.json"))
			}
			assert.ElementsMatch(t, want, at2(rules[0], "matches"))
			// A per-request workspace is reachable only through the MCP tools: no path names a run.
			matches, ok := at2(rules[0], "matches").([]any)
			require.True(t, ok)
			for _, m := range matches {
				assert.Equal(t, "Exact", at2(m, "path", "type"))
				assert.NotContains(t, at2(m, "path", "value"), "dd-run")
			}
		})
	}
}

func TestOrchestrationAllowedAgentsLimit(t *testing.T) {
	t.Parallel()
	agents := make([]string, 30)
	for i := range agents {
		agents[i] = fmt.Sprintf("agent-%d", i)
	}
	// The release declares sample and review, which the computed list holds after the listed names.
	renderArgs := func(listed int) []string {
		return append(orchestrationArgs(), "--set", "orchestration.allowedAgents={"+strings.Join(agents[:listed], ",")+"}")
	}
	docs := parseDocs(t, renderOK(t, renderArgs(29)...))
	route := named(t, docs, "HTTPRoute", "orchestration")
	rules, ok := at2(route, "spec", "rules").([]any)
	require.True(t, ok)
	require.Len(t, rules, 1)
	assert.Len(t, at2(rules[0], "matches"), 64)

	res := helmTemplate(t, renderArgs(30)...)
	assert.NotZero(t, res.exit)
	assert.Empty(t, res.stdout)
	assert.Contains(t, res.stderr, "agents and orchestration.allowedAgents")
}

func TestOrchestrationGatewayTakesNoInClusterTraffic(t *testing.T) {
	t.Parallel()
	docs := parseDocs(t, renderOK(t, orchestrationArgs()...))
	policy := named(t, docs, "NetworkPolicy", "orchestration-gateway")
	assert.Equal(t, "kagent", at2(policy, "metadata", "namespace"))
	assert.Equal(t, mustParse(`
podSelector:
  matchLabels: {gateway.networking.k8s.io/gateway-name: orchestration}
policyTypes: [Ingress]
ingress: []
`), policy["spec"])
	for _, s := range collectStrings(policy) {
		assert.NotContains(t, s, "0.0.0.0/0")
	}
	assert.False(t, hasKey(policy, "ipBlock"))
	assert.False(t, hasKey(policy, "from"))
	assert.False(t, emptySelector(policy))

	t.Run("disabled renders no gateway policy", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, append(orchestrationArgs(), "--set", "orchestration.enabled=false")...))
		assert.Nil(t, find(docs, "NetworkPolicy", "orchestration-gateway"))
	})
}

func TestOrchestrationFilterScope(t *testing.T) {
	t.Parallel()
	docs := parseDocs(t, renderOK(t, orchestrationArgs()...))
	policy := named(t, docs, "NetworkPolicy", "orchestration-filter")
	assert.Equal(t, "kagent", at2(policy, "metadata", "namespace"))
	assert.Equal(t, mustParse(`
podSelector:
  matchLabels: {app.kubernetes.io/name: orchestration-filter}
policyTypes: [Ingress]
ingress:
  - from:
      - podSelector:
          matchLabels:
            app.kubernetes.io/name: orchestration
            gateway.networking.k8s.io/gateway-name: orchestration
    ports: [{protocol: TCP, port: 8080}]
`), policy["spec"])
	role := named(t, docs, "ClusterRole", "drydock-orchestration-tokenreview")
	assert.Equal(t, []any{object{"apiGroups": []any{"authentication.k8s.io"}, "resources": []any{"tokenreviews"}, "verbs": []any{"create"}}}, role["rules"])
	binding := named(t, docs, "ClusterRoleBinding", "drydock-orchestration-tokenreview")
	assert.Equal(t, object{"kind": "ClusterRole", "apiGroup": "rbac.authorization.k8s.io", "name": "drydock-orchestration-tokenreview"}, binding["roleRef"])
	assert.Equal(t, []any{object{"kind": "ServiceAccount", "name": "orchestration-filter", "namespace": "kagent"}}, binding["subjects"])
	assert.Len(t, ofKind(docs, "ClusterRoleBinding"), 1)
	// The filter's one namespaced grant is the per-request creator's (admission_test.go pins it).
	assert.Equal(t, []string{creatorRole}, namesOf(docs, "RoleBinding"))
	assert.Equal(t, wantRole, named(t, docs, "Role", "drydock-orchestrator")["rules"])
	deployment := named(t, docs, "Deployment", "orchestration-filter")
	assert.Equal(t, "kagent", at2(deployment, "metadata", "namespace"))
	pod := at2(deployment, "spec", "template", "spec")
	assert.Equal(t, "orchestration-filter", at2(pod, "serviceAccountName"))
	gracePeriod, ok := at2(pod, "terminationGracePeriodSeconds").(float64)
	require.True(t, ok)
	assert.InDelta(t, 120, gracePeriod, 0)
	assert.Equal(t, true, at2(pod, "securityContext", "runAsNonRoot"))
	containers, ok := at2(pod, "containers").([]any)
	require.True(t, ok)
	require.Len(t, containers, 1)
	assert.Equal(t, "drydock/orchestration-filter:dev", at2(containers[0], "image"))
	probe := at2(containers[0], "readinessProbe")
	assert.Equal(t, "/readyz", at2(probe, "httpGet", "path"))
	assert.Equal(t, "http", at2(probe, "httpGet", "port"))
	periodSeconds, ok := at2(probe, "periodSeconds").(float64)
	require.True(t, ok)
	assert.InDelta(t, 2, periodSeconds, 0)
	timeoutSeconds, ok := at2(probe, "timeoutSeconds").(float64)
	require.True(t, ok)
	assert.InDelta(t, 1, timeoutSeconds, 0)
	failureThreshold, ok := at2(probe, "failureThreshold").(float64)
	require.True(t, ok)
	assert.InDelta(t, 2, failureThreshold, 0)
	assert.Less(t, periodSeconds*failureThreshold, float64(10))
	assert.Less(t, float64(10+95), gracePeriod)
	assert.Equal(t, mustParse(`
- {name: DRYDOCK_GATEWAY_HOSTNAME, value: orchestration.test}
- {name: DRYDOCK_GATEWAY_PUBLIC_PORT, value: "443"}
- {name: DRYDOCK_TOKEN_AUDIENCE, value: kagent-invocation}
- {name: DRYDOCK_ALLOWED_SUBJECTS, value: 'system:serviceaccount:kagent:reviewer-a,system:serviceaccount:kagent:reviewer-b'}
- {name: DRYDOCK_ALLOWED_AGENTS, value: 'sample,review'}
- name: DRYDOCK_AGENT_DEFINITIONS
  value: '{"review":{"model":"claude-opus-5-6","provider":"mock"},"sample":{"model":"claude-opus-5-6","provider":"mock"}}'
- {name: DRYDOCK_WORKSPACE_AGENTS, value: '["sample"]'}
- {name: DRYDOCK_MAX_REPOSITORY_MIB, value: "250"}
- {name: DRYDOCK_MAX_RUNS, value: "20"}
- {name: DRYDOCK_RUN_START_MINUTES, value: "5"}
- {name: DRYDOCK_RUN_MAX_AGE_HOURS, value: "24"}
- {name: DRYDOCK_ROUTING_CONFIDENCE, value: "0.7"}
- {name: DRYDOCK_RESULT_PAGE_KIB, value: "128"}
- {name: DRYDOCK_LIST_RUNS, value: "20"}
- {name: DRYDOCK_MAX_CALLS, value: "48"}
- {name: GOMEMLIMIT, value: 1536MiB}
`), at2(containers[0], "env"))
	service := named(t, docs, "Service", "orchestration-filter")
	assert.Equal(t, "ClusterIP", at2(service, "spec", "type"))
	assert.Equal(t, "kagent", at2(service, "metadata", "namespace"))
}

func TestOrchestrationAdvertisedPort(t *testing.T) {
	t.Parallel()
	args := append(orchestrationArgs(), "--set", "orchestration.hostname=localhost", "--set", "orchestration.publicPort=18443")
	docs := parseDocs(t, renderOK(t, args...))
	route := named(t, docs, "HTTPRoute", "orchestration")
	assert.Equal(t, []any{"localhost"}, at2(route, "spec", "hostnames"))
	gateway := named(t, docs, "Gateway", "orchestration")
	listeners, ok := at2(gateway, "spec", "listeners").([]any)
	require.True(t, ok)
	require.Len(t, listeners, 1)
	assert.InDelta(t, 443, at2(listeners[0], "port"), 0)
	assert.Equal(t, "localhost", at2(listeners[0], "hostname"))

	deployment := named(t, docs, "Deployment", "orchestration-filter")
	containers, ok := at2(deployment, "spec", "template", "spec", "containers").([]any)
	require.True(t, ok)
	require.Len(t, containers, 1)
	assert.Contains(t, at2(containers[0], "env"), object{"name": "DRYDOCK_GATEWAY_PUBLIC_PORT", "value": "18443"})
}

func TestOrchestrationValuesFailClosed(t *testing.T) {
	t.Parallel()
	t.Run("disabled omits the orchestration templates", func(t *testing.T) {
		t.Parallel()
		out := renderOK(t, append(orchestrationArgs(), "--set", "orchestration.enabled=false")...)
		assert.NotContains(t, out, "templates/orchestration/")
		// The admission policies name the filter's identity in every case; nothing else may.
		assert.Equal(t, 2, strings.Count(out, creatorUser))
		out = strings.ReplaceAll(out, creatorUser, "")
		assert.NotContains(t, out, "orchestration-filter")
		assert.Empty(t, ofKind(parseDocs(t, out), "RoleBinding"))
	})
	t.Run("all enabled inputs are required", func(t *testing.T) {
		t.Parallel()
		res := helmTemplate(t, "--set", "orchestration.enabled=true")
		assert.NotZero(t, res.exit)
		assert.Empty(t, res.stdout)
		for _, field := range []string{"hostname", "tlsSecretRef", "filterImage", "allowedSubjects"} {
			assert.Contains(t, res.stderr, field)
		}
		assert.NotContains(t, res.stderr, "allowedAgents", "the list is optional")
	})
	for _, tc := range []struct{ name, override, field string }{
		{"wildcard hostname", "hostname=*.test", "hostname"},
		{"IP literal", "hostname=127.0.0.1", "hostname"},
		{"other single-label hostname", "hostname=review", "hostname"},
		{"hostname with port", "hostname=localhost:18443", "hostname"},
		{"zero public port", "publicPort=0", "publicPort"},
		{"out-of-range public port", "publicPort=65536", "publicPort"},
		{"non-integer public port", "publicPort=port", "publicPort"},
		{"non-boolean switch", "enabled=maybe", "enabled"},
		{"invalid Secret reference", "tlsSecretRef=other/edge", "tlsSecretRef"},
		{"image without version", "filterImage=drydock/filter", "filterImage"},
		{"inline credential key", "token=synthetic", "token"},
		{"non-ServiceAccount subject", "allowedSubjects={reviewer}", "allowedSubjects"},
		{"empty subjects", "allowedSubjects=[]", "allowedSubjects"},
		{"duplicate subjects", "allowedSubjects={system:serviceaccount:kagent:reviewer,system:serviceaccount:kagent:reviewer}", "allowedSubjects"},
		{"namespace-qualified agent name", "allowedAgents={other/admin}", "allowedAgents"},
		{"empty agents", "allowedAgents=[]", "allowedAgents"},
		{"duplicate agent names", "allowedAgents={sample,sample}", "allowedAgents"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			set := "--set"
			if tc.override == "allowedSubjects=[]" || tc.override == "allowedAgents=[]" {
				set = "--set-json"
			}
			res := helmTemplate(t, append(orchestrationArgs(), set, "orchestration."+tc.override)...)
			assert.NotZero(t, res.exit)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, tc.field)
		})
	}
}

func TestOrchestrationRepositorySizeLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"the default", nil, "250"},
		{"an operator's value", []string{"--set", "orchestration.maxRepositoryMiB=1"}, "1"},
		{"the largest, written as a whole number", []string{"--set", "orchestration.maxRepositoryMiB=102400"}, "102400"},
		// A release from before the value carries an orchestration key without it.
		{"a release without the value", []string{"--set", "orchestration.maxRepositoryMiB=null"}, "250"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := envOf(t, parseDocs(t, renderOK(t, append(orchestrationArgs(), tc.args...)...)))
			assert.Equal(t, tc.want, env["DRYDOCK_MAX_REPOSITORY_MIB"])
		})
	}
	for _, tc := range []struct{ name, set, value string }{
		{"zero", "--set", "0"},
		{"negative", "--set", "-1"},
		{"beyond the bound", "--set", "102401"},
		{"a fraction", "--set", "1.5"},
		{"a text", "--set-string", "250"},
		{"no limit", "--set", "false"},
	} {
		t.Run(tc.name+" is refused", func(t *testing.T) {
			t.Parallel()
			res := helmTemplate(t, append(orchestrationArgs(), tc.set, "orchestration.maxRepositoryMiB="+tc.value)...)
			assert.NotZero(t, res.exit)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, "maxRepositoryMiB")
		})
	}
}

// definition is one entry of DRYDOCK_AGENT_DEFINITIONS.
type definition struct {
	Model    string `json:"model"`
	Provider string `json:"provider"`
}

// agentDefinitions renders the filter with the given args and returns the raw DRYDOCK_AGENT_DEFINITIONS
// and the parsed object, or "" and nil with false when the variable is not set.
func agentDefinitions(t *testing.T, args ...string) (string, map[string]definition, bool) {
	t.Helper()
	raw, ok := envOf(t, parseDocs(t, renderOK(t, args...)))["DRYDOCK_AGENT_DEFINITIONS"]
	if !ok {
		return "", nil, false
	}
	var got map[string]definition
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	require.NoError(t, dec.Decode(&got), raw)
	return raw, got, true
}

func TestOrchestrationAgentDefinitions(t *testing.T) {
	t.Parallel()
	const zeta = "agents:\n  zeta:\n    harness: kagent\n    models:\n      - use: claude-sonnet-5-5\n    prompt:\n      text: hi\n"
	allowed := func(names ...string) string {
		return "orchestration:\n  allowedAgents: [" + strings.Join(names, ", ") + "]\n"
	}
	mock := func(model string) definition { return definition{Model: model, Provider: "mock"} }

	tests := []struct {
		name   string
		args   []string
		values string
		want   map[string]definition
	}{
		{"the allowed agents the release declares", decisionOrchestrationArgs(), "",
			map[string]definition{"sample": mock("claude-opus-5-6"), "review": mock("claude-opus-5-6")}},
		{"an allowed name that is not declared is left out", decisionOrchestrationArgs(), allowed("sample", "ghost"),
			map[string]definition{"sample": mock("claude-opus-5-6"), "review": mock("claude-opus-5-6")}},
		{"a declared agent the list omits is defined too", decisionOrchestrationArgs(), allowed("sample"),
			map[string]definition{"sample": mock("claude-opus-5-6"), "review": mock("claude-opus-5-6")}},
		{"the model is the agent's first model", decisionOrchestrationArgs(), zeta + allowed("zeta", "sample"),
			map[string]definition{"zeta": mock("claude-sonnet-5-5"), "sample": mock("claude-opus-5-6"), "review": mock("claude-opus-5-6")}},
		{"an e2e name nobody declared is left out", decisionOrchestrationArgs(), allowed("e2e-claude-sonnet-5-5", "review"),
			map[string]definition{"sample": mock("claude-opus-5-6"), "review": mock("claude-opus-5-6")}},
		{"without a decision model", orchestrationArgs(), "",
			map[string]definition{"sample": mock("claude-opus-5-6"), "review": mock("claude-opus-5-6")}},
		{"a mixed release names each model's own provider type", append([]string{"-f", overlay("anthropic")}, orchestrationArgs()...),
			"models:\n  claude-sonnet-5-5:\n    provider: mock\n" + zeta + allowed("zeta", "sample"),
			map[string]definition{
				"zeta":   {Model: "claude-sonnet-5-5", Provider: "mock"},
				"sample": {Model: "claude-opus-5-6", Provider: "anthropic"},
				"review": {Model: "claude-opus-5-6", Provider: "anthropic"},
			}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			args := tc.args
			if tc.values != "" {
				args = append(append([]string{}, args...), "-f", valuesFile(t, tc.values))
			}
			_, got, ok := agentDefinitions(t, args...)
			require.True(t, ok)
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("the encoding is sorted by name and compact", func(t *testing.T) {
		t.Parallel()
		raw, _, ok := agentDefinitions(t, decisionOrchestrationArgs()...)
		require.True(t, ok)
		assert.Equal(t, `{"review":{"model":"claude-opus-5-6","provider":"mock"},"sample":{"model":"claude-opus-5-6","provider":"mock"}}`, raw) //nolint:testifylint // the exact bytes are the claim: JSONEq would ignore the order
		other, _, _ := agentDefinitions(t, append(decisionOrchestrationArgs(), "--set", "orchestration.allowedAgents={sample,review}")...)
		assert.Equal(t, raw, other, "the order of allowedAgents does not change the value")
	})
	t.Run("no variable when no allowed agent is declared", func(t *testing.T) {
		t.Parallel()
		// Without the review persona, and with the default sample removed, the list holds the only names.
		args := append(mockArgs(), "-f", fixture("orchestration"), "-f", valuesFile(t, "agents:\n  sample: null\n"),
			"-f", valuesFile(t, allowed("ghost", "e2e-x")))
		_, _, ok := agentDefinitions(t, args...)
		assert.False(t, ok)
	})
	t.Run("no variable and no filter when orchestration is off", func(t *testing.T) {
		t.Parallel()
		docs := parseDocs(t, renderOK(t, append(decisionOrchestrationArgs(), "--set", "orchestration.enabled=false")...))
		assert.Nil(t, find(docs, "Deployment", "orchestration-filter"))
	})
	t.Run("the variable does not depend on the decision model", func(t *testing.T) {
		t.Parallel()
		_, withModel, ok := agentDefinitions(t, decisionOrchestrationArgs()...)
		require.True(t, ok)
		_, without, ok := agentDefinitions(t, append(decisionOrchestrationArgs(), "--set", "orchestration.decisionModel=null")...)
		require.True(t, ok)
		assert.Equal(t, withModel, without)
	})
}

// TestOrchestrationAgentDefinitionsEveryProfile checks the variable under every profile the goldens cover
// with orchestration on: valid JSON, every agent the release declares, listed or not, the model each agent's
// AgentTemplate names and the provider type that serves it, and nothing a deployment file holds.
func TestOrchestrationAgentDefinitionsEveryProfile(t *testing.T) {
	t.Parallel()
	for _, c := range cases() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			args := append(c.args(), orchestrationArgs()...)
			out := renderOK(t, args...)
			docs := parseDocs(t, out)
			// The probe's Agent comes from subscription mode, not from agents, and only the list admits it. A
			// build agent is declared with a template and no Agent.
			declared := slices.DeleteFunc(namesOf(docs, "Agent"), func(name string) bool { return name == "subscription-probe" })
			declared = append(declared, buildAgentNames(docs)...)
			require.Subset(t, declared, []string{"sample", "review"})
			want := map[string]definition{}
			for _, name := range declared {
				// A definition names the drydock model, without the level of the ModelConfig.
				model, _ := personaLevel(str(named(t, docs, "AgentTemplate", name), "spec", "modelConfig", "name"))
				provider, ok := c.models[model]
				require.True(t, ok, "%s: no provider type for %s", c.name, model)
				want[name] = definition{Model: model, Provider: provider}
			}
			raw, got, ok := agentDefinitions(t, args...)
			require.True(t, ok)
			assert.Equal(t, want, got)
			// The region, the upstream model IDs, the OpenRouter slugs and hosts, any base URL and the
			// Secret names stay in the objects that need them.
			for _, banned := range []string{fixtureRegion, "claude-example", "http", "/", ".svc", "Secret", bedrockSecretName, openrouterSecretName} {
				assert.NotContains(t, raw, banned, c.name)
			}
			facts := loadExampleFacts()
			for _, slug := range facts.slugs {
				assert.NotContains(t, raw, slug, c.name)
			}
			for _, host := range facts.hosts {
				assert.NotContains(t, raw, host, c.name)
			}
		})
	}
}
