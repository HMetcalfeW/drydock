package orchestration

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	a2aVersion = "1.0"
	maxText    = 256 << 10
	maxHistory = 100
)

var resourceID = regexp.MustCompile(`^[a-zA-Z0-9._~-]{1,128}$`)

type rpcRequest struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type sendMessage struct {
	Tenant  string      `json:"tenant,omitempty"`
	Message userMessage `json:"message"`
	Config  *sendConfig `json:"configuration,omitempty"`
}

type userMessage struct {
	ID        string     `json:"messageId"`
	Role      string     `json:"role"`
	Parts     []textPart `json:"parts"`
	TaskID    string     `json:"taskId,omitempty"`
	ContextID string     `json:"contextId,omitempty"`
}

type textPart struct {
	Text string `json:"text"`
}

type sendConfig struct {
	Immediate     bool `json:"returnImmediately,omitempty"`
	HistoryLength *int `json:"historyLength,omitempty"`
}

type taskID struct {
	Tenant string `json:"tenant,omitempty"`
	ID     string `json:"id"`
}

type getTask struct {
	taskID
	HistoryLength *int `json:"historyLength,omitempty"`
}

type listTasks struct {
	Tenant               string     `json:"tenant,omitempty"`
	ContextID            string     `json:"contextId,omitempty"`
	Status               string     `json:"status,omitempty"`
	StatusTimestampAfter *time.Time `json:"statusTimestampAfter,omitempty"`
	PageSize             int        `json:"pageSize,omitempty"`
	PageToken            string     `json:"pageToken,omitempty"`
	HistoryLength        *int       `json:"historyLength,omitempty"`
	IncludeArtifacts     bool       `json:"includeArtifacts,omitempty"`
}

func (h *filter) serveA2A(w http.ResponseWriter, r *http.Request, token string) {
	agent, ok := strings.CutPrefix(r.URL.Path, agentPathPrefix)
	if !ok {
		http.NotFound(w, r)
		return
	}
	agent, card := strings.CutSuffix(agent, cardSuffix)
	if !h.agents[agent] {
		http.NotFound(w, r)
		return
	}
	if card && r.Method == http.MethodGet && r.ContentLength == 0 &&
		len(r.TransferEncoding) == 0 && len(r.Header.Values("Content-Encoding")) == 0 {
		h.serveCard(w, r, token, agent)
		return
	}
	if card || r.Method != http.MethodPost {
		writeStatus(w, http.StatusMethodNotAllowed)
		return
	}
	if versions := r.Header.Values("A2A-Version"); len(versions) > 1 || len(versions) == 1 && versions[0] != a2aVersion {
		writeStatus(w, http.StatusBadRequest)
		return
	}
	body, ok := readRequest(w, r)
	if !ok {
		return
	}
	request, ok := parseRPC(body)
	if !ok || !validRPCID(request.ID) {
		writeRPCError(w, nil, -32600, "Invalid Request")
		return
	}
	h.dispatchA2A(w, r, token, agent, request)
}

func parseRPC(data []byte) (rpcRequest, bool) {
	var req rpcRequest
	err := jsonv2.Unmarshal(data, &req, jsonv2.RejectUnknownMembers(true))
	return req, err == nil && req.Version == "2.0" && req.Method != "" && jsontext.Value(data).IsValid()
}

func validRPCID(raw json.RawMessage) bool {
	var text string
	var n int64
	return len(raw) != 0 && !bytes.Equal(raw, []byte("null")) &&
		(json.Unmarshal(raw, &text) == nil && len(text) <= 128 || json.Unmarshal(raw, &n) == nil)
}

func writeRPCError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	writeJSON(w, struct {
		Version string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   rpcError        `json:"error"`
	}{"2.0", id, rpcError{code, message}})
}

func (h *filter) dispatchA2A(w http.ResponseWriter, r *http.Request, token, agent string, req rpcRequest) {
	params, ok := a2aParams(req, agentNamespace+"/"+agent)
	if params == nil {
		writeRPCError(w, req.ID, -32601, "Method not found")
		return
	}
	if !ok {
		writeRPCError(w, req.ID, -32602, "Invalid params")
		return
	}
	if h.refuseForeignSend(w, r, token, agent, req.ID, params) {
		return
	}
	var err error
	req.Params, err = json.Marshal(params)
	if err != nil {
		writeStatus(w, http.StatusBadGateway)
		return
	}
	body, err := json.Marshal(req)
	if err != nil {
		writeStatus(w, http.StatusBadGateway)
		return
	}
	response, status, err := h.a2aRequest(r.Context(), http.MethodPost, agentPathPrefix+agent, token, body)
	h.writeA2A(w, r, response, status, err)
}

func a2aParams(req rpcRequest, tenant string) (any, bool) {
	switch req.Method {
	case "SendMessage":
		var p sendMessage
		ok := decodeParams(req, &p) && validTenant(p.Tenant, tenant) && validUserMessage(p.Message) &&
			(p.Config == nil || validHistory(p.Config.HistoryLength))
		return p, ok
	case "GetTask":
		var p getTask
		ok := decodeParams(req, &p) && validTenant(p.Tenant, tenant) && resourceID.MatchString(p.ID) && validHistory(p.HistoryLength)
		return p, ok
	case "ListTasks":
		var p listTasks
		ok := decodeParams(req, &p) && validTenant(p.Tenant, tenant) && optionalID(p.ContextID) &&
			len(p.PageToken) <= 1024 && p.PageSize >= 0 && p.PageSize <= 100 && validHistory(p.HistoryLength) && validState(p.Status)
		return p, ok
	case "CancelTask":
		var p taskID
		ok := decodeParams(req, &p) && validTenant(p.Tenant, tenant) && resourceID.MatchString(p.ID)
		return p, ok
	default:
		return nil, false
	}
}

func decodeParams(req rpcRequest, dest any) bool {
	return len(req.Params) != 0 && req.Params[0] == '{' && jsonv2.Unmarshal(req.Params, dest, jsonv2.RejectUnknownMembers(true)) == nil
}

func validTenant(tenant, route string) bool { return tenant == "" || tenant == route }

func validHistory(length *int) bool { return length == nil || *length >= 0 && *length <= maxHistory }

func optionalID(id string) bool { return id == "" || resourceID.MatchString(id) }

func validState(value string) bool {
	return slices.Contains([]string{
		"", "TASK_STATE_UNSPECIFIED", "TASK_STATE_SUBMITTED", "TASK_STATE_WORKING", "TASK_STATE_COMPLETED",
		"TASK_STATE_FAILED", "TASK_STATE_CANCELED", "TASK_STATE_INPUT_REQUIRED", "TASK_STATE_REJECTED",
		"TASK_STATE_AUTH_REQUIRED",
	}, value)
}

func validUserMessage(message userMessage) bool {
	if message.Role != "ROLE_USER" || !resourceID.MatchString(message.ID) || !optionalID(message.ContextID) ||
		!optionalID(message.TaskID) || len(message.Parts) == 0 || len(message.Parts) > 16 {
		return false
	}
	total := 0
	for _, part := range message.Parts {
		if strings.TrimSpace(part.Text) == "" {
			return false
		}
		total += len(part.Text)
	}
	return total <= maxText
}

func (h *filter) a2aRequest(ctx context.Context, method, path, token string, body []byte) ([]byte, int, error) {
	u := h.origin
	u.Path = path
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body)) //nolint:gosec // G704: Only the allowlisted path varies; the authority is fixed.
	if err != nil {
		return nil, 0, errBackend
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("A2A-Version", a2aVersion)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req) //nolint:gosec // G704: The controller authority is fixed and redirects are disabled.
	if err != nil {
		return nil, 0, errBackend
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, nil
	}
	body, err = readBounded(resp.Body, maxReplyBytes)
	if err != nil || !jsontext.Value(body).IsValid() {
		return nil, 0, errBackend
	}
	return body, resp.StatusCode, nil
}

func (h *filter) writeA2A(w http.ResponseWriter, r *http.Request, data []byte, status int, err error) {
	switch {
	case r.Context().Err() == context.DeadlineExceeded:
		writeStatus(w, http.StatusGatewayTimeout)
	case err != nil:
		writeStatus(w, http.StatusBadGateway)
	case status == http.StatusOK:
		writeJSONBytes(w, data)
	case status == http.StatusBadRequest || status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound:
		writeStatus(w, status)
	default:
		writeStatus(w, http.StatusBadGateway)
	}
}
