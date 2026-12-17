package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/prreview"
)

const (
	fixtureOrigin = "https://gateway.example.invalid:18888"
	fixtureToken  = "fixture.synthetic.bearer"
	fixtureBase   = "1111111111111111111111111111111111111111"
	fixtureHead   = "2222222222222222222222222222222222222222"
	fixturePath   = "src.go"
)

type stubTransport func(*http.Request) (*http.Response, error)

func (s stubTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return s(r)
}

type fixtureRPC func(rpcRequest, json.RawMessage) (any, error)

func testClient(t *testing.T, rpc fixtureRPC) connector {
	t.Helper()
	return func() (*a2aClient, error) {
		c := newA2AClient(fixtureOrigin, fixtureToken)
		c.http.Transport = stubTransport(func(r *http.Request) (*http.Response, error) {
			assert.Equal(t, fixtureOrigin+r.URL.Path, r.URL.String())
			assert.Equal(t, "Bearer "+fixtureToken, r.Header.Get("Authorization"))
			assert.Equal(t, "1.0", r.Header.Get("A2A-Version"))
			if r.Method == http.MethodGet {
				assert.Equal(t, reviewerPath+"/.well-known/agent-card.json", r.URL.Path)
				return testResponse(http.StatusOK, `{"name":"review","supportedInterfaces":[{"protocolBinding":"JSONRPC","protocolVersion":"1.0","url":"`+fixtureOrigin+reviewerPath+`"}]}`), nil
			}
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, reviewerPath, r.URL.Path)
			assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
			var request struct {
				rpcRequest
				Params json.RawMessage `json:"params"`
			}
			defer func() { _ = r.Body.Close() }()
			require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
			require.Equal(t, "2.0", request.Version)
			require.NotEmpty(t, request.ID)
			result, err := rpc(request.rpcRequest, request.Params)
			if err != nil {
				return nil, err
			}
			raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
			require.NoError(t, err)
			return testResponse(http.StatusOK, string(raw)), nil
		})
		return c, nil
	}
}

func testResponse(code int, body string) *http.Response {
	header := make(http.Header)
	header.Set("X-Drydock-Edge", "agentgateway")
	return &http.Response{StatusCode: code, Header: header, Body: io.NopCloser(strings.NewReader(body))}
}

func gitFixture(t *testing.T) (opts options, argv []string) {
	t.Helper()
	root := t.TempDir()
	git := func(input string, args ...string) string {
		t.Helper()
		//nolint:gosec // the arguments operate on a fresh synthetic Git repository
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", root}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return strings.TrimSpace(string(out))
	}
	git("", "init", "--object-format=sha1")
	commit := func(content string) string {
		blob := git(content, "hash-object", "-w", "--stdin")
		tree := git("100644 blob "+blob+"\t"+fixturePath+"\n", "mktree")
		body := "tree " + tree + "\nauthor Fixture <fixture@example.invalid> 1000000000 +0000\n" +
			"committer Fixture <fixture@example.invalid> 1000000000 +0000\n\nfixture\n"
		return git(body, "hash-object", "-t", "commit", "-w", "--stdin")
	}
	base := commit("package oldfixture\n")
	head := commit("package newfixture\n")
	dir := t.TempDir()
	criteria := filepath.Join(dir, "criteria.txt")
	require.NoError(t, os.WriteFile(criteria, []byte("review-fixture-criteria"), 0o600))
	receipt := filepath.Join(dir, "receipt.json")
	return options{repo: root, base: base, head: head, criteria: criteria, receipt: receipt},
		[]string{"submit", "--repo", root, "--base", base, "--head", head, "--criteria", criteria, "--receipt", receipt, "--", fixturePath}
}

func receivedInput(t *testing.T, path string, params json.RawMessage) message {
	t.Helper()
	var send struct {
		Message       message        `json:"message"`
		Configuration map[string]any `json:"configuration"`
	}
	require.NoError(t, json.Unmarshal(params, &send))
	assert.Equal(t, map[string]any{"returnImmediately": true}, send.Configuration)
	assert.NotContains(t, string(params), "contextId")
	assert.NotContains(t, string(params), "taskId")
	assert.Equal(t, "ROLE_USER", send.Message.Role)
	require.Len(t, send.Message.Parts, 1)
	require.True(t, send.Message.Parts[0].isText())
	receipt, err := prreview.LoadReceipt(path)
	require.NoError(t, err, "receipt must be durable before the first send")
	assert.Equal(t, fixtureOrigin, receipt.GatewayOrigin)
	assert.Equal(t, unresolved, receipt.State)
	assert.Equal(t, send.Message.ID, receipt.MessageID)
	assert.Equal(t, promptDigest(*send.Message.Parts[0].Text), receipt.PromptSHA256)
	return send.Message
}

func makeTask(id, contextID, state string, history message, texts ...string) task {
	reply := task{ID: id, ContextID: contextID, History: []message{history}}
	reply.Status.State = state
	if len(texts) > 0 {
		a := artifact{}
		for _, value := range texts {
			a.Parts = append(a.Parts, part{Text: new(value)})
		}
		reply.Artifacts = []artifact{a}
	}
	return reply
}

func TestReviewLifecycle(t *testing.T) {
	tests := []struct {
		name  string
		state string
		reply func(options) string
		err   string
	}{
		{"clean review", completed, func(o options) string {
			return `{"base":"` + o.base + `","head":"` + o.head + `","findings":[]}`
		}, ""},
		{"located finding", completed, func(o options) string {
			return `{"base":"` + o.base + `","head":"` + o.head + `","findings":[{"severity":"high","path":"src.go","line":1,"reasoning":"The package name changed."}]}`
		}, ""},
		{"wrong head", completed, func(o options) string {
			return `{"base":"` + o.base + `","head":"` + fixtureHead + `","findings":[]}`
		}, "invalid-output"},
		{"mock marker", completed, func(options) string {
			return "DRYDOCK-MOCK-WIRE-FIXTURE"
		}, "invalid-output"},
		{"working with partial artifacts", working, func(options) string { return "untrusted draft" }, ""},
		{"agent failure", failed, func(options) string { return "untrusted failure" }, failed},
		{"needs input", input, func(options) string { return "untrusted question" }, input},
		{"canceled", canceled, func(options) string { return "untrusted partial" }, canceled},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o, argv := gitFixture(t)
			var history message
			var out bytes.Buffer
			submit := testClient(t, func(r rpcRequest, params json.RawMessage) (any, error) {
				require.Equal(t, "SendMessage", r.Method)
				history = receivedInput(t, o.receipt, params)
				assert.Contains(t, *history.Parts[0].Text, "review-fixture-criteria")
				return map[string]task{"task": makeTask("task-1", "context-1", submitted, history)}, nil
			})
			require.NoError(t, run(t.Context(), argv, &out, submit))
			assert.JSONEq(t, `{"state":"TASK_STATE_SUBMITTED"}`, out.String())
			out.Reset()

			reply := tc.reply(o)
			get := testClient(t, func(r rpcRequest, params json.RawMessage) (any, error) {
				require.Equal(t, "GetTask", r.Method)
				assert.JSONEq(t, `{"id":"task-1"}`, string(params))
				return makeTask("task-1", "context-1", tc.state, history, reply[:len(reply)/2], reply[len(reply)/2:]), nil
			})
			err := run(t.Context(), []string{"get", "--receipt", o.receipt}, &out, get)
			switch {
			case tc.err != "":
				require.ErrorContains(t, err, tc.err)
				assert.NotContains(t, err.Error(), reply)
				assert.Empty(t, out.String())
			case tc.state == completed:
				require.NoError(t, err)
				assert.JSONEq(t, reply, out.String())
			default:
				require.NoError(t, err)
				assert.JSONEq(t, `{"state":"TASK_STATE_WORKING"}`, out.String())
			}
			receipt, err := prreview.LoadReceipt(o.receipt)
			require.NoError(t, err)
			assert.Equal(t, tc.state, receipt.State)
			assert.Equal(t, "task-1", receipt.TaskID)
			assert.Equal(t, "context-1", receipt.ContextID)
			raw, err := os.ReadFile(o.receipt)
			require.NoError(t, err)
			assert.NotContains(t, string(raw), fixtureToken)
			assert.NotContains(t, string(raw), "review-fixture-criteria")
			assert.NotContains(t, string(raw), "untrusted")
			assert.Equal(t, tc.state == completed && tc.err == "", receipt.Result != nil)
		})
	}
}

func TestLostAcknowledgement(t *testing.T) {
	o, argv := gitFixture(t)
	var history message
	submissions := 0
	send := testClient(t, func(r rpcRequest, params json.RawMessage) (any, error) {
		require.Equal(t, "SendMessage", r.Method)
		submissions++
		history = receivedInput(t, o.receipt, params)
		return nil, errors.New("untrusted transport error")
	})
	var out bytes.Buffer
	err := run(t.Context(), argv, &out, send)
	require.ErrorContains(t, err, "submission unresolved")
	assert.NotContains(t, err.Error(), "untrusted transport error")
	require.ErrorContains(t, run(t.Context(), argv, &out, send), "receipt already exists")
	assert.Equal(t, 1, submissions)

	page := 0
	get := testClient(t, func(r rpcRequest, params json.RawMessage) (any, error) {
		switch r.Method {
		case "ListTasks":
			page++
			if page == 1 {
				assert.JSONEq(t, `{"pageSize":20}`, string(params))
				return taskPage{Tasks: []task{makeTask("task-1", "context-1", working, history)}, NextPageToken: "next", TotalSize: 2}, nil
			}
			assert.JSONEq(t, `{"pageSize":20,"pageToken":"next"}`, string(params))
			unrelated := makeTask("task-2", "context-2", submitted, message{Role: "ROLE_USER", ID: "other-user-message", Parts: history.Parts})
			unrelated.History = append(unrelated.History, message{Role: "ROLE_AGENT", ID: history.ID, Parts: history.Parts})
			return taskPage{Tasks: []task{unrelated}, TotalSize: 2}, nil
		case "GetTask":
			assert.Equal(t, 2, page, "select a candidate only after finishing the scan")
			assert.JSONEq(t, `{"id":"task-1"}`, string(params))
			return makeTask("task-1", "context-1", working, history), nil
		default:
			t.Fatalf("unexpected method %s", r.Method)
			return nil, nil
		}
	})
	require.NoError(t, run(t.Context(), []string{"get", "--receipt", o.receipt}, &out, get))
	receipt, err := prreview.LoadReceipt(o.receipt)
	require.NoError(t, err)
	assert.Equal(t, history.ID, receipt.MessageID)
	assert.Equal(t, "task-1", receipt.TaskID)
	assert.Equal(t, "context-1", receipt.ContextID)
	assert.Equal(t, working, receipt.State)
}

func sampleReceipt(t *testing.T, state string) (string, prreview.Receipt, message) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "review.json")
	prompt := "synthetic initial request"
	m := message{ID: "message-1", Role: "ROLE_USER", Parts: []part{{Text: &prompt}}}
	r := prreview.Receipt{
		Version: prreview.ReceiptVersion, GatewayOrigin: fixtureOrigin, Reviewer: reviewer, MessageID: m.ID, State: state,
		PromptSHA256: promptDigest(prompt),
		Snapshot:     prreview.Snapshot{Base: fixtureBase, Head: fixtureHead, Paths: map[string]int{fixturePath: 2}},
	}
	if state != unresolved {
		r.TaskID, r.ContextID = "task-1", "context-1"
	}
	require.NoError(t, prreview.CreateReceipt(path, r))
	return path, r, m
}

func TestMalformedAcknowledgementLeavesReceiptUnresolved(t *testing.T) {
	path, original, history := sampleReceipt(t, unresolved)
	request, err := encodeSend(history.ID, *history.Parts[0].Text)
	require.NoError(t, err)
	client, err := testClient(t, func(r rpcRequest, _ json.RawMessage) (any, error) {
		require.Equal(t, "SendMessage", r.Method)
		ack := makeTask("task-1", "context-1", submitted, history)
		ack.History = append(ack.History, message{ID: history.ID, Role: "ROLE_UNSPECIFIED"})
		return map[string]task{"task": ack}, nil
	})()
	require.NoError(t, err)
	var out bytes.Buffer
	err = submitOnce(t.Context(), client, path, original, request, &out)
	require.ErrorContains(t, err, "acknowledgement history differed")
	assert.Empty(t, out.String())
	after, err := prreview.LoadReceipt(path)
	require.NoError(t, err)
	assert.Equal(t, original, after)
}

func TestRecoveryRejectsUnprovenCandidates(t *testing.T) {
	for _, name := range []string{
		"no candidate", "wrong digest", "duplicate", "repeated task", "repeated cursor", "truncated",
		"empty nonfinal page", "too many tasks", "oversized page", "contradictory page size", "invalid total",
		"excess cursor", "long cursor", "changing total", "missing history", "unavailable", "conflicting GetTask",
	} {
		t.Run(name, func(t *testing.T) {
			path, expected, history := sampleReceipt(t, unresolved)
			page := 0
			get := testClient(t, func(r rpcRequest, _ json.RawMessage) (any, error) {
				if r.Method == "GetTask" {
					if name == "missing history" {
						unknown := makeTask("task-2", "context-2", submitted, history)
						unknown.History = nil
						return unknown, nil
					}
					require.Equal(t, "conflicting GetTask", name)
					return makeTask("task-1", "different", working, history), nil
				}
				require.Equal(t, "ListTasks", r.Method)
				page++
				require.LessOrEqual(t, page, 2)
				match := makeTask("task-"+strconv.Itoa(page), "context-1", submitted, history)
				result := taskPage{Tasks: []task{match}, TotalSize: 1}
				switch name {
				case "no candidate":
					return taskPage{}, nil
				case "wrong digest":
					match.History[0].Parts = []part{{Text: new("unexpected input")}}
				case "duplicate", "repeated task", "changing total":
					if page == 1 {
						return taskPage{Tasks: []task{match}, NextPageToken: "next", TotalSize: 2}, nil
					}
					result.TotalSize = 2
					if name == "repeated task" {
						result.Tasks[0].ID = "task-1"
						result.Tasks[0].History[0].ID = "other-user"
					}
					if name == "changing total" {
						result.TotalSize = 3
						result.NextPageToken = "more"
					}
				case "repeated cursor":
					if page > 1 {
						match.History[0].ID = "other-message"
					}
					return taskPage{Tasks: []task{match}, NextPageToken: "next", TotalSize: 3}, nil
				case "truncated":
					result.TotalSize = 2
				case "empty nonfinal page":
					return taskPage{Tasks: []task{}, NextPageToken: "next", TotalSize: 1}, nil
				case "too many tasks":
					result.TotalSize, result.NextPageToken = maxRecoveryTasks+1, "next"
				case "oversized page":
					for n := range recoverySize {
						other := makeTask("other-"+strconv.Itoa(n), "context-2", submitted, history)
						other.History[0].ID = "other-message"
						result.Tasks = append(result.Tasks, other)
					}
					result.TotalSize = len(result.Tasks)
				case "contradictory page size":
					result.PageSize = new(0)
				case "invalid total":
					result.TotalSize = -1
				case "excess cursor":
					result.NextPageToken = "next"
				case "long cursor":
					result.TotalSize, result.NextPageToken = 2, strings.Repeat("x", 1025)
				case "missing history":
					unknown := makeTask("task-2", "context-2", submitted, history)
					unknown.History = nil
					return taskPage{Tasks: []task{match, unknown}, TotalSize: 2}, nil
				case "unavailable":
					return nil, errors.New("untrusted upstream details")
				}
				return result, nil
			})
			var out bytes.Buffer
			err := run(t.Context(), []string{"get", "--receipt", path}, &out, get)
			require.ErrorContains(t, err, "submission unresolved")
			assert.NotContains(t, err.Error(), "untrusted")
			assert.Empty(t, out.String())
			actual, err := prreview.LoadReceipt(path)
			require.NoError(t, err)
			assert.Equal(t, expected, actual)
		})
	}
}

func TestCancel(t *testing.T) {
	tests := []struct {
		name       string
		start      string
		cancel     string
		reread     string
		want       string
		wantErr    string
		wantCancel bool
		wantReads  int
	}{
		{name: "active task", start: working, cancel: canceled, want: canceled, wantCancel: true, wantReads: 1},
		{name: "lost cancel ack already applied", start: canceled, want: canceled, wantReads: 1},
		{name: "completion preceded cancel", start: completed, want: completed, wantReads: 1},
		{name: "completion races cancel", start: working, cancel: completed, want: completed, wantCancel: true, wantReads: 2},
		{name: "another user turn raced cancel", start: working, cancel: completed, reread: "additional user input", want: completed, wantErr: "original review input", wantCancel: true, wantReads: 2},
		{name: "cancel returned wrong ID", start: working, cancel: canceled, reread: "different ID", want: working, wantErr: "different or invalid task", wantCancel: true, wantReads: 1},
		{name: "cancel still pending", start: working, cancel: working, want: working, wantErr: "cancellation unconfirmed", wantCancel: true, wantReads: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path, _, history := sampleReceipt(t, working)
			clean := `{"base":"` + fixtureBase + `","head":"` + fixtureHead + `","findings":[]}`
			didCancel, reads := false, 0
			connect := testClient(t, func(r rpcRequest, params json.RawMessage) (any, error) {
				assert.JSONEq(t, `{"id":"task-1"}`, string(params))
				switch r.Method {
				case "GetTask":
					reads++
					state := tc.start
					if reads == 2 {
						state = completed
					}
					reply := makeTask("task-1", "context-1", state, history, clean)
					if reads == 2 && tc.reread == "additional user input" {
						reply.History = append(reply.History, message{ID: "unrelated", Role: "ROLE_USER", Parts: history.Parts})
					}
					return reply, nil
				case "CancelTask":
					didCancel = true
					id := "task-1"
					if tc.reread == "different ID" {
						id = "task-2"
					}
					return makeTask(id, "context-1", tc.cancel, history, clean), nil
				default:
					t.Fatalf("unexpected method %s", r.Method)
					return nil, nil
				}
			})
			var out bytes.Buffer
			err := run(t.Context(), []string{"cancel", "--receipt", path}, &out, connect)
			switch {
			case tc.wantErr != "":
				require.ErrorContains(t, err, tc.wantErr)
				assert.Empty(t, out.String())
			case tc.want == completed:
				require.NoError(t, err)
				assert.JSONEq(t, clean, out.String())
			default:
				require.NoError(t, err)
				assert.JSONEq(t, `{"state":"TASK_STATE_CANCELED"}`, out.String())
			}
			assert.Equal(t, tc.wantCancel, didCancel)
			assert.Equal(t, tc.wantReads, reads)
			r, err := prreview.LoadReceipt(path)
			require.NoError(t, err)
			assert.Equal(t, tc.want, r.State)
			assert.Equal(t, tc.want == completed && tc.wantErr == "", r.Result != nil)
		})
	}
}

func TestCompletedResultCannotChange(t *testing.T) {
	path, receipt, history := sampleReceipt(t, completed)
	receipt.Result = &prreview.Result{Base: fixtureBase, Head: fixtureHead, Findings: []prreview.Finding{}}
	require.NoError(t, prreview.SaveReceipt(path, receipt))
	for _, tc := range []struct {
		name     string
		findings string
		wantErr  string
	}{
		{name: "unchanged", findings: "[]"},
		{name: "changed", findings: `[{"severity":"low","path":"src.go","line":1,"reasoning":"A new claim."}]`, wantErr: "changed an already validated review"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := `{"base":"` + fixtureBase + `","head":"` + fixtureHead + `","findings":` + tc.findings + `}`
			connect := testClient(t, func(r rpcRequest, _ json.RawMessage) (any, error) {
				assert.Equal(t, "GetTask", r.Method)
				return makeTask("task-1", "context-1", completed, history, reply), nil
			})
			var out bytes.Buffer
			err := run(t.Context(), []string{"get", "--receipt", path}, &out, connect)
			if tc.wantErr == "" {
				require.NoError(t, err)
				assert.JSONEq(t, reply, out.String())
			} else {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Empty(t, out.String())
			}
			got, err := prreview.LoadReceipt(path)
			require.NoError(t, err)
			assert.Equal(t, receipt, got)
		})
	}
}

func TestReviewPreflight(t *testing.T) {
	o, argv := gitFixture(t)
	invalid := append(append([]string(nil), argv[:len(argv)-1]...), "../src.go")
	never := func() (*a2aClient, error) {
		t.Fatal("invalid local request reached gateway setup")
		return nil, nil
	}
	require.Error(t, run(t.Context(), invalid, io.Discard, never))
	assert.NoFileExists(t, o.receipt)
	release, err := prreview.LockReceipt(o.receipt)
	require.NoError(t, err)
	defer release()
	require.ErrorContains(t, run(t.Context(), argv, io.Discard, never), "receipt directory lock")
	assert.NoFileExists(t, o.receipt)
}

func TestSingleTextArtifact(t *testing.T) {
	_, r, history := sampleReceipt(t, completed)
	clean := `{"base":"` + fixtureBase + `","head":"` + fixtureHead + `","findings":[]}`
	for _, tc := range []struct {
		name  string
		parts []artifact
	}{
		{name: "two candidate artifacts", parts: []artifact{{Parts: []part{{Text: &clean}}}, {Parts: []part{{Text: &clean}}}}},
		{name: "URL payload", parts: []artifact{{Parts: []part{{URL: json.RawMessage(`"https://untrusted.invalid"`)}}}}},
		{name: "empty artifact", parts: []artifact{{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := makeTask("task-1", "context-1", completed, history)
			reply.Artifacts = tc.parts
			_, err := validatedResult(r.Snapshot, reply)
			require.ErrorContains(t, err, "invalid-output")
		})
	}
}
