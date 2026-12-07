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
	"strings"
)

const completed = "TASK_STATE_COMPLETED"

var errTaskHidden = errors.New("task is not visible to this subject")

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
	ID    string `json:"messageId"`
	Role  string `json:"role"`
	Parts []part `json:"parts"`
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

func (g gateway) verifyCard(ctx context.Context, agent, route string) error {
	raw, err := g.a2a(ctx, http.MethodGet, route+cardSuffix, nil)
	if err != nil {
		return err
	}
	var card struct {
		Name       string `json:"name"`
		Interfaces []struct {
			Binding string `json:"protocolBinding"`
			Version string `json:"protocolVersion"`
			Tenant  string `json:"tenant"`
			URL     string `json:"url"`
		} `json:"supportedInterfaces"`
	}
	if json.Unmarshal(raw, &card) != nil || card.Name != agent {
		return errors.New("gateway did not identify the expected agent")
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
		taskOperation := method == "GetTask" || method == "ListTasks" || method == "CancelTask"
		if taskOperation && len(reply.Result) == 0 && reply.Error.Code == -32001 &&
			reply.Error.Message == "Task not found" && (len(reply.Error.Data) == 0 || bytes.Equal(reply.Error.Data, []byte("null"))) {
			return errTaskHidden
		}
		return errors.New("unexpected A2A JSON-RPC error")
	}
	if len(reply.Result) == 0 || bytes.Equal(reply.Result, []byte("null")) || jsonv2.Unmarshal(reply.Result, out) != nil {
		return errors.New("invalid A2A JSON-RPC result")
	}
	return nil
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
