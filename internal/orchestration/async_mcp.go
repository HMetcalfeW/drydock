package orchestration

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	asyncBindingDomain  = "drydock-mcp-v1"
	asyncMessageMaxAge  = 24 * time.Hour
	asyncMessageMaxSkew = 5 * time.Minute
	minAsyncEpoch       = 1_000_000_000
	maxAsyncEpoch       = 9_999_999_999
)

var asyncMessageIDRegex = regexp.MustCompile(`^ddm-([0-9]{10})-([0-9a-f]{32})-([0-9a-f]{16})$`)

type prepareInvokeInput struct {
	SessionID string    `json:"session_id,omitempty"`
	Agent     *agentRef `json:"agent,omitempty"`
	Message   string    `json:"message"`
}

type prepareInvokeOutput struct {
	MessageID            string   `json:"message_id"`
	Origin               string   `json:"origin"`
	PrincipalFingerprint string   `json:"principal_fingerprint"`
	Agent                agentRef `json:"agent"`
	SessionMode          string   `json:"session_mode"`
	SessionID            string   `json:"session_id,omitempty"`
	ContentSHA256        string   `json:"content_sha256"`
	ExpiresAt            string   `json:"expires_at"`
}

type a2aSendTask struct {
	ID        string `json:"id"`
	ContextID string `json:"contextId"`
	Status    struct {
		State string `json:"state"`
	} `json:"status"`
}

type a2aSendMessagePart struct {
	Text *string `json:"text"`
}

type a2aSendMessage struct {
	Role      string               `json:"role"`
	ContextID string               `json:"contextId"`
	Parts     []a2aSendMessagePart `json:"parts"`
}

type asyncTaskResult struct {
	Kind      string `json:"kind"`
	SessionID string `json:"session_id"`
	ContextID string `json:"context_id"`
	TaskID    string `json:"task_id"`
	MessageID string `json:"message_id"`
	State     string `json:"state"`
}

type asyncMessageResult struct {
	Kind      string `json:"kind"`
	MessageID string `json:"message_id"`
	Message   string `json:"message"`
}

func principalFingerprint(publicOrigin string, id Identity) string {
	sum := sha256.Sum256([]byte(publicOrigin + "\x00" + id.User.Username + "\x00" + id.User.UID))
	return hex.EncodeToString(sum[:8])
}

func contentSHA256(message string) string {
	sum := sha256.Sum256([]byte(message))
	return hex.EncodeToString(sum[:])
}

func canonicalAgentName(ref agentRef) string {
	return ref.Namespace + "/" + ref.Name
}

func sessionScope(sessionID string) string {
	if sessionID == "" {
		return "fresh"
	}
	return "session:" + sessionID
}

func asyncBindingHex(principalFP, epoch, nonce, canonicalAgent, scope, contentHash string) string {
	sum := sha256.Sum256([]byte(
		asyncBindingDomain + "\x00" +
			principalFP + "\x00" +
			epoch + "\x00" +
			nonce + "\x00" +
			canonicalAgent + "\x00" +
			scope + "\x00" +
			contentHash,
	))
	return hex.EncodeToString(sum[:8])
}

func mintAsyncMessageID(now time.Time, publicOrigin string, id Identity, agent agentRef, sessionID, message string) (messageID, principalFP, contentHash string, expiresAt time.Time, err error) {
	epoch := now.UTC().Unix()
	if epoch < minAsyncEpoch || epoch > maxAsyncEpoch {
		return "", "", "", time.Time{}, errBackend
	}
	var rawNonce [16]byte
	if _, err := rand.Read(rawNonce[:]); err != nil {
		return "", "", "", time.Time{}, errBackend
	}
	epochStr := strconv.FormatInt(epoch, 10)
	nonce := hex.EncodeToString(rawNonce[:])
	principalFP = principalFingerprint(publicOrigin, id)
	contentHash = contentSHA256(message)
	bind16 := asyncBindingHex(principalFP, epochStr, nonce, canonicalAgentName(agent), sessionScope(sessionID), contentHash)
	messageID = reservedMessageIDPrefix + epochStr + "-" + nonce + "-" + bind16
	expiresAt = time.Unix(epoch, 0).UTC().Add(asyncMessageMaxAge)
	return messageID, principalFP, contentHash, expiresAt, nil
}

func parseAsyncMessageID(messageID string, now time.Time) (epochStr, nonce, bind16 string, ok bool) {
	matches := asyncMessageIDRegex.FindStringSubmatch(messageID)
	if len(matches) != 4 {
		return "", "", "", false
	}
	epochStr, nonce, bind16 = matches[1], matches[2], matches[3]
	epoch, err := strconv.ParseInt(epochStr, 10, 64)
	if err != nil || epoch < minAsyncEpoch {
		return "", "", "", false
	}
	issuedAt := time.Unix(epoch, 0).UTC()
	nowUTC := now.UTC()
	if nowUTC.Sub(issuedAt) > asyncMessageMaxAge || issuedAt.Sub(nowUTC) > asyncMessageMaxSkew {
		return "", "", "", false
	}
	return epochStr, nonce, bind16, true
}

func validateAsyncMessageID(messageID string, now time.Time, publicOrigin string, id Identity, agent agentRef, sessionID, message string) bool {
	epochStr, nonce, bind16, ok := parseAsyncMessageID(messageID, now)
	if !ok {
		return false
	}
	expected := asyncBindingHex(
		principalFingerprint(publicOrigin, id),
		epochStr,
		nonce,
		canonicalAgentName(agent),
		sessionScope(sessionID),
		contentSHA256(message),
	)
	return subtle.ConstantTimeCompare([]byte(bind16), []byte(expected)) == 1
}

func (h *filter) lookupSessionAgent(callCtx context.Context, sessionID string) (agentRef, *mcp.CallToolResult, error) {
	if callCtx.Err() != nil {
		return agentRef{}, nil, errBackend
	}
	session, err := h.connectMCP(callCtx)
	if err != nil {
		return agentRef{}, nil, errBackend
	}
	defer func() { _ = session.Close() }()
	if callCtx.Err() != nil {
		return agentRef{}, nil, errBackend
	}
	ref, failed := h.resolveSessionAgent(callCtx, session, sessionID)
	if callCtx.Err() != nil {
		return agentRef{}, nil, errBackend
	}
	if failed != nil {
		return agentRef{}, failed, nil
	}
	return ref, nil, nil
}

func (h *filter) prepareInvoke(ctx context.Context, _ *mcp.CallToolRequest, input prepareInvokeInput) (*mcp.CallToolResult, *prepareInvokeOutput, error) {
	callCtx, cancel := deriveCallContext(ctx)
	defer cancel()
	if callCtx.Err() != nil {
		return nil, nil, errBackend
	}
	id, ok := callerIdentity(callCtx)
	if !ok {
		return nil, nil, errBackend
	}
	if (input.SessionID == "") == (input.Agent == nil) || !optionalID(input.SessionID) ||
		strings.TrimSpace(input.Message) == "" || len(input.Message) > maxText {
		return toolFailure(errMCPParams, "invalid_argument"), nil, nil
	}
	var (
		resolvedAgent agentRef
		mode          string
	)
	if input.SessionID == "" {
		if !h.allowed(*input.Agent) {
			return toolFailure(errAgentDenied, "permission_denied"), nil, nil
		}
		resolvedAgent = *input.Agent
		mode = "fresh"
	} else {
		var (
			failed *mcp.CallToolResult
			err    error
		)
		resolvedAgent, failed, err = h.lookupSessionAgent(callCtx, input.SessionID)
		if err != nil || callCtx.Err() != nil {
			return nil, nil, errBackend
		}
		if failed != nil {
			return failed, nil, nil
		}
		mode = "continue"
	}
	if callCtx.Err() != nil {
		return nil, nil, errBackend
	}
	messageID, principalFP, contentHash, expiresAt, err := mintAsyncMessageID(
		h.currentTime(), h.publicOrigin, id, resolvedAgent, input.SessionID, input.Message,
	)
	if err != nil {
		return nil, nil, errBackend
	}
	return nil, &prepareInvokeOutput{
		MessageID:            messageID,
		Origin:               h.publicOrigin,
		PrincipalFingerprint: principalFP,
		Agent:                resolvedAgent,
		SessionMode:          mode,
		SessionID:            input.SessionID,
		ContentSHA256:        contentHash,
		ExpiresAt:            expiresAt.Format(time.RFC3339),
	}, nil
}

func (h *filter) invokeAgentAsync(ctx context.Context, input invokeInput) (*mcp.CallToolResult, any, error) {
	callCtx, cancel := deriveCallContext(ctx)
	defer cancel()
	if callCtx.Err() != nil {
		return nil, nil, errBackend
	}
	id, ok := callerIdentity(callCtx)
	if !ok {
		return nil, nil, errBackend
	}
	token, _ := callCtx.Value(bearerKey{}).(string)
	if token == "" {
		return nil, nil, errBackend
	}
	now := h.currentTime()
	if (input.SessionID == "") == (input.Agent == nil) || !optionalID(input.SessionID) ||
		strings.TrimSpace(input.Message) == "" || len(input.Message) > maxText {
		return invalidArguments()
	}
	if _, _, _, ok := parseAsyncMessageID(input.MessageID, now); !ok {
		return invalidArguments()
	}
	msg := userMessage{
		ID:        input.MessageID,
		Role:      "ROLE_USER",
		ContextID: input.SessionID,
		Parts:     []textPart{{Text: input.Message}},
	}
	var resolvedAgent agentRef
	if input.SessionID == "" {
		if !h.allowed(*input.Agent) {
			return toolFailure(errAgentDenied, "permission_denied"), nil, nil
		}
		if !validateAsyncMessageID(input.MessageID, now, h.publicOrigin, id, *input.Agent, "", input.Message) {
			return invalidArguments()
		}
		resolvedAgent = *input.Agent
	} else {
		var (
			failed *mcp.CallToolResult
			err    error
		)
		resolvedAgent, failed, err = h.lookupSessionAgent(callCtx, input.SessionID)
		if err != nil || callCtx.Err() != nil {
			return nil, nil, errBackend
		}
		if failed != nil {
			return failed, nil, nil
		}
		if !validateAsyncMessageID(input.MessageID, now, h.publicOrigin, id, resolvedAgent, input.SessionID, input.Message) {
			return invalidArguments()
		}
		if callCtx.Err() != nil {
			return nil, nil, errBackend
		}
		owned, err := h.authorizeSend(callCtx, token, resolvedAgent.Name, msg)
		if callCtx.Err() != nil || err != nil {
			return nil, nil, errBackend
		}
		if !owned {
			return toolFailure(errors.New("session or task not found"), "not_found"), nil, nil
		}
	}
	if callCtx.Err() != nil {
		return nil, nil, errBackend
	}
	rawParams, err := json.Marshal(sendMessage{
		Message: msg,
		Config:  &sendConfig{Immediate: true},
	})
	if err != nil {
		return nil, nil, errBackend
	}
	controllerID := newControllerRPCID()
	controllerIDRaw, err := jsonv2.Marshal(controllerID)
	if err != nil {
		return nil, nil, errBackend
	}
	body, err := json.Marshal(rpcRequest{
		Version: "2.0",
		ID:      controllerIDRaw,
		Method:  "SendMessage",
		Params:  rawParams,
	})
	if err != nil {
		return nil, nil, errBackend
	}
	if callCtx.Err() != nil {
		return nil, nil, errBackend
	}
	if _, _, _, ok := parseAsyncMessageID(input.MessageID, h.currentTime()); !ok {
		return invalidArguments()
	}
	replyBody, status, err := h.a2aRequest(callCtx, http.MethodPost, agentPathPrefix+resolvedAgent.Name, token, body)
	if callCtx.Err() != nil {
		return nil, nil, errBackend
	}
	if err != nil {
		return outcomeUnknownFailure(), nil, nil
	}
	if status != http.StatusOK {
		return mapA2ASendHTTPStatus(status), nil, nil
	}
	result, rpcErr, ok := correlateRPCReply(replyBody, controllerID)
	if !ok {
		return outcomeUnknownFailure(), nil, nil
	}
	if len(rpcErr) != 0 {
		return mapA2ASendError(rpcErr), nil, nil
	}
	return mapA2ASendResult(result, input.SessionID, input.MessageID), nil, nil
}

func outcomeUnknownFailure() *mcp.CallToolResult {
	return toolFailure(errors.New("invocation outcome unknown; reconcile with read-only inspection before retrying"), "outcome_unknown")
}

func mapA2ASendHTTPStatus(status int) *mcp.CallToolResult {
	switch status {
	case http.StatusBadRequest:
		return toolFailure(errors.New("controller rejected the request"), "invalid_argument")
	case http.StatusUnauthorized:
		return toolFailure(errors.New("controller rejected the request"), "unauthenticated")
	case http.StatusForbidden:
		return toolFailure(errors.New("operation forbidden"), "permission_denied")
	case http.StatusNotFound:
		return toolFailure(errors.New("session or task not found"), "not_found")
	default:
		return outcomeUnknownFailure()
	}
}

func extractErrorInfoReasons(data jsontext.Value) []string {
	if len(data) == 0 || bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return nil
	}
	var details []struct {
		Reason string `json:"reason"`
	}
	if jsonv2.Unmarshal(data, &details) == nil {
		reasons := make([]string, 0, len(details))
		for _, detail := range details {
			if detail.Reason != "" {
				reasons = append(reasons, detail.Reason)
			}
		}
		return reasons
	}
	var detail struct {
		Reason string `json:"reason"`
	}
	if jsonv2.Unmarshal(data, &detail) == nil && detail.Reason != "" {
		return []string{detail.Reason}
	}
	return nil
}

func mapA2ASendError(rpcErr jsontext.Value) *mcp.CallToolResult {
	var errObj rpcErrorObject
	if jsonv2.Unmarshal(rpcErr, &errObj, jsonv2.RejectUnknownMembers(true)) != nil || errObj.Code == nil {
		return outcomeUnknownFailure()
	}
	reasons := extractErrorInfoReasons(errObj.Data)
	code := *errObj.Code
	switch {
	case code == -32004 || slices.Contains(reasons, "KAGENT_SEND_NOT_ACCEPTED"):
		return outcomeUnknownFailure()
	case code == -32001 || slices.Contains(reasons, "TASK_NOT_FOUND"):
		return toolFailure(errors.New("session or task not found"), "not_found")
	case code == -32602:
		return toolFailure(errors.New("controller rejected the request"), "invalid_argument")
	default:
		return outcomeUnknownFailure()
	}
}

func mapA2ASendResult(result jsontext.Value, sessionID, messageID string) *mcp.CallToolResult {
	var payload struct {
		Task    *a2aSendTask    `json:"task"`
		Message *a2aSendMessage `json:"message"`
	}
	if jsonv2.Unmarshal(result, &payload) != nil || (payload.Task == nil) == (payload.Message == nil) {
		return outcomeUnknownFailure()
	}
	if payload.Task != nil {
		task := payload.Task
		if !resourceID.MatchString(task.ID) || !resourceID.MatchString(task.ContextID) ||
			(sessionID != "" && task.ContextID != sessionID) ||
			task.Status.State == "" || !validState(task.Status.State) {
			return outcomeUnknownFailure()
		}
		out := asyncTaskResult{
			Kind:      "task",
			SessionID: task.ContextID,
			ContextID: task.ContextID,
			TaskID:    task.ID,
			MessageID: messageID,
			State:     task.Status.State,
		}
		data, err := json.Marshal(out)
		if err != nil {
			return outcomeUnknownFailure()
		}
		res := &mcp.CallToolResult{
			StructuredContent: json.RawMessage(data),
			Content:           []mcp.Content{&mcp.TextContent{Text: string(data)}},
		}
		switch task.Status.State {
		case "TASK_STATE_FAILED", "TASK_STATE_REJECTED", "TASK_STATE_AUTH_REQUIRED":
			res.IsError = true
		}
		return res
	}
	msg := payload.Message
	if msg.Role != "ROLE_AGENT" || !optionalID(msg.ContextID) ||
		(sessionID != "" && msg.ContextID != sessionID) {
		return outcomeUnknownFailure()
	}
	texts := make([]string, 0, len(msg.Parts))
	for _, part := range msg.Parts {
		if part.Text == nil {
			continue
		}
		if strings.TrimSpace(*part.Text) == "" {
			return outcomeUnknownFailure()
		}
		texts = append(texts, *part.Text)
	}
	if len(texts) == 0 {
		return outcomeUnknownFailure()
	}
	out := asyncMessageResult{
		Kind:      "message",
		MessageID: messageID,
		Message:   strings.Join(texts, "\n"),
	}
	data, err := json.Marshal(out)
	if err != nil {
		return outcomeUnknownFailure()
	}
	return &mcp.CallToolResult{
		StructuredContent: json.RawMessage(data),
		Content:           []mcp.Content{&mcp.TextContent{Text: string(data)}},
	}
}
