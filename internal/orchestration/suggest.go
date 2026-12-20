package orchestration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxSuggestTask       = 16384
	maxAgentDescriptions = 31
	maxDescriptionChars  = 256
	maxDecisionsReply    = 64 << 10
	decisionsTimeout     = 20 * time.Second
	decisionsPort        = "8081"
	decisionsPath        = "/v1/decisions"
	decisionsHostSuffix  = ".svc.cluster.local"
	decisionsKey         = "agent"
	decisionsInstruction = "Choose the single agent best suited to carry out the task described in the state. " +
		"Answer with exactly one of the agent keys."
)

var (
	errDecisionsDeclined = errors.New("the decision model declined to choose")
	errDecisionsRequest  = errors.New("decision model request failed")
	errDecisionsReply    = errors.New("decision model returned an invalid response")
	errDecisionsChoice   = errors.New("the decision model chose an agent that is not admitted")
	errNoAgents          = errors.New("no agents are admitted at this endpoint")
)

// decisions is the optional, advisory decision-model client behind suggest_agent. It holds no caller
// credential: its requests carry no Authorization header.
type decisions struct {
	model  string
	url    string
	client *http.Client
}

type suggestInput struct {
	Task string `json:"task" jsonschema:"What the caller wants done, 1 to 16384 bytes."`
}

type suggestedAgent struct {
	Name        string  `json:"name"`
	Probability float64 `json:"probability"`
}

type suggestOutput struct {
	Advisory   bool             `json:"advisory"`
	Source     string           `json:"source"`
	Model      string           `json:"model,omitempty"`
	Suggested  string           `json:"suggested"`
	Confidence *float64         `json:"confidence,omitempty"`
	Agents     []suggestedAgent `json:"agents,omitempty"`
}

type decisionsQuestion struct {
	Type         string            `json:"type"`
	Instructions string            `json:"instructions"`
	Criteria     map[string]string `json:"criteria"`
}

type decisionsRequest struct {
	Model     string                       `json:"model"`
	State     string                       `json:"state"`
	Questions map[string]decisionsQuestion `json:"questions"`
}

type decisionsAnswer struct {
	Type          string             `json:"type"`
	Choice        string             `json:"choice"`
	Confidence    *float64           `json:"confidence"`
	Probabilities map[string]float64 `json:"probabilities"`
}

type decisionsReply struct {
	Answers map[string]decisionsAnswer `json:"answers"`
}

// newDecisions validates the two settings, which are set together or not at all, and returns nil when
// neither is set.
func newDecisions(model, rawURL string) (*decisions, error) {
	if model == "" && rawURL == "" {
		return nil, nil
	}
	if model == "" || rawURL == "" {
		return nil, errors.New("the decisions model and URL must be set together")
	}
	if len(model) > 63 || !dnsLabel.MatchString(model) {
		return nil, errors.New("the decisions model is not a DNS label")
	}
	if err := checkDecisionsURL(rawURL); err != nil {
		return nil, err
	}
	return &decisions{model: model, url: rawURL, client: newDecisionsClient(decisionsTimeout)}, nil
}

// closeIdleConnections is safe on a nil receiver, which is what a filter with no decision model holds.
func (d *decisions) closeIdleConnections() {
	if d == nil {
		return
	}
	d.client.CloseIdleConnections()
}

// CloseIdleConnections closes the idle connections of the decisions client and of the commit checker, the
// transports New creates itself. It is safe with no decision model configured and safe to call more than once; the
// caller still closes the controller client it passed to New.
func (h *filter) CloseIdleConnections() {
	h.decisions.closeIdleConnections()
	if h.runs != nil {
		h.runs.closeIdleConnections()
	}
}

// checkDescriptions validates the optional per-agent descriptions the decision model sees. Only an
// allowed agent may have one, so a description for any other agent can never be sent.
func checkDescriptions(descriptions map[string]string, agents map[string]bool) (map[string]string, error) {
	if len(descriptions) > maxAgentDescriptions {
		return nil, errors.New("too many agent descriptions")
	}
	for name, description := range descriptions {
		if !agents[name] {
			return nil, fmt.Errorf("an agent description names %q, which is not an allowed agent", name)
		}
		// Count code points, as the chart schema's maxLength does, so a description the chart accepted is never refused here.
		chars := utf8.RuneCountInString(description)
		if !utf8.ValidString(description) || chars < 1 || chars > maxDescriptionChars ||
			strings.ContainsFunc(description, unicode.IsControl) {
			return nil, fmt.Errorf("the description of agent %q must be 1 to 256 characters of UTF-8 with no control characters", name)
		}
	}
	return maps.Clone(descriptions), nil
}

func checkDecisionsURL(raw string) error {
	invalid := errors.New("the decisions URL must be http://<service>.<namespace>.svc.cluster.local:8081/v1/decisions")
	u, err := url.Parse(raw)
	if err != nil || strings.ContainsAny(raw, "?#") || u.Scheme != "http" || u.User != nil || u.Opaque != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Path != decisionsPath || u.RawPath != "" ||
		u.Port() != decisionsPort {
		return invalid
	}
	host := u.Hostname()
	if !strings.HasSuffix(host, decisionsHostSuffix) || len(host) == len(decisionsHostSuffix) || !validDNSName(host) {
		return invalid
	}
	return nil
}

// newDecisionsClient never shares a transport, cookie jar or credential with the controller client, and
// never follows a redirect or a proxy.
func newDecisionsClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext:            (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			MaxIdleConns:           4,
			IdleConnTimeout:        30 * time.Second,
			MaxResponseHeaderBytes: 32 << 10,
			DisableCompression:     true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (h *filter) addSuggestTool(server *mcp.Server, annotations *mcp.ToolAnnotations) {
	if h.decisions == nil {
		return
	}
	mcp.AddTool(server, &mcp.Tool{
		Name: "suggest_agent",
		Description: "Advisory only: ask a decision model which admitted agent best fits a task. It never prepares or " +
			"invokes anything; to act on the suggestion the client must still use prepare_invoke and invoke_agent, with approval.",
		Annotations: annotations,
	}, h.suggestAgent)
}

func (h *filter) suggestAgent(ctx context.Context, _ *mcp.CallToolRequest, input suggestInput) (*mcp.CallToolResult, *suggestOutput, error) {
	callCtx, cancel := deriveCallContext(ctx)
	defer cancel()
	if callCtx.Err() != nil {
		return nil, nil, errBackend
	}
	if _, ok := callerIdentity(callCtx); !ok {
		return nil, nil, errBackend
	}
	if strings.TrimSpace(input.Task) == "" || len(input.Task) > maxSuggestTask {
		return toolFailure(errMCPParams, "invalid_argument"), nil, nil
	}
	names := make([]string, 0, len(h.agents))
	for name := range h.agents {
		names = append(names, name)
	}
	slices.Sort(names)
	switch len(names) {
	case 0:
		return toolFailure(errNoAgents, ""), nil, nil
	case 1:
		one := 1.0
		return nil, &suggestOutput{
			Advisory: true, Source: "only-allowed-agent", Suggested: names[0], Confidence: &one,
			Agents: []suggestedAgent{{Name: names[0], Probability: 1}},
		}, nil
	}
	out, err := h.decisions.choose(callCtx, input.Task, names, h.descriptions)
	if err != nil {
		if callCtx.Err() != nil {
			return nil, nil, errBackend
		}
		return toolFailure(err, ""), nil, nil
	}
	return nil, out, nil
}

func (d *decisions) choose(ctx context.Context, task string, names []string, descriptions map[string]string) (*suggestOutput, error) {
	criteria := make(map[string]string, len(names))
	for _, name := range names {
		criteria[name] = name
		if description := descriptions[name]; description != "" {
			criteria[name] = description
		}
	}
	body, err := json.Marshal(decisionsRequest{Model: d.model, State: task, Questions: map[string]decisionsQuestion{
		decisionsKey: {Type: "choice", Instructions: decisionsInstruction, Criteria: criteria},
	}})
	if err != nil {
		return nil, errDecisionsRequest
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.url, bytes.NewReader(body))
	if err != nil {
		return nil, errDecisionsRequest
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, errDecisionsRequest
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("decision model returned HTTP %d", resp.StatusCode)
	}
	data, err := readBounded(resp.Body, maxDecisionsReply)
	if err != nil {
		return nil, errDecisionsReply
	}
	var reply decisionsReply
	if json.Unmarshal(data, &reply) != nil {
		return nil, errDecisionsReply
	}
	return d.result(reply.Answers[decisionsKey], names)
}

func (d *decisions) result(answer decisionsAnswer, names []string) (*suggestOutput, error) {
	switch answer.Type {
	case "refusal":
		return nil, errDecisionsDeclined
	case "choice":
	default:
		return nil, errDecisionsReply
	}
	if !slices.Contains(names, answer.Choice) {
		return nil, errDecisionsChoice
	}
	if !unit(answer.Confidence) {
		return nil, errDecisionsReply
	}
	out := &suggestOutput{Advisory: true, Source: "decision-model", Model: d.model, Suggested: answer.Choice, Confidence: answer.Confidence}
	for name, probability := range answer.Probabilities {
		if !slices.Contains(names, name) {
			continue
		}
		if math.IsNaN(probability) || probability < 0 || probability > 1 {
			return nil, errDecisionsReply
		}
		out.Agents = append(out.Agents, suggestedAgent{Name: name, Probability: probability})
	}
	slices.SortFunc(out.Agents, func(a, b suggestedAgent) int {
		if a.Probability != b.Probability {
			if a.Probability > b.Probability {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, nil
}

// unit reports whether an optional number is absent or within [0, 1].
func unit(v *float64) bool { return v == nil || !math.IsNaN(*v) && *v >= 0 && *v <= 1 }

// routingThreshold is the confidence a decision-model choice must reach before prepare_invoke acts on it. It is
// a constant, not a chart value: nothing needs another number yet, and the live check on the decision model is
// where it gets calibrated.
const routingThreshold = 0.7

// sourceOnlyCandidate is the routing source when exactly one agent could be chosen, so no model was asked.
const sourceOnlyCandidate = "only-candidate"

var (
	errRoutingTooLong = errors.New("the request is too long to route to an agent; name the agent in agent")
	errNoRouting      = errors.New("name the agent in agent: this gateway has no decision model to choose one")
	errNoWorkspaceFit = errors.New("no agent takes a workspace")
)

// routingCandidate is one agent the filter offered the decision model, with the probability it gave it.
type routingCandidate struct {
	Name        string   `json:"name"`
	Probability *float64 `json:"probability,omitempty"`
}

// routingReceipt is what a receipt shows of a choice the filter made: who chose, with what confidence, and from
// which agents. The caller never sends it back; invoke_agent runs the agent the receipt names, and the message
// ID binds that agent.
type routingReceipt struct {
	Source     string             `json:"source"`
	Model      string             `json:"model,omitempty"`
	Confidence float64            `json:"confidence"`
	Candidates []routingCandidate `json:"candidates"`
}

// routingUndecided is the failure for every way a choice does not come out: below the threshold, a refusal, a
// failed or malformed model call, an agent outside the candidates. Nothing was sent and no message ID was minted.
// The text holds the operator's own agent names and nothing the model or the network said.
func routingUndecided(candidates []string) *mcp.CallToolResult {
	return toolFailure(fmt.Errorf("could not choose an agent for this request with enough confidence; nothing was sent "+
		"and no message_id was minted. Name one of %s in agent and call prepare_invoke again", strings.Join(candidates, ", ")),
		"routing_undecided")
}

// routingCandidates are the agents prepare_invoke may choose from: the allowed agents, or with a workspace the
// allowed agents the release declares, because only those take one. The list is sorted.
func (h *filter) routingCandidates(withWorkspace bool) []string {
	var names []string
	if withWorkspace {
		if h.runs == nil {
			return nil
		}
		names = slices.Collect(maps.Keys(h.definitions))
	} else {
		names = slices.Collect(maps.Keys(h.agents))
	}
	slices.Sort(names)
	return names
}

// routeAgent picks the agent for a fresh prepare_invoke that named none. It never sends anything. A non-nil
// failure is the whole answer; the caller must still check its own context, since a cancelled call ends here as
// routing_undecided.
func (h *filter) routeAgent(ctx context.Context, input prepareInvokeInput) (agentRef, *routingReceipt, *mcp.CallToolResult) {
	if h.decisions == nil {
		return agentRef{}, nil, toolFailure(errNoRouting, "invalid_argument")
	}
	if input.Workspace != nil {
		// A bad workspace is refused before any model call.
		if h.runs == nil {
			return agentRef{}, nil, toolFailure(errNoWorkspaceFit, "permission_denied")
		}
		if _, _, err := input.Workspace.validate(); err != nil {
			return agentRef{}, nil, toolFailure(err, "invalid_argument")
		}
	}
	candidates := h.routingCandidates(input.Workspace != nil)
	switch len(candidates) {
	case 0:
		return agentRef{}, nil, toolFailure(errNoWorkspaceFit, "permission_denied")
	case 1:
		one := 1.0
		return agentRef{Namespace: agentNamespace, Name: candidates[0]}, &routingReceipt{
			Source: sourceOnlyCandidate, Confidence: one, Candidates: []routingCandidate{{Name: candidates[0], Probability: &one}},
		}, nil
	}
	if len(input.Message) > maxSuggestTask {
		return agentRef{}, nil, toolFailure(errRoutingTooLong, "invalid_argument")
	}
	out, err := h.decisions.choose(ctx, input.Message, candidates, h.descriptions)
	if err != nil || out.Confidence == nil || *out.Confidence < routingThreshold || !slices.Contains(candidates, out.Suggested) {
		return agentRef{}, nil, routingUndecided(candidates)
	}
	return agentRef{Namespace: agentNamespace, Name: out.Suggested}, &routingReceipt{
		Source: out.Source, Model: out.Model, Confidence: *out.Confidence, Candidates: scoredCandidates(out.Agents, candidates),
	}, nil
}

// scoredCandidates lists every candidate, those the model gave a probability first (highest first), then the
// rest by name.
func scoredCandidates(scored []suggestedAgent, candidates []string) []routingCandidate {
	out := make([]routingCandidate, 0, len(candidates))
	seen := make(map[string]bool, len(scored))
	for _, s := range scored {
		out = append(out, routingCandidate{Name: s.Name, Probability: &s.Probability})
		seen[s.Name] = true
	}
	for _, name := range candidates {
		if !seen[name] {
			out = append(out, routingCandidate{Name: name})
		}
	}
	return out
}
