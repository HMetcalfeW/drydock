package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestA2ARPCRefusesMalformedReplies(t *testing.T) {
	for _, tc := range []struct {
		name  string
		code  int
		body  string
		error string
	}{
		{"redirect", http.StatusTemporaryRedirect, "diag-marker", "HTTP 307"},
		{"unauthorized", http.StatusUnauthorized, "diag-marker", "HTTP 401"},
		{"wrong request ID", http.StatusOK, `{"jsonrpc":"2.0","id":"wrong","result":{}}`, "invalid JSON-RPC envelope"},
		{"raw diagnostic", http.StatusOK, "diag-marker", "invalid JSON-RPC envelope"},
		{"JSON-RPC error", http.StatusOK, `{"jsonrpc":"2.0","id":"MATCH","error":{"code":-32603,"message":"diag-marker"}}`, "JSON-RPC error"},
		{"null result", http.StatusOK, `{"jsonrpc":"2.0","id":"MATCH","result":null}`, "invalid result"},
		{"oversized", http.StatusOK, strings.Repeat("x", maxReplyBytes+1), "bounded AgentGateway reply"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newA2AClient(fixtureOrigin, fixtureToken)
			transport, ok := c.http.Transport.(*http.Transport)
			require.True(t, ok)
			assert.Nil(t, transport.Proxy)
			assert.Positive(t, c.http.Timeout)
			request, err := encodeRPC("GetTask", taskParams{ID: "task-1"})
			require.NoError(t, err)
			calls := 0
			c.http.Transport = stubTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				assert.Equal(t, fixtureOrigin+reviewerPath, r.URL.String())
				if r.Body != nil {
					require.NoError(t, r.Body.Close())
				}
				reply := testResponse(tc.code, strings.ReplaceAll(tc.body, "MATCH", request.id))
				reply.Header.Set("Location", "https://untrusted.invalid")
				return reply, nil
			})
			err = c.callEncoded(t.Context(), request, &task{})
			require.ErrorContains(t, err, tc.error)
			assert.NotContains(t, err.Error(), "diag-marker")
			assert.Equal(t, 1, calls)
		})
	}
}

func TestSendWireBoundAndOnlyAcceptsTasks(t *testing.T) {
	_, err := encodeSend("initial", strings.Repeat("\"", maxSendBytes/2))
	require.ErrorContains(t, err, "encoded review submission exceeds")
	request, err := encodeSend("initial", "review evidence fixture")
	require.NoError(t, err)
	connect := testClient(t, func(r rpcRequest, _ json.RawMessage) (any, error) {
		assert.Equal(t, "SendMessage", r.Method)
		return map[string]any{"message": map[string]string{"role": "ROLE_AGENT"}}, nil
	})
	c, err := connect()
	require.NoError(t, err)
	_, err = c.send(t.Context(), request)
	require.ErrorContains(t, err, "did not confirm a task")
}

func TestMutationDoesNotRetryMarkedBadGateway(t *testing.T) {
	for _, method := range []string{"SendMessage", "CancelTask"} {
		t.Run(method, func(t *testing.T) {
			_, _, history := sampleReceipt(t, unresolved)
			calls := 0
			connect := recoveryClient(t, func(_ context.Context, req recoveryRequest) (*http.Response, error) {
				calls++
				require.Equal(t, 1, calls)
				require.Equal(t, method, req.Method)
				return testResponse(http.StatusBadGateway, "untrusted diagnostic"), nil
			})
			c, err := connect()
			require.NoError(t, err)
			if method == "SendMessage" {
				request, err := encodeSend(history.ID, *history.Parts[0].Text)
				require.NoError(t, err)
				_, err = c.send(t.Context(), request)
				require.ErrorIs(t, err, errEdgeBadGateway)
			} else {
				_, err := c.readTask(t.Context(), method, "task-1", "context-1")
				require.ErrorIs(t, err, errEdgeBadGateway)
			}
			assert.Equal(t, 1, calls)
		})
	}
}

func TestSuccessfulRepliesRequireGatewayEdgeMarker(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []string
	}{
		{name: "absent"},
		{name: "wrong", values: []string{"other"}},
		{name: "duplicate", values: []string{"agentgateway", "agentgateway"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newA2AClient(fixtureOrigin, fixtureToken)
			c.http.Transport = stubTransport(func(r *http.Request) (*http.Response, error) {
				if r.Body != nil {
					require.NoError(t, r.Body.Close())
				}
				reply := testResponse(http.StatusOK, `{"name":"review","supportedInterfaces":[{"protocolBinding":"JSONRPC","protocolVersion":"1.0"}]}`)
				reply.Header["X-Drydock-Edge"] = tc.values
				return reply, nil
			})
			require.ErrorContains(t, c.verifyReviewer(t.Context()), "expected edge marker")
			require.ErrorContains(t, c.call(t.Context(), "GetTask", taskParams{ID: "task-1"}, &task{}), "expected edge marker")
		})
	}
}

func TestReviewerCardRequiredBeforeDispatch(t *testing.T) {
	o, argv := gitFixture(t)
	const iface = `"protocolBinding":"JSONRPC","protocolVersion":"1.0","url":"` + fixtureOrigin + reviewerPath + `"`
	for _, card := range []string{
		`{"name":"sample","supportedInterfaces":[{"protocolBinding":"JSONRPC","protocolVersion":"1.0","url":"` + fixtureOrigin + reviewerPath + `"}]}`,
		`{"name":"review","supportedInterfaces":[{"protocolBinding":"JSONRPC","protocolVersion":"0.3","url":"` + fixtureOrigin + reviewerPath + `"}]}`,
		`{"name":"review","supportedInterfaces":[{"protocolBinding":"JSONRPC","protocolVersion":"1.0","url":"` + fixtureOrigin + reviewerPath + `","tenant":"elsewhere/agent"}]}`,
		`{"name":"review","supportedInterfaces":[{"protocolBinding":"JSONRPC","protocolVersion":"1.0","url":"https://gateway.example.invalid` + reviewerPath + `"}]}`,
		`{"name":"review","supportedInterfaces":[{"protocolBinding":"JSONRPC","protocolVersion":"1.0","url":"` + fixtureOrigin + `/agents/kagent/sample"}]}`,
		`{"name":"wrong","Name":"review","supportedInterfaces":[{` + iface + `}]}`,
		`{"name":"wrong","name":"review","supportedInterfaces":[{` + iface + `}]}`,
		`{"name":"review","supportedInterfaces":[{` + iface + `,"tenant":"elsewhere/agent","Tenant":"kagent/review"}]}`,
		`{"name":"review","supportedInterfaces":[{` + iface + `,"tenant":"elsewhere/agent","tenant":"kagent/review"}]}`,
		`{"name":"review","ignored":"` + "\xff" + `","supportedInterfaces":[{` + iface + `}]}`,
	} {
		t.Run(card, func(t *testing.T) {
			receipt := filepath.Join(t.TempDir(), "receipt.json")
			args := slices.Clone(argv)
			args[slices.Index(args, o.receipt)] = receipt
			c := newA2AClient(fixtureOrigin, fixtureToken)
			c.http.Transport = stubTransport(func(r *http.Request) (*http.Response, error) {
				if r.Body != nil {
					require.NoError(t, r.Body.Close())
				}
				require.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "Bearer "+fixtureToken, r.Header.Get("Authorization"))
				return testResponse(http.StatusOK, card), nil
			})
			connect := func() (*a2aClient, error) {
				return c, nil
			}
			require.ErrorContains(t, run(t.Context(), args, io.Discard, connect), "review agent")
			assert.NoFileExists(t, receipt)
		})
	}
}

func TestReviewerCardUsesCanonicalIdentity(t *testing.T) {
	c := newA2AClient(fixtureOrigin, fixtureToken)
	c.http.Transport = stubTransport(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodGet, r.Method)
		return testResponse(http.StatusOK,
			`{"name":"review","Name":"wrong","supportedInterfaces":[{"protocolBinding":"JSONRPC","protocolVersion":"1.0","url":"`+
				fixtureOrigin+reviewerPath+`","tenant":"kagent/review","Tenant":"elsewhere/agent"}]}`), nil
	})
	require.NoError(t, c.verifyReviewer(t.Context()))
}

func TestCommandRejectsUnexpectedArguments(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"my-config", "get", "--receipt", "output.json"},
		{"submit", "--repo", ".", "--receipt", "output.json"},
		{"get", "--receipt", "output.json", "surprise"},
		{"cancel", "--receipt", "output.json", "--head", "surprise"},
		{"get", "--receipt", "output.json", "--secret", "do-not-print"},
	} {
		var out, errOut bytes.Buffer
		assert.Equal(t, 2, programMain(args, &out, &errOut))
		assert.Contains(t, errOut.String(), "usage:")
		assert.NotContains(t, errOut.String(), "do-not-print")
		assert.Empty(t, out.String())
	}
}
