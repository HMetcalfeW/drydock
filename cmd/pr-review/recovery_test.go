package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/prreview"
)

func failedRecovery(ctx context.Context, t *testing.T, command, path string, get connector) error {
	t.Helper()
	before, err := os.ReadFile(path) //nolint:gosec // sampleReceipt created this test fixture.
	require.NoError(t, err)
	var out bytes.Buffer
	err = run(ctx, []string{command, "--receipt", path}, &out, get)
	require.ErrorContains(t, err, "submission unresolved")
	assert.Empty(t, out.String())
	after, readErr := os.ReadFile(path) //nolint:gosec // sampleReceipt created this test fixture.
	require.NoError(t, readErr)
	assert.Equal(t, before, after)
	return err
}

func TestRecoveryScansBeyondTwoHundredTasks(t *testing.T) {
	for _, tc := range []struct {
		name    string
		first   int
		wantErr string
	}{
		{"late match", 245, ""},
		{"early match", 0, ""},
		{"late duplicate", 0, "ambiguous review history"},
		{"late conflict", 0, "conflicting review input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, original, history := sampleReceipt(t, unresolved)
			const total = 251
			match := makeTask("original", "original-context", working, history)
			scanned, confirmations := 0, 0
			get := testClient(t, func(r rpcRequest, raw json.RawMessage) (any, error) {
				if r.Method == "GetTask" {
					require.Empty(t, tc.wantErr)
					assert.Equal(t, total, scanned)
					assert.JSONEq(t, `{"id":"original"}`, string(raw))
					confirmations++
					return match, nil
				}
				require.Equal(t, "ListTasks", r.Method)
				params := listParams{PageSize: recoverySize}
				if scanned > 0 {
					params.PageToken = strconv.Itoa(scanned)
				}
				expected, err := json.Marshal(params)
				require.NoError(t, err)
				assert.JSONEq(t, string(expected), string(raw))
				page := taskPage{TotalSize: total, PageSize: new(recoverySize)}
				for end := min(total, scanned+recoverySize); scanned < end; scanned++ {
					m := history
					m.ID = "different-message"
					row := makeTask("task-"+strconv.Itoa(scanned), "context", submitted, m)
					if scanned == tc.first {
						row = match
					} else if scanned == total-1 && tc.wantErr != "" {
						row.History[0] = history
						if tc.name == "late conflict" {
							row.History[0].Parts = []part{{Text: new("different input")}}
						}
					}
					page.Tasks = append(page.Tasks, row)
				}
				if scanned < total {
					page.NextPageToken = strconv.Itoa(scanned)
				}
				return page, nil
			})
			if tc.wantErr != "" {
				require.ErrorContains(t, failedRecovery(t.Context(), t, "get", path, get), tc.wantErr)
				assert.Equal(t, total, scanned)
				assert.Zero(t, confirmations)
				return
			}
			var out bytes.Buffer
			require.NoError(t, run(t.Context(), []string{"get", "--receipt", path}, &out, get))
			assert.JSONEq(t, `{"state":"TASK_STATE_WORKING"}`, out.String())
			assert.Equal(t, 1, confirmations)
			recovered, err := prreview.LoadReceipt(path)
			require.NoError(t, err)
			original.State, original.TaskID, original.ContextID = working, match.ID, match.ContextID
			assert.Equal(t, original, recovered)
		})
	}
}

func TestRecoveryFillsMissingHistoryAndRechecksMatch(t *testing.T) {
	for _, name := range []string{"omitted history", "agent only", "omitted prompt", "empty part", "blank text"} {
		t.Run(name, func(t *testing.T) {
			path, _, history := sampleReceipt(t, unresolved)
			match := makeTask("match", "context", submitted, history)
			other := makeTask("other", "different", completed, history)
			other.History[0].ID = "other-user"
			listed := match
			switch name {
			case "omitted history":
				listed.History = nil
			case "agent only":
				listed.History = []message{{Role: "ROLE_AGENT", ID: history.ID}}
			case "omitted prompt":
				listed.History = []message{{Role: "ROLE_USER", ID: history.ID}}
			case "empty part":
				listed.History = []message{{Role: "ROLE_USER", ID: history.ID, Parts: []part{{}}}}
			case "blank text":
				listed.History = []message{{Role: "ROLE_USER", ID: history.ID, Parts: []part{{Text: new("  ")}}}}
			}
			incomplete := other
			incomplete.History = nil
			var reads []string
			get := testClient(t, func(r rpcRequest, raw json.RawMessage) (any, error) {
				if r.Method == "ListTasks" {
					require.Empty(t, reads)
					return taskPage{Tasks: []task{listed, incomplete}, TotalSize: 2}, nil
				}
				require.Equal(t, "GetTask", r.Method)
				var params taskParams
				require.NoError(t, json.Unmarshal(raw, &params))
				reads = append(reads, params.ID)
				if params.ID == other.ID {
					return other, nil
				}
				require.Equal(t, match.ID, params.ID)
				if len(reads) == 3 {
					match.Status.State = working
				}
				return match, nil
			})
			var out bytes.Buffer
			require.NoError(t, run(t.Context(), []string{"get", "--receipt", path}, &out, get))
			assert.Equal(t, []string{"match", "other", "match"}, reads)
			assert.JSONEq(t, `{"state":"TASK_STATE_WORKING"}`, out.String())
			recovered, err := prreview.LoadReceipt(path)
			require.NoError(t, err)
			assert.Equal(t, match.ID, recovered.TaskID)
			assert.Equal(t, working, recovered.State)
		})
	}
}

func TestRecoveryRejectsContradictoryHistory(t *testing.T) {
	for _, name := range []string{
		"hidden duplicate", "hidden conflict", "dropped message", "wrong task", "wrong context",
		"invalid message ID", "mismatched user context", "extra user", "unavailable", "missing prompt",
		"state regression", "final input changed", "final state reversed",
	} {
		t.Run(name, func(t *testing.T) {
			path, _, history := sampleReceipt(t, unresolved)
			match := makeTask("original", "context", working, history)
			listed := makeTask("other", "another", working, history)
			listed.History = nil
			if name == "dropped message" {
				listed.History = []message{{Role: "ROLE_USER", ID: "missing"}}
			}
			final := name == "final input changed" || name == "final state reversed"
			get := testClient(t, func(r rpcRequest, raw json.RawMessage) (any, error) {
				if r.Method == "ListTasks" {
					if final {
						return taskPage{Tasks: []task{match}, TotalSize: 1}, nil
					}
					return taskPage{Tasks: []task{match, listed}, TotalSize: 2}, nil
				}
				require.Equal(t, "GetTask", r.Method)
				if final {
					assert.JSONEq(t, `{"id":"original"}`, string(raw))
					if name == "final input changed" {
						match.History[0].Parts = []part{{Text: new("different")}}
					} else {
						match.Status.State = submitted
					}
					return match, nil
				}
				require.JSONEq(t, `{"id":"other"}`, string(raw))
				full := makeTask(listed.ID, listed.ContextID, working, history)
				full.History[0].ID = "other-message"
				switch name {
				case "hidden duplicate":
					full.History[0] = history
				case "hidden conflict":
					full.History[0].ID = history.ID
					full.History[0].Parts = []part{{Text: new("different")}}
				case "wrong task":
					full.ID = "different"
				case "wrong context":
					full.ContextID = "different"
				case "invalid message ID":
					full.History[0].ID = ""
				case "mismatched user context":
					full.History[0].ContextID = "different"
				case "extra user":
					full.History = append(full.History, history)
				case "unavailable":
					return nil, errors.New("untrusted failure")
				case "missing prompt":
					full.History[0].Parts = nil
				case "state regression":
					full.Status.State = submitted
				}
				return full, nil
			})
			err := failedRecovery(t.Context(), t, "get", path, get)
			assert.NotContains(t, err.Error(), "untrusted")
		})
	}
}

func TestRecoveryStopsWhenContextEnds(t *testing.T) {
	for _, name := range []string{"expired before lookup", "after list", "during history lookup", "during confirmation"} {
		t.Run(name, func(t *testing.T) {
			path, _, history := sampleReceipt(t, unresolved)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wantErr := context.Canceled
			if name == "expired before lookup" {
				expired, stop := context.WithDeadline(ctx, time.Unix(1, 0))
				defer stop()
				ctx, wantErr = expired, context.DeadlineExceeded
			}
			var methods []string
			get := testClient(t, func(r rpcRequest, _ json.RawMessage) (any, error) {
				methods = append(methods, r.Method)
				match := makeTask("match", "context", working, history)
				if r.Method == "ListTasks" {
					if name == "after list" {
						cancel()
					}
					if name == "during history lookup" {
						match.History = nil
					}
					return taskPage{Tasks: []task{match}, TotalSize: 1}, nil
				}
				require.Equal(t, "GetTask", r.Method)
				cancel()
				return match, nil
			})
			require.ErrorIs(t, failedRecovery(ctx, t, "get", path, get), wantErr)
			switch name {
			case "expired before lookup":
				assert.Empty(t, methods)
			case "after list":
				assert.Equal(t, []string{"ListTasks"}, methods)
			default:
				assert.Equal(t, []string{"ListTasks", "GetTask"}, methods)
			}
		})
	}
}

func TestReviewRejectsUnknownRoleAtConfirmation(t *testing.T) {
	for _, tc := range []struct {
		command, state, role string
	}{
		{"get", unresolved, ""},
		{"cancel", unresolved, "ROLE_UNSPECIFIED"},
		{"get", submitted, "ROLE_UNSPECIFIED"},
		{"cancel", submitted, ""},
	} {
		t.Run(tc.command+" from "+tc.state, func(t *testing.T) {
			path, original, history := sampleReceipt(t, tc.state)
			get := testClient(t, func(r rpcRequest, _ json.RawMessage) (any, error) {
				match := makeTask("task-1", "context-1", working, history)
				if r.Method == "ListTasks" && tc.state == unresolved {
					return taskPage{Tasks: []task{match}, TotalSize: 1}, nil
				}
				require.Equal(t, "GetTask", r.Method, "a malformed confirmation must never reach CancelTask")
				conflict := message{ID: history.ID, Role: tc.role, Parts: []part{{Text: new("different input")}}}
				match.History = append(match.History, conflict)
				return match, nil
			})
			var out bytes.Buffer
			err := run(t.Context(), []string{tc.command, "--receipt", path}, &out, get)
			require.ErrorContains(t, err, "GetTask did not confirm")
			assert.Empty(t, out.String())
			after, err := prreview.LoadReceipt(path)
			require.NoError(t, err)
			assert.Equal(t, original, after)
		})
	}
}

func TestRecoveryUsesExactReplyFieldNames(t *testing.T) {
	for _, tc := range []struct {
		name    string
		methods []string
		wantErr string
	}{
		{"request ID", []string{"ListTasks"}, "invalid JSON-RPC envelope"},
		{"listing total", []string{"ListTasks"}, "ended before the reported total"},
		{"second user", []string{"ListTasks", "GetTask"}, "GetTask did not confirm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, original, user := sampleReceipt(t, unresolved)
			match := makeTask("task-1", "context-1", working, user)
			row, err := json.Marshal(match)
			require.NoError(t, err)
			input, err := json.Marshal(user)
			require.NoError(t, err)
			client := newA2AClient(fixtureOrigin, fixtureToken)
			var methods []string
			client.http.Transport = stubTransport(func(req *http.Request) (*http.Response, error) {
				defer func() { _ = req.Body.Close() }()
				var rpc rpcRequest
				require.NoError(t, json.NewDecoder(req.Body).Decode(&rpc))
				methods = append(methods, rpc.Method)
				id := `"id":"` + rpc.ID + `"`
				result := string(row)
				switch rpc.Method {
				case "ListTasks":
					total := `"totalSize":1`
					switch tc.name {
					case "request ID":
						id = `"id":"wrong","ID":"` + rpc.ID + `"`
					case "listing total":
						total = `"totalSize":2,"TotalSize":1`
					}
					result = `{"tasks":[` + string(row) + `],"nextPageToken":"",` + total + `}`
				case "GetTask":
					if tc.name == "second user" {
						result = `{"id":"task-1","contextId":"context-1","status":{"state":"TASK_STATE_WORKING"},` +
							`"history":[` + string(input) + `,{"role":"ROLE_USER","Role":"ROLE_AGENT","messageId":"other","parts":[{"text":"later input"}]}]}`
					}
				default:
					t.Fatalf("unconfirmed recovery must not call %s", rpc.Method)
				}
				return testResponse(http.StatusOK, `{"jsonrpc":"2.0",`+id+`,"result":`+result+`}`), nil
			})
			var out bytes.Buffer
			err = run(t.Context(), []string{"cancel", "--receipt", path}, &out, func() (*a2aClient, error) { return client, nil })
			require.ErrorContains(t, err, tc.wantErr)
			assert.Equal(t, tc.methods, methods)
			assert.Empty(t, out.String())
			after, err := prreview.LoadReceipt(path)
			require.NoError(t, err)
			assert.Equal(t, original, after)
		})
	}
}

func TestRecoveryChecksMalformedNonmatchesBeforeCancel(t *testing.T) {
	for _, tc := range []struct {
		name    string
		id      string
		part    part
		wantGet bool
	}{
		{"trailing space", "message-1 ", part{Text: new("later input")}, false},
		{"embedded whitespace", "bad id", part{Text: new("later input")}, false},
		{"colon in message ID", "message:1", part{Text: new("later input")}, false},
		{"data instead of text", "later", part{Data: json.RawMessage(`{}`)}, false},
		{"missing part text", "later", part{}, true},
		{"blank part text", "later", part{Text: new(" ")}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, original, history := sampleReceipt(t, unresolved)
			match := makeTask("first", "context", working, history)
			other := makeTask("other", "another", working, message{ID: tc.id, Role: "ROLE_USER", Parts: []part{tc.part}})
			var methods []string
			get := testClient(t, func(r rpcRequest, params json.RawMessage) (any, error) {
				methods = append(methods, r.Method)
				if r.Method == "ListTasks" {
					return taskPage{Tasks: []task{match, other}, TotalSize: 2}, nil
				}
				require.Equal(t, "GetTask", r.Method)
				require.JSONEq(t, `{"id":"other"}`, string(params))
				other.History[0].Parts = []part{{Text: new("later input")}}
				other.History = append(other.History, history)
				return other, nil
			})
			var out bytes.Buffer
			err := run(t.Context(), []string{"cancel", "--receipt", path}, &out, get)
			if tc.wantGet {
				require.ErrorContains(t, err, "ambiguous review history")
				assert.Equal(t, []string{"ListTasks", "GetTask"}, methods)
			} else {
				require.ErrorContains(t, err, "invalid user history")
				assert.Equal(t, []string{"ListTasks"}, methods)
			}
			assert.Empty(t, out.String())
			after, err := prreview.LoadReceipt(path)
			require.NoError(t, err)
			assert.Equal(t, original, after)
		})
	}
}

func TestRecoveryRejectsInvalidListedTaskIdentityBeforeLookup(t *testing.T) {
	for _, tc := range []struct {
		name, id, contextID string
	}{
		{"task ID", "other:task", "other-context"},
		{"context ID", "other-task", "other:context"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, _, history := sampleReceipt(t, unresolved)
			match := makeTask("match", "context", working, history)
			other := makeTask(tc.id, tc.contextID, working, history)
			other.History = nil
			var methods []string
			get := testClient(t, func(r rpcRequest, _ json.RawMessage) (any, error) {
				methods = append(methods, r.Method)
				require.Equal(t, "ListTasks", r.Method)
				return taskPage{Tasks: []task{match, other}, TotalSize: 2}, nil
			})
			err := failedRecovery(t.Context(), t, "cancel", path, get)
			require.ErrorContains(t, err, "invalid or repeated tasks")
			assert.NotContains(t, err.Error(), "other")
			assert.Equal(t, []string{"ListTasks"}, methods)
		})
	}
}

func TestReviewRejectsInvalidStoredTaskIdentityBeforeLookup(t *testing.T) {
	for _, tc := range []struct {
		name, id, contextID string
	}{
		{"task ID", "stored:task", "context-1"},
		{"context ID", "task-1", "stored:context"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, original, _ := sampleReceipt(t, working)
			original.TaskID, original.ContextID = tc.id, tc.contextID
			require.NoError(t, prreview.SaveReceipt(path, original))
			get := testClient(t, func(r rpcRequest, _ json.RawMessage) (any, error) {
				t.Fatalf("malformed stored identity reached %s", r.Method)
				return nil, nil
			})
			var out bytes.Buffer
			err := run(t.Context(), []string{"cancel", "--receipt", path}, &out, get)
			require.ErrorContains(t, err, "review task or context ID is invalid for AgentGateway")
			assert.NotContains(t, err.Error(), "stored:")
			assert.Empty(t, out.String())
			after, err := prreview.LoadReceipt(path)
			require.NoError(t, err)
			assert.Equal(t, original, after)
		})
	}
}
