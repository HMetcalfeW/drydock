//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

const (
	bedrockSecret    = "bedrock-credentials" //nolint:gosec // a Secret name, not a credential
	bedrockService   = "bedrock"
	bedrockMockRoute = "/anthropic/v1/messages"
	// profileReady is the line hack/profile.sh bedrock ends with.
	profileReady = "profile bedrock ready; requests to these models are billed to the AWS account whose credentials you supplied"
	opusModel    = "claude-opus-5-5"
	// routeHint is the failure message for a request that did not reach the mock's Messages route.
	// agentgateway chooses Messages or Converse for Bedrock from the model name after the chart's
	// model transformation (is_anthropic_model, crates/llm/src/bedrock.rs:64 and :248, called from
	// process_chat_request in crates/agentgateway/src/llm/mod.rs after read_body_resolving_model has
	// run the mutations), so the fixture IDs must contain "anthropic.claude".
	routeHint = "gateway did not use the Bedrock Messages route; see bedrock.rs is_anthropic_model"
)

// bedrockFixture is the synthetic overlay the suite installs with, read from the chart's test data.
type bedrockFixture struct {
	valuesPath string // a copy outside the repository, which profile.sh insists on
	region     string
	ids        map[string]string // drydock model name -> upstream ID
}

// loadBedrockFixture reads charts/testdata/overlay/bedrock-mock-endpoint.yaml, requires it to point
// at the mock, and writes a copy to a temp directory.
func loadBedrockFixture(t testing.TB) bedrockFixture {
	t.Helper()
	src := filepath.Join(repoRoot(t), "charts", "testdata", "overlay", "bedrock-mock-endpoint.yaml")
	data, err := os.ReadFile(src) //nolint:gosec // fixed path in the repository
	require.NoError(t, err)
	var doc struct {
		Providers map[string]struct {
			Region   string            `json:"region"`
			BaseURL  string            `json:"baseURL"`
			ModelIDs map[string]string `json:"modelIds"`
		} `json:"providers"`
	}
	require.NoError(t, yaml.Unmarshal(data, &doc))
	p, ok := doc.Providers["bedrock"]
	require.True(t, ok, "the fixture declares providers.bedrock")
	require.Equal(t, mockRoot, p.BaseURL, "the fixture must point at the mock, never at AWS")
	require.NotEmpty(t, p.Region)
	for _, m := range models {
		require.NotEmpty(t, p.ModelIDs[m], "fixture ID for %s", m)
	}
	dst := filepath.Join(t.TempDir(), "values.yaml")
	require.NoError(t, os.WriteFile(dst, data, 0o600)) //nolint:gosec // dst is under t.TempDir()
	return bedrockFixture{valuesPath: dst, region: p.Region, ids: p.ModelIDs}
}

// installBedrock runs hack/profile.sh bedrock and waits until the gateway signs requests for the
// mock. profile.sh waits for the mock only in the mock profile, so the mock is waited for here.
func installBedrock(t *testing.T, fx bedrockFixture, c awsCreds) {
	t.Helper()
	res := runIn(t, 8*time.Minute, awsEnv(t, fx.valuesPath, &c), "",
		filepath.Join(repoRoot(t), "hack", "profile.sh"), "bedrock")
	require.Equal(t, 0, res.code, "profile.sh bedrock failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	assert.Contains(t, res.combined(), profileReady)
	kubectl(t, "-n", nsInference, "rollout", "status", "deployment/mock-llm", "--timeout=300s")
	// Before any request: every model must still be safe to call.
	require.NoError(t, requireNoLiveModels())
	waitModelsAccepted(t)
	eventually(t, 2*time.Minute, 2*time.Second, "gateway signs for the mock on the Messages route ("+routeHint+")", func() (bool, string) {
		status, body := chat(t, opusModel, false)
		return status == http.StatusOK && strings.Contains(body, fx.ids[opusModel]), fmt.Sprintf("%d %s", status, body)
	})
}

// TestBedrockProfileThroughMock proves, against the in-cluster mock and never AWS, that a model on
// the bedrock provider is signed with SigV4 by agentgateway for the configured region and service,
// that the drydock name is mapped to the upstream ID, that a task works, and that a replaced Secret
// changes the signing identity. Steps run in order; each depends on the state the one before left.
func TestBedrockProfileThroughMock(t *testing.T) {
	failDiag(t)
	baseline(t)
	fx := loadBedrockFixture(t)
	creds := newAWSCreds(t)
	restoreAfterBedrock(t)
	installBedrock(t, fx, creds)

	t.Run("models are accepted on the right providers", func(t *testing.T) { // VB1
		for m, provider := range map[string]string{opusModel: "Bedrock", "claude-sonnet-5-5": "Bedrock", "claude-haiku-5-5": "OpenAI"} {
			assert.Equal(t, provider, jsonPath(t, nsInference, "agentgatewaymodel/"+m, "{.spec.provider}"), "model %s", m)
		}
	})
	t.Run("signed requests reach the mock", func(t *testing.T) { testSignedRequests(t, fx, creds) })
	t.Run("a model left on the mock is served as before", testHaikuOnMock)
	t.Run("an unknown model is refused", testUnknownModel)
	t.Run("a task on sample runs through Bedrock", func(t *testing.T) { testTask(t, fx) })
	t.Run("an unsigned request to the mock is refused", testUnsigned)
	t.Run("no session token refuses the profile", func(t *testing.T) { testNoSessionToken(t, fx) })
	t.Run("rotating the Secret changes the signing identity", func(t *testing.T) { testRotation(t, fx) })
	t.Run("a Secret without secretKey fails requests", testMissingSecretKey)
}

// callCase is one client format, model and streaming mode.
type callCase struct {
	client string // "chat" or "messages"
	model  string
	stream bool
}

func (c callCase) call(t testing.TB) (int, string) {
	t.Helper()
	if c.client == "messages" {
		return messages(t, c.model, c.stream)
	}
	return chat(t, c.model, c.stream)
}

func (c callCase) text(t testing.TB, body string) string {
	t.Helper()
	if c.client == "messages" {
		return messagesContent(t, body, c.stream)
	}
	return chatContent(t, body, c.stream)
}

// testSignedRequests is VB1 and VB3: both client formats, streaming and not, reach the mock's
// Bedrock route with a credential scope for the fixture region and service and the hashes of the
// generated credentials, with the drydock name mapped to the upstream ID.
func testSignedRequests(t *testing.T, fx bedrockFixture, c awsCreds) {
	t.Helper()
	cases := []callCase{
		{"chat", opusModel, false}, {"chat", opusModel, true},
		{"messages", opusModel, false}, {"messages", opusModel, true},
		{"chat", "claude-sonnet-5-5", false},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s/%s/stream=%t", tc.client, tc.model, tc.stream), func(t *testing.T) {
			upstream := fx.ids[tc.model]
			beforeChat, before := readBedrock(t)
			status, body := tc.call(t)
			afterChat, after := readBedrock(t)
			require.Equal(t, before.Messages+1, after.Messages, "bedrock.messages (status %d): %s\n%s", status, routeHint, body)
			require.Equal(t, before.Models[upstream]+1, after.Models[upstream], "bedrock.models must hold the rewritten ID %s: %s", upstream, routeHint)
			require.Equal(t, http.StatusOK, status, body)
			assert.Contains(t, tc.text(t, body), fmt.Sprintf(markerFmt, upstream), "the reply names the upstream ID") // VB3

			wantStreamed := before.Streamed
			if tc.stream {
				wantStreamed++
			}
			assert.Equal(t, wantStreamed, after.Streamed, "bedrock.streamed")
			assert.Equal(t, before.Rejected, after.Rejected, "bedrock.rejected")
			assert.Equal(t, beforeChat, afterChat, "chat_completions and via_gateway must not move")
			require.NotNil(t, after.Last, "the mock recorded the credential scope")
			assert.Equal(t, fx.region, after.Last.Region)
			assert.Equal(t, bedrockService, after.Last.Service)
			assert.Equal(t, sha256Hex(c.accessKeyID), after.Last.AccessKeySHA256)
			assert.Equal(t, sha256Hex(c.sessionToken), after.Last.SessionTokenSHA256)
		})
	}
}

func testHaikuOnMock(t *testing.T) {
	beforeChat, before := readBedrock(t)
	status, body := chat(t, "claude-haiku-5-5", false)
	require.Equal(t, http.StatusOK, status, body)
	assert.Equal(t, fmt.Sprintf(markerFmt, "claude-haiku-5-5"), chatContent(t, body, false))
	afterChat, after := readBedrock(t)
	assert.Equal(t, beforeChat.ViaGateway+1, afterChat.ViaGateway, "via_gateway")
	assert.Equal(t, beforeChat.ChatCompletions+1, afterChat.ChatCompletions, "chat_completions")
	assert.Equal(t, before, after, "the Bedrock route must not be touched")
}

func testUnknownModel(t *testing.T) {
	beforeChat, before := readBedrock(t)
	status, body := chat(t, "claude-opus-4", false)
	assert.Equal(t, http.StatusNotFound, status, body)
	assert.Contains(t, body, "model_not_found")
	afterChat, after := readBedrock(t)
	assert.Equal(t, beforeChat, afterChat, "the mock must not be reached")
	assert.Equal(t, before, after, "the Bedrock route must not be reached")
}

// testTask runs the whole path: kagent harness, ModelConfig, gateway, signature, mock.
func testTask(t *testing.T, fx bedrockFixture) {
	t.Helper()
	beforeChat, before := readBedrock(t)
	res := runTask(t, "sample", "say hello through bedrock")
	require.Equal(t, 0, res.code, "task failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	assert.Contains(t, res.combined(), fmt.Sprintf(markerFmt, fx.ids[opusModel]))
	afterChat, after := readBedrock(t)
	assert.GreaterOrEqual(t, after.Messages, before.Messages+1, "bedrock.messages")
	assert.Equal(t, beforeChat.ChatCompletions, afterChat.ChatCompletions, "chat_completions must not move")
	assertKagentUnchanged(t)
}

// testUnsigned sends a request straight to the mock's Bedrock route with no Authorization header.
// The API server's proxy removes an Authorization header from what it forwards, so a malformed one
// cannot be sent this way; the mock's own tests cover that shape.
func testUnsigned(t *testing.T) {
	_, before := readBedrock(t)
	body := `{"model":"unsigned","max_tokens":16,"messages":[{"role":"user","content":"x"}]}`
	res := send(t, http.MethodPost, serviceURL("mock-llm", bedrockMockRoute), "",
		map[string]string{"Content-Type": "application/json"}, body)
	assert.Equal(t, http.StatusForbidden, res.status, res.body)
	_, after := readBedrock(t)
	assert.Equal(t, before.Rejected+1, after.Rejected, "bedrock.rejected")
	assert.Equal(t, before.Messages, after.Messages, "bedrock.messages")
}

func testNoSessionToken(t *testing.T, fx bedrockFixture) {
	t.Helper()
	_, revision := releaseStatus(t)
	c := newAWSCreds(t)
	c.sessionToken = ""
	res := runIn(t, 2*time.Minute, awsEnv(t, fx.valuesPath, &c), "",
		filepath.Join(repoRoot(t), "hack", "profile.sh"), "bedrock")
	assert.NotEqual(t, 0, res.code, "a long-lived key must be refused")
	assert.Contains(t, res.combined(), "AWS_SESSION_TOKEN")
	_, after := releaseStatus(t)
	assert.Equal(t, revision, after, "a refused profile must not add a release revision")
}

// testRotation is VB2: the same script `make bedrock-credentials` runs replaces the Secret, and the
// mock must see the new identity with no gateway pod replaced or restarted. The outcome is logged
// either way, because it decides whether the Make target needs a gateway restart.
func testRotation(t *testing.T, fx bedrockFixture) {
	t.Helper()
	pods := gatewayPods(t)
	next := newAWSCreds(t)
	res := runIn(t, time.Minute, awsEnv(t, fx.valuesPath, &next), "",
		filepath.Join(repoRoot(t), "profiles", "secrets", "k8s", "put-aws-secret.sh"), nsInference, bedrockSecret)
	require.Equal(t, 0, res.code, "put-aws-secret.sh failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)

	start := time.Now()
	eventually(t, time.Minute, time.Second,
		"VB2 refuted: the gateway keeps signing with the old credentials without a restart, so make bedrock-credentials must restart it",
		func() (bool, string) {
			status, _ := chat(t, opusModel, false)
			_, b := readBedrock(t)
			rotated := b.Last != nil && b.Last.AccessKeySHA256 == sha256Hex(next.accessKeyID) &&
				b.Last.SessionTokenSHA256 == sha256Hex(next.sessionToken)
			return status == http.StatusOK && rotated, fmt.Sprintf("status %d, last %+v", status, b.Last)
		})
	assert.Equal(t, pods, gatewayPods(t), "no gateway pod may be replaced or restarted by a rotation")
	t.Logf("VB2 confirmed: the mock saw the new signing identity %s after the Secret changed, with no gateway restart",
		time.Since(start).Round(time.Second))
}

// testMissingSecretKey removes secretKey from the Secret. Once the gateway has noticed, requests
// must fail and the mock must not count an accepted Bedrock message for them.
func testMissingSecretKey(t *testing.T) {
	_, before := readBedrock(t)
	kubectl(t, "-n", nsInference, "patch", "secret", bedrockSecret, "--type=json",
		"-p", `[{"op":"remove","path":"/data/secretKey"}]`)
	served := 0
	eventually(t, 2*time.Minute, 2*time.Second, "requests fail once the Secret lacks secretKey", func() (bool, string) {
		status, body := chat(t, opusModel, false)
		if status == http.StatusOK {
			served++
		}
		return status != http.StatusOK, fmt.Sprintf("%d %s", status, body)
	})
	_, after := readBedrock(t)
	assert.Equal(t, before.Messages+served, after.Messages, "only requests served before the gateway noticed were counted")
}

// TestLiveModelGuard is the negative proof for the TestMain guard: the suite refuses to start when a
// model could reach a live provider.
func TestLiveModelGuard(t *testing.T) {
	mockModel := modelSpec{"claude-haiku-5-5", "OpenAI", mockBaseURL}
	tests := []struct {
		name  string
		specs []modelSpec
		want  []string // model names expected to be flagged
	}{
		{"mock", []modelSpec{mockModel}, nil},
		{"dead backend in the cluster", []modelSpec{{"m", "OpenAI", "http://dead-llm.drydock-inference.svc.cluster.local:8080/v1"}}, nil},
		{"bedrock at the mock", []modelSpec{{"m", "Bedrock", mockRoot}}, nil},
		{"bedrock at the mock, trailing slash", []modelSpec{{"m", "Bedrock", mockRoot + "/"}}, nil},
		{"anthropic", []modelSpec{{"a", "Anthropic", ""}}, []string{"a"}},
		{"bedrock without a baseURL", []modelSpec{{"b", "Bedrock", ""}}, []string{"b"}},
		{"bedrock at another URL", []modelSpec{{"b", "Bedrock", "https://bedrock-runtime.us-east-1.amazonaws.com"}}, []string{"b"}},
		{"openai without a baseURL", []modelSpec{{"o", "OpenAI", ""}}, []string{"o"}},
		{"openai outside the cluster", []modelSpec{{"o", "OpenAI", "https://api.example.test/v1"}}, []string{"o"}},
		{"cluster name only as a prefix", []modelSpec{{"o", "OpenAI", "http://x.svc.cluster.local.example.test/v1"}}, []string{"o"}},
		{"https to a cluster name", []modelSpec{{"o", "OpenAI", "https://x.svc.cluster.local/v1"}}, []string{"o"}},
		{"unknown provider", []modelSpec{{"u", "Gemini", ""}}, []string{"u"}},
		{"one bad model among good ones", []modelSpec{mockModel, {"b", "Bedrock", ""}}, []string{"b"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := liveModels(tc.specs)
			require.Len(t, got, len(tc.want), got)
			for i, name := range tc.want {
				assert.True(t, strings.HasPrefix(got[i], name+": "), got[i])
			}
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
		{"no models", `{"items":[]}`, 0, "no AgentgatewayModel"},
		{"not JSON", `nope`, 0, "parse the model list"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := liveModelsIn([]byte(tc.json))
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Len(t, got, tc.wantLen)
		})
	}
}
