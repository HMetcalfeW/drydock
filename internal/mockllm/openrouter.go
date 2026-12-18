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
	// openRouterAuth is what the gateway sends when the Secret holds the
	// marker the CI fixture stores. It is a marker, not a credential.
	openRouterAuth = "Bearer drydock-mock-only"

	maxProviderBytes = 4096
	providerOversize = "oversize"
)

// openRouterForbidden are the body fields no caller may set through the
// gateway; the mock records which of them arrived, and how. Sorted.
var openRouterForbidden = [...]string{"models", "plugins", "preset", "route"}

// openRouterAuthorized reports whether the request carried exactly one
// Authorization header and that header is the marker.
func openRouterAuthorized(h http.Header) bool {
	values := h.Values("Authorization")
	return len(values) == 1 && values[0] == openRouterAuth
}

// handleOpenRouter serves POST /api/v1/chat/completions. It keeps what the
// gateway did to the body (the model, the routing object, the four fields it
// must neutralise) and nothing of the prompt or the headers.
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
	if err != nil {
		s.rejectOpenRouter(w, true, http.StatusBadRequest, err.Error())
		return
	}
	s.stats.recordOpenRouter(req.Model, last)
	s.respondChat(w, req, replyMarker+req.Model)
}

// rejectOpenRouter counts the refusal and answers it. The reason is a fixed
// sentence, so it is safe to log and to send.
func (s *Server) rejectOpenRouter(w http.ResponseWriter, authMatched bool, status int, reason string) {
	s.stats.recordOpenRouterRejected(authMatched)
	s.logger.Warn("openrouter request rejected", "func", "rejectOpenRouter", "status", status, "reason", reason)
	writeError(w, status, reason)
}

// parseOpenRouter reads the fields of a chat completion body the mock cares
// about. Only a body that is not a JSON object or has no messages is an
// error; any other field is optional and a field of an unexpected type counts
// as absent, because the gateway's job is to rewrite them, not the mock's to
// police them.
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
	}
	last := openRouterLast{
		Provider:      canonicalProvider(fields),
		Forbidden:     []string{},
		ForbiddenNull: []string{},
		Tools:         len(decodeField[[]json.RawMessage](fields, "tools")) > 0,
		Streamed:      req.Stream,
	}
	if len(req.Model) <= maxModelNameLen {
		last.Model = req.Model
	}
	for _, key := range openRouterForbidden {
		raw, present := fields[key]
		switch {
		case !present:
		case bytes.Equal(bytes.TrimSpace(raw), []byte("null")):
			last.ForbiddenNull = append(last.ForbiddenNull, key)
		default:
			last.Forbidden = append(last.Forbidden, key)
		}
	}
	return req, last, nil
}

// decodeField returns fields[key] decoded as T, or T's zero value when the key
// is absent or holds another type. Numbers stay as written (json.Number) so a
// value that is re-marshalled is not rounded.
func decodeField[T any](fields map[string]json.RawMessage, key string) T {
	var v T
	dec := json.NewDecoder(bytes.NewReader(fields[key]))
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
