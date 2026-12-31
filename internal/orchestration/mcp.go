package orchestration

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxMCPResult = 1 << 20
	minMCPResult = 4 << 10
	// maxPageSize is the largest page_size a caller may ask for.
	maxPageSize = 100
)

type (
	bearerKey         struct{}
	requestContextKey struct{}
)

type agentRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

type agentListInput struct {
	Namespace string `json:"namespace,omitempty"`
}

type agentListOutput struct {
	Agents []listedAgent `json:"agents"`
}

// listedAgent is an agentRef with, for an agent whose effort a caller may choose, its default level and the
// others.
type listedAgent struct {
	Namespace      string   `json:"namespace"`
	Name           string   `json:"name"`
	Effort         string   `json:"effort,omitempty"`
	AllowedEfforts []string `json:"allowed_efforts,omitempty"`
}

type invokeInput struct {
	SessionID         string    `json:"session_id,omitempty"`
	Agent             *agentRef `json:"agent,omitempty"`
	Message           string    `json:"message"`
	MessageID         string    `json:"message_id,omitempty"`
	ReturnImmediately bool      `json:"return_immediately,omitempty" jsonschema:"When true, dispatch asynchronously using a server-prepared message_id from prepare_invoke and return immediately."`
	// Workspace is copied from the receipt; it needs return_immediately and a message_id prepared with it.
	Workspace *workspaceInput `json:"workspace,omitempty" jsonschema:"The repository and commit prepared with the message_id, copied verbatim from prepare_invoke. Needs return_immediately=true."`
	Effort    string          `json:"effort,omitempty" jsonschema:"Effort copied verbatim from prepare_invoke; needs a workspace and return_immediately=true."`
}

type syncInvokeInput struct {
	SessionID string    `json:"session_id,omitempty"`
	Agent     *agentRef `json:"agent,omitempty"`
	Message   string    `json:"message"`
	MessageID string    `json:"message_id,omitempty"`
}

type sessionListInput struct {
	Agent     agentRef `json:"agent"`
	PageSize  int      `json:"page_size,omitempty"`
	PageToken string   `json:"page_token,omitempty"`
	AllStates bool     `json:"all_states,omitempty" jsonschema:"List sessions in every state, not only ready ones. The state filter applies after paging, so without it a page can be short or empty while next_page_token is set. runs always lists every state."`
}

type taskListInput struct {
	SessionID string `json:"session_id"`
	PageSize  int    `json:"page_size,omitempty"`
	PageToken string `json:"page_token,omitempty"`
	MaxBytes  int    `json:"max_bytes,omitempty"`
}

type taskInput struct {
	SessionID string `json:"session_id"`
	TaskID    string `json:"task_id"`
	FromItem  int    `json:"from_item,omitempty"`
	MaxBytes  int    `json:"max_bytes,omitempty"`
	Summary   bool   `json:"summary,omitempty" jsonschema:"Answer with state, timestamp, a tool_calls count, the artifact count and, unless the task is submitted or working, the reply, instead of the transcript. timestamp is when the state last changed, so it stays put while a task works: watch tool_calls for progress. An answer over max_bytes has its reply cut, ending …[N bytes clipped], and says clipped. clipped also marks a turn over 2 MiB, which the controller cuts; only then can tool_calls be missing. Reads only the session's latest task. Not with from_item."`
}

func (h *filter) mcpHandler() http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "drydock-orchestration", Version: "1.0"}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
	})
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true}
	prepareOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}
	mcp.AddTool(server, &mcp.Tool{Name: "list_agents", Description: "List agents admitted at this endpoint. An agent with allowed_efforts takes one of them as effort on a repository run; effort is its default.", Annotations: readOnly}, h.listAgents)
	mcp.AddTool(server, &mcp.Tool{Name: "prepare_invoke", Description: h.prepareDescription(), Annotations: prepareOnly}, h.prepareInvoke)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "invoke_agent",
		Description: "Send text to an admitted agent or continue your session. Set return_immediately=true with a message_id from prepare_invoke for async dispatch; on outcome_unknown or an ambiguous failure, reconcile read-only with find_invocation before retrying." + h.folderHint(),
	}, h.invokeAgent)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "find_invocation",
		Description: "Find a prepared async invocation by receipt without dispatching or spending. Returns the task handle or outcome_unknown when reconciliation cannot prove a unique match.",
		Annotations: readOnly,
	}, h.findInvocation)
	mcp.AddTool(server, &mcp.Tool{Name: "list_sessions", Description: "List your sessions for a selected agent. The first page also lists, under runs, the sessions of your runs of that agent on a repository. runs_unavailable means that they could not be read: call again.", Annotations: readOnly}, h.listSessions)
	mcp.AddTool(server, &mcp.Tool{Name: "list_tasks", Description: "List tasks in your session. A session and its results expire about a day after its last activity.", Annotations: readOnly}, h.listTasks)
	mcp.AddTool(server, &mcp.Tool{Name: "get_task", Description: "Poll with summary=true: state, progress and the answer, without the transcript. " +
		"Without summary it returns the transcript page by page, tool results included, which can be very large. " +
		"Reads one task in your session. A session and its results expire about a day after its last activity. " +
		"A failed task whose model call the provider refused carries _meta drydock.dev/task-failure (rate_limited or " +
		"provider_unavailable): it has ended, nothing is resent, and a person decides what happens next.", Annotations: readOnly}, h.getTask)
	mcp.AddTool(server, &mcp.Tool{Name: "list_runs", Description: h.listRunsDescription(), Annotations: readOnly}, h.listOwnRuns)
	destructive := true
	mcp.AddTool(server, &mcp.Tool{Name: "cancel_task", Description: cancelTaskDescription, Annotations: &mcp.ToolAnnotations{DestructiveHint: &destructive, IdempotentHint: true}}, h.cancelTask)
	h.addSuggestTool(server, &mcp.ToolAnnotations{ReadOnlyHint: true})
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		PropagateRequestCancellation: true,
	})
}

// deriveCallContext binds a tool call to the originating HTTP request context so deadlines and
// client disconnects propagate across every negotiated MCP protocol version, including legacy
// versions where go-sdk wraps handler contexts in notDone.
func deriveCallContext(ctx context.Context) (context.Context, context.CancelFunc) {
	reqCtx, _ := ctx.Value(requestContextKey{}).(context.Context)
	// Defensive guard for direct calls where ctx is already the request context.
	if reqCtx == nil || reqCtx == ctx {
		return ctx, func() {}
	}
	return bindContext(reqCtx, ctx)
}

// bindContext derives a child of primary that also observes secondary's deadline and cancellation.
// Preserving primary as the parent keeps primary's values and ensures shared or matched deadlines
// report context.DeadlineExceeded rather than racing into context.Canceled. Because
// context.WithDeadlineCause fixes its deadline cause at creation time (when context.Cause(secondary)
// is still nil), a live tighter secondary deadline reports context.DeadlineExceeded on expiry while
// a pre-expired secondary preserves its actual elapsed deadline and context.Cause(secondary).
func bindContext(primary, secondary context.Context) (context.Context, context.CancelFunc) {
	if secondary == nil || secondary == primary || primary.Err() != nil {
		return primary, func() {}
	}
	if secondary.Err() != nil {
		if errors.Is(secondary.Err(), context.DeadlineExceeded) {
			d, ok := secondary.Deadline()
			if !ok || d.After(time.Now()) {
				d = time.Now()
			}
			return context.WithDeadlineCause(primary, d, context.Cause(secondary))
		}
		bound, cancel := context.WithCancelCause(primary)
		cancel(context.Cause(secondary))
		return bound, func() { cancel(nil) }
	}
	parent := primary
	stopDeadline := func() {}
	if deadline, ok := secondary.Deadline(); ok {
		primaryDeadline, primaryHasDeadline := primary.Deadline()
		if !primaryHasDeadline || deadline.Before(primaryDeadline) {
			parent, stopDeadline = context.WithDeadlineCause(primary, deadline, nil)
		}
	}
	bound, cancel := context.WithCancelCause(parent)
	stop := context.AfterFunc(secondary, func() {
		if parent.Err() != nil {
			return
		}
		if errors.Is(secondary.Err(), context.DeadlineExceeded) {
			if d, ok := parent.Deadline(); ok && !d.After(time.Now()) {
				return
			}
		}
		cancel(context.Cause(secondary))
	})
	return bound, func() {
		stop()
		cancel(nil)
		stopDeadline()
	}
}

type mcpResponseWriter struct {
	http.ResponseWriter
	ctx     context.Context
	mu      sync.Mutex
	written bool
}

func (w *mcpResponseWriter) WriteHeader(code int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.written || w.ctx.Err() != nil {
		return
	}
	w.ResponseWriter.Header().Set("Cache-Control", "private, no-store")
	w.written = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *mcpResponseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.written {
		if err := w.ctx.Err(); err != nil {
			return 0, err
		}
		w.ResponseWriter.Header().Set("Cache-Control", "private, no-store")
		w.written = true
		w.ResponseWriter.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *mcpResponseWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.written {
		if w.ctx.Err() != nil {
			return
		}
		w.ResponseWriter.Header().Set("Cache-Control", "private, no-store")
		w.written = true
		w.ResponseWriter.WriteHeader(http.StatusOK)
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *mcpResponseWriter) hasWritten() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.written
}

func writeMCPContextError(w http.ResponseWriter, err error) {
	// Restore the filter's security header after go-sdk overwrote it for streamable responses.
	w.Header().Set("Cache-Control", "private, no-store")
	if errors.Is(err, context.DeadlineExceeded) {
		writeStatus(w, http.StatusGatewayTimeout)
		return
	}
	writeStatus(w, http.StatusBadGateway)
}

func (h *filter) serveMCP(w http.ResponseWriter, r *http.Request, token string, identity Identity) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeStatus(w, http.StatusMethodNotAllowed)
		return
	}
	body, ok := readRequest(w, r)
	if !ok {
		return
	}
	request, ok := parseRPC(body)
	if !ok || len(request.ID) != 0 && !validRPCID(request.ID) {
		writeRPCError(w, nil, -32600, "Invalid Request")
		return
	}
	switch request.Method {
	case "server/discover", "initialize", "notifications/initialized", "ping", "tools/list", "tools/call":
		if err := r.Context().Err(); err != nil {
			writeMCPContextError(w, err)
			return
		}
		baseCtx := context.WithValue(r.Context(), bearerKey{}, token)
		baseCtx = context.WithValue(baseCtx, identityKey{}, identity)
		replayed := r.WithContext(context.WithValue(baseCtx, requestContextKey{}, baseCtx))
		replayed.Body = io.NopCloser(bytes.NewReader(body))
		replayed.ContentLength = int64(len(body))
		rw := &mcpResponseWriter{ResponseWriter: w, ctx: r.Context()}
		h.mcp.ServeHTTP(rw, replayed)
		if !rw.hasWritten() && r.Context().Err() != nil {
			writeMCPContextError(w, r.Context().Err())
		}
	default:
		writeRPCError(w, request.ID, -32601, "Method not found")
	}
}

// folderHint says how a folder becomes a workspace, when there is a store to send it to.
func (h *filter) folderHint() string {
	if h.runs == nil || h.runs.snapshots == nil {
		return ""
	}
	return " For a folder on your computer, run drydock-snapshot there and pass the workspace that its --send prints."
}

// prepareDescription says that agent may be left out only when the filter can route.
func (h *filter) prepareDescription() string {
	base := "Prepare a server-validated message ID and receipt for an asynchronous agent invocation."
	if h.runs != nil {
		base += " With a workspace, a private repository works only if the operator listed it, takes a full commit, and has neither its commit nor its size checked. size_check not_checked means that the size was not compared with the gateway's limit: api.github.com's request limit was reached, or the repository is private."
	}
	base += h.folderHint()
	if h.decisions == nil {
		return base
	}
	return base + " agent may be omitted (with no session_id) to let the gateway choose it with the decision model; " +
		"it picks only at confidence " + strconv.FormatFloat(h.routingConfidence, 'g', -1, 64) +
		" or more, otherwise routing_undecided and no agent gets the message. Routing makes one decision-model request that sends the message to its provider."
}

func (h *filter) allowed(ref agentRef) bool {
	return ref.Namespace == agentNamespace && h.agents[ref.Name]
}

func (h *filter) listAgents(ctx context.Context, _ *mcp.CallToolRequest, input agentListInput) (*mcp.CallToolResult, *agentListOutput, error) {
	callCtx, cancel := deriveCallContext(ctx)
	defer cancel()
	if callCtx.Err() != nil {
		return nil, nil, errBackend
	}
	if _, ok := callerIdentity(callCtx); !ok {
		return nil, nil, errBackend
	}
	if input.Namespace != "" && input.Namespace != agentNamespace {
		return nil, nil, errAgentDenied
	}
	out := &agentListOutput{Agents: make([]listedAgent, 0, len(h.agents))}
	names := make([]string, 0, len(h.agents))
	for name := range h.agents {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		levels := h.efforts[name]
		out.Agents = append(out.Agents, listedAgent{Namespace: agentNamespace, Name: name, Effort: levels.Default, AllowedEfforts: levels.Allowed})
	}
	return nil, out, nil
}

func (h *filter) invokeAgent(ctx context.Context, _ *mcp.CallToolRequest, input invokeInput) (*mcp.CallToolResult, any, error) {
	if input.ReturnImmediately {
		return h.invokeAgentAsync(ctx, input)
	}
	if input.Workspace != nil {
		return toolFailure(errors.New("a workspace needs return_immediately=true with a message_id from prepare_invoke"), "invalid_argument"), nil, nil
	}
	if input.Effort != "" {
		// The controller's tool takes no effort, so it would be dropped without a word.
		return toolFailure(errors.New("effort needs a workspace and return_immediately=true with a message_id from prepare_invoke"), "invalid_argument"), nil, nil
	}
	if (input.SessionID == "") == (input.Agent == nil) || !optionalID(input.SessionID) || !optionalPublicMessageID(input.MessageID) ||
		strings.TrimSpace(input.Message) == "" || len(input.Message) > maxText {
		return invalidArguments()
	}
	if input.Agent != nil && !h.allowed(*input.Agent) {
		return toolFailure(errAgentDenied, "permission_denied"), nil, nil
	}
	if input.Agent != nil && h.buildAgents[input.Agent.Name] {
		return buildNeedsWorkspace(), nil, nil
	}
	return h.controllerTool(ctx, "invoke_agent", syncInvokeInput{
		SessionID: input.SessionID,
		Agent:     input.Agent,
		Message:   input.Message,
		MessageID: input.MessageID,
	}, input.SessionID)
}

func (h *filter) listSessions(ctx context.Context, _ *mcp.CallToolRequest, input sessionListInput) (*mcp.CallToolResult, any, error) {
	if !h.allowed(input.Agent) {
		return toolFailure(errAgentDenied, "permission_denied"), nil, nil
	}
	if !validPage(input.PageSize, input.PageToken) {
		return invalidArguments()
	}
	if input.PageSize == 0 {
		input.PageSize = 50
	}
	page, _, err := h.controllerTool(ctx, "list_sessions", input, "")
	if err != nil || page.IsError || input.PageToken != "" {
		return page, nil, err
	}
	// Only a declared agent can have per-request runs, and only the first page lists them. An agent that no
	// longer takes a workspace keeps listing the runs it had.
	if _, failed := h.runDefinition(input.Agent); failed != nil {
		return page, nil, nil
	}
	return h.listRunSessions(ctx, input.Agent.Name, page)
}

func (h *filter) listTasks(ctx context.Context, _ *mcp.CallToolRequest, input taskListInput) (*mcp.CallToolResult, any, error) {
	if !resourceID.MatchString(input.SessionID) || !validPage(input.PageSize, input.PageToken) || !validMaxBytes(input.MaxBytes) {
		return invalidArguments()
	}
	input.MaxBytes = h.boundResult(input.MaxBytes)
	return h.controllerTool(ctx, "list_tasks", input, input.SessionID)
}

func (h *filter) getTask(ctx context.Context, _ *mcp.CallToolRequest, input taskInput) (*mcp.CallToolResult, any, error) {
	if !resourceID.MatchString(input.SessionID) || !resourceID.MatchString(input.TaskID) ||
		input.FromItem < 0 || input.FromItem > 100_000 || !validMaxBytes(input.MaxBytes) ||
		input.Summary && input.FromItem != 0 {
		return invalidArguments()
	}
	input.MaxBytes = h.boundResult(input.MaxBytes)
	if input.Summary {
		return h.summarizeTask(ctx, input)
	}
	result, out, err := h.controllerTool(ctx, "get_task", input, input.SessionID)
	if err == nil {
		labelTaskFailure(result)
	}
	return result, out, err
}

func validPage(size int, token string) bool {
	return size >= 0 && size <= maxPageSize && len(token) <= 1024
}

func validMaxBytes(n int) bool { return n == 0 || n >= minMCPResult && n <= maxMCPResult }

func (h *filter) boundResult(n int) int {
	if n == 0 {
		return h.resultPageBytes
	}
	return n
}

func invalidArguments() (*mcp.CallToolResult, any, error) {
	return toolFailure(errMCPParams, "invalid_argument"), nil, nil
}

func (h *filter) controllerTool(ctx context.Context, name string, input any, sessionID string) (*mcp.CallToolResult, any, error) {
	callCtx, cancel := deriveCallContext(ctx)
	defer cancel()
	if callCtx.Err() != nil {
		return nil, nil, errBackend
	}
	if _, ok := callerIdentity(callCtx); !ok {
		return nil, nil, errBackend
	}
	session, err := h.connectMCP(callCtx)
	if err != nil {
		return nil, nil, errBackend
	}
	defer func() { _ = session.Close() }()
	if sessionID != "" {
		if callCtx.Err() != nil {
			return nil, nil, errBackend
		}
		resolved, failed := h.resolveSessionAgent(callCtx, session, sessionID)
		if failed != nil {
			if callCtx.Err() != nil {
				return nil, nil, errBackend
			}
			return failed, nil, nil
		}
		if name == "invoke_agent" {
			if gone, err := h.continuationGone(callCtx, resolved); err != nil || gone != nil {
				return gone, nil, err
			}
		}
	}
	if callCtx.Err() != nil {
		return nil, nil, errBackend
	}
	result, err := session.CallTool(callCtx, &mcp.CallToolParams{Name: name, Arguments: input})
	if err != nil || result == nil || result.InputRequests != nil {
		return nil, nil, errBackend
	}
	if result.IsError {
		if refused := pastLastItem(result, input); refused != nil {
			return toolFailure(refused, "invalid_argument"), nil, nil
		}
		var failed *mcp.CallToolResult
		if name == "invoke_agent" {
			failed = safeInvokeError(result, sessionID)
			if sent, _ := input.(syncInvokeInput); sent.MessageID == "" && failed.Meta[kagentErrorCode] == notAcceptedCode {
				failed = notAcceptedFailure(false)
			}
		} else {
			failed = safeToolError(result)
		}
		session.reportResult(callCtx, name, result, failed)
		return failed, nil, nil
	}
	// Keep the pinned tool's structured result and text representation.
	return &mcp.CallToolResult{Content: result.Content, StructuredContent: structuredContent(result.StructuredContent)}, nil, nil
}

func (h *filter) resolveSessionAgent(ctx context.Context, mcpSession *controllerSession, id string) (agentRef, *mcp.CallToolResult) {
	result, err := mcpSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "get_session", Arguments: map[string]any{"session_id": id, "last_turns": 1, "max_bytes": minMCPResult},
	})
	if err != nil {
		return agentRef{}, toolFailure(errBackend, "")
	}
	ref, failed := h.parseSessionAgentResult(result, id)
	if failed != nil {
		mcpSession.reportResult(ctx, "get_session", result, failed)
	}
	return ref, failed
}

func (h *filter) parseSessionAgentResult(result *mcp.CallToolResult, id string) (agentRef, *mcp.CallToolResult) {
	if result == nil || result.InputRequests != nil {
		return agentRef{}, toolFailure(errBackend, "")
	}
	if result.IsError {
		return agentRef{}, safeToolError(result)
	}
	var output struct {
		Session struct {
			ID    string `json:"id"`
			Agent string `json:"agent"`
		} `json:"session"`
	}
	structured := structuredContent(result.StructuredContent)
	if structured == nil {
		return agentRef{}, toolFailure(errBackend, "")
	}
	raw, err := json.Marshal(structured)
	if err != nil || jsonv2.Unmarshal(raw, &output) != nil || output.Session.ID != id {
		return agentRef{}, toolFailure(errBackend, "")
	}
	namespace, name, _ := strings.Cut(output.Session.Agent, "/")
	ref := agentRef{Namespace: namespace, Name: name}
	if !h.allowed(ref) && !isRunRef(ref) {
		return agentRef{}, toolFailure(errAgentDenied, "permission_denied")
	}
	return ref, nil
}
