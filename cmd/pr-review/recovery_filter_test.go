package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/orchestration"
	"github.com/HMetcalfeW/drydock/internal/prreview"
)

type trackedRecoveryBody struct {
	io.ReadCloser
	bytesRead int
	closed    bool
}

func (b *trackedRecoveryBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.bytesRead += n
	return n, err
}

func (b *trackedRecoveryBody) Close() error {
	b.closed = true
	return b.ReadCloser.Close()
}

func readRecoveryRequest(t *testing.T, body io.Reader) recoveryRequest {
	t.Helper()
	var req recoveryRequest
	require.NoError(t, json.NewDecoder(body).Decode(&req))
	if req.Method == "ListTasks" || req.Method == "GetTask" {
		var params map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(req.Params, &params))
		require.NotContains(t, params, "historyLength")
	}
	return req
}

func newRecoveryTestFilter(t *testing.T, controller http.RoundTripper, subjects map[string]string) http.Handler {
	t.Helper()
	allowed := make([]string, 0, len(subjects))
	for _, subject := range subjects {
		allowed = append(allowed, subject)
	}
	review := func(_ context.Context, bearer, audience string) (orchestration.Identity, error) {
		assert.Equal(t, orchestration.Audience, audience)
		subject, ok := subjects[bearer]
		require.True(t, ok)
		identity := orchestration.Identity{Authenticated: true, Audiences: []string{audience}}
		identity.User.Username, identity.User.UID = subject, subject+"-uid"
		return identity, nil
	}
	filter, err := orchestration.New(orchestration.Config{
		Hostname: "gateway.example.invalid", PublicPort: 18888, Audience: orchestration.Audience,
		Subjects: allowed, Agents: []string{"review"},
	}, review, "http://controller.fixture.invalid", &http.Client{Transport: controller})
	require.NoError(t, err)
	return filter
}

func recoveryFilterTransport(t *testing.T, filter http.Handler, bearer string, statuses *[]int) http.RoundTripper {
	t.Helper()
	return stubTransport(func(req *http.Request) (*http.Response, error) {
		defer func() { _ = req.Body.Close() }()
		require.Equal(t, "Bearer "+bearer, req.Header.Get("Authorization"))
		require.NotNil(t, req.GetBody)
		raw, err := req.GetBody()
		require.NoError(t, err)
		defer func() { _ = raw.Close() }()
		readRecoveryRequest(t, raw)
		response := httptest.NewRecorder()
		response.Header().Set("X-Drydock-Edge", "agentgateway")
		filter.ServeHTTP(response, req)
		*statuses = append(*statuses, response.Code)
		return response.Result(), nil
	})
}

func TestRecoveryThroughFilterKeepsCallerScope(t *testing.T) {
	const alpha, beta = "synthetic.alpha", "synthetic.beta"
	alphaPath, alphaReceipt, alphaInput := sampleReceipt(t, unresolved)
	betaPath, betaReceipt, betaInput := sampleReceipt(t, unresolved)
	peerPath, peerReceipt, _ := sampleReceipt(t, unresolved)
	require.Equal(t, alphaReceipt, peerReceipt)
	betaInput.ID = "beta-original"
	betaReceipt.MessageID = betaInput.ID
	require.NoError(t, prreview.SaveReceipt(betaPath, betaReceipt))
	rows := map[string]task{
		"Bearer " + alpha: makeTask("alpha-target", "alpha-context", working, alphaInput),
		"Bearer " + beta:  makeTask("beta-target", "beta-context", working, betaInput),
	}
	var observed []string
	controller := stubTransport(func(req *http.Request) (*http.Response, error) {
		defer func() { _ = req.Body.Close() }()
		wire := readRecoveryRequest(t, req.Body)
		authorization := req.Header.Get("Authorization")
		row, ok := rows[authorization]
		require.True(t, ok)
		observed = append(observed, authorization+" "+wire.Method)
		if wire.Method == "ListTasks" {
			return recoveryResult(t, wire.ID, taskPage{Tasks: []task{row}, TotalSize: 1}), nil
		}
		require.Equal(t, "GetTask", wire.Method, "recovery must not cancel a peer's task")
		require.JSONEq(t, fmt.Sprintf(`{"id":%q}`, row.ID), string(wire.Params))
		return recoveryResult(t, wire.ID, row), nil
	})
	filter := newRecoveryTestFilter(t, controller, map[string]string{
		alpha: "system:serviceaccount:kagent:synthetic-alpha",
		beta:  "system:serviceaccount:kagent:synthetic-beta",
	})
	var statuses []int
	connect := func(bearer string) connector {
		return func() (*a2aClient, error) {
			client := newA2AClient(fixtureOrigin, bearer)
			client.http.Transport = recoveryFilterTransport(t, filter, bearer, &statuses)
			return client, nil
		}
	}
	for _, tc := range []struct {
		bearer, path string
		receipt      prreview.Receipt
	}{{alpha, alphaPath, alphaReceipt}, {beta, betaPath, betaReceipt}} {
		var out bytes.Buffer
		require.NoError(t, run(t.Context(), []string{"get", "--receipt", tc.path}, &out, connect(tc.bearer)))
		assert.JSONEq(t, `{"state":"TASK_STATE_WORKING"}`, out.String())
		got, err := prreview.LoadReceipt(tc.path)
		require.NoError(t, err)
		row := rows["Bearer "+tc.bearer]
		tc.receipt.State, tc.receipt.TaskID, tc.receipt.ContextID = working, row.ID, row.ContextID
		assert.Equal(t, tc.receipt, got)
	}
	err := failedRecovery(t.Context(), t, "cancel", peerPath, connect(beta))
	require.ErrorContains(t, err, "task lookup found no matching review")
	assert.Equal(t, []string{
		"Bearer " + alpha + " ListTasks", "Bearer " + alpha + " GetTask",
		"Bearer " + beta + " ListTasks", "Bearer " + beta + " GetTask", "Bearer " + beta + " ListTasks",
	}, observed)
	assert.Equal(t, []int{200, 200, 200, 200, 200}, statuses)
}
