package e2eguard_test

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/HMetcalfeW/drydock/internal/e2eguard"
)

const (
	mockBaseURL = "http://mock-llm.drydock-inference.svc.cluster.local:8080/v1"
	orURL       = "http://mock-llm.drydock-inference.svc.cluster.local:8080/api/v1"
)

// TestLiveModelGuard is the negative proof for the TestMain guard: the suite refuses to start when a
// model could reach a live provider.
func TestLiveModelGuard(t *testing.T) {
	mockModel := e2eguard.ModelSpec{Name: "claude-haiku-5-5", Provider: "OpenAI", BaseURL: mockBaseURL}
	spec := func(name, provider, baseURL string) e2eguard.ModelSpec {
		return e2eguard.ModelSpec{Name: name, Provider: provider, BaseURL: baseURL}
	}
	root := e2eguard.MockRoot
	custom := func(name, baseURL string, formats ...string) e2eguard.ModelSpec {
		return e2eguard.ModelSpec{Name: name, Provider: "Custom", BaseURL: baseURL, Formats: formats}
	}
	withFields := func(m e2eguard.ModelSpec, fields ...string) e2eguard.ModelSpec {
		m.CustomFields = fields
		return m
	}
	tests := []struct {
		name  string
		specs []e2eguard.ModelSpec
		want  []string // model names expected to be flagged
	}{
		{"mock", []e2eguard.ModelSpec{mockModel}, nil},
		{"dead backend in the cluster", []e2eguard.ModelSpec{spec("m", "OpenAI", "http://dead-llm.drydock-inference.svc.cluster.local:8080/v1")}, nil},
		{"bedrock at the mock", []e2eguard.ModelSpec{spec("m", "Bedrock", root)}, nil},
		{"bedrock at the mock, trailing slash", []e2eguard.ModelSpec{spec("m", "Bedrock", root+"/")}, nil},
		{"openrouter at the mock", []e2eguard.ModelSpec{spec("m", "Openrouter", orURL)}, nil},
		{"openrouter at the mock, trailing slash", []e2eguard.ModelSpec{spec("m", "Openrouter", orURL+"/")}, nil},
		{"openrouter without a baseURL", []e2eguard.ModelSpec{spec("r", "Openrouter", "")}, []string{"r"}},
		{"openrouter at its live API", []e2eguard.ModelSpec{spec("r", "Openrouter", "https://openrouter.ai/api/v1")}, []string{"r"}},
		{"openrouter at the mock with no path", []e2eguard.ModelSpec{spec("r", "Openrouter", root)}, []string{"r"}},
		{"openrouter at the mock's /v1", []e2eguard.ModelSpec{spec("r", "Openrouter", root+"/v1")}, []string{"r"}},
		{"openrouter at another API path", []e2eguard.ModelSpec{spec("r", "Openrouter", root+"/api/v2")}, []string{"r"}},
		{"openrouter below the API path", []e2eguard.ModelSpec{spec("r", "Openrouter", orURL+"/chat/completions")}, []string{"r"}},
		{"openrouter with two trailing slashes", []e2eguard.ModelSpec{spec("r", "Openrouter", orURL+"//")}, []string{"r"}},
		{"openrouter over https", []e2eguard.ModelSpec{spec("r", "Openrouter", "https://mock-llm.drydock-inference.svc.cluster.local:8080/api/v1")}, []string{"r"}},
		{"openrouter at another port", []e2eguard.ModelSpec{spec("r", "Openrouter", "http://mock-llm.drydock-inference.svc.cluster.local:8081/api/v1")}, []string{"r"}},
		{"openrouter at another in-cluster service", []e2eguard.ModelSpec{spec("r", "Openrouter", "http://dead-llm.drydock-inference.svc.cluster.local:8080/api/v1")}, []string{"r"}},
		{"openrouter at a lookalike host", []e2eguard.ModelSpec{spec("r", "Openrouter", "http://mock-llm.drydock-inference.svc.cluster.local.example.test:8080/api/v1")}, []string{"r"}},
		{"openrouter with the mock as user information", []e2eguard.ModelSpec{spec("r", "Openrouter", "http://mock-llm.drydock-inference.svc.cluster.local:8080@openrouter.ai/api/v1")}, []string{"r"}},
		{"provider spelled OpenRouter", []e2eguard.ModelSpec{spec("r", "OpenRouter", orURL)}, []string{"r"}},
		{"one bad openrouter model among good ones", []e2eguard.ModelSpec{mockModel, spec("ok", "Openrouter", orURL), spec("r", "Openrouter", ""), spec("b", "Bedrock", root)}, []string{"r"}},
		{"anthropic", []e2eguard.ModelSpec{spec("a", "Anthropic", "")}, []string{"a"}},
		{"bedrock without a baseURL", []e2eguard.ModelSpec{spec("b", "Bedrock", "")}, []string{"b"}},
		{"bedrock at another URL", []e2eguard.ModelSpec{spec("b", "Bedrock", "https://bedrock-runtime.us-east-1.amazonaws.com")}, []string{"b"}},
		{"openai without a baseURL", []e2eguard.ModelSpec{spec("o", "OpenAI", "")}, []string{"o"}},
		{"openai outside the cluster", []e2eguard.ModelSpec{spec("o", "OpenAI", "https://api.example.test/v1")}, []string{"o"}},
		{"cluster name only as a prefix", []e2eguard.ModelSpec{spec("o", "OpenAI", "http://x.svc.cluster.local.example.test/v1")}, []string{"o"}},
		{"https to a cluster name", []e2eguard.ModelSpec{spec("o", "OpenAI", "https://x.svc.cluster.local/v1")}, []string{"o"}},
		{"unknown provider", []e2eguard.ModelSpec{spec("u", "Gemini", "")}, []string{"u"}},
		{"custom decisions at the mock's /v1", []e2eguard.ModelSpec{custom("d", mockBaseURL, "Decisions")}, nil},
		{"custom decisions at the mock's /api/v1", []e2eguard.ModelSpec{custom("d", orURL, "Decisions")}, nil},
		{"custom decisions with a trailing slash", []e2eguard.ModelSpec{custom("d", mockBaseURL+"/", "Decisions")}, nil},
		{"custom decisions at OpenRouter's live API", []e2eguard.ModelSpec{custom("d", "https://openrouter.ai/api/v1", "Decisions")}, []string{"d"}},
		{"custom decisions without a baseURL", []e2eguard.ModelSpec{custom("d", "", "Decisions")}, []string{"d"}},
		{"custom decisions at another in-cluster service", []e2eguard.ModelSpec{custom("d", "http://dead-llm.drydock-inference.svc.cluster.local:8080/v1", "Decisions")}, []string{"d"}},
		{"custom decisions at the mock with no path", []e2eguard.ModelSpec{custom("d", root, "Decisions")}, []string{"d"}},
		{"custom completions at the mock's /v1", []e2eguard.ModelSpec{custom("s", mockBaseURL, "Completions")}, nil},
		{"custom completions with a trailing slash", []e2eguard.ModelSpec{custom("s", mockBaseURL+"/", "Completions")}, nil},
		{"custom completions at the mock's /api/v1", []e2eguard.ModelSpec{custom("s", orURL, "Completions")}, []string{"s"}},
		{"custom completions at the mock with no path", []e2eguard.ModelSpec{custom("s", root, "Completions")}, []string{"s"}},
		{"custom completions below /v1", []e2eguard.ModelSpec{custom("s", mockBaseURL+"/chat/completions", "Completions")}, []string{"s"}},
		{"custom completions with two trailing slashes", []e2eguard.ModelSpec{custom("s", mockBaseURL+"//", "Completions")}, []string{"s"}},
		{"custom completions without a baseURL", []e2eguard.ModelSpec{custom("s", "", "Completions")}, []string{"s"}},
		{"custom completions at a self-hosted server", []e2eguard.ModelSpec{custom("s", "http://models.example.internal:8000/v1", "Completions")}, []string{"s"}},
		{"custom completions at another in-cluster service", []e2eguard.ModelSpec{custom("s", "http://dead-llm.drydock-inference.svc.cluster.local:8080/v1", "Completions")}, []string{"s"}},
		{"custom completions over https", []e2eguard.ModelSpec{custom("s", "https://mock-llm.drydock-inference.svc.cluster.local:8080/v1", "Completions")}, []string{"s"}},
		{"custom completions at another port", []e2eguard.ModelSpec{custom("s", "http://mock-llm.drydock-inference.svc.cluster.local:8081/v1", "Completions")}, []string{"s"}},
		{"custom completions with the mock as user information", []e2eguard.ModelSpec{custom("s", "http://mock-llm.drydock-inference.svc.cluster.local:8080@models.example.internal/v1", "Completions")}, []string{"s"}},
		{"custom completions with a second format", []e2eguard.ModelSpec{custom("s", mockBaseURL, "Completions", "Responses")}, []string{"s"}},
		{"the mock's two formats", []e2eguard.ModelSpec{custom("b", mockBaseURL, "Completions", "Messages")}, nil},
		{"custom completions twice", []e2eguard.ModelSpec{custom("s", mockBaseURL, "Completions", "Completions")}, []string{"s"}},
		{"custom completions with a backendRef", []e2eguard.ModelSpec{withFields(custom("s", mockBaseURL, "Completions"), "backendRef")}, []string{"s"}},
		{"custom completions with a providerOverride", []e2eguard.ModelSpec{withFields(custom("s", mockBaseURL, "Completions"), "providerOverride")}, []string{"s"}},
		{"custom with another format", []e2eguard.ModelSpec{custom("d", mockBaseURL, "Messages")}, []string{"d"}},
		{"custom with two formats", []e2eguard.ModelSpec{custom("d", mockBaseURL, "Decisions", "Completions")}, []string{"d"}},
		{"custom with no formats", []e2eguard.ModelSpec{custom("d", mockBaseURL)}, []string{"d"}},
		{"custom decisions with a backendRef", []e2eguard.ModelSpec{withFields(custom("d", mockBaseURL, "Decisions"), "backendRef")}, []string{"d"}},
		{"custom decisions with a providerOverride", []e2eguard.ModelSpec{withFields(custom("d", mockBaseURL, "Decisions"), "providerOverride")}, []string{"d"}},
		{"custom decisions with a future field", []e2eguard.ModelSpec{withFields(custom("d", mockBaseURL, "Decisions"), "someFutureField")}, []string{"d"}},
		{"custom decisions with two extra fields", []e2eguard.ModelSpec{withFields(custom("d", orURL, "Decisions"), "backendRef", "providerOverride")}, []string{"d"}},
		{"one bad model among good ones", []e2eguard.ModelSpec{mockModel, spec("b", "Bedrock", "")}, []string{"b"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := e2eguard.LiveModels(tc.specs)
			require.Len(t, got, len(tc.want), got)
			for i, name := range tc.want {
				assert.True(t, strings.HasPrefix(got[i], name+": "), got[i])
			}
		})
	}
}

func TestLiveModelDescribesOpenRouter(t *testing.T) {
	got := e2eguard.LiveModels([]e2eguard.ModelSpec{{Name: "r", Provider: "Openrouter"}})
	assert.Equal(t, []string{`r: provider Openrouter with baseURL "" is not the mock's`}, got)
}

func TestLiveModelDescribesCustom(t *testing.T) {
	tests := []struct {
		name string
		spec e2eguard.ModelSpec
		want string
	}{
		{"formats", e2eguard.ModelSpec{Name: "d", Provider: "Custom", BaseURL: mockBaseURL, Formats: []string{"Messages"}},
			`d: provider Custom with formats ["Messages"] is not decisions-only, completions-only or the mock's pair ["Completions" "Messages"]`},
		{"the pair with more", e2eguard.ModelSpec{Name: "b", Provider: "Custom", BaseURL: mockBaseURL, Formats: []string{"Completions", "Messages"}, Extra: []string{"spec.policies.auth"}},
			`b: provider Custom with formats ["Completions" "Messages"] also sets spec.policies.auth, which the chart's mock model never does`},
		{"the pair's baseURL", e2eguard.ModelSpec{Name: "b", Provider: "Custom", BaseURL: mockBaseURL + "/", Formats: []string{"Completions", "Messages"}},
			`b: provider Custom with baseURL "` + mockBaseURL + `/" is not the mock's`},
		{"completions baseURL", e2eguard.ModelSpec{Name: "s", Provider: "Custom", BaseURL: orURL, Formats: []string{"Completions"}},
			`s: provider Custom with baseURL "` + orURL + `" is not the mock's`},
		{"baseURL", e2eguard.ModelSpec{Name: "d", Provider: "Custom", BaseURL: "https://openrouter.ai/api/v1", Formats: []string{"Decisions"}},
			`d: provider Custom with baseURL "https://openrouter.ai/api/v1" is not the mock's`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, []string{tc.want}, e2eguard.LiveModels([]e2eguard.ModelSpec{tc.spec}))
		})
	}
}

func TestLiveModelsIn(t *testing.T) {
	tests := []struct {
		name    string
		json    string
		wantLen int
		wantErr string
	}{
		{"safe", `{"items":[{"metadata":{"name":"m"},"spec":{"provider":"OpenAI","baseURL":"` + mockBaseURL + `"}}]}`, 0, ""},
		{"live", `{"items":[{"metadata":{"name":"m"},"spec":{"provider":"Anthropic"}}]}`, 1, ""},
		{"openrouter at the mock", `{"items":[{"metadata":{"name":"m"},"spec":{"provider":"Openrouter","baseURL":"` + orURL + `"}}]}`, 0, ""},
		{"openrouter without a baseURL", `{"items":[{"metadata":{"name":"m"},"spec":{"provider":"Openrouter"}}]}`, 1, ""},
		{"custom decisions at the mock", `{"items":[{"metadata":{"name":"m"},"spec":{"provider":"Custom","baseURL":"` + mockBaseURL + `","custom":{"formats":[{"type":"Decisions"}]}}}]}`, 0, ""},
		{"custom decisions at the mock's /api/v1", `{"items":[{"metadata":{"name":"m"},"spec":{"provider":"Custom","baseURL":"` + orURL + `","custom":{"formats":[{"type":"Decisions"}]}}}]}`, 0, ""},
		{"custom decisions at OpenRouter", `{"items":[{"metadata":{"name":"m"},"spec":{"provider":"Custom","baseURL":"https://openrouter.ai/api/v1","custom":{"formats":[{"type":"Decisions"}]}}}]}`, 1, ""},
		{"custom completions at the mock", `{"items":[{"metadata":{"name":"m"},"spec":{"provider":"Custom","baseURL":"` + mockBaseURL + `","custom":{"formats":[{"type":"Completions"}]}}}]}`, 0, ""},
		{"custom completions elsewhere", `{"items":[{"metadata":{"name":"m"},"spec":{"provider":"Custom","baseURL":"http://models.example.internal:8000/v1","custom":{"formats":[{"type":"Completions"}]}}}]}`, 1, ""},
		{"custom completions with a second format", `{"items":[{"metadata":{"name":"m"},"spec":{"provider":"Custom","baseURL":"` + mockBaseURL + `","custom":{"formats":[{"type":"Completions"},{"type":"Responses"}]}}}]}`, 1, ""},
		{"custom formats entry of the wrong shape", `{"items":[{"metadata":{"name":"m"},"spec":{"provider":"Custom","custom":{"formats":[{"type":1}]}}}]}`, 0, "parse spec.custom of m"},
		{"policies of the wrong shape", `{"items":[{"metadata":{"name":"m"},"spec":{"provider":"Custom","policies":"none"}}]}`, 0, "parse spec.policies of m"},
		{"custom completions with a backendRef", `{"items":[{"metadata":{"name":"m"},"spec":{"provider":"Custom","baseURL":"` + mockBaseURL + `","custom":{"formats":[{"type":"Completions"}],"backendRef":{"name":"outside","kind":"Service"}}}}]}`, 1, ""},
		{"custom with another format", `{"items":[{"metadata":{"name":"m"},"spec":{"provider":"Custom","baseURL":"` + mockBaseURL + `","custom":{"formats":[{"type":"Messages"}]}}}]}`, 1, ""},
		{"custom with two formats", `{"items":[{"metadata":{"name":"m"},"spec":{"provider":"Custom","baseURL":"` + mockBaseURL + `","custom":{"formats":[{"type":"Decisions"},{"type":"Completions"}]}}}]}`, 1, ""},
		{"custom with no custom block", `{"items":[{"metadata":{"name":"m"},"spec":{"provider":"Custom","baseURL":"` + mockBaseURL + `"}}]}`, 1, ""},
		{"custom decisions with a backendRef", `{"items":[{"metadata":{"name":"m"},"spec":{"provider":"Custom","baseURL":"` + mockBaseURL + `","custom":{"formats":[{"type":"Decisions"}],"backendRef":{"name":"outside","kind":"Service"}}}}]}`, 1, ""},
		{"custom decisions with a providerOverride", `{"items":[{"metadata":{"name":"m"},"spec":{"provider":"Custom","baseURL":"` + mockBaseURL + `","custom":{"formats":[{"type":"Decisions"}],"providerOverride":"x"}}}]}`, 1, ""},
		{"custom decisions with an unknown future field", `{"items":[{"metadata":{"name":"m"},"spec":{"provider":"Custom","baseURL":"` + mockBaseURL + `","custom":{"formats":[{"type":"Decisions"}],"routeTo":{}}}}]}`, 1, ""},
		{"custom formats of the wrong shape", `{"items":[{"metadata":{"name":"m"},"spec":{"provider":"Custom","custom":{"formats":"Decisions"}}}]}`, 0, "parse spec.custom of m"},
		{"no models", `{"items":[]}`, 0, "no AgentgatewayModel"},
		{"not JSON", `nope`, 0, "parse the model list"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := e2eguard.LiveModelsIn([]byte(tc.json))
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Len(t, got, tc.wantLen)
		})
	}
}

func TestLiveModelsInNamesTheCustomField(t *testing.T) {
	got, err := e2eguard.LiveModelsIn([]byte(`{"items":[{"metadata":{"name":"d"},"spec":{"provider":"Custom","baseURL":"` + mockBaseURL +
		`","custom":{"formats":[{"type":"Decisions"}],"routeTo":{},"backendRef":{"name":"x"}}}}]}`))
	require.NoError(t, err)
	assert.Equal(t, []string{"d: provider Custom sets spec.custom.backendRef, spec.custom.routeTo, which could route somewhere other than its baseURL"}, got)
}

// TestMockPair runs the table of testdata/mock_pair.json, which hack's TestVerifyMockModelsPair runs against
// the shell guard: the two-format shape of the chart's mock models, then that shape with one part changed.
func TestMockPair(t *testing.T) {
	data, err := os.ReadFile("testdata/mock_pair.json")
	require.NoError(t, err)
	var cases []struct {
		Name string          `json:"name"`
		Safe bool            `json:"safe"`
		Spec json.RawMessage `json:"spec"`
	}
	require.NoError(t, json.Unmarshal(data, &cases))
	require.NotEmpty(t, cases)
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			got, err := e2eguard.LiveModelsIn([]byte(`{"items":[{"metadata":{"name":"m"},"spec":` + string(tc.Spec) + `}]}`))
			require.NoError(t, err)
			if tc.Safe {
				assert.Empty(t, got)
				return
			}
			require.Len(t, got, 1)
			assert.True(t, strings.HasPrefix(got[0], "m: "), got[0])
		})
	}
}

// TestMockPairIsWhatTheChartRenders: the guard takes the models the chart renders while build.enabled is on,
// so a change to them fails here before it stops the suite on a cluster.
func TestMockPairIsWhatTheChartRenders(t *testing.T) {
	data, err := os.ReadFile("../../charts/testdata/golden/mock-build.yaml")
	require.NoError(t, err)
	var items []map[string]any
	for _, doc := range bytes.Split(data, []byte("\n---\n")) {
		var object map[string]any
		require.NoError(t, yaml.Unmarshal(doc, &object))
		if object["kind"] == "AgentgatewayModel" {
			items = append(items, object)
		}
	}
	require.Len(t, items, 4, "three chat models and the decision model")
	list, err := json.Marshal(map[string]any{"items": items})
	require.NoError(t, err)
	got, err := e2eguard.LiveModelsIn(list)
	require.NoError(t, err)
	assert.Empty(t, got)
}
