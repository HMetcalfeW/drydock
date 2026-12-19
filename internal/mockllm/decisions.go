package mockllm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

const (
	decisionsPath = "/v1/decisions"
	// refuseMarker in a question's instructions makes the mock answer that
	// question with a refusal, so the filter's refusal path can be exercised.
	refuseMarker = "DRYDOCK-MOCK-REFUSE"

	decisionProvider = "drydock-mock"
	decisionIDPrefix = "mock-decision-"

	maxQuestions     = 400
	minChoiceOptions = 2
	maxChoiceOptions = 255
	minScoreLevels   = 2
	maxScoreLevels   = 10
	maxNameShown     = 64

	noulProbability   = 0.64
	winnerProbability = 0.8
	topScoreLevel     = 0.9
)

var (
	errNotObject = errors.New("request body is not a JSON object")
	errNoModel   = errors.New("model must be a non-empty string")
	errNoState   = errors.New("state must be present")
	errNoAsk     = fmt.Errorf("questions must be an object with 1 to %d entries", maxQuestions)
)

// decisionQuestion is one validated entry of "questions".
type decisionQuestion struct {
	name    string
	kind    string
	refuse  bool
	options []string // choice: sorted keys; score: the levels as written
}

// decisionRequest is a validated decisions body. fields keeps the top-level
// keys so the OpenRouter route can record what the gateway left in place.
type decisionRequest struct {
	model     string
	stateText string
	questions []decisionQuestion
	fields    map[string]json.RawMessage
}

func shown(name string) string {
	if len(name) > maxNameShown {
		name = name[:maxNameShown] + "..."
	}
	return strconv.Quote(name)
}

// parseDecisions validates body against the OpenRouter decisions wire format.
func parseDecisions(body []byte) (*decisionRequest, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return nil, errNotObject
	}
	var model string
	if err := json.Unmarshal(fields["model"], &model); err != nil || model == "" {
		return nil, errNoModel
	}
	state, ok := fields["state"]
	if !ok || isJSONNull(state) {
		return nil, errNoState
	}
	var rawQuestions map[string]json.RawMessage
	if err := json.Unmarshal(fields["questions"], &rawQuestions); err != nil || len(rawQuestions) == 0 || len(rawQuestions) > maxQuestions {
		return nil, errNoAsk
	}
	req := &decisionRequest{model: model, stateText: stateText(state), fields: fields}
	names := make([]string, 0, len(rawQuestions))
	for name := range rawQuestions {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		q, err := parseQuestion(name, rawQuestions[name])
		if err != nil {
			return nil, err
		}
		req.questions = append(req.questions, q)
	}
	return req, nil
}

// stateText is the text a choice question looks for its options in: the state
// itself when it is a string, else its compact JSON encoding.
func stateText(state json.RawMessage) string {
	var text string
	if json.Unmarshal(state, &text) == nil {
		return text
	}
	var compact bytes.Buffer
	if json.Compact(&compact, state) != nil {
		return string(state)
	}
	return compact.String()
}

func parseQuestion(name string, raw json.RawMessage) (decisionQuestion, error) {
	var entry struct {
		Type         string          `json:"type"`
		Instructions json.RawMessage `json:"instructions"`
		Criteria     json.RawMessage `json:"criteria"`
	}
	if err := json.Unmarshal(raw, &entry); err != nil || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return decisionQuestion{}, fmt.Errorf("question %s must be an object", shown(name))
	}
	q := decisionQuestion{name: name, kind: entry.Type}
	var instructions string
	if json.Unmarshal(entry.Instructions, &instructions) == nil {
		q.refuse = strings.Contains(instructions, refuseMarker)
	}
	switch entry.Type {
	case "noul":
	case "choice":
		var criteria map[string]json.RawMessage
		if err := json.Unmarshal(entry.Criteria, &criteria); err != nil || len(criteria) < minChoiceOptions || len(criteria) > maxChoiceOptions {
			return q, fmt.Errorf("question %s: choice criteria must be an object with %d to %d keys", shown(name), minChoiceOptions, maxChoiceOptions)
		}
		for key := range criteria {
			q.options = append(q.options, key)
		}
		sort.Strings(q.options)
	case "score":
		var levels []string
		if err := json.Unmarshal(entry.Criteria, &levels); err != nil || len(levels) < minScoreLevels || len(levels) > maxScoreLevels {
			return q, fmt.Errorf("question %s: score criteria must be an array of %d to %d strings", shown(name), minScoreLevels, maxScoreLevels)
		}
		q.options = levels
	default:
		return q, fmt.Errorf("question %s: type must be noul, choice or score", shown(name))
	}
	return q, nil
}

func round6(v float64) float64 { return math.Round(v*1e6) / 1e6 }

type decisionAnswer struct {
	Type          string             `json:"type"`
	Noul          *float64           `json:"noul,omitempty"`
	Choice        string             `json:"choice,omitempty"`
	Score         *float64           `json:"score,omitempty"`
	Confidence    *float64           `json:"confidence,omitempty"`
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
}

// answer is the deterministic reply for one question.
func (q decisionQuestion) answer(state string) decisionAnswer {
	if q.refuse {
		return decisionAnswer{Type: "refusal"}
	}
	switch q.kind {
	case "noul":
		v := noulProbability
		return decisionAnswer{Type: "noul", Noul: &v, Confidence: &v}
	case "choice":
		return choiceAnswer(q.options, state)
	}
	return scoreAnswer(q.options)
}

// choiceAnswer picks the first sorted option the state mentions, else the first
// sorted option; the winner gets 0.8 and the rest share 0.2.
func choiceAnswer(options []string, state string) decisionAnswer {
	winner := options[0]
	for _, opt := range options {
		if strings.Contains(state, opt) {
			winner = opt
			break
		}
	}
	rest := round6((1 - winnerProbability) / float64(len(options)-1))
	probs := make(map[string]float64, len(options))
	for _, opt := range options {
		probs[opt] = rest
	}
	probs[winner] = winnerProbability
	conf := winnerProbability
	return decisionAnswer{Type: "choice", Choice: winner, Confidence: &conf, Probabilities: probs}
}

// scoreAnswer puts 0.9 on the last level and shares 0.1 among the others.
func scoreAnswer(levels []string) decisionAnswer {
	n := len(levels)
	rest := (1 - topScoreLevel) / float64(n-1)
	probs := make(map[string]float64, n)
	expected := 0.0
	for i := range levels {
		p := rest
		if i == n-1 {
			p = topScoreLevel
		}
		probs[strconv.Itoa(i)] = round6(p)
		expected += float64(i) * p
	}
	score, conf := round6(expected), topScoreLevel
	return decisionAnswer{Type: "score", Score: &score, Confidence: &conf, Probabilities: probs}
}

type decisionUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	TotalTokens  int `json:"total_tokens"`
}

// respondDecisions answers every question of a validated request.
func (s *Server) respondDecisions(w http.ResponseWriter, req *decisionRequest) {
	answers := make(map[string]decisionAnswer, len(req.questions))
	for _, q := range req.questions {
		answers[q.name] = q.answer(req.stateText)
	}
	in := max(len(req.stateText)/4, 1)
	writeJSON(w, http.StatusOK, map[string]any{
		"id":       decisionIDPrefix + strconv.Itoa(s.stats.nextDecisionSeq()),
		"model":    req.model,
		"provider": decisionProvider,
		"answers":  answers,
		"usage":    decisionUsage{InputTokens: in, TotalTokens: in},
	})
}

// writeDecisionError sends OpenRouter's own error body.
func writeDecisionError(w http.ResponseWriter, status int, reason string) {
	var body openRouterError
	body.Error.Message = reason
	body.Error.Code = status
	writeJSON(w, status, body)
}

// readDecisions reads and validates a decisions body; the status is the one to
// answer with when it is rejected.
func readDecisions(w http.ResponseWriter, r *http.Request) (*decisionRequest, int, error) {
	body, status, err := readBody(w, r)
	if err != nil {
		return nil, status, err
	}
	req, err := parseDecisions(body)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	return req, 0, nil
}

// handleDecisions serves POST /v1/decisions, with no authorization check.
func (s *Server) handleDecisions(w http.ResponseWriter, r *http.Request) {
	req, status, err := readDecisions(w, r)
	if err != nil {
		s.stats.recordDecisionRejected()
		s.logger.Warn("decisions request rejected", "func", "handleDecisions", "status", status, "reason", err.Error())
		writeDecisionError(w, status, err.Error())
		return
	}
	s.stats.recordDecision(req.model, r.Header.Get(viaHeader) == viaValue)
	s.respondDecisions(w, req)
}

// handleOpenRouterDecisions serves POST /api/v1/decisions behind the same
// authorization and recording as the OpenRouter chat route.
func (s *Server) handleOpenRouterDecisions(w http.ResponseWriter, r *http.Request) {
	if !openRouterAuthorized(r.Header) {
		s.rejectOpenRouterWithUpstreamBody(w, false, http.StatusUnauthorized, "authorization is missing or is not the mock marker")
		return
	}
	req, status, err := readDecisions(w, r)
	if err != nil {
		s.rejectOpenRouterWithUpstreamBody(w, true, status, err.Error())
		return
	}
	last, err := openRouterRecord(req.fields, req.model)
	if err != nil {
		s.rejectOpenRouterWithUpstreamBody(w, true, http.StatusBadRequest, err.Error())
		return
	}
	s.stats.recordOpenRouterDecision(req.model, last)
	s.respondDecisions(w, req)
}
