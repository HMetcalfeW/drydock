package e2eguard_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
