package gatewayreview

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const ciFixtureOrigin = "https://localhost:18443"

var seedID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

func hostedFixture(origin string) bool {
	return origin == ciFixtureOrigin && os.Getenv("CI") == "true" && os.Getenv("GITHUB_ACTIONS") == "true" &&
		os.Getenv("RUNNER_ENVIRONMENT") == "github-hosted" && os.Getenv("GITHUB_JOB") == "e2e"
}

func TestGatewayReviewSeedControl(t *testing.T) {
	path := os.Getenv("DRYDOCK_GATEWAY_CI_SEED_PATH")
	if path == "" {
		t.Skip("requires the hosted CI mock fixture")
	}
	origin := os.Getenv("DRYDOCK_GATEWAY_URL")
	require.True(t, hostedFixture(origin) && os.Getenv("DRYDOCK_GATEWAY_REVIEW") == mockMode,
		"seeding is reserved for the hosted CI mock fixture")
	token := os.Getenv("DRYDOCK_GATEWAY_OTHER_TOKEN")
	require.True(t, len(token) <= maxBearer && bearerValue.MatchString(token), "seed caller credential is invalid")

	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	runID := "drydock-acceptance-" + hex.EncodeToString(nonce[:])
	t.Logf("Gateway access-log correlation ID %s", runID)
	transport := &http.Transport{
		ForceAttemptHTTP2:      true,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		MaxResponseHeaderBytes: 64 << 10,
	}
	t.Cleanup(transport.CloseIdleConnections)
	client := gatewayClient(transport, origin, token, runID)
	client.Timeout = 100 * time.Second
	g := gateway{origin: origin, http: client}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	ref, err := g.seedReview(ctx)
	require.NoError(t, err)

	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // private output path supplied by the CI bootstrap
	require.NoError(t, err)
	writeErr := json.NewEncoder(out).Encode(ref)
	require.NoError(t, out.Close())
	require.NoError(t, writeErr)
}

func (g gateway) seedReview(ctx context.Context) (taskRef, error) {
	session, err := g.connectMCP(ctx)
	if err != nil {
		return taskRef{}, errors.New("control review MCP initialization failed")
	}
	defer func() { _ = session.Close() }()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "invoke_agent",
		Arguments: map[string]any{
			"agent":      map[string]string{"namespace": "kagent", "name": "review"},
			"message":    prompt,
			"message_id": rand.Text(),
		},
	})
	if err != nil || result == nil || result.IsError || result.InputRequests != nil {
		return taskRef{}, errors.New("control review invocation unresolved (check the gateway correlation ID before rerunning)")
	}
	return decodeSeedReview(result.StructuredContent)
}

func decodeSeedReview(content any) (taskRef, error) {
	raw, err := json.Marshal(content)
	if err != nil {
		return taskRef{}, errors.New("could not decode control review result")
	}
	var result struct {
		TaskID    string `json:"task_id"`
		ContextID string `json:"context_id"`
		SessionID string `json:"session_id"`
		State     string `json:"state"`
		Text      string `json:"text"`
	}
	if json.Unmarshal(raw, &result) != nil || !seedID.MatchString(result.TaskID) ||
		!seedID.MatchString(result.ContextID) || result.SessionID != result.ContextID ||
		result.State != completed || result.Text != mockReply {
		return taskRef{}, errors.New("MCP did not return a completed control task from the expected mock model")
	}
	return taskRef{ID: result.TaskID, ContextID: result.ContextID}, nil
}

func TestSeedControlFixture(t *testing.T) {
	for _, tc := range []struct {
		name, state, reply, session, task string
		wantErr                           bool
	}{
		{"completed mock", completed, mockReply, controlTask.ContextID, controlTask.ID, false},
		{"unfinished", "TASK_STATE_WORKING", mockReply, controlTask.ContextID, controlTask.ID, true},
		{"incorrect artifact", completed, fixtureReply, controlTask.ContextID, controlTask.ID, true},
		{"different session", completed, mockReply, firstTask.ContextID, controlTask.ID, true},
		{"unsafe task ID", completed, mockReply, controlTask.ContextID, "unexpected/task", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fixture{t: t}
			invokes := 0
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				assert.Equal(t, "Bearer "+fixtureOther, r.Header.Get("Authorization"))
				assert.Equal(t, fixtureRun, r.Header.Get(runHeader))
				assert.Equal(t, mcpRoute, r.URL.Path)
				defer func() { _ = r.Body.Close() }()
				var call fixtureRequest
				if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
					return nil, err
				}
				if call.Method != "tools/call" {
					return f.mcp(call, false)
				}
				invokes++
				var params mcp.CallToolParams
				if err := json.Unmarshal(call.Params, &params); err != nil {
					return nil, err
				}
				assert.Equal(t, "invoke_agent", params.Name)
				args, ok := params.Arguments.(map[string]any)
				if !assert.True(t, ok) {
					return nil, errors.New("fixture arguments are not an object")
				}
				assert.Equal(t, map[string]any{"namespace": "kagent", "name": "review"}, args["agent"])
				actualPrompt, _ := args["message"].(string)
				assert.JSONEq(t, prompt, actualPrompt)
				assert.NotEmpty(t, args["message_id"])
				return wireResponse(call.ID, "result", map[string]any{"structuredContent": map[string]string{
					"task_id": tc.task, "context_id": controlTask.ContextID, "session_id": tc.session,
					"state": tc.state, "text": tc.reply,
				}}, true)
			})
			g := gateway{origin: fixtureURL, http: gatewayClient(rt, fixtureURL, fixtureOther, fixtureRun)}
			ref, err := g.seedReview(t.Context())
			assert.Equal(t, 1, invokes)
			if tc.wantErr {
				require.ErrorContains(t, err, "MCP did not return a completed control task")
				assert.Empty(t, ref)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, controlTask, ref)
		})
	}
}
