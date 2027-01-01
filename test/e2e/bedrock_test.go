//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/HMetcalfeW/drydock/internal/mockllm"
)

const (
	bedrockSecret    = "bedrock-credentials" //nolint:gosec // a Secret name, not a credential
	bedrockService   = "bedrock"
	bedrockMockRoute = "/anthropic/v1/messages"
	// profileReady is the line hack/profile.sh bedrock ends with.
	profileReady = "profile bedrock ready; requests to these models are billed to the AWS account whose credentials you supplied"
	opusModel    = "claude-opus-5-6"
	// routeHint is the failure message for a request that did not reach the mock's Messages route.
	// agentgateway chooses Messages or Converse for Bedrock from the model name after the chart's
	// model transformation (is_anthropic_model, crates/llm/src/bedrock.rs:64 and :248, called from
	// process_chat_request in crates/agentgateway/src/llm/mod.rs after read_body_and_default_model has
	// run the mutations), so the fixture IDs must contain "anthropic.claude".
	routeHint = "gateway did not use the Bedrock Messages route; see bedrock.rs is_anthropic_model"
	// untaggedModel is on the Messages route under an ID that names none of the chart's Claude models and is no
	// ARN, so the chart adds no catalog entry for it.
	untaggedModel   = "messages-untagged"
	untaggedModelID = "us.anthropic.claude-example-untagged-v1:0"
)

// bedrockFixture is the synthetic overlay the suite installs with, read from the chart's test data.
type bedrockFixture struct {
	valuesPath string // DRYDOCK_VALUES: copies outside the repository, which profile.sh insists on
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

// withUntagged adds untaggedModel in a further private file, as withConverse adds its models.
func (fx bedrockFixture) withUntagged(t testing.TB) bedrockFixture {
	t.Helper()
	data, err := yaml.Marshal(map[string]any{
		"providers": map[string]any{"bedrock": map[string]any{"modelIds": map[string]string{untaggedModel: untaggedModelID}}},
		"models":    map[string]any{untaggedModel: map[string]any{"provider": "bedrock"}},
	})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "untagged.yaml")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	ids := maps.Clone(fx.ids)
	ids[untaggedModel] = untaggedModelID
	return bedrockFixture{valuesPath: fx.valuesPath + ":" + path, region: fx.region, ids: ids}
}

// installBedrock runs hack/profile.sh bedrock and waits until the gateway signs requests for the
// mock. profile.sh waits for the mock only when the mock is the Claude backend, so the mock is
// waited for here.
func installBedrock(t *testing.T, fx bedrockFixture, c awsCreds) {
	t.Helper()
	res := runProfile(t, 8*time.Minute, awsEnv(t, fx.valuesPath, &c), "bedrock")
	require.Equal(t, 0, res.code, "profile.sh bedrock failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
	assert.Contains(t, res.combined(), profileReady)
	kubectl(t, "-n", nsInference, "rollout", "status", "deployment/mock-llm", "--timeout=300s")
	// Before any request: every model must still be safe to call.
	require.NoError(t, requireNoLiveModels())
	waitModelsAccepted(t, converseModel, converseProfile, untaggedModel)
	eventually(t, 2*time.Minute, 2*time.Second, "gateway signs for the mock on the Messages route ("+routeHint+")", func() (bool, string) {
		status, body := chat(t, opusModel, false)
		return status == http.StatusOK && strings.Contains(body, fx.ids[opusModel]), fmt.Sprintf("%d %s", status, body)
	})
}

// TestBedrockProfileThroughMock proves, against the in-cluster mock and never AWS, that a model on
// the bedrock provider is signed with SigV4 by agentgateway for the configured region and service,
// with a signature the mock recomputes, that the drydock name is mapped to the upstream ID, that the ID
// decides between the Messages route and Converse, that a task works on each and may call tools, what a client
// and a task get when AWS throttles, breaks off a stream or refuses the credential, and that a replaced Secret
// changes the signing identity. Steps run in order; each depends on the state the one before left.
func TestBedrockProfileThroughMock(t *testing.T) {
	onlyInCI(t, "on a workstation the bedrock profile assumes the invoke role in AWS; CI gives it generated credentials and the mock")
	failDiag(t)
	baseline(t)
	fx := loadBedrockFixture(t).withConverse(t).withUntagged(t)
	creds := newAWSCreds(t)
	restoreAfterBedrock(t)
	installBedrock(t, fx, creds)

	t.Run("models are accepted on the right providers", func(t *testing.T) {
		for m, provider := range map[string]string{opusModel: "Bedrock", "claude-sonnet-5-5": "Bedrock", "claude-haiku-5-5": "OpenAI"} {
			assert.Equal(t, provider, jsonPath(t, nsInference, "agentgatewaymodel/"+m, "{.spec.provider}"), "model %s", m)
		}
	})
	t.Run("signed requests reach the mock", func(t *testing.T) { testSignedRequests(t, fx, creds) })
	t.Run("a reasoning effort arrives as adaptive thinking", func(t *testing.T) { testAdaptiveThinking(t, fx) })
	t.Run("thinking disabled is dropped for an always-on model", func(t *testing.T) { testDisabledThinking(t, fx) })
	t.Run("a reasoning effort on Converse is adaptive thinking or a token budget", testConverseThinking)
	t.Run("a model left on the mock is served as before", testHaikuOnMock)
	t.Run("an unknown model is refused", testUnknownModel)
	t.Run("a path the agents do not use is refused", testOtherPaths)
	t.Run("a task on sample runs through Bedrock", func(t *testing.T) { testTask(t, fx) })
	applyConverseAgent(t)
	t.Run("a task runs through Converse", testConverseTask)
	t.Run("an agent calls tools", func(t *testing.T) { testBedrockTools(t, fx) })
	t.Run("a throttled call reaches the client and labels the task", func(t *testing.T) { testBedrockRefusals(t, fx) })
	t.Run("an error in a stream", func(t *testing.T) { testBedrockBrokenStreams(t, fx) })
	t.Run("the inference policy retries a throttled call", func(t *testing.T) { testBedrockRetry(t, fx) })
	t.Run("an unsigned request to the mock is refused", testUnsigned)
	t.Run("no session token refuses the profile", func(t *testing.T) { testNoSessionToken(t, fx) })
	t.Run("a refused credential reaches the client as AWS's error", func(t *testing.T) { testRefusedCredentials(t, fx) })
	t.Run("rotating the Secret changes the signing identity", func(t *testing.T) { testRotation(t, fx) })
	t.Run("a Secret without secretKey fails requests", testMissingSecretKey)
}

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

// testSignedRequests checks that both client formats, streaming and not, reach the mock's Bedrock route
// for the upstream ID, Messages or Converse, with a credential scope for the fixture region and service
// and the hashes of the generated credentials, with the drydock name mapped to the upstream ID.
func testSignedRequests(t *testing.T, fx bedrockFixture, c awsCreds) {
	t.Helper()
	cases := []callCase{
		{"chat", opusModel, false}, {"chat", opusModel, true},
		{"messages", opusModel, false}, {"messages", opusModel, true},
		{"chat", "claude-sonnet-5-5", false},
		{"chat", converseModel, false}, {"chat", converseModel, true},
		{"messages", converseModel, false}, {"messages", converseModel, true},
		{"chat", converseProfile, false}, {"messages", converseProfile, true},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%s/%s/stream=%t", tc.client, tc.model, tc.stream), func(t *testing.T) {
			upstream := fx.ids[tc.model]
			beforeChat, before := readBedrock(t)
			status, body := tc.call(t)
			afterChat, after := readBedrock(t)
			wantMessages, wantConverse, hint := before.Messages+1, before.Converse, routeHint
			if usesConverse(upstream) {
				wantMessages, wantConverse, hint = before.Messages, before.Converse+1, converseHint
			}
			require.Equal(t, wantMessages, after.Messages, "bedrock.messages (status %d): %s\n%s", status, hint, body)
			require.Equal(t, wantConverse, after.Converse, "bedrock.converse (status %d): %s\n%s", status, hint, body)
			require.Equal(t, before.Models[upstream]+1, after.Models[upstream], "bedrock.models must hold the rewritten ID %s: %s", upstream, hint)
			require.Equal(t, http.StatusOK, status, body)
			assert.Contains(t, tc.text(t, body), fmt.Sprintf(markerFmt, upstream), "the reply names the upstream ID")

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

// testAdaptiveThinking sends a reasoning_effort for Opus and checks what reached Bedrock's route. The pinned
// gateway's model catalog does not have the fixture's Opus ID, so without the chart's catalog overlay it sends
// thinking: enabled with a token budget, which the model refuses. The overlay reaches the proxy in a rollout
// of its own, so the request is repeated until the pods that hold it serve.
func testAdaptiveThinking(t *testing.T, fx bedrockFixture) {
	t.Helper()
	upstream := fx.ids[opusModel]
	for _, stream := range []bool{false, true} {
		eventually(t, 2*time.Minute, 2*time.Second,
			fmt.Sprintf("reasoning_effort high (stream=%t) reaches Bedrock as adaptive thinking; see drydock.modelCatalog", stream),
			func() (bool, string) {
				_, before := readBedrock(t)
				status, body := effortChat(t, opusModel, "high", stream)
				_, after := readBedrock(t)
				last := after.Last
				ok := status == http.StatusOK && after.Models[upstream] == before.Models[upstream]+1 && last != nil &&
					last.Thinking == "adaptive" && last.Effort == "high" && !last.BudgetTokens
				return ok, fmt.Sprintf("status %d, last %+v, %s", status, last, body)
			})
	}
	// With no effort the gateway asks for no thinking at all.
	status, body := chat(t, opusModel, false)
	require.Equal(t, http.StatusOK, status, body)
	_, after := readBedrock(t)
	require.NotNil(t, after.Last)
	assert.Empty(t, after.Last.Thinking, "thinking without a reasoning_effort")
	assert.Empty(t, after.Last.Effort, "effort without a reasoning_effort")
	assert.False(t, after.Last.BudgetTokens, "a token budget without a reasoning_effort")
}

// testDisabledThinking sends a client's thinking: disabled in a native Messages request. The gateway drops it for an
// ID that its catalog tags always_on_thinking, which the fixture's Opus ID is only through the chart's overlay, and
// forwards it for an ID with no entry. The request is repeated as in testAdaptiveThinking.
func testDisabledThinking(t *testing.T, fx bedrockFixture) {
	t.Helper()
	for _, tc := range []struct {
		model string
		want  string // the thinking type that arrives; empty means no thinking setting
	}{
		{opusModel, ""},
		{untaggedModel, "disabled"}, // the control: the route carries the setting, and the mock records it
	} {
		upstream := fx.ids[tc.model]
		body := string(mustJSON(t, map[string]any{
			"model":      tc.model,
			"max_tokens": 16,
			"messages":   []map[string]string{{"role": "user", "content": "say hello"}},
			"thinking":   map[string]string{"type": "disabled"},
		}))
		eventually(t, 2*time.Minute, 2*time.Second,
			fmt.Sprintf("thinking disabled for %s reaches Bedrock as %q; see drydock.modelCatalog", tc.model, tc.want),
			func() (bool, string) {
				_, before := readBedrock(t)
				res := send(t, http.MethodPost, serviceURL("inference-gateway", "/v1/messages"), "",
					map[string]string{"Content-Type": "application/json", "Anthropic-Version": "2023-06-01"}, body)
				_, after := readBedrock(t)
				last := after.Last
				ok := res.status == http.StatusOK && after.Messages == before.Messages+1 &&
					after.Models[upstream] == before.Models[upstream]+1 && last != nil &&
					last.Thinking == tc.want && last.Effort == "" && !last.BudgetTokens
				return ok, fmt.Sprintf("status %d, last %+v, %s", res.status, last, res.body)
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

// testOtherPaths sends the gateway's other model paths for a Claude name. Without the model's authorization
// policy the gateway signs these and sends them on: the mock answers the Responses request and the native
// Converse one with a 200. The status and the code are pinned, because a refusal for another reason, such as a
// route the mock does not serve, would hide a missing policy.
func testOtherPaths(t *testing.T) {
	headers := map[string]string{"Content-Type": "application/json", "Anthropic-Version": "2023-06-01"}
	hello := []map[string]string{{"role": "user", "content": "say hello"}}
	for _, tc := range []struct {
		name, method, path string
		body               map[string]any
	}{
		{"responses", http.MethodPost, "/v1/responses", map[string]any{"model": opusModel, "input": "say hello"}},
		{"native converse", http.MethodPost, "/model/" + opusModel + "/converse", map[string]any{
			"messages": []map[string]any{{"role": "user", "content": []map[string]string{{"text": "say hello"}}}},
		}},
		{"token count", http.MethodPost, "/v1/messages/count_tokens", map[string]any{"model": opusModel, "messages": hello}},
		{"another method", http.MethodPut, "/v1/chat/completions", map[string]any{"model": opusModel, "messages": hello}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			beforeChat, before := readBedrock(t)
			res := send(t, tc.method, serviceURL("inference-gateway", tc.path), "", headers, string(mustJSON(t, tc.body)))
			assert.Equal(t, http.StatusForbidden, res.status, res.body)
			assert.Contains(t, res.body, "model_authorization_denied")
			afterChat, after := readBedrock(t)
			assert.Equal(t, beforeChat, afterChat, "the mock must not be reached")
			assert.Equal(t, before, after, "the Bedrock route must not be reached")
		})
	}
	t.Run("the model list leaves the name out", func(t *testing.T) {
		status, body := httpDo(t, http.MethodGet, serviceURL("inference-gateway", "/v1/models"), nil)
		require.Equal(t, http.StatusOK, status, body)
		assert.Contains(t, body, "claude-haiku-5-5", "a model on the mock carries no policy")
		assert.NotContains(t, body, opusModel)
	})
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
	assert.Equal(t, claudeMaxTokens, readLimits(t)[fx.ids[opusModel]],
		"max_tokens of the last Messages request: the model's limit, not the gateway's 4096")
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
	assert.Equal(t, before.Rejections["MissingAuthenticationToken"]+1, after.Rejections["MissingAuthenticationToken"], "bedrock.rejections")
	assert.Equal(t, before.Messages, after.Messages, "bedrock.messages")
}

func testNoSessionToken(t *testing.T, fx bedrockFixture) {
	t.Helper()
	_, revision := releaseStatus(t)
	c := newAWSCreds(t)
	c.sessionToken = ""
	res := runProfile(t, 2*time.Minute, awsEnv(t, fx.valuesPath, &c), "bedrock")
	assert.NotEqual(t, 0, res.code, "a long-lived key must be refused")
	assert.Contains(t, res.combined(), "AWS_SESSION_TOKEN")
	_, after := releaseStatus(t)
	assert.Equal(t, revision, after, "a refused profile must not add a release revision")
}

// putAWSSecret replaces the gateway's credential with the script `make bedrock-credentials` runs.
func putAWSSecret(t *testing.T, fx bedrockFixture, c awsCreds) {
	t.Helper()
	res := runIn(t, time.Minute, awsEnv(t, fx.valuesPath, &c), "",
		filepath.Join(repoRoot(t), "profiles", "secrets", "k8s", "put-aws-secret.sh"), nsInference, bedrockSecret)
	require.Equal(t, 0, res.code, "put-aws-secret.sh failed\nstdout: %s\nstderr: %s", res.stdout, res.stderr)
}

// testRefusedCredentials gives the gateway a credential that AWS would refuse and checks that each client
// gets a 403 that says why, and that no model answered. It leaves a refused credential in the Secret:
// testRotation, which comes next, proves that a good one is enough to recover.
func testRefusedCredentials(t *testing.T, fx bedrockFixture) {
	t.Helper()
	const sonnet = "claude-sonnet-5-5"
	wrongSecret := newAWSCreds(t)
	wrongSecret.secretKey = newAWSCreds(t).secretKey
	tests := []struct {
		name      string
		creds     awsCreds
		errType   string
		wantInMsg string
		// served is a model the same credential may still invoke.
		served string
	}{
		{"wrong secret key", wrongSecret, "InvalidSignatureException", "signature we calculated does not match", ""},
		{"expired session", awsCredsFor(t, mockllm.BedrockSession{Expires: time.Now().Add(-time.Minute)}),
			"ExpiredTokenException", "security token included in the request is expired", ""},
		{"model outside the policy", awsCredsFor(t, mockllm.BedrockSession{
			Expires: time.Now().Add(time.Hour), Models: []string{fx.ids[sonnet]},
		}), "AccessDeniedException", "not authorized to perform: bedrock:InvokeModel", sonnet},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			putAWSSecret(t, fx, tc.creds)
			eventually(t, time.Minute, time.Second, "the gateway signs with the refused credential", func() (bool, string) {
				for _, model := range []string{opusModel, converseModel} {
					if status, body := chat(t, model, false); status != http.StatusForbidden || !strings.Contains(body, tc.wantInMsg) {
						return false, fmt.Sprintf("%s: %d %s", model, status, body)
					}
				}
				return true, ""
			})
			for _, c := range []callCase{
				{"chat", opusModel, false}, {"chat", opusModel, true},
				{"messages", opusModel, false}, {"messages", opusModel, true},
				{"chat", converseModel, false}, {"chat", converseModel, true},
				{"messages", converseModel, false}, {"messages", converseModel, true},
			} {
				_, before := readBedrock(t)
				status, body := c.call(t)
				_, after := readBedrock(t)
				assert.Equal(t, http.StatusForbidden, status, "%+v: %s", c, body)
				assert.Contains(t, body, tc.wantInMsg, "%+v: the client is told why", c)
				assert.Equal(t, refusalType(fx, c), clientErrorType(t, body), "%+v: the type docs/bedrock.md names", c)
				if c.stream && tc.served != "" {
					assert.Contains(t, body, "bedrock:InvokeModelWithResponseStream", "%+v: a stream needs its own action", c)
				}
				assert.Equal(t, before.Rejections[tc.errType]+1, after.Rejections[tc.errType], "%+v: %s, sent once", c, tc.errType)
				assert.Equal(t, before.Rejected+1, after.Rejected, "%+v: bedrock.rejected", c)
				assert.Equal(t, before.Messages, after.Messages, "%+v: no model answered", c)
				assert.Equal(t, before.Converse, after.Converse, "%+v: no model answered", c)
			}
			if tc.served != "" {
				status, body := chat(t, tc.served, false)
				assert.Equal(t, http.StatusOK, status, "%s: %s", tc.served, body)
			}
		})
	}
}

// refusalType is the error type the gateway gives a client for a 403 from Bedrock.
func refusalType(fx bedrockFixture, c callCase) string {
	if c.client == "messages" && !usesConverse(fx.ids[c.model]) {
		return "authentication_error"
	}
	return "invalid_request_error"
}

// clientErrorType reads error.type, which both client formats have. A refused stream is plain JSON too.
func clientErrorType(t testing.TB, body string) string {
	t.Helper()
	var r struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &r), body)
	return r.Error.Type
}

// testRotation checks that a new Secret is enough for the gateway to sign with the new identity, with
// no gateway pod replaced or restarted.
func testRotation(t *testing.T, fx bedrockFixture) {
	t.Helper()
	pods := gatewayPods(t)
	next := newAWSCreds(t)
	putAWSSecret(t, fx, next)

	start := time.Now()
	eventually(t, time.Minute, time.Second,
		"the gateway keeps signing with the old credentials without a restart, so make bedrock-credentials must restart it",
		func() (bool, string) {
			status, _ := chat(t, opusModel, false)
			_, b := readBedrock(t)
			rotated := b.Last != nil && b.Last.AccessKeySHA256 == sha256Hex(next.accessKeyID) &&
				b.Last.SessionTokenSHA256 == sha256Hex(next.sessionToken)
			return status == http.StatusOK && rotated, fmt.Sprintf("status %d, last %+v", status, b.Last)
		})
	assert.Equal(t, pods, gatewayPods(t), "no gateway pod may be replaced or restarted by a rotation")
	t.Logf("the mock saw the new signing identity %s after the Secret changed, with no gateway restart",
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
