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
}

// counters holds the request counters; every method is safe for concurrent use.
type counters struct {
	mu     sync.Mutex
	total  int
	via    int
	stream int
	models map[string]int
	other  int
}

func newCounters() *counters {
	return &counters{models: make(map[string]int)}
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
	_, known := c.models[model]
	switch {
	case model == "" || len(model) > maxModelNameLen:
		c.other++
	case known || len(c.models) < maxTrackedModels:
		c.models[model]++
	default:
		c.other++
	}
}

// snapshot returns a copy of the counters that is safe to marshal.
func (c *counters) snapshot() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	models := make(map[string]int, len(c.models)+1)
	for name, n := range c.models {
		models[name] = n
	}
	if c.other > 0 {
		models[otherModelBucket] += c.other
	}
	return Stats{
		ChatCompletions: c.total,
		ViaGateway:      c.via,
		Streamed:        c.stream,
		Models:          models,
	}
}
