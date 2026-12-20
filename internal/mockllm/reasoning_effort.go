package mockllm

// ReasoningEffortStats counts chat completion requests whose body carried a
// JSON string reasoning_effort, so CI can prove the value arrives. It is absent
// from /stats until the first such request, which keeps every other snapshot
// unchanged. The mock does not check the value against a list of levels.
type ReasoningEffortStats struct {
	Requests int                  `json:"requests"`
	Last     *ReasoningEffortLast `json:"last,omitempty"`
}

// ReasoningEffortLast is the most recent such request: its model and the value,
// both clamped like every other label. It never holds message content.
type ReasoningEffortLast struct {
	Model  string `json:"model"`
	Effort string `json:"effort"`
}

type reasoningEffortCounters struct {
	requests int
	last     *ReasoningEffortLast
}

// recordReasoningEffort notes one chat completion that carried reasoning_effort.
func (c *counters) recordReasoningEffort(model, effort string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.effort.requests++
	c.effort.last = &ReasoningEffortLast{Model: clampLabel(model), Effort: clampLabel(effort)}
}

// reasoningEffortSnapshot returns nil until the first recorded request. The
// caller holds c.mu.
func (c *counters) reasoningEffortSnapshot() *ReasoningEffortStats {
	if c.effort.requests == 0 {
		return nil
	}
	st := &ReasoningEffortStats{Requests: c.effort.requests}
	if c.effort.last != nil {
		last := *c.effort.last
		st.Last = &last
	}
	return st
}
