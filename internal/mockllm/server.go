// Package mockllm is a stdlib-only mock of the OpenAI-compatible and OpenRouter
// chat completions endpoints, of Anthropic's Messages route and of Bedrock's
// Anthropic Messages, Converse and ConverseStream routes.
// It exists so drydock can prove a request travelled agent -> gateway ->
// backend without calling a paid model.
package mockllm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
)

const (
	maxBodyBytes = 1 << 20
	viaHeader    = "X-Drydock-Via"
	viaValue     = "agentgateway"
	completionID = "chatcmpl-drydock-mock"
	createdAt    = 1700000000
	listedModel  = "mock"
	replyMarker  = "DRYDOCK-MOCK-OK model="
)

// Server is the mock LLM. Create it with New.
type Server struct {
	logger *slog.Logger
	stats  *counters
	// replies numbers the Messages replies.
	replies atomic.Uint64
}

// New returns a Server that logs to logger.
func New(logger *slog.Logger) *Server {
	return &Server{logger: logger, stats: newCounters()}
}

// Handler returns the HTTP handler for all routes.
func (s *Server) Handler() http.Handler {
	return s.logRequests(http.HandlerFunc(s.route))
}

type usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// chatFaultTypes are the error types of injected faults on the chat completions route.
var chatFaultTypes = map[int]string{
	http.StatusTooManyRequests:     "rate_limit_error",
	http.StatusInternalServerError: "server_error",
	http.StatusServiceUnavailable:  "server_error",
	statusOverloaded:               "server_error",
}

var mockUsage = usage{PromptTokens: 10, CompletionTokens: 8, TotalTokens: 18}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatRequest struct {
	Model          string            `json:"model"`
	Messages       []json.RawMessage `json:"messages"`
	Stream         bool              `json:"stream"`
	StreamOptions  *streamOptions    `json:"stream_options"`
	ResponseFormat *responseFormat   `json:"response_format"`
	// Tools stays raw so a malformed value cannot fail the whole request.
	Tools json.RawMessage `json:"tools"`
	// ReasoningEffort is nil for an absent key and for JSON null; any other
	// type fails the decode like a bad stream flag does.
	ReasoningEffort *string `json:"reasoning_effort"`
	// MaxTokens stays raw, so a value of another type is ignored, not refused.
	MaxTokens json.RawMessage `json:"max_tokens"`
	// body is the request as received, for a script's probes.
	body []byte
}

func (r *chatRequest) includeUsage() bool {
	return r.StreamOptions != nil && r.StreamOptions.IncludeUsage
}

func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	routes := map[string]struct {
		method  string
		handler http.HandlerFunc
	}{
		"/v1/chat/completions":  {http.MethodPost, s.handleChat},
		openRouterChatPath:      {http.MethodPost, s.handleOpenRouter},
		openRouterDecisionsPath: {http.MethodPost, s.handleOpenRouterDecisions},
		decisionsPath:           {http.MethodPost, s.handleDecisions},
		bedrockMessagesPath:     {http.MethodPost, s.handleBedrockMessages},
		messagesPath:            {http.MethodPost, s.handleMessages},
		"/v1/models":            {http.MethodGet, s.handleModels},
		"/healthz":              {http.MethodGet, s.handleHealth},
		"/stats":                {http.MethodGet, s.handleStats},
	}
	route, ok := routes[r.URL.Path]
	if model, stream, isConverse := parseConversePath(r.URL.EscapedPath()); isConverse {
		route.method, ok = http.MethodPost, true
		route.handler = func(w http.ResponseWriter, r *http.Request) { s.handleConverse(w, r, model, stream) }
	}
	if !ok {
		// The gateway appends a provider path to the base URL, so a request
		// that lands elsewhere under the prefix is evidence worth counting.
		if strings.HasPrefix(r.URL.Path, openRouterPrefix) {
			s.stats.recordOpenRouterOtherPath()
		}
		writeError(w, http.StatusNotFound, "unknown path "+r.URL.Path)
		return
	}
	if r.Method != route.method {
		w.Header().Set("Allow", route.method)
		writeError(w, http.StatusMethodNotAllowed, "method "+r.Method+" not allowed; use "+route.method)
		return
	}
	route.handler(w, r)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "ok")
}

func (s *Server) handleStats(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.stats.snapshot())
}

func (s *Server) handleModels(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data": []map[string]any{
			{"id": listedModel, "object": "model", "created": createdAt, "owned_by": "drydock"},
		},
	})
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	req, status, err := decodeChat(w, r)
	if err != nil {
		writeError(w, status, err.Error())
		return
	}
	s.stats.recordAPIKeys(req.Model, r.Header)
	// Only whether the header was the marker is counted, never its value.
	if len(r.Header.Values("Authorization")) > 0 {
		s.stats.recordAuthorization(req.Model, openRouterAuthorized(r.Header))
	}
	turn, err := nextScriptTurn(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	lastMsg := req.markerMessage(turn)
	content := replyMarker + req.Model
	if turn != nil && turn.call == nil {
		content = turn.content
	}
	var structuredSummary *StructuredOutputLast
	if req.ResponseFormat != nil {
		summary, prepared, err := prepareStructuredOutput(req, lastMsg)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		structuredSummary = &summary
		if prepared != "" {
			content = prepared
		}
	}
	s.stats.record(req.Model, r.Header.Get(viaHeader) == viaValue, req.Stream, structuredSummary)
	s.recordTools(req)
	s.stats.recordMaxTokens(req.Model, outputLimit(req.MaxTokens))
	if req.ReasoningEffort != nil {
		s.stats.recordReasoningEffort(req.Model, *req.ReasoningEffort)
	}
	faults := faultRoute{
		answerTypes: chatFaultTypes,
		refuse:      func(message string) { writeError(w, http.StatusBadRequest, message) },
		fail: func(status int, errType, message string) {
			writeJSON(w, status, map[string]any{"error": map[string]any{"message": message, "type": errType}})
		},
	}
	if req.Stream {
		faults.breakOff = func(_, _ string) { s.streamChat(w, req, content, true) }
	}
	if applyFault(w, r, lastMsg, faults) {
		return
	}
	if turn != nil && turn.call != nil {
		s.respondToolCall(w, req, turn)
		return
	}
	s.respondChat(w, req, content)
}

func (s *Server) respondChat(w http.ResponseWriter, req *chatRequest, content string) {
	if req.Stream {
		s.streamChat(w, req, content, false)
		return
	}
	writeCompletion(w, req.Model, map[string]any{"role": "assistant", "content": content}, "stop")
}

func writeCompletion(w http.ResponseWriter, model string, message map[string]any, finish string) {
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      completionID,
		"object":  "chat.completion",
		"created": createdAt,
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       message,
			"finish_reason": finish,
		}},
		"usage": mockUsage,
	})
}

func readBody(w http.ResponseWriter, r *http.Request) ([]byte, int, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, http.StatusRequestEntityTooLarge, fmt.Errorf("request body exceeds %d bytes", maxBodyBytes)
		}
		return nil, http.StatusBadRequest, errors.New("could not read request body")
	}
	return body, 0, nil
}

func decodeChat(w http.ResponseWriter, r *http.Request) (*chatRequest, int, error) {
	body, status, err := readBody(w, r)
	if err != nil {
		return nil, status, err
	}
	var req chatRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, http.StatusBadRequest, errors.New("request body is not valid JSON for a chat completion")
	}
	if len(req.Messages) == 0 {
		return nil, http.StatusBadRequest, errors.New("messages must be a non-empty array")
	}
	req.body = body
	return &req, 0, nil
}

// streamChat writes a text answer as server-sent events.
func (s *Server) streamChat(w http.ResponseWriter, req *chatRequest, content string, cut bool) {
	s.streamDelta(w, req, map[string]any{"content": content}, "stop", cut)
}

// streamDelta streams an answer whose content is in one delta. With cut set it breaks the connection after the
// first chunk, so the client has a 200 and part of an answer, and neither [DONE] nor the end of the body.
func (s *Server) streamDelta(w http.ResponseWriter, req *chatRequest, delta map[string]any, finishReason string, cut bool) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	chunk := func(delta map[string]any, finish any, u *usage, noChoices bool) map[string]any {
		c := map[string]any{
			"id":      completionID,
			"object":  "chat.completion.chunk",
			"created": createdAt,
			"model":   req.Model,
		}
		if noChoices {
			c["choices"] = []any{}
		} else {
			c["choices"] = []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}}
		}
		if u != nil {
			c["usage"] = u
		}
		return c
	}

	events := []map[string]any{
		chunk(map[string]any{"role": "assistant", "content": ""}, nil, nil, false),
		chunk(delta, nil, nil, false),
		chunk(map[string]any{}, finishReason, nil, false),
	}
	if req.includeUsage() {
		events = append(events, chunk(nil, nil, &mockUsage, true))
	}
	flusher, _ := w.(http.Flusher)
	for _, ev := range events {
		data, err := json.Marshal(ev)
		if err != nil {
			s.logger.Error("marshal stream chunk", "func", "streamDelta", "error", err)
			return
		}
		writeSSE(w, flusher, data)
		if cut {
			// net/http closes the connection without ending the body and logs nothing.
			panic(http.ErrAbortHandler)
		}
	}
	writeSSE(w, flusher, []byte("[DONE]"))
}

func writeSSE(w io.Writer, flusher http.Flusher, data []byte) {
	var buf bytes.Buffer
	buf.WriteString("data: ")
	buf.Write(data)
	buf.WriteString("\n\n")
	_, _ = w.Write(buf.Bytes())
	if flusher != nil {
		flusher.Flush()
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"message": message, "type": "invalid_request_error"},
	})
}

// statusRecorder captures the response status for logging and keeps Flush
// working for streaming responses.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// logRequests never logs request bodies. It logs in a defer, so an answer that was broken off is logged too.
func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			s.logger.Info("request",
				"func", "logRequests",
				"method", r.Method,
				"path", r.URL.Path,
				"status", rec.status,
				"via_header", strings.TrimSpace(r.Header.Get(viaHeader)) != "",
			)
		}()
		next.ServeHTTP(rec, r)
	})
}
