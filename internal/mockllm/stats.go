package mockllm

import "sync"

const (
	// maxModelNameLen and maxTrackedModels bound the per-model map so a client
	// cannot grow the mock's memory by sending arbitrary model names.
	maxModelNameLen  = 128
	maxTrackedModels = 64
	otherModelBucket = "other"
)

// Stats is the JSON served at GET /stats.
type Stats struct {
	ChatCompletions int            `json:"chat_completions"`
	ViaGateway      int            `json:"via_gateway"`
	Streamed        int            `json:"streamed"`
	Models          map[string]int `json:"models"`
	// Bedrock is absent until the first request to the Bedrock route, so the
	// OpenAI-route document is unchanged.
	Bedrock *BedrockStats `json:"bedrock,omitempty"`
}

// BedrockStats counts the Bedrock-native Messages route apart from the chat
// completions counters. Rejected requests (no usable SigV4 header) are not in
// Messages.
type BedrockStats struct {
	Messages int            `json:"messages"`
	Streamed int            `json:"streamed"`
	Rejected int            `json:"rejected"`
	Models   map[string]int `json:"models"`
	Last     *bedrockLast   `json:"last,omitempty"`
}

// bedrockLast describes the most recent accepted Bedrock request. It holds
// the credential scope and hashes only, never a credential value; an empty
// hash means the request carried no such value.
type bedrockLast struct {
	Region             string `json:"region"`
	Service            string `json:"service"`
	AccessKeySHA256    string `json:"access_key_sha256"`
	SessionTokenSHA256 string `json:"session_token_sha256"`
}

// counters holds the request counters; every method is safe for concurrent use.
type counters struct {
	mu     sync.Mutex
	total  int
	via    int
	stream int
	models map[string]int
	other  int

	bedrock bedrockCounters
}

// bedrockCounters is the Bedrock route's share of counters; its model map is
// bounded the same way as the chat completions one.
type bedrockCounters struct {
	messages int
	stream   int
	rejected int
	models   map[string]int
	other    int
	last     *bedrockLast
}

func newCounters() *counters {
	return &counters{
		models:  make(map[string]int),
		bedrock: bedrockCounters{models: make(map[string]int)},
	}
}

// record counts one accepted chat completion request.
func (c *counters) record(model string, viaGateway, streamed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.total++
	if viaGateway {
		c.via++
	}
	if streamed {
		c.stream++
	}
	c.other += countModel(c.models, model)
}

// recordBedrock counts one accepted Bedrock Messages request.
func (c *counters) recordBedrock(model string, streamed bool, last bedrockLast) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b := &c.bedrock
	b.messages++
	if streamed {
		b.stream++
	}
	b.other += countModel(b.models, model)
	b.last = &last
}

// recordBedrockRejected counts one Bedrock request refused for its
// Authorization header.
func (c *counters) recordBedrockRejected() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bedrock.rejected++
}

// countModel adds one to model in models and returns 1 when the name belongs
// in the "other" bucket instead (empty, over-long, or past the cap).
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

// snapshot returns a copy of the counters that is safe to marshal.
func (c *counters) snapshot() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := Stats{
		ChatCompletions: c.total,
		ViaGateway:      c.via,
		Streamed:        c.stream,
		Models:          copyModels(c.models, c.other),
	}
	b := &c.bedrock
	if b.messages == 0 && b.rejected == 0 {
		return st
	}
	st.Bedrock = &BedrockStats{
		Messages: b.messages,
		Streamed: b.stream,
		Rejected: b.rejected,
		Models:   copyModels(b.models, b.other),
	}
	if b.last != nil {
		last := *b.last
		st.Bedrock.Last = &last
	}
	return st
}
