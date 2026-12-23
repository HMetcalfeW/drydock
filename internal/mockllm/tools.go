package mockllm

import (
	"encoding/json"
	"sync"
)

// maxToolEntries bounds how many entries of a request's tools array are read,
// so a body full of tiny tool objects cannot make one request expensive. The
// per-name length and the number of distinct names reuse the model limits.
const maxToolEntries = 256

// toolCounters counts, per function name, how many chat requests offered that
// tool to the model. It holds names only: never a description, a parameter
// schema or any message content.
type toolCounters struct {
	mu    sync.Mutex
	names map[string]int
	other int
}

// record counts names and adds dropped, the entries toolNames did not read, to
// the overflow bucket, so an empty overflow bucket means every tool was seen.
func (t *toolCounters) record(names []string, dropped int) {
	if len(names) == 0 && dropped == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.names == nil {
		t.names = make(map[string]int)
	}
	t.other += dropped
	for _, name := range names {
		t.other += countModel(t.names, name)
	}
}

// snapshot is nil until a request carried a tool, so a snapshot of tool-free
// traffic is unchanged.
func (t *toolCounters) snapshot() map[string]int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.names) == 0 && t.other == 0 {
		return nil
	}
	return copyModels(t.names, t.other)
}

// toolNames returns the distinct function names in the tools array of a chat
// completions request, in order of first appearance. An absent, null or
// malformed array, and an entry without a string function name, yield nothing:
// the mock does not police the request, it only notes what the model was
// offered. The second result counts the entries past maxToolEntries, which are
// not read.
func toolNames(raw json.RawMessage) (names []string, dropped int) {
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, 0
	}
	if len(entries) > maxToolEntries {
		dropped = len(entries) - maxToolEntries
		entries = entries[:maxToolEntries]
	}
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		var tool struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if err := json.Unmarshal(entry, &tool); err != nil || tool.Function.Name == "" {
			continue
		}
		if _, dup := seen[tool.Function.Name]; dup {
			continue
		}
		seen[tool.Function.Name] = struct{}{}
		names = append(names, tool.Function.Name)
	}
	return names, dropped
}

func (s *Server) recordTools(req *chatRequest) {
	names, dropped := toolNames(req.Tools)
	s.stats.tools.record(names, dropped)
}
