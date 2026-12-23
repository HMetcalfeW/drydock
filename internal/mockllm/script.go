package mockllm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// A script is a user message that makes the mock call tools, one per turn, and then report what the request
// held. The mock keeps no state: the conversation carries it.
const (
	scriptMarker       = "DRYDOCK-MOCK-SCRIPT"
	scriptCallIDPrefix = "drydock-mock-call-"
	maxScriptBytes     = 16 << 10
	maxScriptSteps     = 24
	maxScriptArgBytes  = 4 << 10
	maxScriptProbes    = 16

	roleSystem    = "system"
	roleUser      = "user"
	roleAssistant = "assistant"
	roleTool      = "tool"
)

var (
	scriptToolName = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
	scriptProbeID  = regexp.MustCompile(`^[a-z0-9-]{1,24}$`)
	// JSON holds each of these as itself or as a \u escape, which searchable writes out.
	scriptLiteral = regexp.MustCompile(`^[A-Za-z0-9 ._:=+-]{4,128}$`)
	asciiEscape   = regexp.MustCompile(`\\+(?:u005[cC]\\*)*u00[0-7][0-9a-fA-F]`)
)

// Fixed sentences: none of them echoes anything from the request.
var (
	errScriptForm = errors.New(scriptMarker + " must be the whole user message: `" + scriptMarker +
		` {"steps":[{"call":"<tool>","args":{}}],"probes":{"<id>":"<literal>"}}` + "`, within its bounds")
	errScriptTool       = errors.New(scriptMarker + ": a step calls a tool this request does not offer")
	errScriptResults    = errors.New(scriptMarker + ": more tool results than steps")
	errScriptStructured = errors.New(scriptMarker + " is not supported with structured output")
)

type script struct {
	Steps  []scriptStep      `json:"steps"`
	Probes map[string]string `json:"probes"`
}

type scriptStep struct {
	Call string          `json:"call"`
	Args json.RawMessage `json:"args"`
}

// scriptTurn is a script's answer to one request: the next call, or else the final reply.
type scriptTurn struct {
	call    *scriptStep
	callID  string
	content string
}

// parts splits what the turn streams in two, as a model does in more, so a client has to join it. Every reply
// starts with replyMarker and every argument object with a brace, so neither cut splits a character.
func (t scriptTurn) parts() []string {
	text, cut := t.content, len(replyMarker)
	if t.call != nil {
		text, cut = string(t.call.Args), 1
	}
	return []string{text[:cut], text[cut:]}
}

type chatMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// readMessage yields what it can of a message; the mock does not police the rest.
func readMessage(raw json.RawMessage) chatMessage {
	var m chatMessage
	_ = json.Unmarshal(raw, &m)
	return m
}

// scriptText returns the whole text of a user message (a string, or one text part), that text as the request
// encodes it, and whether any of the message's text holds the marker. Another shape has no whole text.
func scriptText(content json.RawMessage) (whole string, token json.RawMessage, marked bool) {
	var s string
	if json.Unmarshal(content, &s) == nil {
		return s, content, strings.Contains(s, scriptMarker)
	}
	var parts []struct {
		Type string          `json:"type"`
		Text json.RawMessage `json:"text"`
	}
	_ = json.Unmarshal(content, &parts)
	for _, p := range parts {
		var text string
		_ = json.Unmarshal(p.Text, &text)
		marked = marked || strings.Contains(text, scriptMarker)
		if len(parts) == 1 && p.Type == "text" {
			whole, token = text, p.Text
		}
	}
	return whole, token, marked
}

func parseScript(text string) (script, error) {
	text = strings.TrimSpace(text)
	rest, ok := strings.CutPrefix(text, scriptMarker)
	object := strings.TrimSpace(rest)
	// object == rest means no white space follows the marker.
	if !ok || object == rest || !strings.HasPrefix(object, "{") || len(text) > maxScriptBytes {
		return script{}, errScriptForm
	}
	dec := json.NewDecoder(strings.NewReader(object))
	dec.DisallowUnknownFields()
	var sc script
	if err := dec.Decode(&sc); err != nil {
		return script{}, errScriptForm
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return script{}, errScriptForm
	}
	if len(sc.Steps) > maxScriptSteps || len(sc.Probes) > maxScriptProbes {
		return script{}, errScriptForm
	}
	for _, step := range sc.Steps {
		if !scriptToolName.MatchString(step.Call) || len(step.Args) > maxScriptArgBytes ||
			!bytes.HasPrefix(step.Args, []byte("{")) {
			return script{}, errScriptForm
		}
	}
	for id, literal := range sc.Probes {
		if !scriptProbeID.MatchString(id) || !scriptLiteral.MatchString(literal) {
			return script{}, errScriptForm
		}
	}
	return sc, nil
}

// nextScriptTurn reads a script from the last user message only, never from a system, assistant or tool
// message: what an agent's tools read reaches the model as a tool message. It returns nil and no error when
// that message holds no script marker.
func nextScriptTurn(req *chatRequest) (*scriptTurn, error) {
	roles := make([]string, len(req.Messages))
	at := -1
	var content json.RawMessage
	for i, raw := range req.Messages {
		m := readMessage(raw)
		roles[i] = m.Role
		if m.Role == roleUser {
			at, content = i, m.Content
		}
	}
	if at < 0 {
		return nil, nil
	}
	text, token, marked := scriptText(content)
	if !marked {
		return nil, nil
	}
	sc, err := parseScript(text)
	if err != nil {
		return nil, err
	}
	if req.ResponseFormat != nil {
		return nil, errScriptStructured
	}
	offered, _ := toolNames(req.Tools)
	for _, step := range sc.Steps {
		if !slices.Contains(offered, step.Call) {
			return nil, errScriptTool
		}
	}
	done, total := 0, 0
	for i, role := range roles {
		if role != roleTool {
			continue
		}
		total++
		if i > at {
			done++
		}
	}
	switch {
	case done > len(sc.Steps):
		return nil, errScriptResults
	case done < len(sc.Steps):
		// Numbered over the whole conversation: the harness pairs a call with its result by ID, across turns.
		return &scriptTurn{call: &sc.Steps[done], callID: scriptCallIDPrefix + strconv.Itoa(total+1)}, nil
	}
	return &scriptTurn{content: scriptReport(req, sc, roles, at, token)}, nil
}

// scriptReport is the final reply. It holds counts, tool names, the caller's probe ids and region letters,
// never a literal, an argument or any message text.
func scriptReport(req *chatRequest, sc script, roles []string, at int, own json.RawMessage) string {
	names, other := reportedTools(req.Tools)
	stream := 0
	if req.Stream {
		stream = 1
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s%s script=done calls=%d stream=%d tools=%s tools_other=%d",
		replyMarker, req.Model, len(sc.Steps), stream, listOrDash(names), other)
	seenIn := probeSearch(req, roles, at, own)
	for _, id := range slices.Sorted(maps.Keys(sc.Probes)) {
		fmt.Fprintf(&b, " seen.%s=%s", id, listOrDash(seenIn([]byte(sc.Probes[id]))))
	}
	return b.String()
}

// reportedTools splits the request's tools into the names the report shows and the count of the rest: an entry
// with no name it can read or show, one past maxToolEntries, or a tools value that is not an array.
func reportedTools(raw json.RawMessage) (names []string, other int) {
	var entries []json.RawMessage
	if len(raw) > 0 && json.Unmarshal(raw, &entries) != nil {
		return nil, 1
	}
	for i, entry := range entries {
		var tool struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		_ = json.Unmarshal(entry, &tool)
		if i >= maxToolEntries || !scriptToolName.MatchString(tool.Function.Name) {
			other++
			continue
		}
		names = append(names, tool.Function.Name)
	}
	slices.Sort(names)
	return slices.Compact(names), other
}

// searchable is raw as sent, then raw with the \u escapes of ASCII characters written out, however a string
// inside a string wrote the backslash. A match in either counts: writing out can also erase one. The zero byte
// is in no literal, so the two halves do not join.
func searchable(raw []byte) []byte {
	written := asciiEscape.ReplaceAllFunc(raw, func(escape []byte) []byte {
		c, _ := strconv.ParseUint(string(escape[len(escape)-2:]), 16, 8)
		return []byte{byte(c)}
	})
	return slices.Concat(raw, []byte{0}, written)
}

// probeSearch returns a function that lists where a literal occurs in the request: s system messages, d the
// tools array, u user messages, a assistant messages, t<N> the Nth tool message, o anywhere else. o means the
// body holds more matches than those places and the script's own text (own) account for. No region at all
// means the literal is not in the request as contiguous text: encoded (base64) or split text is not found.
func probeSearch(req *chatRequest, roles []string, at int, own json.RawMessage) func(literal []byte) []string {
	body, tools, script := searchable(req.body), searchable(req.Tools), searchable(own)
	messages := make([][]byte, len(req.Messages))
	for i, raw := range req.Messages {
		messages[i] = searchable(raw)
	}
	return func(literal []byte) []string {
		inTools := bytes.Count(tools, literal)
		explained := bytes.Count(script, literal) + inTools
		found := map[string]bool{"tools": inTools > 0}
		var results []string
		n := 0
		for i, message := range messages {
			if roles[i] == roleTool {
				n++
			}
			matches := bytes.Count(message, literal)
			if i == at || matches == 0 {
				continue
			}
			switch roles[i] {
			case roleTool:
				results = append(results, "t"+strconv.Itoa(n))
			case roleSystem, roleUser, roleAssistant:
				found[roles[i]] = true
			default:
				continue
			}
			explained += matches
		}
		var regions []string
		for _, r := range []struct{ key, letter string }{
			{roleSystem, "s"}, {"tools", "d"}, {roleUser, "u"}, {roleAssistant, "a"},
		} {
			if found[r.key] {
				regions = append(regions, r.letter)
			}
		}
		regions = append(regions, results...)
		if bytes.Count(body, literal) > explained {
			regions = append(regions, "o")
		}
		return regions
	}
}

func listOrDash(items []string) string {
	if len(items) == 0 {
		return "-"
	}
	return strings.Join(items, ",")
}

// respondToolCall asks the client to run one tool, in the shape of an OpenAI chat completion.
func (s *Server) respondToolCall(w http.ResponseWriter, req *chatRequest, turn *scriptTurn) {
	call := map[string]any{
		"id":       turn.callID,
		"type":     "function",
		"function": map[string]any{"name": turn.call.Call, "arguments": string(turn.call.Args)},
	}
	if !req.Stream {
		writeCompletion(w, req.Model, map[string]any{"role": roleAssistant, "content": nil, "tool_calls": []any{call}}, "tool_calls")
		return
	}
	call["index"] = 0
	s.streamDelta(w, req, map[string]any{"tool_calls": []any{call}}, "tool_calls", false)
}
