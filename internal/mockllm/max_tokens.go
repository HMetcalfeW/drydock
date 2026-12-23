package mockllm

import (
	"encoding/json"
	"strconv"
)

// The max_tokens section of /stats maps a model to the output limit of the most
// recent accepted request for it, on any route that answers with a completion,
// so CI can prove an agent's limit arrives. A request that carried none drops
// its model's entry, and the section is absent while the map is empty, which
// keeps every other snapshot unchanged. It holds numbers only.

// outputLimit is the limit a request body states: a JSON integer above 0, or 0
// for anything else. The value is never refused or echoed here.
func outputLimit(raw json.RawMessage) int {
	n, err := strconv.Atoi(string(raw))
	if err != nil || n < 1 {
		return 0
	}
	return n
}

// recordMaxTokens notes the limit of an accepted request; 0 means it carried
// none. The model map is bounded like the others, with no "other" bucket.
func (c *counters) recordMaxTokens(model string, limit int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if limit == 0 {
		delete(c.maxTokens, model)
		return
	}
	if model == "" || len(model) > maxModelNameLen {
		return
	}
	if _, known := c.maxTokens[model]; known || len(c.maxTokens) < maxTrackedModels {
		c.maxTokens[model] = limit
	}
}
