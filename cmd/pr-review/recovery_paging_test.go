package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/prreview"
)

type recoveryRequest struct {
	Method string          `json:"method"`
	ID     string          `json:"id"`
	Params json.RawMessage `json:"params"`
}

func recoveryClient(t *testing.T, reply func(context.Context, recoveryRequest) (*http.Response, error)) connector {
	t.Helper()
	return func() (*a2aClient, error) {
		c := newA2AClient(fixtureOrigin, fixtureToken)
		c.http.Transport = stubTransport(func(req *http.Request) (*http.Response, error) {
			defer func() { _ = req.Body.Close() }()
			require.Equal(t, "Bearer "+fixtureToken, req.Header.Get("Authorization"))
			return reply(req.Context(), readRecoveryRequest(t, req.Body))
		})
		return c, nil
	}
}

func recoveryResult(t *testing.T, id string, result any) *http.Response {
	t.Helper()
	raw, err := json.Marshal(result)
	require.NoError(t, err)
	return testResponse(http.StatusOK, `{"jsonrpc":"2.0","id":"`+id+`","result":`+string(raw)+`}`)
}

const largeAgentTextMarker = "large-agent-text-placeholder"

func historyPageReply(t *testing.T, id string, page taskPage, agentText string) *http.Response {
	t.Helper()
	raw, err := json.Marshal(page)
	require.NoError(t, err)
	body := `{"jsonrpc":"2.0","id":"` + id + `","result":` + string(raw) + `}`
	pieces := strings.Split(body, largeAgentTextMarker)
	size := len(body) + (len(pieces)-1)*(len(agentText)-len(largeAgentTextMarker))
	// Stream copies of the same text into the history without allocating the expanded body.
	readers := make([]io.Reader, 0, 2*len(pieces)-1)
	for i, piece := range pieces {
		if i > 0 {
			readers = append(readers, strings.NewReader(agentText))
		}
		readers = append(readers, strings.NewReader(piece))
	}
	reply := testResponse(http.StatusOK, "")
	require.NoError(t, reply.Body.Close())
	reply.Body = io.NopCloser(io.MultiReader(readers...))
	reply.ContentLength = int64(size)
	return reply
}

func TestRecoveryShrinksOversizedPages(t *testing.T) {
	for _, name := range []string{"oversized OK reply", "filter 502", "oversized single task", "filter streaming oversized single task"} {
		t.Run(name, func(t *testing.T) {
			path, original, history := sampleReceipt(t, unresolved)
			history.ID, history.TaskID, history.ContextID = "message~one", "match~one", "session~one"
			original.MessageID = history.ID
			require.NoError(t, prreview.SaveReceipt(path, original))
			match := makeTask(history.TaskID, history.ContextID, working, history)
			history.ID = "different-message"
			history.TaskID, history.ContextID = "", ""
			streamed := name == "filter streaming oversized single task"
			total := 41
			if streamed {
				total = 1
			}
			rows := make([]task, total)
			single := name == "oversized single task" || streamed
			throughFilter := name == "filter 502" || streamed
			textSize := maxReplyBytes / recoverySize
			if single {
				textSize = maxReplyBytes
			}
			agentText := strings.Repeat("x", textSize)
			for i := range rows {
				rows[i] = makeTask("other-"+strconv.Itoa(i), "other-context", working, history)
				if (single && i == recoverySize) || (!single && i >= recoverySize) {
					agent := message{Role: "ROLE_AGENT", Parts: []part{{Text: new(largeAgentTextMarker)}}}
					rows[i].History = append(rows[i].History, agent)
				}
			}
			matchIndex := recoverySize - 1
			if throughFilter {
				matchIndex = total - 1
			}
			if streamed {
				agent := message{Role: "ROLE_AGENT", Parts: []part{{Text: new(largeAgentTextMarker)}}}
				match.History = append(match.History, agent)
			}
			rows[matchIndex] = match
			var deadline time.Time
			var calls []string
			var bodies []*trackedRecoveryBody
			connect := recoveryClient(t, func(ctx context.Context, req recoveryRequest) (*http.Response, error) {
				require.Less(t, len(calls), 7)
				if req.Method != "CancelTask" {
					requestDeadline, ok := ctx.Deadline()
					require.True(t, ok)
					if len(calls) == 0 {
						deadline = requestDeadline
						assert.LessOrEqual(t, time.Until(deadline), recoveryTimeout)
					}
					assert.Equal(t, deadline, requestDeadline)
				}
				if req.Method == "ListTasks" {
					var params listParams
					require.NoError(t, json.Unmarshal(req.Params, &params))
					start := 0
					if params.PageToken != "" {
						var err error
						start, err = strconv.Atoi(params.PageToken)
						require.NoError(t, err)
					}
					require.Positive(t, params.PageSize)
					require.GreaterOrEqual(t, start, 0)
					require.Less(t, start, total)
					calls = append(calls, fmt.Sprintf("ListTasks %d @%d", params.PageSize, start))
					end := min(start+params.PageSize, total)
					page := taskPage{Tasks: rows[start:end], TotalSize: total, PageSize: &params.PageSize}
					if end < total {
						page.NextPageToken = strconv.Itoa(end)
					}
					reply := historyPageReply(t, req.ID, page, agentText)
					if throughFilter && start == recoverySize && params.PageSize == recoverySize {
						assert.Greater(t, reply.ContentLength, int64(maxReplyBytes))
					}
					if streamed {
						require.Empty(t, reply.Header.Get("Content-Length"))
						body := &trackedRecoveryBody{ReadCloser: reply.Body}
						bodies = append(bodies, body)
						reply.Body = body
						reply.ContentLength = -1
						reply.TransferEncoding = []string{"chunked"}
					}
					return reply, nil
				}
				require.False(t, single, "an oversized single task must stop the scan")
				require.Contains(t, []string{"GetTask", "CancelTask"}, req.Method)
				calls = append(calls, req.Method)
				assert.JSONEq(t, `{"id":"match~one"}`, string(req.Params))
				result := match
				if req.Method == "CancelTask" {
					result.Status.State = canceled
				}
				return recoveryResult(t, req.ID, result), nil
			})
			var statuses []int
			get := func() (*a2aClient, error) {
				client, err := connect()
				require.NoError(t, err)
				if throughFilter {
					filter := newRecoveryTestFilter(t, client.http.Transport,
						map[string]string{fixtureToken: "system:serviceaccount:kagent:review-fixture"})
					client.http.Transport = recoveryFilterTransport(t, filter, fixtureToken, &statuses)
				}
				return client, nil
			}
			if streamed {
				err := failedRecovery(t.Context(), t, "cancel", path, get)
				require.ErrorIs(t, err, errEdgeBadGateway)
				assert.Equal(t, []string{"ListTasks 20 @0", "ListTasks 10 @0", "ListTasks 5 @0",
					"ListTasks 2 @0", "ListTasks 1 @0"}, calls)
				assert.Equal(t, []int{502, 502, 502, 502, 502}, statuses)
				require.Len(t, bodies, 5)
				for _, body := range bodies {
					assert.Equal(t, maxReplyBytes+1, body.bytesRead)
					assert.True(t, body.closed)
				}
				return
			}
			if single {
				err := failedRecovery(t.Context(), t, "cancel", path, get)
				require.ErrorIs(t, err, errOversizedReply)
				assert.Equal(t, []string{"ListTasks 20 @0", "ListTasks 20 @20", "ListTasks 10 @20",
					"ListTasks 5 @20", "ListTasks 2 @20", "ListTasks 1 @20"}, calls)
				return
			}
			var out bytes.Buffer
			require.NoError(t, run(t.Context(), []string{"cancel", "--receipt", path}, &out, get))
			assert.Equal(t, []string{"ListTasks 20 @0", "ListTasks 20 @20", "ListTasks 10 @20",
				"ListTasks 10 @30", "ListTasks 10 @40", "GetTask", "CancelTask"}, calls)
			if throughFilter {
				assert.Equal(t, []int{http.StatusOK, http.StatusBadGateway, http.StatusOK, http.StatusOK,
					http.StatusOK, http.StatusOK, http.StatusOK}, statuses)
			}
			assert.JSONEq(t, `{"state":"TASK_STATE_CANCELED"}`, out.String())
			recovered, err := prreview.LoadReceipt(path)
			require.NoError(t, err)
			original.State, original.TaskID, original.ContextID = canceled, match.ID, match.ContextID
			assert.Equal(t, original, recovered)
		})
	}
}

func TestRecoveryRejectsFailuresAtReducedPageSize(t *testing.T) {
	for _, tc := range []struct {
		name, wantErr string
	}{
		{"persistent 502", "HTTP 502"},
		{"too many rows", "invalid page statistics"},
		{"reported size too large", "invalid page statistics"},
		{"negative total", "invalid page statistics"},
		{"total changed", "total changed while paging. Retry after review activity settles"},
		{"task limit", "recovery limit of 10000 tasks"},
		{"repeated cursor", "repeated continuation token"},
		{"ambiguous match", "ambiguous review history"},
		{"GetTask 502", "GetTask failed (AgentGateway returned HTTP 502)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, _, history := sampleReceipt(t, unresolved)
			match := makeTask("match", "context", working, history)
			other := makeTask("other", "other-context", working, history)
			other.History[0].ID = "other-message"
			total := 2
			if tc.name == "too many rows" || tc.name == "repeated cursor" {
				total = 3
			}
			var sizes []int
			confirmations := 0
			get := recoveryClient(t, func(_ context.Context, req recoveryRequest) (*http.Response, error) {
				if req.Method == "GetTask" {
					require.Equal(t, "GetTask 502", tc.name)
					assert.JSONEq(t, `{"id":"match"}`, string(req.Params))
					confirmations++
					return testResponse(http.StatusBadGateway, "untrusted diagnostic"), nil
				}
				require.Equal(t, "ListTasks", req.Method, "a failed scan must never cancel")
				var params listParams
				require.NoError(t, json.Unmarshal(req.Params, &params))
				sizes = append(sizes, params.PageSize)
				require.LessOrEqual(t, len(sizes), 6)
				if len(sizes) == 1 {
					assert.Empty(t, params.PageToken)
					return recoveryResult(t, req.ID, taskPage{Tasks: []task{match}, NextPageToken: "next", TotalSize: total}), nil
				}
				assert.Equal(t, "next", params.PageToken)
				if params.PageSize > 1 || tc.name == "persistent 502" {
					return testResponse(http.StatusBadGateway, "untrusted diagnostic"), nil
				}
				page := taskPage{Tasks: []task{other}, TotalSize: total}
				switch tc.name {
				case "too many rows":
					page.Tasks = append(page.Tasks, makeTask("extra", "other-context", working, other.History[0]))
				case "reported size too large":
					page.PageSize = new(2)
				case "negative total":
					page.TotalSize = -1
				case "total changed":
					page.TotalSize = 1
				case "task limit":
					page.TotalSize = maxRecoveryTasks + 1
				case "repeated cursor":
					page.NextPageToken = "next"
				case "ambiguous match":
					page.Tasks[0].History = []message{history}
				}
				return recoveryResult(t, req.ID, page), nil
			})
			err := failedRecovery(t.Context(), t, "cancel", path, get)
			require.ErrorContains(t, err, tc.wantErr)
			assert.NotContains(t, err.Error(), "untrusted")
			assert.Equal(t, []int{20, 20, 10, 5, 2, 1}, sizes)
			if tc.name == "GetTask 502" {
				assert.Equal(t, 1, confirmations)
			} else {
				assert.Zero(t, confirmations)
			}
		})
	}
}

func TestRecoveryDoesNotShrinkOnOtherFailures(t *testing.T) {
	for _, tc := range []struct {
		name, wantErr string
	}{
		{"unmarked 502", "HTTP 502"},
		{"duplicate marker 502", "HTTP 502"},
		{"unmarked OK", "expected edge marker"},
		{"marked 504", "HTTP 504"},
		{"connection error", "connection failed or timed out"},
		{"read error", "bounded AgentGateway reply"},
		{"malformed success", "invalid JSON-RPC envelope"},
		{"JSON-RPC error", "JSON-RPC error"},
		{"canceled 502", "context canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, _, _ := sampleReceipt(t, unresolved)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			get := recoveryClient(t, func(_ context.Context, req recoveryRequest) (*http.Response, error) {
				calls++
				require.Equal(t, 1, calls)
				require.Equal(t, "ListTasks", req.Method)
				assert.JSONEq(t, `{"pageSize":20}`, string(req.Params))
				switch tc.name {
				case "unmarked 502", "duplicate marker 502":
					reply := testResponse(http.StatusBadGateway, "untrusted diagnostic")
					reply.Header.Del("X-Drydock-Edge")
					if tc.name == "duplicate marker 502" {
						reply.Header["X-Drydock-Edge"] = []string{"agentgateway", "agentgateway"}
					}
					return reply, nil
				case "unmarked OK":
					reply := testResponse(http.StatusOK, "untrusted diagnostic")
					reply.Header.Del("X-Drydock-Edge")
					return reply, nil
				case "marked 504":
					return testResponse(http.StatusGatewayTimeout, "untrusted diagnostic"), nil
				case "connection error":
					return nil, errors.New("untrusted diagnostic")
				case "read error":
					reply := testResponse(http.StatusOK, "")
					require.NoError(t, reply.Body.Close())
					reply.Body = io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))
					return reply, nil
				case "JSON-RPC error":
					return testResponse(http.StatusOK, `{"jsonrpc":"2.0","id":"`+req.ID+`","error":{"code":-32603,"message":"HTTP 502"}}`), nil
				case "canceled 502":
					cancel()
					return testResponse(http.StatusBadGateway, "untrusted diagnostic"), nil
				default:
					return testResponse(http.StatusOK, "untrusted diagnostic"), nil
				}
			})
			err := failedRecovery(ctx, t, "cancel", path, get)
			require.ErrorContains(t, err, tc.wantErr)
			assert.NotContains(t, err.Error(), "untrusted")
			assert.Equal(t, 1, calls)
		})
	}
}
