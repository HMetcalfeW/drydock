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
	asyncBindingDomain          = "drydock-mcp-v1"
	asyncMessageMaxAge          = 24 * time.Hour
	asyncMessageMaxSkew         = 5 * time.Minute
	minAsyncEpoch               = 1_000_000_000
	maxAsyncEpoch               = 9_999_999_999
	defaultFindMaxSessionPages  = 10
	defaultFindMaxSessions      = 50
	defaultFindMaxTaskPages     = 10
	defaultFindMaxTimelinePages = 20
	findSessionsPageSize        = 100
	findTasksPageSize           = 50
	// findTasksMaxBytes is fixed, so an operator's default page does not change what reconciliation reads. The
	// controller clips tasks to fit max_bytes, and refuses a list whose share for each task is too small.
	findTasksMaxBytes = 128 << 10
)

var (
	asyncMessageIDRegex = regexp.MustCompile(`^ddm-([0-9]{10})-([0-9a-f]{32})-([0-9a-f]{16})$`)
	hex16Regex          = regexp.MustCompile(`^[0-9a-f]{16}$`)
	hex64Regex          = regexp.MustCompile(`^[0-9a-f]{64}$`)
	errOutcomeUnknown   = errors.New("invocation outcome unknown")
)

type prepareInvokeInput struct {
	SessionID string    `json:"session_id,omitempty"`
	Agent     *agentRef `json:"agent,omitempty"`
	Message   string    `json:"message"`
	// Workspace pins one public or listed private repository at one commit for a fresh request to an agent that takes a workspace.
	Workspace *prepareWorkspaceInput `json:"workspace,omitempty" jsonschema:"Optional repository and commit the request runs on, with an agent that takes a workspace, or with no agent so the gateway chooses one, and never with session_id. Use with return_immediately on invoke_agent."`
	Effort    string                 `json:"effort,omitempty" jsonschema:"Optional reasoning effort of a repository run: one of the agent's allowed_efforts in list_agents, or its default effort, which is the same as none. Needs a named agent and a workspace, never session_id. Copy it to invoke_agent and find_invocation."`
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
	// The workspace fields are set only for a request with a workspace; Model and Provider for a declared agent.
	Workspace   *workspaceInput `json:"workspace,omitempty"`
	Private     bool            `json:"private,omitempty" jsonschema:"true for a private repository that the operator listed."`
	Local       bool            `json:"local,omitempty" jsonschema:"true for a snapshot of a folder that was uploaded to the gateway."`
	Files       *int64          `json:"files,omitempty" jsonschema:"How many files that snapshot holds."`
	Bytes       *int64          `json:"bytes,omitempty" jsonschema:"The bytes a checkout of those files takes on disk, in 4 KiB blocks."`
	RunAgent    string          `json:"run_agent,omitempty"`
	CommitCheck string          `json:"commit_check,omitempty"`
	SizeCheck   string          `json:"size_check,omitempty" jsonschema:"within_limit, or not_checked: the size of the repository was not checked, because api.github.com's request limit was reached or the repository is private."`
	// ResolvedRef is information for the person approving, set only when the caller gave a ref. It is not an
	// input anywhere: Workspace.Commit is what the message ID binds.
	ResolvedRef *resolvedRef `json:"resolved_ref,omitempty"`
	Model       string       `json:"model,omitempty"`
	Provider    string       `json:"provider,omitempty"`
	// Routing is set only when the filter chose the agent because the call named none.
	Routing *routingReceipt `json:"routing,omitempty"`
	// Effort repeats the caller's effort.
	Effort string `json:"effort,omitempty"`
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

type findInvocationInput struct {
	MessageID                    string          `json:"message_id" jsonschema:"Server-prepared ddm- message_id copied verbatim from prepare_invoke."`
	Agent                        agentRef        `json:"agent" jsonschema:"Canonical agent object copied verbatim from prepare_invoke."`
	SessionID                    string          `json:"session_id,omitempty" jsonschema:"Session ID copied from prepare_invoke for continuations; omit or leave empty for fresh invocations."`
	ExpectedPrincipalFingerprint string          `json:"expected_principal_fingerprint" jsonschema:"Principal fingerprint copied verbatim from prepare_invoke."`
	ExpectedContentSHA256        string          `json:"expected_content_sha256" jsonschema:"Message content SHA-256 copied verbatim from prepare_invoke."`
	Workspace                    *workspaceInput `json:"workspace,omitempty" jsonschema:"Workspace copied verbatim from prepare_invoke; omit it for a request prepared without one, and with session_id."`
	Effort                       string          `json:"effort,omitempty" jsonschema:"Effort copied verbatim from prepare_invoke; omit it for a request prepared without one."`
}

type mcpSessionListOutput struct {
	Sessions []struct {
		ID        string `json:"id"`
		Agent     string `json:"agent"`
		CreatedAt string `json:"created_at"`
	} `json:"sessions"`
	NextPageToken string `json:"next_page_token"`
}

type mcpTaskListOutput struct {
	SessionID     string `json:"session_id"`
	TotalSize     *int   `json:"total_size"`
	NextPageToken string `json:"next_page_token"`
	Tasks         []struct {
		TaskID string `json:"task_id"`
	} `json:"tasks"`
}

type mcpTimelinePart struct {
	Text *string        `json:"text"`
	Data jsontext.Value `json:"data"`
	Raw  jsontext.Value `json:"raw"`
	URL  jsontext.Value `json:"url"`
}

type mcpTimelineMessage struct {
	ID        string            `json:"messageId"`
	Role      string            `json:"role"`
	TaskID    string            `json:"taskId"`
	ContextID string            `json:"contextId"`
	Parts     []mcpTimelinePart `json:"parts"`
}

type mcpTimelineItem struct {
	Index        *int                `json:"index"`
	OmittedBytes int                 `json:"omitted_bytes"`
	Message      *mcpTimelineMessage `json:"message"`
	Artifact     jsontext.Value      `json:"artifact"`
}

type mcpTaskTimelineOutput struct {
	SessionID  string            `json:"session_id"`
	TaskID     string            `json:"task_id"`
	State      string            `json:"state"`
	TotalItems *int              `json:"total_items"`
	FromItem   *int              `json:"from_item"`
	NextItem   int               `json:"next_item"`
	Truncated  bool              `json:"truncated"`
	Items      []mcpTimelineItem `json:"items"`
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

// sessionScope is the bind scope of a request with no workspace: "fresh" or "session:<id>". A request with a
// workspace binds workspaceScope instead.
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

func mintAsyncMessageID(now time.Time, publicOrigin string, id Identity, agent agentRef, scope, message string) (messageID, principalFP, contentHash string, expiresAt time.Time, err error) {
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
	bind16 := asyncBindingHex(principalFP, epochStr, nonce, canonicalAgentName(agent), scope, contentHash)
	messageID = reservedMessageIDPrefix + epochStr + "-" + nonce + "-" + bind16
	expiresAt = time.Unix(epoch, 0).UTC().Add(asyncMessageMaxAge)
	return messageID, principalFP, contentHash, expiresAt, nil
}

func parseAsyncMessageIDWithTime(messageID string, now time.Time) (epochStr, nonce, bind16 string, issuedAt time.Time, ok bool) {
	matches := asyncMessageIDRegex.FindStringSubmatch(messageID)
	if len(matches) != 4 {
		return "", "", "", time.Time{}, false
	}
	epochStr, nonce, bind16 = matches[1], matches[2], matches[3]
	epoch, err := strconv.ParseInt(epochStr, 10, 64)
	if err != nil || epoch < minAsyncEpoch {
		return "", "", "", time.Time{}, false
	}
	issuedAt = time.Unix(epoch, 0).UTC()
	nowUTC := now.UTC()
	if nowUTC.Sub(issuedAt) > asyncMessageMaxAge || issuedAt.Sub(nowUTC) > asyncMessageMaxSkew {
		return "", "", "", time.Time{}, false
	}
	return epochStr, nonce, bind16, issuedAt, true
}

func parseAsyncMessageID(messageID string, now time.Time) (epochStr, nonce, bind16 string, ok bool) {
	epochStr, nonce, bind16, _, ok = parseAsyncMessageIDWithTime(messageID, now)
	return epochStr, nonce, bind16, ok
}

func validateAsyncBinding(epochStr, nonce, bind16, principalFP string, agent agentRef, scope, contentHash string) bool {
	expected := asyncBindingHex(
		principalFP,
		epochStr,
		nonce,
		canonicalAgentName(agent),
		scope,
		contentHash,
	)
	return subtle.ConstantTimeCompare([]byte(bind16), []byte(expected)) == 1
}

func validateAsyncMessageID(messageID string, now time.Time, publicOrigin string, id Identity, agent agentRef, scope, message string) bool {
	epochStr, nonce, bind16, ok := parseAsyncMessageID(messageID, now)
	if !ok {
		return false
	}
	return validateAsyncBinding(epochStr, nonce, bind16, principalFingerprint(publicOrigin, id), agent, scope, contentSHA256(message))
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
	if input.Effort != "" && (input.Agent == nil || input.Workspace == nil || input.SessionID != "") {
		return effortNeedsWorkspace(), nil, nil
	}
	// With neither agent nor session_id the filter may choose the agent (see routeAgent); with both it is an error.
	if input.SessionID != "" && input.Agent != nil || !optionalID(input.SessionID) ||
		strings.TrimSpace(input.Message) == "" || len(input.Message) > maxText ||
		input.Workspace != nil && input.SessionID != "" {
		return toolFailure(errMCPParams, "invalid_argument"), nil, nil
	}
	var (
		resolvedAgent agentRef
		mode          string
		scope         = sessionScope(input.SessionID)
		target        *workspaceTarget
		commitCheck   string
		sizeCheck     string
		resolved      *resolvedRef
		routing       *routingReceipt
	)
	if input.SessionID == "" {
		var failed *mcp.CallToolResult
		if resolvedAgent, routing, failed = h.freshAgent(callCtx, input); failed != nil {
			if callCtx.Err() != nil {
				return nil, nil, errBackend
			}
			return failed, nil, nil
		}
		mode = "fresh"
		if input.Workspace == nil && h.buildAgents[resolvedAgent.Name] {
			return buildNeedsWorkspace(), nil, nil
		}
		if input.Workspace != nil {
			if target, commitCheck, resolved, failed = h.prepareWorkspace(callCtx, resolvedAgent, input.Workspace, input.Effort); failed != nil || target == nil {
				if callCtx.Err() != nil || failed == nil {
					return nil, nil, errBackend
				}
				return failed, nil, nil
			}
			// A fresh prepare is a new run, so a refusal here is true even when an earlier run's Agent exists.
			var refused *workspaceFailure
			sizeCheck, refused = h.runs.checkSize(callCtx, target.in)
			if callCtx.Err() != nil {
				return nil, nil, errBackend
			}
			if refused != nil {
				return failureResult(refused), nil, nil
			}
			scope = target.scope
		}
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
		if gone, err := h.continuationGone(callCtx, resolvedAgent); err != nil || gone != nil {
			return gone, nil, err
		}
		mode = "continue"
	}
	if callCtx.Err() != nil {
		return nil, nil, errBackend
	}
	messageID, principalFP, contentHash, expiresAt, err := mintAsyncMessageID(
		h.currentTime(), h.publicOrigin, id, resolvedAgent, scope, input.Message,
	)
	if err != nil {
		return nil, nil, errBackend
	}
	out := &prepareInvokeOutput{
		MessageID:            messageID,
		Origin:               h.publicOrigin,
		PrincipalFingerprint: principalFP,
		Agent:                resolvedAgent,
		SessionMode:          mode,
		SessionID:            input.SessionID,
		ContentSHA256:        contentHash,
		ExpiresAt:            expiresAt.Format(time.RFC3339),
		Routing:              routing,
		Effort:               input.Effort,
	}
	if def, ok := h.definitions[resolvedAgent.Name]; ok {
		out.Model, out.Provider = def.Model, def.Provider
	}
	if target != nil {
		out.Workspace, out.CommitCheck, out.ResolvedRef = &target.in, commitCheck, resolved
		out.SizeCheck = sizeCheck
		out.Private = h.runs.secretFor(target.in.URL) != ""
		if size := target.snapshot; size != nil {
			out.Local, out.Files, out.Bytes = true, &size.files, &size.bytes
		}
		out.RunAgent = runAgentName(principalFP, target.template, target.in.URL, target.in.Commit, h.runs.build[target.template])
	}
	return nil, out, nil
}

// freshAgent resolves the agent of a fresh prepare_invoke: the one the caller named, if it may invoke it, or
// else the one routeAgent chooses. Either way the agent is allowed, and the message ID binds it.
func (h *filter) freshAgent(ctx context.Context, input prepareInvokeInput) (agentRef, *routingReceipt, *mcp.CallToolResult) {
	if input.Agent == nil {
		return h.routeAgent(ctx, input)
	}
	if !h.allowed(*input.Agent) {
		return agentRef{}, nil, toolFailure(errAgentDenied, "permission_denied")
	}
	return *input.Agent, nil, nil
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
	if input.Effort != "" && (input.Agent == nil || input.Workspace == nil || input.SessionID != "") {
		return effortNeedsWorkspace(), nil, nil
	}
	if (input.SessionID == "") == (input.Agent == nil) || !optionalID(input.SessionID) ||
		strings.TrimSpace(input.Message) == "" || len(input.Message) > maxText ||
		input.Workspace != nil && input.SessionID != "" {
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
	if input.Agent != nil {
		agent := *input.Agent
		if !h.allowed(agent) {
			return toolFailure(errAgentDenied, "permission_denied"), nil, nil
		}
		if input.Workspace == nil && h.buildAgents[agent.Name] {
			return buildNeedsWorkspace(), nil, nil
		}
		scope := sessionScope("")
		var target *workspaceTarget
		if input.Workspace != nil {
			var failed *mcp.CallToolResult
			if target, failed = h.workspaceFor(agent, input.Workspace, input.Effort); failed != nil || target == nil {
				if failed == nil {
					return nil, nil, errBackend
				}
				return failed, nil, nil
			}
			scope = target.scope
		}
		if !validateAsyncMessageID(input.MessageID, now, h.publicOrigin, id, agent, scope, input.Message) {
			return invalidArguments()
		}
		resolvedAgent = agent
		if target != nil {
			name, failed, err := h.ensureRun(callCtx, id, target.template, input.MessageID, target.in)
			if failed != nil || err != nil {
				return failed, nil, err
			}
			resolvedAgent.Name = name
		}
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
		if !validateAsyncMessageID(input.MessageID, now, h.publicOrigin, id, resolvedAgent, sessionScope(input.SessionID), input.Message) {
			return invalidArguments()
		}
		if gone, err := h.continuationGone(callCtx, resolvedAgent); err != nil || gone != nil {
			return gone, nil, err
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
	replyBody, status, err := h.a2aRequest(callCtx, "SendMessage", http.MethodPost, agentPathPrefix+resolvedAgent.Name, token, body)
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
		h.logFailure(callCtx, "invokeAgentAsync", "SendMessage", classDecode, 0)
		return outcomeUnknownFailure(), nil, nil
	}
	if len(rpcErr) != 0 {
		return h.reportSend(callCtx, classRPCError, mapA2ASendError(rpcErr)), nil, nil
	}
	return h.reportSend(callCtx, classRejected, mapA2ASendResult(result, input.SessionID, input.MessageID)), nil, nil
}

// reportSend logs a reply to a send that leaves its outcome unknown.
func (h *filter) reportSend(ctx context.Context, class string, mapped *mcp.CallToolResult) *mcp.CallToolResult {
	if mapped.Meta[kagentErrorCode] == "outcome_unknown" {
		h.logFailure(ctx, "reportSend", "SendMessage", class, 0)
	}
	return mapped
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
	if jsonv2.Unmarshal(result, &payload) != nil {
		return outcomeUnknownFailure()
	}
	if payload.Task != nil && payload.Message == nil {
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
	if payload.Message == nil || payload.Task != nil {
		return outcomeUnknownFailure()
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

func (h *filter) maxFindSessionPages() int {
	if h.findMaxSessionPages > 0 {
		return h.findMaxSessionPages
	}
	return defaultFindMaxSessionPages
}

func (h *filter) maxFindSessions() int {
	if h.findMaxSessions > 0 {
		return h.findMaxSessions
	}
	return defaultFindMaxSessions
}

func (h *filter) maxFindTaskPages() int {
	if h.findMaxTaskPages > 0 {
		return h.findMaxTaskPages
	}
	return defaultFindMaxTaskPages
}

func (h *filter) maxFindTimelinePages() int {
	if h.findMaxTimelinePages > 0 {
		return h.findMaxTimelinePages
	}
	return defaultFindMaxTimelinePages
}

func decodeStructuredToolResult(result *mcp.CallToolResult, dest any) bool {
	if result == nil || result.InputRequests != nil || result.IsError {
		return false
	}
	structured := structuredContent(result.StructuredContent)
	if structured == nil {
		return false
	}
	raw, err := json.Marshal(structured)
	if err != nil {
		return false
	}
	return jsonv2.Unmarshal(raw, dest) == nil
}

func (h *filter) findInvocation(ctx context.Context, _ *mcp.CallToolRequest, input findInvocationInput) (*mcp.CallToolResult, *asyncTaskResult, error) {
	callCtx, cancel := deriveCallContext(ctx)
	defer cancel()
	if callCtx.Err() != nil {
		return nil, nil, errBackend
	}
	id, ok := callerIdentity(callCtx)
	if !ok {
		return nil, nil, errBackend
	}
	if token, _ := callCtx.Value(bearerKey{}).(string); token == "" {
		return nil, nil, errBackend
	}
	// A continuation receipt names the per-request Agent its session resolved to; that is the one place a
	// caller passes such a name, and the resolution below must return exactly it.
	if !h.allowed(input.Agent) && (input.SessionID == "" || !isRunRef(input.Agent)) {
		return toolFailure(errAgentDenied, "permission_denied"), nil, nil
	}
	if !optionalID(input.SessionID) ||
		!asyncMessageIDRegex.MatchString(input.MessageID) ||
		!hex16Regex.MatchString(input.ExpectedPrincipalFingerprint) ||
		!hex64Regex.MatchString(input.ExpectedContentSHA256) ||
		input.Workspace != nil && input.SessionID != "" {
		return toolFailure(errMCPParams, "invalid_argument"), nil, nil
	}
	// Without a workspace a level names no template. The answer is that of a run that was not found, never a
	// refusal, which a caller would read as nothing sent.
	if input.Effort != "" && input.Workspace == nil {
		return outcomeUnknownFailure(), nil, nil
	}
	scope := sessionScope(input.SessionID)
	var targets []*workspaceTarget
	if input.Workspace != nil {
		var failed *mcp.CallToolResult
		if targets, failed = h.workspacesToFind(input.Agent, input.Workspace, input.Effort); failed != nil {
			return failed, nil, nil
		}
	}
	epochStr, nonce, bind16, issuedAt, ok := parseAsyncMessageIDWithTime(input.MessageID, h.currentTime())
	if !ok {
		return outcomeUnknownFailure(), nil, nil
	}
	liveFP := principalFingerprint(h.publicOrigin, id)
	if subtle.ConstantTimeCompare([]byte(input.ExpectedPrincipalFingerprint), []byte(liveFP)) != 1 {
		return outcomeUnknownFailure(), nil, nil
	}
	bound := func(scope string) bool {
		return validateAsyncBinding(epochStr, nonce, bind16, liveFP, input.Agent, scope, input.ExpectedContentSHA256)
	}
	var target *workspaceTarget
	if i := slices.IndexFunc(targets, func(t *workspaceTarget) bool { return bound(t.scope) }); i >= 0 {
		target, scope = targets[i], targets[i].scope
	} else if targets != nil || !bound(scope) {
		return outcomeUnknownFailure(), nil, nil
	}
	session, err := h.connectMCP(callCtx)
	if err == nil {
		defer func() { _ = session.Close() }()
	}
	if callCtx.Err() != nil {
		return nil, nil, errBackend
	}
	if err != nil {
		return outcomeUnknownFailure(), nil, nil
	}

	var matches []asyncTaskResult
	if input.SessionID != "" {
		if callCtx.Err() != nil {
			return nil, nil, errBackend
		}
		resolvedAgent, failed := h.resolveSessionAgent(callCtx, session, input.SessionID)
		if callCtx.Err() != nil {
			return nil, nil, errBackend
		}
		if failed != nil || resolvedAgent != input.Agent {
			return outcomeUnknownFailure(), nil, nil
		}
		matches, err = h.scanSessionForInvocation(
			callCtx, session, input.SessionID, input.MessageID,
			epochStr, nonce, bind16, liveFP, input.Agent, scope, input.ExpectedContentSHA256,
		)
		if callCtx.Err() != nil {
			return nil, nil, errBackend
		}
		if err != nil {
			session.report(callCtx, "findInvocation", "find_invocation", classRejected, 0)
			return outcomeUnknownFailure(), nil, nil
		}
	} else {
		listed := input.Agent
		if target != nil {
			listed = agentRef{agentNamespace, runAgentName(liveFP, target.template, target.in.URL, target.in.Commit, h.runs.build[target.template])}
		}
		candidates, err := h.listCandidateSessions(callCtx, session, listed, issuedAt)
		if callCtx.Err() != nil {
			return nil, nil, errBackend
		}
		if err != nil {
			session.report(callCtx, "findInvocation", "find_invocation", classRejected, 0)
			return outcomeUnknownFailure(), nil, nil
		}
		for _, sid := range candidates {
			if callCtx.Err() != nil {
				return nil, nil, errBackend
			}
			sessionMatches, err := h.scanSessionForInvocation(
				callCtx, session, sid, input.MessageID,
				epochStr, nonce, bind16, liveFP, input.Agent, scope, input.ExpectedContentSHA256,
			)
			if callCtx.Err() != nil {
				return nil, nil, errBackend
			}
			if err != nil {
				session.report(callCtx, "findInvocation", "find_invocation", classRejected, 0)
				return outcomeUnknownFailure(), nil, nil
			}
			matches = append(matches, sessionMatches...)
			if len(matches) > 1 {
				session.report(callCtx, "findInvocation", "find_invocation", classRejected, 0)
				return outcomeUnknownFailure(), nil, nil
			}
		}
	}
	if len(matches) != 1 {
		return outcomeUnknownFailure(), nil, nil
	}
	return nil, &matches[0], nil
}

func (h *filter) listCandidateSessions(callCtx context.Context, session *controllerSession, agent agentRef, issuedAt time.Time) ([]string, error) {
	maxPages := h.maxFindSessionPages()
	maxSessions := h.maxFindSessions()
	wantAgent := canonicalAgentName(agent)
	cutoff := issuedAt.Add(-asyncMessageMaxSkew)

	seenTokens := make(map[string]bool)
	seenSessions := make(map[string]bool)
	var candidates []string
	pageToken := ""

	for page := 1; ; page++ {
		if callCtx.Err() != nil {
			return nil, errBackend
		}
		result, err := session.CallTool(callCtx, &mcp.CallToolParams{
			Name: "list_sessions",
			Arguments: sessionListInput{
				Agent:     agent,
				PageSize:  findSessionsPageSize,
				PageToken: pageToken,
				AllStates: true,
			},
		})
		if callCtx.Err() != nil {
			return nil, errBackend
		}
		if err != nil {
			return nil, errOutcomeUnknown
		}
		var out mcpSessionListOutput
		if !session.decode(callCtx, "list_sessions", result, &out) || out.Sessions == nil {
			return nil, errOutcomeUnknown
		}
		for _, s := range out.Sessions {
			if !resourceID.MatchString(s.ID) || s.Agent == "" {
				return nil, errOutcomeUnknown
			}
			if s.Agent != wantAgent {
				continue
			}
			if seenSessions[s.ID] {
				continue
			}
			seenSessions[s.ID] = true
			if s.CreatedAt != "" {
				createdAt, err := time.Parse(time.RFC3339Nano, s.CreatedAt)
				if err != nil {
					return nil, errOutcomeUnknown
				}
				if createdAt.Before(cutoff) {
					continue
				}
			}
			candidates = append(candidates, s.ID)
			if len(candidates) > maxSessions {
				return nil, errOutcomeUnknown
			}
		}
		if out.NextPageToken == "" {
			return candidates, nil
		}
		if len(out.NextPageToken) > 1024 || seenTokens[out.NextPageToken] || page >= maxPages {
			return nil, errOutcomeUnknown
		}
		seenTokens[out.NextPageToken] = true
		pageToken = out.NextPageToken
	}
}

func (h *filter) scanSessionForInvocation(
	callCtx context.Context,
	session *controllerSession,
	sessionID, messageID string,
	epochStr, nonce, bind16, liveFP string,
	agent agentRef,
	scope, expectedContentHash string,
) ([]asyncTaskResult, error) {
	maxTaskPages := h.maxFindTaskPages()
	maxTasks := maxTaskPages * findTasksPageSize
	seenTokens := make(map[string]bool)
	seenTasks := make(map[string]bool)
	var taskIDs []string
	lastTotalSize := -1
	pageToken := ""

	for page := 1; ; page++ {
		if callCtx.Err() != nil {
			return nil, errBackend
		}
		result, err := session.CallTool(callCtx, &mcp.CallToolParams{
			Name: "list_tasks",
			Arguments: taskListInput{
				SessionID: sessionID,
				PageSize:  findTasksPageSize,
				PageToken: pageToken,
				MaxBytes:  findTasksMaxBytes,
			},
		})
		if callCtx.Err() != nil {
			return nil, errBackend
		}
		if err != nil {
			return nil, errOutcomeUnknown
		}
		var out mcpTaskListOutput
		if !session.decode(callCtx, "list_tasks", result, &out) || out.SessionID != sessionID || out.TotalSize == nil || out.Tasks == nil {
			return nil, errOutcomeUnknown
		}
		if *out.TotalSize < 0 || (lastTotalSize >= 0 && *out.TotalSize < lastTotalSize) {
			return nil, errOutcomeUnknown
		}
		lastTotalSize = *out.TotalSize
		for _, task := range out.Tasks {
			if !resourceID.MatchString(task.TaskID) {
				return nil, errOutcomeUnknown
			}
			if seenTasks[task.TaskID] {
				continue
			}
			seenTasks[task.TaskID] = true
			taskIDs = append(taskIDs, task.TaskID)
			if len(taskIDs) > maxTasks {
				return nil, errOutcomeUnknown
			}
		}
		if out.NextPageToken == "" {
			if len(taskIDs) != lastTotalSize {
				return nil, errOutcomeUnknown
			}
			break
		}
		if len(out.NextPageToken) > 1024 || seenTokens[out.NextPageToken] || page >= maxTaskPages {
			return nil, errOutcomeUnknown
		}
		seenTokens[out.NextPageToken] = true
		pageToken = out.NextPageToken
	}

	var matches []asyncTaskResult
	for _, tid := range taskIDs {
		if callCtx.Err() != nil {
			return nil, errBackend
		}
		taskMatches, err := h.scanTaskTimeline(
			callCtx, session, sessionID, tid, messageID,
			epochStr, nonce, bind16, liveFP, agent, scope, expectedContentHash,
		)
		if callCtx.Err() != nil {
			return nil, errBackend
		}
		if err != nil {
			return nil, err
		}
		matches = append(matches, taskMatches...)
		if len(matches) > 1 {
			return nil, errOutcomeUnknown
		}
	}
	return matches, nil
}

func (h *filter) scanTaskTimeline(
	callCtx context.Context,
	session *controllerSession,
	sessionID, taskID, messageID string,
	epochStr, nonce, bind16, liveFP string,
	agent agentRef,
	scope, expectedContentHash string,
) ([]asyncTaskResult, error) {
	maxPages := h.maxFindTimelinePages()
	from := 0
	var (
		matches   []asyncTaskResult
		wantTotal int
		wantState string
	)

	for page := 1; ; page++ {
		if callCtx.Err() != nil {
			return nil, errBackend
		}
		result, err := session.CallTool(callCtx, &mcp.CallToolParams{
			Name: "get_task",
			Arguments: taskInput{
				SessionID: sessionID,
				TaskID:    taskID,
				FromItem:  from,
				MaxBytes:  maxMCPResult,
			},
		})
		if callCtx.Err() != nil {
			return nil, errBackend
		}
		if err != nil {
			return nil, errOutcomeUnknown
		}
		var out mcpTaskTimelineOutput
		if !session.decode(callCtx, "get_task", result, &out) || out.TotalItems == nil || out.FromItem == nil {
			return nil, errOutcomeUnknown
		}
		totalItems := *out.TotalItems
		fromItem := *out.FromItem
		if out.SessionID != sessionID || out.TaskID != taskID ||
			fromItem != from || totalItems < 0 ||
			from+len(out.Items) > totalItems ||
			out.State == "" || !validState(out.State) {
			return nil, errOutcomeUnknown
		}
		if page == 1 {
			wantTotal = totalItems
			wantState = out.State
		} else {
			if totalItems < wantTotal {
				return nil, errOutcomeUnknown
			}
			wantTotal = totalItems
			wantState = out.State
		}
		for i, item := range out.Items {
			if item.Index == nil || *item.Index != from+i || item.OmittedBytes != 0 {
				return nil, errOutcomeUnknown
			}
			hasArtifact := len(item.Artifact) > 0 && !bytes.Equal(bytes.TrimSpace(item.Artifact), []byte("null"))
			if (item.Message != nil) == hasArtifact {
				return nil, errOutcomeUnknown
			}
			if item.Message == nil || item.Message.Role != "ROLE_USER" || item.Message.ID != messageID {
				continue
			}
			if (item.Message.TaskID != "" && item.Message.TaskID != taskID) ||
				(item.Message.ContextID != "" && item.Message.ContextID != sessionID) {
				return nil, errOutcomeUnknown
			}
			if len(item.Message.Parts) != 1 {
				return nil, errOutcomeUnknown
			}
			p := item.Message.Parts[0]
			if p.Text == nil || len(p.Data) != 0 || len(p.Raw) != 0 || len(p.URL) != 0 {
				return nil, errOutcomeUnknown
			}
			actualHash := contentSHA256(*p.Text)
			if subtle.ConstantTimeCompare([]byte(actualHash), []byte(expectedContentHash)) != 1 ||
				!validateAsyncBinding(epochStr, nonce, bind16, liveFP, agent, scope, actualHash) {
				return nil, errOutcomeUnknown
			}
			matches = append(matches, asyncTaskResult{
				Kind:      "task",
				SessionID: sessionID,
				ContextID: sessionID,
				TaskID:    taskID,
				MessageID: messageID,
				State:     wantState,
			})
			if len(matches) > 1 {
				return nil, errOutcomeUnknown
			}
		}
		if out.NextItem > 0 {
			if len(out.Items) == 0 || out.NextItem != from+len(out.Items) || out.NextItem >= totalItems || !out.Truncated || page >= maxPages {
				return nil, errOutcomeUnknown
			}
			from = out.NextItem
			continue
		}
		if out.NextItem < 0 || out.Truncated || from+len(out.Items) != totalItems {
			return nil, errOutcomeUnknown
		}
		for i := range matches {
			matches[i].State = wantState
		}
		return matches, nil
	}
}

// workspaceTarget is a validated workspace for an agent that may take one.
type workspaceTarget struct {
	in    workspaceInput
	scope string
	// template is the AgentTemplate the run uses: the agent's, or "<agent>.<level>" for a chosen effort.
	template string
	// snapshot is what the store holds of a snapshot workspace at prepare, and nil for any other.
	snapshot *snapshotSize
}

func (h *filter) newWorkspaceTarget(in workspaceInput, def Definition, agent, template string) *workspaceTarget {
	scope := workspaceScope(in, def)
	// Only a chosen level and the build Harness are bound, so a receipt with neither keeps the binding it
	// always had. The run's name has the Harness too: a receipt that outlived a switch would name another run.
	if template != agent {
		scope += "\x00" + template
	}
	if h.runs.build[template] {
		scope += "\x00" + buildHarness
	}
	return &workspaceTarget{in: in, scope: scope, template: template}
}

// runTemplate is the AgentTemplate a run of agent at effort uses. No effort and the agent's default are the
// same: the agent's own. A non-nil result is the tool failure to return; it never repeats the caller's value.
func (h *filter) runTemplate(agent, effort string) (string, *mcp.CallToolResult) {
	levels := h.efforts[agent]
	var refused string
	switch {
	case effort == "" || effort == levels.Default:
		return agent, nil
	case slices.Contains(levels.Allowed, effort):
		return agent + "." + effort, nil
	case len(levels.Allowed) == 0:
		refused = "this agent takes no effort; leave effort out"
	default:
		refused = "this agent takes effort " + strings.Join(levels.Allowed, " or ") + "; leave effort out for its default"
	}
	return "", toolFailure(errors.New(refused), "invalid_argument")
}

func effortNeedsWorkspace() *mcp.CallToolResult {
	return toolFailure(errors.New("effort needs a named agent and a workspace, and is never used with session_id"), "invalid_argument")
}

func buildNeedsWorkspace() *mcp.CallToolResult {
	return toolFailure(errors.New("this agent builds a repository: pass workspace with a url and a commit"), "permission_denied")
}

// buildRefusal is non-nil when agent is a build agent and url is not a public github.com repository's: an
// uploaded folder or a listed private repository. It asks nobody, so it goes ahead of every check that does.
func (h *filter) buildRefusal(agent, url string) *mcp.CallToolResult {
	var refused string
	switch {
	case !h.buildAgents[agent]:
		return nil
	case h.runs.isSnapshot(url):
		refused = "this agent builds only a public github.com repository, not an uploaded folder"
	case h.runs.secretFor(url) != "":
		refused = "this agent builds only a public github.com repository, not a listed private one"
	default:
		return nil
	}
	return toolFailure(errors.New(refused), "permission_denied")
}

// workspaceDefinition returns the definition of an agent that takes a workspace: only one named in the
// workspace agents does, and only when the filter can create Agents. A non-nil result is the tool failure to
// return.
func (h *filter) workspaceDefinition(agent agentRef) (Definition, *mcp.CallToolResult) {
	if !h.workspaceAgents[agent.Name] {
		return Definition{}, noWorkspace()
	}
	return h.runDefinition(agent)
}

// runDefinition returns the definition of an agent that can have per-request runs: a declared one, when the
// filter can create Agents. It is what reading a run needs, since an agent that no longer takes a workspace
// keeps the runs it had. Starting a run needs workspaceDefinition.
func (h *filter) runDefinition(agent agentRef) (Definition, *mcp.CallToolResult) {
	def, ok := h.definitions[agent.Name]
	if !ok || h.runs == nil {
		return Definition{}, noWorkspace()
	}
	return def, nil
}

func noWorkspace() *mcp.CallToolResult {
	return toolFailure(errors.New("this agent does not take a workspace"), "permission_denied")
}

// workspaceFor admits the receipt's workspace and effort for agent, for invoke_agent. A non-nil result is the
// tool failure to return.
func (h *filter) workspaceFor(agent agentRef, in *workspaceInput, effort string) (*workspaceTarget, *mcp.CallToolResult) {
	def, failed := h.workspaceDefinition(agent)
	if failed != nil {
		return nil, failed
	}
	template, failed := h.runTemplate(agent.Name, effort)
	if failed != nil {
		return nil, failed
	}
	if failed := h.buildRefusal(agent.Name, in.URL); failed != nil {
		return nil, failed
	}
	if err := h.runs.validate(*in); err != nil {
		return nil, toolFailure(err, "invalid_argument")
	}
	return h.newWorkspaceTarget(*in, def, agent.Name, template), nil
}

// workspacesToFind are the targets a find_invocation receipt may name: the agent's own template and, with an
// effort, "<agent>.<effort>". The message ID is bound to one of them. Neither the workspace key nor the allowed
// levels are read, since both may have changed since the send. Where no run is found the answer is
// outcome_unknown, never a refusal that reads as though nothing was sent.
func (h *filter) workspacesToFind(agent agentRef, in *workspaceInput, effort string) ([]*workspaceTarget, *mcp.CallToolResult) {
	def, failed := h.runDefinition(agent)
	if failed != nil {
		return nil, failed
	}
	if effort != "" && (!effortLevel.MatchString(effort) || len(agent.Name)+1+len(effort) > 63) {
		return nil, toolFailure(errMCPParams, "invalid_argument")
	}
	if err := h.runs.validate(*in); err != nil {
		return nil, toolFailure(err, "invalid_argument")
	}
	targets := []*workspaceTarget{h.newWorkspaceTarget(*in, def, agent.Name, agent.Name)}
	if effort != "" {
		targets = append(targets, h.newWorkspaceTarget(*in, def, agent.Name, agent.Name+"."+effort))
	}
	return targets, nil
}

// prepareWorkspace admits the workspace of prepare_invoke. A ref is resolved here, once, to the full commit
// that the receipt pins; GitHub has just advertised that commit, so it is verified without a second request.
// A commit goes through the commit check. Nothing after the receipt resolves anything. A non-nil result is
// the tool failure to return.
func (h *filter) prepareWorkspace(ctx context.Context, agent agentRef, in *prepareWorkspaceInput, effort string) (*workspaceTarget, string, *resolvedRef, *mcp.CallToolResult) {
	def, failed := h.workspaceDefinition(agent)
	if failed != nil {
		return nil, "", nil, failed
	}
	template, failed := h.runTemplate(agent.Name, effort)
	if failed != nil {
		return nil, "", nil, failed
	}
	if failed := h.buildRefusal(agent.Name, in.URL); failed != nil {
		return nil, "", nil, failed
	}
	if err := h.runs.checkPrepare(*in); err != nil {
		return nil, "", nil, toolFailure(err, "invalid_argument")
	}
	ws := workspaceInput{URL: in.URL, Commit: in.Commit}
	if h.runs.isSnapshot(ws.URL) {
		id, _ := callerIdentity(ctx)
		size, failure := h.runs.held(ctx, principalFingerprint(h.publicOrigin, id), ws)
		if failure != nil {
			return nil, "", nil, failureResult(failure)
		}
		target := h.newWorkspaceTarget(ws, def, agent.Name, template)
		target.snapshot = size
		return target, "verified", nil, nil
	}
	owner, repo, _ := parseWorkspaceURL(in.URL)
	commitCheck := "verified"
	var resolved *resolvedRef
	if in.Ref != "" {
		res, failure := h.runs.resolve(ctx, owner, repo, in.Ref)
		if failure != nil {
			return nil, "", nil, failureResult(failure)
		}
		ws.Commit, resolved = res.Commit, &res.Ref
	} else if commitCheck, failed = h.checkCommit(ctx, ws); failed != nil {
		return nil, "", nil, failed
	}
	return h.newWorkspaceTarget(ws, def, agent.Name, template), commitCheck, resolved, nil
}

// checkCommit asks GitHub whether the commit is served, for prepare_invoke's commit_check.
func (h *filter) checkCommit(ctx context.Context, in workspaceInput) (string, *mcp.CallToolResult) {
	verdict, err := h.runs.check(ctx, in)
	switch {
	case err != nil:
		return "", toolFailure(err, "invalid_argument")
	case verdict == verdictMissing:
		return "", failureResult(failNotFound)
	case verdict == verdictServed:
		return "verified", nil
	}
	return "unverified", nil
}

func isRunRef(ref agentRef) bool { return ref.Namespace == agentNamespace && isRunAgentName(ref.Name) }

func failureResult(f *workspaceFailure) *mcp.CallToolResult {
	return toolFailure(errors.New(f.Text), f.Code)
}

// workspaceErrors are the fixed answers to a failed create: no server text reaches the caller.
var workspaceErrors = []struct {
	err        error
	text, code string
}{
	{errAgentQuota, "the per-request Agent quota is full; nothing was created or sent. The gateway removes older per-request agents after they reach a minimum age; try again later with the same message_id", "resource_exhausted"},
	{errAdmissionOpen, "per-request Agent admission is not enforcing; nothing was created or sent", "failed_precondition"},
	{errAgentRefused, "the cluster refused the per-request Agent; nothing was created or sent", "permission_denied"},
	{errNameConflict, "per-request agent name conflict; nothing was sent", "internal"},
}

// ensureRun makes the per-request Agent for this caller and workspace Ready and returns its name. A non-nil
// result or error means nothing was sent and the call ends there.
func (h *filter) ensureRun(ctx context.Context, id Identity, definition, messageID string, in workspaceInput) (string, *mcp.CallToolResult, error) {
	name, failure, err := h.runs.ensure(ctx, principalFingerprint(h.publicOrigin, id), definition, in)
	if err != nil {
		h.logCallError(ctx, "ensureRun", "agent_ensure", err)
	}
	if ctx.Err() != nil {
		return "", nil, errBackend
	}
	switch {
	case failure == failPreparing:
		res := failureResult(failure)
		data, _ := json.Marshal(struct {
			Kind              string `json:"kind"`
			RunAgent          string `json:"run_agent"`
			MessageID         string `json:"message_id"`
			RetryAfterSeconds int    `json:"retry_after_seconds"`
		}{"preparing", name, messageID, 15})
		res.StructuredContent = json.RawMessage(data)
		return "", res, nil
	case failure != nil:
		return "", failureResult(failure), nil
	case err == nil:
		return name, nil, nil
	}
	for _, e := range workspaceErrors {
		if errors.Is(err, e.err) {
			return "", toolFailure(errors.New(e.text), e.code), nil
		}
	}
	return "", nil, errBackend
}

// continuationGone refuses a send that continues a per-request session whose Agent is gone (or that a filter
// with no Kubernetes client cannot confirm) or is not as the gateway made it for this caller, whose private
// repository is no longer listed as it was, or whose agent is no longer offered or was switched to or from
// building. A changed Agent is logged, as for a new run. Reads never come here.
func (h *filter) continuationGone(ctx context.Context, ref agentRef) (*mcp.CallToolResult, error) {
	if !isRunRef(ref) {
		return nil, nil
	}
	refused := failGone
	if h.runs != nil {
		id, ok := callerIdentity(ctx)
		if !ok {
			return nil, errBackend
		}
		var err error
		if refused, err = h.runs.present(ctx, ref.Name, principalFingerprint(h.publicOrigin, id), h.agents); err != nil {
			h.logCallError(ctx, "continuationGone", "agent_present", err)
			return nil, errBackend
		}
	}
	if refused == nil {
		return nil, nil
	}
	if refused == failChanged {
		h.logCallError(ctx, "continuationGone", "agent_present", errNameConflict)
	}
	return failureResult(refused), nil
}
