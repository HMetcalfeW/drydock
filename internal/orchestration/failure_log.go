package orchestration

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The closed classes of a failed call to the kagent controller, the Kubernetes API or GitHub. A log line holds the
// function, the operation, the class and the HTTP status, and nothing else: no token, header, message, URL or
// server text, and never an error's own string.
const (
	classTransport  = "transport"
	classTimeout    = "timeout"
	classCanceled   = "canceled"
	classStatus     = "status"
	classDecode     = "decode"   // a reply that does not read
	classRejected   = "rejected" // a reply that reads and fails a check or a scan bound
	classTooLarge   = "too_large"
	classToolError  = "tool_error"
	classRPCError   = "rpc_error"
	classCredential = "credential"
	classConflict   = "conflict"
	// The two ways a question to GitHub can fail before a connection is there to carry it: its name was
	// not resolved in time or at all, or the TCP connection or TLS handshake failed or did not end in time.
	classDNS     = "dns"
	classConnect = "connect"
	// classAdmissionOpen is the security refusal: nothing is creating because the policy that bounds creates
	// did not deny the canary.
	classAdmissionOpen = "admission_not_enforcing"
	// The size check's own: a repository over the limit, a run that goes on unchecked at api.github.com's
	// request limit, and a list of files that GitHub marks as cut short.
	classSizeOverLimit  = "size_over_limit"
	classSizeNotChecked = "size_not_checked"
	classListCutShort   = "list_cut_short"
	// A call refused because the filter was already serving its limit of calls at once.
	classCallsAtLimit = "calls_at_limit"
)

// logFailure writes the one line of a failed call. A caller that went away is not a backend failure.
func (h *filter) logFailure(ctx context.Context, fn, op, class string, status int) {
	writeFailure(ctx, h.logger, fn, op, class, status)
}

// writeFailure is logFailure for what holds a logger and no filter. A nil logger is slog.Default.
func writeFailure(ctx context.Context, logger *slog.Logger, fn, op, class string, status int) {
	if logger == nil {
		logger = slog.Default()
	}
	level := slog.LevelError
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		class, level = classCanceled, slog.LevelDebug
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		class = classTimeout
	}
	attrs := []slog.Attr{slog.String("func", fn), slog.String("op", op), slog.String("class", class)}
	if status != 0 {
		attrs = append(attrs, slog.Int("status", status))
	}
	logger.LogAttrs(ctx, level, "orchestration backend call failed", attrs...)
}

// callError is a fixed error with the class and HTTP status of the call that failed, for the log alone.
type callError struct {
	err    error
	class  string
	status int
}

func (e *callError) Error() string { return e.err.Error() }
func (e *callError) Unwrap() error { return e.err }

// causeOf is the class and HTTP status of an error of the Kubernetes API client or the token reviewer.
func causeOf(err error) (string, int) {
	var call *callError
	switch {
	case errors.As(err, &call):
		return call.class, call.status
	case errors.Is(err, errNameConflict):
		return classConflict, 0
	}
	return transportClass(err), 0
}

func (h *filter) logCallError(ctx context.Context, fn, op string, err error) {
	class, status := causeOf(err)
	h.logFailure(ctx, fn, op, class, status)
}

// transportClass is the class of an error from sending a request or reading its reply.
func transportClass(err error) string {
	var tooLarge *http.MaxBytesError
	var timeout interface{ Timeout() bool }
	switch {
	case errors.Is(err, errTooBig), errors.As(err, &tooLarge):
		return classTooLarge
	case errors.Is(err, context.Canceled):
		return classCanceled
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return classTimeout
	}
	return classTransport
}

// exchange is what the transport saw fail in the controller call in progress; the SDK's errors do not keep it.
type exchange struct {
	mu     sync.Mutex
	class  string
	status int
}

func (e *exchange) note(class string, status int) {
	if e == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.class, e.status = class, status
}

// take returns what was noted and forgets it.
func (e *exchange) take() (string, int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	class, status := e.class, e.status
	e.class, e.status = "", 0
	return class, status
}

// cause is the class and status of a failed SDK call: what the transport saw, or else what the SDK made of
// the reply.
func (e *exchange) cause(err error) (string, int) {
	if class, status := e.take(); class != "" {
		return class, status
	}
	var rpc *jsonrpc.Error
	if errors.As(err, &rpc) {
		return classRPCError, 0
	}
	return classDecode, 0
}

// notingBody notes a failed read of a reply, such as one over the bound.
type notingBody struct {
	io.ReadCloser
	seen   *exchange
	status int
}

func (b *notingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF && b.status < http.StatusMultipleChoices {
		b.seen.note(transportClass(err), b.status)
	}
	return n, err
}

// controllerSession is one MCP session with the controller. It logs at most one failure.
type controllerSession struct {
	*mcp.ClientSession
	filter *filter
	seen   *exchange
	logged bool
}

func (s *controllerSession) report(ctx context.Context, fn, op, class string, status int) {
	if !s.logged {
		s.logged = true
		s.filter.logFailure(ctx, fn, op, class, status)
	}
}

// CallTool is the SDK's call, logging a call that gets no usable result.
func (s *controllerSession) CallTool(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	s.seen.take()
	result, err := s.ClientSession.CallTool(ctx, params)
	switch {
	case err != nil:
		class, status := s.seen.cause(err)
		s.report(ctx, "CallTool", params.Name, class, status)
	case result == nil || result.InputRequests != nil:
		s.report(ctx, "CallTool", params.Name, classRejected, 0)
	}
	return result, err
}

// reportResult logs a tool result that reaches the caller as a failure of the controller. A refusal the caller
// caused (not found, forbidden, invalid or already there) and a failed task's references are not one.
func (s *controllerSession) reportResult(ctx context.Context, op string, raw, mapped *mcp.CallToolResult) {
	if mapped.StructuredContent != nil {
		return
	}
	switch code, _ := mapped.Meta[kagentErrorCode].(string); code {
	case "not_found", "permission_denied", "invalid_argument", "already_exists":
	default:
		class := classRejected
		if raw != nil && raw.IsError {
			class = classToolError
		}
		s.report(ctx, "reportResult", op, class, 0)
	}
}

// decode reads a result of the recovery scan, logging one that does not read.
func (s *controllerSession) decode(ctx context.Context, op string, result *mcp.CallToolResult, dest any) bool {
	if decodeStructuredToolResult(result, dest) {
		return true
	}
	class := classDecode
	if result != nil && result.IsError {
		class = classToolError
	}
	s.report(ctx, "decode", op, class, 0)
	return false
}
