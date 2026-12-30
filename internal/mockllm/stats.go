package mockllm

import (
	"maps"
	"sync"
)

const (
	// maxModelNameLen and maxTrackedModels bound the per-model map so a client
	// cannot grow the mock's memory by sending arbitrary model names.
	maxModelNameLen  = 128
	maxTrackedModels = 64
	otherModelBucket = "other"
)

// Stats is the JSON served at GET /stats.
type Stats struct {
	ChatCompletions int `json:"chat_completions"`
	// Messages counts the accepted calls to Anthropic's own route, POST /v1/messages. Those calls and the chat
	// completions share ViaGateway, Streamed and Models. It is absent until the first one.
	Messages   int            `json:"messages,omitempty"`
	ViaGateway int            `json:"via_gateway"`
	Streamed   int            `json:"streamed"`
	Models     map[string]int `json:"models"`
	// APIKeyHeaders counts, per requested model name, the x-api-key headers of the model calls, by class
	// (see api_key.go). It is always present.
	APIKeyHeaders map[string]APIKeyCounts `json:"api_key_headers"`
	// Bedrock is absent until the first request to the Bedrock route, so the
	// OpenAI-route document is unchanged.
	Bedrock *BedrockStats `json:"bedrock,omitempty"`
	// Openrouter is absent until the first request to the OpenRouter route or
	// to another path under its prefix, for the same reason.
	Openrouter *OpenRouterStats `json:"openrouter,omitempty"`
	// Decisions counts POST /v1/decisions and is absent until its first hit.
	Decisions *DecisionStats `json:"decisions,omitempty"`
	// StructuredOutput is absent until the first chat completion carrying
	// response_format, so plain chat completion snapshots are unchanged.
	StructuredOutput *StructuredOutputStats `json:"structured_output,omitempty"`
	// Tools counts, per function name, the requests (on the OpenAI, OpenRouter and
	// Anthropic routes) whose tools array offered it. It is absent until the
	// first request that carried a tool.
	Tools map[string]int `json:"tools,omitempty"`
	// MaxTokens is, per model, the output limit of its most recent accepted
	// request (see max_tokens.go). It is absent while no model has one.
	MaxTokens map[string]int `json:"max_tokens,omitempty"`
	// ReasoningEffort is absent until the first chat completion whose body
	// carries a string reasoning_effort.
	ReasoningEffort *ReasoningEffortStats `json:"reasoning_effort,omitempty"`
	// Authorization counts, per requested model name, the chat completions that
	// carried an Authorization header. It is absent until the first one.
	Authorization map[string]AuthorizationCounts `json:"authorization,omitempty"`
}

// AuthorizationCounts says how often the header was exactly the marker the CI
// fixture stores and how often it was anything else. It never holds a value.
type AuthorizationCounts struct {
	Marker int `json:"marker"`
	Other  int `json:"other"`
}

// StructuredOutputStats counts chat completion requests carrying
// response_format and records bounded metadata from the most recent one.
type StructuredOutputStats struct {
	Requests int                   `json:"requests"`
	Last     *StructuredOutputLast `json:"last,omitempty"`
}

// StructuredOutputLast describes the most recent response_format metadata
// without storing prompts or raw schema bytes.
type StructuredOutputLast struct {
	Type         string `json:"type"`
	Name         string `json:"name,omitempty"`
	Strict       *bool  `json:"strict,omitempty"`
	SchemaSHA256 string `json:"schema_sha256,omitempty"`
}

// DecisionStats counts the unauthenticated decisions route. Rejected requests
// (a body that failed validation) are not in Requests.
type DecisionStats struct {
	Requests   int            `json:"requests"`
	ViaGateway int            `json:"via_gateway"`
	Rejected   int            `json:"rejected"`
	Models     map[string]int `json:"models"`
}

// BedrockStats counts the Bedrock-native routes apart from the chat completions
// counters. Messages is the Anthropic Messages route; Converse is Converse and
// ConverseStream, and is absent until the first one. Streamed, Models and Last
// cover both. Rejected requests (a credential, signature or model the mock
// refused) are in neither. Rejections counts them by AWS error type and is
// absent until the first one.
type BedrockStats struct {
	Messages   int            `json:"messages"`
	Converse   int            `json:"converse,omitempty"`
	Streamed   int            `json:"streamed"`
	Rejected   int            `json:"rejected"`
	Rejections map[string]int `json:"rejections,omitempty"`
	Models     map[string]int `json:"models"`
	Last       *bedrockLast   `json:"last,omitempty"`
}

// bedrockLast describes the most recent accepted Bedrock request. It holds
// the credential scope and hashes only, never a credential value; an empty
// hash means the request carried no such value. It never holds message content.
type bedrockLast struct {
	Region             string `json:"region"`
	Service            string `json:"service"`
	AccessKeySHA256    string `json:"access_key_sha256"`
	SessionTokenSHA256 string `json:"session_token_sha256"`
	// Thinking is the body's thinking.type and Effort its output_config.effort,
	// both clamped; BudgetTokens says thinking.budget_tokens arrived. All three
	// are left out when not sent.
	Thinking     string `json:"thinking,omitempty"`
	Effort       string `json:"effort,omitempty"`
	BudgetTokens bool   `json:"budget_tokens,omitempty"`
}

// OpenRouterStats counts the OpenRouter-compatible chat route apart from the
// other routes. Arrivals is Rejected + JSON + Streamed + Decisions: a request
// is counted once, with its outcome. OtherPaths counts requests to any other path under
// the same prefix and is not part of that sum.
type OpenRouterStats struct {
	Arrivals int `json:"arrivals"`
	Rejected int `json:"rejected"`
	JSON     int `json:"json"`
	Streamed int `json:"streamed"`
	// Decisions counts accepted POST /api/v1/decisions requests; it is left out
	// until the first one so the chat-only document is unchanged.
	Decisions int `json:"decisions,omitempty"`
	// OtherPaths is the gateway appending a path the mock does not serve.
	OtherPaths int            `json:"other_paths"`
	Models     map[string]int `json:"models"`
	// AuthMatched is whether the most recent arrival carried the marker.
	AuthMatched bool            `json:"auth_matched"`
	Last        *openRouterLast `json:"last,omitempty"`
}

// openRouterLast describes the most recent accepted OpenRouter request: which
// body fields the gateway left in place, never a header value or any message
// content. Forbidden and ForbiddenNeutral are always arrays: the first names
// the keys that arrived with a value, the second those that arrived as JSON
// null or an empty array.
type openRouterLast struct {
	Model            string   `json:"model"`
	Provider         string   `json:"provider"`
	Forbidden        []string `json:"forbidden"`
	ForbiddenNeutral []string `json:"forbidden_neutral"`
	Tools            bool     `json:"tools"`
	Streamed         bool     `json:"streamed"`
	// ReasoningEffort is the body's string reasoning_effort, clamped; empty
	// (and left out) when absent or not a string.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	// Reasoning is the string effort of the body's reasoning object, clamped;
	// empty (and left out) when absent or when either is not of that shape.
	Reasoning string `json:"reasoning,omitempty"`
}

// Every counters method is safe for concurrent use.
type counters struct {
	mu       sync.Mutex
	total    int
	messages int
	via      int
	stream   int
	models   map[string]int
	other    int

	bedrock    bedrockCounters
	openrouter openRouterCounters
	decisions  decisionCounters
	structured structuredOutputCounters
	tools      toolCounters
	effort     reasoningEffortCounters
	auth       authorizationCounters
	apiKeys    apiKeyCounters
	maxTokens  map[string]int
}

// authorizationCounters is bounded like the model maps: overflow collects the
// names past the bound.
type authorizationCounters struct {
	models   map[string]AuthorizationCounts
	overflow AuthorizationCounts
}

// decisionCounters is the /v1/decisions route's share of counters; its model
// map is bounded the same way as the chat completions one.
type decisionCounters struct {
	requests int
	via      int
	rejected int
	models   map[string]int
	other    int
	// seq numbers every decisions answer, on either route.
	seq int
}

type structuredOutputCounters struct {
	requests int
	last     *StructuredOutputLast
}

type bedrockCounters struct {
	messages int
	converse int
	stream   int
	rejected int
	// rejections is keyed by the mock's own error types, so it needs no bound.
	rejections map[string]int
	models     map[string]int
	other      int
	last       *bedrockLast
}

type openRouterCounters struct {
	arrivals    int
	rejected    int
	json        int
	stream      int
	decisions   int
	otherPaths  int
	models      map[string]int
	other       int
	authMatched bool
	last        *openRouterLast
}

func newCounters() *counters {
	return &counters{
		models:     make(map[string]int),
		maxTokens:  make(map[string]int),
		bedrock:    bedrockCounters{models: make(map[string]int), rejections: make(map[string]int)},
		openrouter: openRouterCounters{models: make(map[string]int)},
		decisions:  decisionCounters{models: make(map[string]int)},
		auth:       authorizationCounters{models: make(map[string]AuthorizationCounts)},
		apiKeys:    apiKeyCounters{models: make(map[string]APIKeyCounts)},
	}
}

// recordAuthorization notes one chat completion that carried an Authorization
// header; marker is whether it was the CI marker.
func (c *counters) recordAuthorization(model string, marker bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	counts, known := c.auth.models[model]
	overflow := model == "" || len(model) > maxModelNameLen || (!known && len(c.auth.models) >= maxTrackedModels)
	if overflow {
		counts = c.auth.overflow
	}
	if marker {
		counts.Marker++
	} else {
		counts.Other++
	}
	if overflow {
		c.auth.overflow = counts
		return
	}
	c.auth.models[model] = counts
}

// snapshot returns nil until the first recorded header. The caller holds the
// counters' lock.
func (a *authorizationCounters) snapshot() map[string]AuthorizationCounts {
	if len(a.models) == 0 && a.overflow == (AuthorizationCounts{}) {
		return nil
	}
	out := maps.Clone(a.models)
	if a.overflow != (AuthorizationCounts{}) {
		counts := out[otherModelBucket]
		counts.Marker += a.overflow.Marker
		counts.Other += a.overflow.Other
		out[otherModelBucket] = counts
	}
	return out
}

func (c *counters) record(model string, viaGateway, streamed bool, structured *StructuredOutputLast) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.total++
	c.countCall(model, viaGateway, streamed)
	if structured != nil {
		copied := StructuredOutputLast{
			Type:         clampLabel(structured.Type),
			Name:         clampLabel(structured.Name),
			Strict:       cloneBoolPtr(structured.Strict),
			SchemaSHA256: structured.SchemaSHA256,
		}
		c.structured.requests++
		c.structured.last = &copied
	}
}

func (c *counters) recordMessages(model string, viaGateway, streamed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.messages++
	c.countCall(model, viaGateway, streamed)
}

// countCall counts what chat completions and Anthropic's route share. The caller holds the lock.
func (c *counters) countCall(model string, viaGateway, streamed bool) {
	if viaGateway {
		c.via++
	}
	if streamed {
		c.stream++
	}
	c.other += countModel(c.models, model)
}

func (c *counters) recordBedrockMessages(model string, streamed bool, last bedrockLast) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bedrock.messages++
	c.bedrock.accept(model, streamed, last)
}

func (c *counters) recordConverse(model string, streamed bool, last bedrockLast) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bedrock.converse++
	c.bedrock.accept(model, streamed, last)
}

// accept counts what the two routes share. The caller holds the lock.
func (b *bedrockCounters) accept(model string, streamed bool, last bedrockLast) {
	if streamed {
		b.stream++
	}
	b.other += countModel(b.models, model)
	b.last = &last
}

func (c *counters) recordBedrockRejected(errType string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bedrock.rejected++
	c.bedrock.rejections[errType]++
}

func (c *counters) recordOpenRouter(model string, last openRouterLast) {
	c.mu.Lock()
	defer c.mu.Unlock()
	o := &c.openrouter
	o.arrivals++
	// Only a request that carried the marker is ever accepted, so authMatched is set.
	o.authMatched = true
	if last.Streamed {
		o.stream++
	} else {
		o.json++
	}
	o.other += countModel(o.models, model)
	o.last = &last
}

func (c *counters) recordOpenRouterDecision(model string, last openRouterLast) {
	c.mu.Lock()
	defer c.mu.Unlock()
	o := &c.openrouter
	o.arrivals++
	o.authMatched = true
	o.decisions++
	o.other += countModel(o.models, model)
	o.last = &last
}

func (c *counters) recordDecision(model string, viaGateway bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := &c.decisions
	d.requests++
	if viaGateway {
		d.via++
	}
	d.other += countModel(d.models, model)
}

func (c *counters) recordDecisionRejected() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.decisions.rejected++
}

// nextDecisionSeq numbers the decisions answers across both routes, from 1.
func (c *counters) nextDecisionSeq() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.decisions.seq++
	return c.decisions.seq
}

func (c *counters) recordOpenRouterRejected(authMatched bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	o := &c.openrouter
	o.arrivals++
	o.rejected++
	o.authMatched = authMatched
}

func (c *counters) recordOpenRouterOtherPath() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.openrouter.otherPaths++
}

func clampLabel(s string) string {
	if len(s) <= maxModelNameLen {
		return s
	}
	n := maxModelNameLen
	for n > 0 && (s[n]&0xc0) == 0x80 {
		n--
	}
	return s[:n]
}

func cloneBoolPtr(b *bool) *bool {
	if b == nil {
		return nil
	}
	v := *b
	return &v
}

func countModel(models map[string]int, model string) int {
	_, known := models[model]
	switch {
	case model == "" || len(model) > maxModelNameLen:
		return 1
	case known || len(models) < maxTrackedModels:
		models[model]++
		return 0
	default:
		return 1
	}
}

func copyModels(models map[string]int, other int) map[string]int {
	out := make(map[string]int, len(models)+1)
	for name, n := range models {
		out[name] = n
	}
	if other > 0 {
		out[otherModelBucket] += other
	}
	return out
}

func (c *counters) snapshot() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := Stats{
		ChatCompletions: c.total,
		Messages:        c.messages,
		ViaGateway:      c.via,
		Streamed:        c.stream,
		Models:          copyModels(c.models, c.other),
		APIKeyHeaders:   c.apiKeys.snapshot(),
	}
	if b := &c.bedrock; b.messages != 0 || b.converse != 0 || b.rejected != 0 {
		st.Bedrock = &BedrockStats{
			Messages:   b.messages,
			Converse:   b.converse,
			Streamed:   b.stream,
			Rejected:   b.rejected,
			Rejections: maps.Clone(b.rejections),
			Models:     copyModels(b.models, b.other),
		}
		if b.last != nil {
			last := *b.last
			st.Bedrock.Last = &last
		}
	}
	if o := &c.openrouter; o.arrivals != 0 || o.otherPaths != 0 {
		st.Openrouter = &OpenRouterStats{
			Arrivals:    o.arrivals,
			Rejected:    o.rejected,
			JSON:        o.json,
			Streamed:    o.stream,
			Decisions:   o.decisions,
			OtherPaths:  o.otherPaths,
			Models:      copyModels(o.models, o.other),
			AuthMatched: o.authMatched,
		}
		if o.last != nil {
			last := *o.last
			st.Openrouter.Last = &last
		}
	}
	if d := &c.decisions; d.requests != 0 || d.rejected != 0 {
		st.Decisions = &DecisionStats{
			Requests:   d.requests,
			ViaGateway: d.via,
			Rejected:   d.rejected,
			Models:     copyModels(d.models, d.other),
		}
	}
	if so := &c.structured; so.requests != 0 {
		st.StructuredOutput = &StructuredOutputStats{
			Requests: so.requests,
		}
		if so.last != nil {
			last := *so.last
			last.Strict = cloneBoolPtr(so.last.Strict)
			st.StructuredOutput.Last = &last
		}
	}
	st.Tools = c.tools.snapshot()
	st.MaxTokens = maps.Clone(c.maxTokens)
	st.ReasoningEffort = c.reasoningEffortSnapshot()
	st.Authorization = c.auth.snapshot()
	return st
}
