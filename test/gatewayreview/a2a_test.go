package gatewayreview

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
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

const completed = "TASK_STATE_COMPLETED"

var (
	errTaskHidden      = errors.New("task is not visible to this subject")
	errSendNotAccepted = errors.New("controller temporarily rejected SendMessage (KAGENT_SEND_NOT_ACCEPTED)")
)

type taskRef struct {
	ID        string `json:"id"`
	ContextID string `json:"contextId"`
}

func (r taskRef) valid() bool {
	return r.ID != "" && strings.TrimSpace(r.ID) == r.ID && r.ContextID != "" && strings.TrimSpace(r.ContextID) == r.ContextID
}

type part struct {
	Text *string         `json:"text,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`
	Raw  json.RawMessage `json:"raw,omitempty"`
	URL  json.RawMessage `json:"url,omitempty"`
}

type message struct {
	ID        string `json:"messageId"`
	Role      string `json:"role"`
	Parts     []part `json:"parts"`
	TaskID    string `json:"taskId,omitempty"`
	ContextID string `json:"contextId,omitempty"`
}

type artifact struct {
	Parts []part `json:"parts"`
}

type reviewTask struct {
	taskRef
	Status struct {
		State string `json:"state"`
	} `json:"status"`
	History   []message  `json:"history"`
	Artifacts []artifact `json:"artifacts"`
}

type gateway struct {
	origin string
	http   *http.Client
}

func (g gateway) a2a(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, g.origin+path, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("could not build A2A request")
	}
	req.Header.Set("A2A-Version", "1.0")
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := g.http.Do(req)
	if err != nil {
		return nil, errors.New("A2A gateway request failed (connection, redirect, or edge marker)")
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected A2A HTTP status %d", res.StatusCode)
	}
	if contentType, _, err := mime.ParseMediaType(res.Header.Get("Content-Type")); err != nil || contentType != "application/json" {
		return nil, errors.New("A2A returned a non-JSON response")
	}
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, errors.New("could not read bounded A2A response")
	}
	return raw, nil
}

func parseChartDescription(data []byte, agent string) (string, error) {
	rawJSON, err := yaml.YAMLToJSONStrict(data)
	if err != nil {
		return "", fmt.Errorf("parse chart values for %s: %w", agent, err)
	}
	var values struct {
		Agents map[string]struct {
			Description string `json:"description"`
		} `json:"agents"`
	}
	if err := jsonv2.Unmarshal(rawJSON, &values); err != nil {
		return "", fmt.Errorf("decode chart values for %s: %w", agent, err)
	}
	desc := values.Agents[agent].Description
	if desc == "" {
		return "", fmt.Errorf("chart values omit description for %s", agent)
	}
	return desc, nil
}

func expectedChartDescription(agent string) (string, error) {
	var rel string
	switch agent {
	case "sample":
		rel = filepath.Join("..", "..", "charts", "drydock", "values.yaml")
	case "review":
		rel = filepath.Join("..", "..", "charts", "drydock", "personas", "review.yaml")
	case "triage":
		rel = filepath.Join("..", "..", "charts", "drydock", "personas", "triage.yaml")
	default:
		return "", errors.New("unknown chart agent")
	}
	raw, err := os.ReadFile(rel) //nolint:gosec // fixed chart values paths inside the repository
	if err != nil {
		return "", fmt.Errorf("read chart values for %s: %w", agent, err)
	}
	return parseChartDescription(raw, agent)
}

func (g gateway) verifyCard(ctx context.Context, agent, route, wantDescription string) error {
	if wantDescription == "" {
		return errors.New("expected agent card description is required")
	}
	raw, err := g.a2a(ctx, http.MethodGet, route+cardSuffix, nil)
	if err != nil {
		return err
	}
	var card struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Interfaces  []struct {
			Binding string `json:"protocolBinding"`
			Version string `json:"protocolVersion"`
			Tenant  string `json:"tenant"`
			URL     string `json:"url"`
		} `json:"supportedInterfaces"`
	}
	if jsonv2.Unmarshal(raw, &card) != nil || card.Name != agent {
		return errors.New("gateway did not identify the expected agent")
	}
	if card.Description != wantDescription {
		return errors.New("agent card did not report the expected description")
	}
	for _, iface := range card.Interfaces {
		if iface.Version == "1.0" && iface.Binding == "JSONRPC" && iface.URL == g.origin+route &&
			(iface.Tenant == "" || iface.Tenant == "kagent/"+agent) {
			return nil
		}
	}
	return errors.New("agent did not advertise A2A 1.0 JSON-RPC at the configured gateway URL")
}

type rpcRequest struct {
	Version string `json:"jsonrpc"`
	ID      string `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

func (g gateway) callA2A(ctx context.Context, method string, params, out any) error {
	id := rand.Text()
	body, err := json.Marshal(rpcRequest{Version: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return errors.New("could not encode A2A request")
	}
	raw, err := g.a2a(ctx, http.MethodPost, reviewerRoute, body)
	if err != nil {
		return err
	}
	var reply struct {
		Version string          `json:"jsonrpc"`
		ID      string          `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   *struct {
			Code    int             `json:"code"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data"`
		} `json:"error"`
	}
	if jsonv2.Unmarshal(raw, &reply) != nil || reply.Version != "2.0" || reply.ID != id {
		return errors.New("invalid A2A JSON-RPC reply")
	}
	if reply.Error != nil {
		taskOperation := method == "GetTask" || method == "ListTasks" || method == "CancelTask" || method == "SendMessage"
		if taskOperation && len(reply.Result) == 0 && reply.Error.Code == -32001 &&
			sanitizedTaskDenial(reply.Error.Message, reply.Error.Data) &&
			jsonv2.Unmarshal(raw, &reply, jsonv2.RejectUnknownMembers(true)) == nil {
			return errTaskHidden
		}
		if method == "SendMessage" && len(reply.Result) == 0 && reply.Error.Code == -32004 &&
			isSendNotAccepted(reply.Error.Data) {
			return errSendNotAccepted
		}
		return errors.New("unexpected A2A JSON-RPC error")
	}
	if len(reply.Result) == 0 || bytes.Equal(reply.Result, []byte("null")) || jsonv2.Unmarshal(reply.Result, out) != nil {
		return errors.New("invalid A2A JSON-RPC result")
	}
	return nil
}

func sanitizedTaskDenial(message string, data json.RawMessage) bool {
	switch message {
	case "Task not found":
		return len(data) == 0 || bytes.Equal(data, []byte("null"))
	case "task not found":
		var details []struct {
			Type     string `json:"@type"`
			Domain   string `json:"domain"`
			Reason   string `json:"reason"`
			Metadata struct {
				Timestamp string `json:"timestamp"`
			} `json:"metadata"`
		}
		if jsonv2.Unmarshal(data, &details, jsonv2.RejectUnknownMembers(true)) != nil || len(details) != 1 {
			return false
		}
		detail := details[0]
		if detail.Type != "type.googleapis.com/google.rpc.ErrorInfo" || detail.Domain != "a2a-protocol.org" ||
			detail.Reason != "TASK_NOT_FOUND" {
			return false
		}
		timestamp := detail.Metadata.Timestamp
		parsed, err := time.Parse(time.RFC3339, timestamp)
		return err == nil && timestamp == parsed.UTC().Format(time.RFC3339)
	default:
		return false
	}
}

func isSendNotAccepted(data json.RawMessage) bool {
	if len(data) == 0 || bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return false
	}
	var details []struct {
		Reason string `json:"reason"`
	}
	if jsonv2.Unmarshal(data, &details) == nil {
		for _, detail := range details {
			if detail.Reason == "KAGENT_SEND_NOT_ACCEPTED" {
				return true
			}
		}
		return false
	}
	var detail struct {
		Reason string `json:"reason"`
	}
	return jsonv2.Unmarshal(data, &detail) == nil && detail.Reason == "KAGENT_SEND_NOT_ACCEPTED"
}

func (g gateway) send(ctx context.Context, input message) (taskRef, error) {
	params := struct {
		Message       message         `json:"message"`
		Configuration map[string]bool `json:"configuration"`
	}{Message: input, Configuration: map[string]bool{"returnImmediately": true}}
	var reply struct {
		Task    *reviewTask     `json:"task"`
		Message json.RawMessage `json:"message"`
	}
	if err := g.callA2A(ctx, "SendMessage", params, &reply); err != nil {
		return taskRef{}, err
	}
	if reply.Task == nil || len(reply.Message) != 0 || !reply.Task.valid() {
		return taskRef{}, errors.New("SendMessage did not return one task and context")
	}
	return reply.Task.taskRef, nil
}

func (g gateway) readA2A(ctx context.Context, ref taskRef) (reviewTask, error) {
	var t reviewTask
	if err := g.callA2A(ctx, "GetTask", struct {
		ID string `json:"id"`
	}{ID: ref.ID}, &t); err != nil {
		return reviewTask{}, err
	}
	if t.taskRef != ref {
		return reviewTask{}, errors.New("A2A returned a different task or context")
	}
	return t, nil
}

func (g gateway) sendInContext(ctx context.Context, contextID string, input message) (taskRef, error) {
	if contextID == "" || strings.TrimSpace(contextID) != contextID {
		return taskRef{}, errors.New("SendMessage continuation requires a valid contextId")
	}
	msg := input
	msg.ContextID = contextID
	msg.TaskID = ""
	params := struct {
		Message       message         `json:"message"`
		Configuration map[string]bool `json:"configuration"`
	}{
		Message:       msg,
		Configuration: map[string]bool{"returnImmediately": true},
	}
	var reply struct {
		Task    *reviewTask     `json:"task"`
		Message json.RawMessage `json:"message"`
	}
	if err := g.callA2A(ctx, "SendMessage", params, &reply); err != nil {
		return taskRef{}, err
	}
	if reply.Task == nil || len(reply.Message) != 0 || !reply.Task.valid() || reply.Task.ContextID != contextID {
		return taskRef{}, errors.New("SendMessage continuation did not return one task in the expected context")
	}
	return reply.Task.taskRef, nil
}

func (g gateway) listA2ATasks(ctx context.Context, contextID string, pageSize int, pageToken string, historyLength *int) (taskPage, error) {
	params := map[string]any{"pageSize": pageSize}
	if contextID != "" {
		params["contextId"] = contextID
	}
	if pageToken != "" {
		params["pageToken"] = pageToken
	}
	if historyLength != nil {
		params["historyLength"] = *historyLength
	}
	var page taskPage
	if err := g.callA2A(ctx, "ListTasks", params, &page); err != nil {
		return taskPage{}, err
	}
	return page, nil
}

func TestA2ATaskDenial(t *testing.T) {
	modern := `"code":-32001,"message":"task not found","data":` + a2aTaskNotFoundData
	legacy := `"code":-32001,"message":"Task not found"`
	for _, tc := range []struct {
		name   string
		method string
		detail string
		extra  string
		id     string
		want   bool
	}{
		{name: "pinned response", detail: modern, want: true},
		{name: "legacy absent data", detail: legacy, want: true},
		{name: "legacy null data", detail: legacy + `,"data":null`, want: true},
		{name: "legacy disclosed data", detail: legacy + `,"data":{"taskId":"hidden"}`},
		{name: "wrong code", detail: strings.Replace(modern, "-32001", "-32603", 1)},
		{name: "wrong message", detail: strings.Replace(modern, "task not found", "task not found: hidden", 1)},
		{name: "wrong reason", detail: strings.Replace(modern, "TASK_NOT_FOUND", "INTERNAL_ERROR", 1)},
		{name: "wrong domain", detail: strings.Replace(modern, "a2a-protocol.org", "other.example", 1)},
		{name: "wrong type", detail: strings.Replace(modern, "google.rpc.ErrorInfo", "google.protobuf.Struct", 1)},
		{name: "missing metadata", detail: strings.Replace(modern, `"metadata":{"timestamp":"2026-12-07T12:34:56Z"},`, "", 1)},
		{name: "invalid timestamp", detail: strings.Replace(modern, "2026-12-07T12:34:56Z", "hidden", 1)},
		{name: "extra metadata", detail: strings.Replace(modern, `"timestamp":`, `"taskId":"hidden","timestamp":`, 1)},
		{name: "extra detail field", detail: strings.Replace(modern, `"reason":`, `"taskId":"hidden","reason":`, 1)},
		{name: "extra detail object", detail: strings.Replace(modern, "}]", `},{"taskId":"hidden"}]`, 1)},
		{name: "extra error field", detail: modern + `,"taskId":"hidden"`},
		{name: "extra envelope field", detail: modern, extra: `,"taskId":"hidden"`},
		{name: "result alongside denial", detail: modern, extra: `,"result":{"id":"hidden"}`},
		{name: "unrelated operation", detail: modern, method: "CreateTaskPushNotificationConfig"},
		{name: "wrong id", detail: modern, id: "unexpected"},
		{name: "duplicate id", detail: modern, extra: `,"id":"unexpected"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			method := tc.method
			if method == "" {
				method = "GetTask"
			}
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				var request rpcRequest
				require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
				if tc.id != "" {
					request.ID = tc.id
				}
				id, err := json.Marshal(request.ID)
				require.NoError(t, err)
				body := `{"jsonrpc":"2.0","id":` + string(id) + `,"error":{` + tc.detail + `}` + tc.extra + `}`
				return fixtureResponse(http.StatusOK, "application/json", body), nil
			})
			g := gateway{origin: "https://gateway.example", http: &http.Client{Transport: rt}}
			var result json.RawMessage
			err := g.callA2A(t.Context(), method, map[string]string{"id": "hidden"}, &result)
			if tc.want {
				assert.ErrorIs(t, err, errTaskHidden)
				return
			}
			require.Error(t, err)
			assert.NotErrorIs(t, err, errTaskHidden)
		})
	}
}

func TestVerifyCardDescription(t *testing.T) {
	for _, agent := range []string{"sample", "review", "triage"} {
		desc, err := expectedChartDescription(agent)
		require.NoError(t, err)
		assert.NotEmpty(t, desc)
	}
	_, err := expectedChartDescription("unknown")
	require.Error(t, err)

	for _, tc := range []struct {
		name    string
		yaml    string
		want    string
		wantErr bool
	}{
		{name: "valid YAML", yaml: "agents:\n  review:\n    description: Tool-free reviewer.\n", want: "Tool-free reviewer."},
		{name: "malformed YAML", yaml: "agents:\n  review: [unterminated\n", wantErr: true},
		{name: "duplicate keys", yaml: "agents:\n  review:\n    description: first\n    description: second\n", wantErr: true},
		{name: "numeric description", yaml: "agents:\n  review:\n    description: 123\n", wantErr: true},
		{name: "boolean description", yaml: "agents:\n  review:\n    description: true\n", wantErr: true},
		{name: "missing description", yaml: "agents:\n  review:\n    harness: kagent\n", wantErr: true},
	} {
		t.Run("parseChartDescription/"+tc.name, func(t *testing.T) {
			got, err := parseChartDescription([]byte(tc.yaml), "review")
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}

	want, err := expectedChartDescription("review")
	require.NoError(t, err)
	wantJSON, err := json.Marshal(want)
	require.NoError(t, err)

	ifaces := `"supportedInterfaces":[{"protocolBinding":"JSONRPC","protocolVersion":"1.0","tenant":"kagent/review","url":"https://gateway.example` + reviewerRoute + `"}]`
	for _, tc := range []struct {
		name      string
		want      string
		body      string
		wantErr   string
		wantCalls int
	}{
		{
			name:      "kagent card with extra members",
			want:      want,
			body:      `{"name":"review","description":` + string(wantJSON) + `,"version":"0.1.0","skills":[],"capabilities":{},"defaultInputModes":["text/plain"],"defaultOutputModes":["text/plain"],` + ifaces + `}`,
			wantCalls: 1,
		},
		{
			name:    "empty expected description",
			want:    "",
			body:    `{"name":"review","description":` + string(wantJSON) + `,` + ifaces + `}`,
			wantErr: "expected agent card description is required",
		},
		{
			name:      "duplicate description key",
			want:      want,
			body:      `{"name":"review","description":"other","description":` + string(wantJSON) + `,` + ifaces + `}`,
			wantErr:   "gateway did not identify the expected agent",
			wantCalls: 1,
		},
		{
			name:      "case alias description key",
			want:      want,
			body:      `{"name":"review","Description":` + string(wantJSON) + `,` + ifaces + `}`,
			wantErr:   "agent card did not report the expected description",
			wantCalls: 1,
		},
		{
			name:      "null description",
			want:      want,
			body:      `{"name":"review","description":null,` + ifaces + `}`,
			wantErr:   "agent card did not report the expected description",
			wantCalls: 1,
		},
		{
			name:      "numeric description",
			want:      want,
			body:      `{"name":"review","description":123,` + ifaces + `}`,
			wantErr:   "gateway did not identify the expected agent",
			wantCalls: 1,
		},
		{
			name:      "mismatched description does not echo untrusted card text",
			want:      want,
			body:      `{"name":"review","description":"UNTRUSTED-CARD-SECRET",` + ifaces + `}`,
			wantErr:   "agent card did not report the expected description",
			wantCalls: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return fixtureResponse(http.StatusOK, "application/json", tc.body), nil
			})
			g := gateway{origin: "https://gateway.example", http: &http.Client{Transport: rt}}
			err := g.verifyCard(t.Context(), "review", reviewerRoute, tc.want)
			assert.Equal(t, tc.wantCalls, calls)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
			assert.NotContains(t, err.Error(), "UNTRUSTED-CARD-SECRET")
		})
	}
}
