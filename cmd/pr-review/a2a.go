package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"
)

const (
	reviewer       = "kagent/review"
	reviewerPath   = "/agents/" + reviewer
	maxSendBytes   = 256 << 10
	maxReplyBytes  = 8 << 20
	requestTimeout = 90 * time.Second
)

var (
	errOversizedReply = errors.New("could not read a bounded AgentGateway reply")
	errEdgeBadGateway = errors.New("AgentGateway returned HTTP 502")
	// Match the orchestration filter's A2A task, context and user message IDs.
	a2aResourceID = regexp.MustCompile(`^[a-zA-Z0-9._~-]{1,128}$`)
)

type a2aClient struct {
	origin       string
	endpoint     string
	token        string
	acceptanceID string
	http         *http.Client
}

func newA2AClient(origin, token string) *a2aClient {
	return &a2aClient{
		origin:   origin,
		endpoint: origin + reviewerPath,
		token:    token,
		http: &http.Client{
			Transport: &http.Transport{
				DisableKeepAlives:      true,
				MaxResponseHeaderBytes: 64 << 10,
			},
			Timeout: requestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (c *a2aClient) request(ctx context.Context, method, endpoint string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("could not build AgentGateway request")
	}
	c.setGatewayHeaders(req)
	req.Header.Set("A2A-Version", "1.0")
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	reply, err := c.http.Do(req)
	if err != nil {
		return nil, errors.New("AgentGateway connection failed or timed out")
	}
	defer func() { _ = reply.Body.Close() }()
	if reply.StatusCode != http.StatusOK {
		if reply.StatusCode == http.StatusBadGateway && hasGatewayMarker(reply) {
			return nil, errEdgeBadGateway
		}
		return nil, fmt.Errorf("AgentGateway returned HTTP %d", reply.StatusCode)
	}
	if !hasGatewayMarker(reply) {
		return nil, errors.New("AgentGateway response did not carry the expected edge marker")
	}
	raw, err := io.ReadAll(io.LimitReader(reply.Body, maxReplyBytes+1))
	if err != nil {
		return nil, errors.New("could not read a bounded AgentGateway reply")
	}
	if len(raw) > maxReplyBytes {
		return nil, errOversizedReply
	}
	return raw, nil
}

func (c *a2aClient) setGatewayHeaders(req *http.Request) {
	req.Header.Set("Authorization", "Bearer "+c.token)
	if c.acceptanceID != "" {
		req.Header.Set("X-Drydock-Acceptance-ID", c.acceptanceID)
	}
}

func hasGatewayMarker(reply *http.Response) bool {
	edge := reply.Header.Values("X-Drydock-Edge")
	return len(edge) == 1 && edge[0] == "agentgateway"
}

func (c *a2aClient) verifyReviewer(ctx context.Context) error {
	var card struct {
		Name                string `json:"name"`
		SupportedInterfaces []struct {
			Binding string `json:"protocolBinding"`
			Version string `json:"protocolVersion"`
			Tenant  string `json:"tenant"`
			URL     string `json:"url"`
		} `json:"supportedInterfaces"`
	}
	raw, err := c.request(ctx, http.MethodGet, c.endpoint+"/.well-known/agent-card.json", nil)
	if err != nil {
		return fmt.Errorf("reviewer card lookup failed (%w)", err)
	}
	if err := jsonv2.Unmarshal(raw, &card); err != nil || card.Name != "review" {
		return errors.New("controller did not identify the review agent")
	}
	for _, iface := range card.SupportedInterfaces {
		if iface.Version == "1.0" && iface.Binding == "JSONRPC" && iface.URL == c.endpoint &&
			(iface.Tenant == "" || iface.Tenant == reviewer) {
			return nil
		}
	}
	return errors.New("review agent did not advertise A2A 1.0 JSON-RPC at the configured gateway URL")
}

type rpcRequest struct {
	Version string `json:"jsonrpc"`
	ID      string `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type rpcResponse struct {
	Version string          `json:"jsonrpc"`
	ID      string          `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

type encodedRPC struct {
	method string
	id     string
	body   []byte
}

func encodeRPC(method string, params any) (encodedRPC, error) {
	id := rand.Text()
	request, err := json.Marshal(rpcRequest{Version: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return encodedRPC{}, errors.New("could not encode A2A request")
	}
	return encodedRPC{method: method, id: id, body: request}, nil
}

func (c *a2aClient) call(ctx context.Context, method string, params, result any) error {
	request, err := encodeRPC(method, params)
	if err != nil {
		return err
	}
	return c.callEncoded(ctx, request, result)
}

func (c *a2aClient) callEncoded(ctx context.Context, request encodedRPC, result any) error {
	raw, err := c.request(ctx, http.MethodPost, c.endpoint, request.body)
	if err != nil {
		return fmt.Errorf("%s failed (%w)", request.method, err)
	}
	var reply rpcResponse
	if err := jsonv2.Unmarshal(raw, &reply); err != nil || reply.Version != "2.0" || reply.ID != request.id {
		return fmt.Errorf("%s received an invalid JSON-RPC envelope", request.method)
	}
	if len(reply.Error) > 0 {
		return fmt.Errorf("%s received a JSON-RPC error", request.method)
	}
	if len(reply.Result) == 0 || bytes.Equal(reply.Result, []byte("null")) || jsonv2.Unmarshal(reply.Result, result) != nil {
		return fmt.Errorf("%s received an invalid result", request.method)
	}
	return nil
}

type part struct {
	Text *string         `json:"text,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`
	Raw  json.RawMessage `json:"raw,omitempty"`
	URL  json.RawMessage `json:"url,omitempty"`
}

func (p part) isText() bool {
	return p.Text != nil && len(p.Data) == 0 && len(p.Raw) == 0 && len(p.URL) == 0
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

type task struct {
	ID        string `json:"id"`
	ContextID string `json:"contextId"`
	Status    struct {
		State string `json:"state"`
	} `json:"status"`
	History   []message  `json:"history"`
	Artifacts []artifact `json:"artifacts"`
}

func encodeSend(messageID, prompt string) (encodedRPC, error) {
	params := struct {
		Message       message         `json:"message"`
		Configuration map[string]bool `json:"configuration"`
	}{
		Message:       message{ID: messageID, Role: "ROLE_USER", Parts: []part{{Text: &prompt}}},
		Configuration: map[string]bool{"returnImmediately": true},
	}
	request, err := encodeRPC("SendMessage", params)
	if err != nil {
		return encodedRPC{}, err
	}
	if len(request.body) > maxSendBytes {
		return encodedRPC{}, fmt.Errorf("encoded review submission exceeds %d bytes", maxSendBytes)
	}
	return request, nil
}

func (c *a2aClient) send(ctx context.Context, request encodedRPC) (task, error) {
	var result struct {
		Task    *task           `json:"task"`
		Message json.RawMessage `json:"message"`
	}
	if err := c.callEncoded(ctx, request, &result); err != nil {
		return task{}, err
	}
	if result.Task == nil || len(result.Message) != 0 || !result.Task.valid() {
		return task{}, errors.New("SendMessage did not confirm a task identity and state")
	}
	return *result.Task, nil
}

type taskParams struct {
	ID string `json:"id"`
}

func (c *a2aClient) readTask(ctx context.Context, method, id, contextID string) (task, error) {
	if !validTaskIdentity(id, contextID) {
		return task{}, errors.New("review task or context ID is invalid for AgentGateway")
	}
	var t task
	if err := c.call(ctx, method, taskParams{ID: id}, &t); err != nil {
		return task{}, err
	}
	if !t.valid() || t.ID != id || t.ContextID != contextID {
		return task{}, fmt.Errorf("%s returned a different or invalid task", method)
	}
	return t, nil
}
