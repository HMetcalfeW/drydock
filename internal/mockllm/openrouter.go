package mockllm

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
)

const (
	// openRouterPrefix is the base path the gateway is given for an OpenRouter
	// model; it appends the provider's own path to it.
	openRouterPrefix   = "/api/v1/"
	openRouterChatPath = openRouterPrefix + "chat/completions"
	// openRouterDecisionsPath is the decisions route behind the same prefix.
	openRouterDecisionsPath = openRouterPrefix + "decisions"
	// openRouterAuth is what the gateway sends when the Secret holds the
	// marker the CI fixture stores. It is a marker, not a credential.
	openRouterAuth = "Bearer drydock-mock-only"

	maxProviderBytes = 4096
	providerOversize = "oversize"
)

// openRouterForbidden are the body fields no caller may set through the
// gateway; the mock records which of them arrived, and how. Sorted.
var openRouterForbidden = [...]string{"models", "plugins", "preset", "route"}

// errPluginsNull is what OpenRouter answers to a body whose plugins key is
// JSON null: the gateway cannot remove a key it always writes, so a chart that
// neutralises plugins with null is refused by the real API and must be here.
var errPluginsNull = errors.New("plugins: Invalid input: expected array, received null")

// openRouterError is the error body OpenRouter itself sends, with its field
// order; writeError's body (a "type" key) is not what the real API returns.
type openRouterError struct {
	Error struct {
		Message string `json:"message"`
		Code    int    `json:"code"`
	} `json:"error"`
}

func openRouterAuthorized(h http.Header) bool {
	values := h.Values("Authorization")
	return len(values) == 1 && values[0] == openRouterAuth
}

// handleOpenRouter records what the gateway did to the body, never the prompt
// or a header value.
func (s *Server) handleOpenRouter(w http.ResponseWriter, r *http.Request) {
	if !openRouterAuthorized(r.Header) {
		s.rejectOpenRouter(w, false, http.StatusUnauthorized, "authorization is missing or is not the mock marker")
		return
	}
	body, status, err := readBody(w, r)
	if err != nil {
		s.rejectOpenRouter(w, true, status, err.Error())
		return
	}
	req, last, err := parseOpenRouter(body)
	if errors.Is(err, errPluginsNull) {
		s.rejectOpenRouterAsUpstream(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		s.rejectOpenRouter(w, true, http.StatusBadRequest, err.Error())
		return
	}
	s.stats.recordOpenRouter(req.Model, last)
	s.stats.recordAPIKeys(req.Model, r.Header)
	s.recordTools(req)
	s.stats.recordMaxTokens(req.Model, outputLimit(req.MaxTokens))
	s.respondChat(w, req, replyMarker+req.Model)
}

// rejectOpenRouter logs reason and sends it back, so callers must pass a fixed
// sentence, never request content.
func (s *Server) rejectOpenRouter(w http.ResponseWriter, authMatched bool, status int, reason string) {
	s.noteOpenRouterRejection(authMatched, status, reason)
	writeError(w, status, reason)
}

// rejectOpenRouterAsUpstream is rejectOpenRouter for a body the real API would
// refuse: counted the same way (the marker matched, the body did not), answered
// with OpenRouter's own error body.
func (s *Server) rejectOpenRouterAsUpstream(w http.ResponseWriter, status int, reason string) {
	s.rejectOpenRouterWithUpstreamBody(w, true, status, reason)
}

// rejectOpenRouterWithUpstreamBody counts the refusal like rejectOpenRouter and
// answers it with OpenRouter's own error body.
func (s *Server) rejectOpenRouterWithUpstreamBody(w http.ResponseWriter, authMatched bool, status int, reason string) {
	s.noteOpenRouterRejection(authMatched, status, reason)
	var body openRouterError
	body.Error.Message = reason
	body.Error.Code = status
	writeJSON(w, status, body)
}

func (s *Server) noteOpenRouterRejection(authMatched bool, status int, reason string) {
	s.stats.recordOpenRouterRejected(authMatched)
	s.logger.Warn("openrouter request rejected", "func", "rejectOpenRouter", "status", status, "reason", reason)
}

// parseOpenRouter reads the fields of a chat completion body the mock cares
// about. A body that is not a JSON object, has no messages or carries
// "plugins": null is an error; any other field is optional and a field of an
// unexpected type counts as absent, because the gateway's job is to rewrite
// them, not the mock's to police them.
func parseOpenRouter(body []byte) (*chatRequest, openRouterLast, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return nil, openRouterLast{}, errors.New("request body is not a JSON object")
	}
	if len(decodeField[[]json.RawMessage](fields, "messages")) == 0 {
		return nil, openRouterLast{}, errors.New("messages must be a non-empty array")
	}
	req := &chatRequest{
		Model:         decodeField[string](fields, "model"),
		Stream:        decodeField[bool](fields, "stream"),
		StreamOptions: decodeField[*streamOptions](fields, "stream_options"),
		Tools:         fields["tools"],
		MaxTokens:     fields["max_tokens"],
	}
	last, err := openRouterRecord(fields, req.Model)
	if err != nil {
		return nil, openRouterLast{}, err
	}
	last.Tools = len(decodeField[[]json.RawMessage](fields, "tools")) > 0
	last.Streamed = req.Stream
	last.ReasoningEffort = clampLabel(decodeField[string](fields, "reasoning_effort"))
	reasoning := decodeField[map[string]json.RawMessage](fields, "reasoning")
	last.Reasoning = clampLabel(decodeField[string](reasoning, "effort"))
	return req, last, nil
}

// openRouterRecord is what the mock keeps of any OpenRouter body, chat or
// decisions: the model, the routing object and which of the four forbidden
// fields arrived. "plugins": null is the only error.
func openRouterRecord(fields map[string]json.RawMessage, model string) (openRouterLast, error) {
	last := openRouterLast{
		Provider:         canonicalProvider(fields),
		Forbidden:        []string{},
		ForbiddenNeutral: []string{},
	}
	if len(model) <= maxModelNameLen {
		last.Model = model
	}
	for _, key := range openRouterForbidden {
		raw, present := fields[key]
		switch {
		case !present:
		case key == "plugins" && isJSONNull(raw):
			return openRouterLast{}, errPluginsNull
		case isNeutral(raw):
			last.ForbiddenNeutral = append(last.ForbiddenNeutral, key)
		default:
			last.Forbidden = append(last.Forbidden, key)
		}
	}
	return last, nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// isNeutral reports whether a value carries nothing to OpenRouter: JSON null
// or an empty array.
func isNeutral(raw json.RawMessage) bool {
	if isJSONNull(raw) {
		return true
	}
	var list []json.RawMessage
	return json.Unmarshal(raw, &list) == nil && list != nil && len(list) == 0
}

func decodeField[T any](fields map[string]json.RawMessage, key string) T {
	var v T
	dec := json.NewDecoder(bytes.NewReader(fields[key]))
	// UseNumber keeps numbers as written, so a re-marshalled value is not rounded.
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		var zero T
		return zero
	}
	return v
}

// canonicalProvider returns the routing object as the mock received it,
// re-marshalled so the key order the sender used does not matter: empty when
// the key is absent, providerOversize past maxProviderBytes.
func canonicalProvider(fields map[string]json.RawMessage) string {
	if _, present := fields["provider"]; !present {
		return ""
	}
	// A value the decoder produced always marshals, so the error is dropped.
	out, _ := json.Marshal(decodeField[any](fields, "provider"))
	if len(out) > maxProviderBytes {
		return providerOversize
	}
	return string(out)
}
