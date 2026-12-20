package mockllm

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// MemoryToolNames returns, sorted, every tool name in a /stats "tools" map that
// names a kagent memory tool (save_memory, load_memory, preload_memory, or any
// other name containing "memory"). The overflow bucket "other" hides names (a
// name past the distinct-name cap, a name over the length limit, an entry past
// the per-request tool bound, or a tool literally named other), so a caller that
// relies on an empty result must also require counts["other"] to be zero.
func MemoryToolNames(counts map[string]int) []string {
	var found []string
	for name := range counts {
		if strings.Contains(strings.ToLower(name), "memory") {
			found = append(found, name)
		}
	}
	slices.Sort(found)
	return found
}

type harnessItem struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Kagent struct {
			Memory json.RawMessage `json:"memory"`
		} `json:"kagent"`
	} `json:"spec"`
}

func decodeHarnesses(list []byte) ([]harnessItem, error) {
	var doc struct {
		Items []harnessItem `json:"items"`
	}
	if err := json.Unmarshal(list, &doc); err != nil {
		return nil, fmt.Errorf("decode harness list: %w", err)
	}
	return doc.Items, nil
}

// HarnessNames takes the JSON of a Harness list (kubectl get harnesses -o json)
// and returns, sorted, the metadata.name of every item. It reads names, not raw
// text, so a name that only appears as a reference inside another item does not
// count.
func HarnessNames(list []byte) ([]string, error) {
	items, err := decodeHarnesses(list)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, item := range items {
		names = append(names, item.Metadata.Name)
	}
	slices.Sort(names)
	return names, nil
}

// HarnessesWithMemory takes the JSON of a Harness list (kubectl get harnesses
// -o json) and returns, sorted, the names of the Harnesses whose
// spec.kagent.memory is set. An absent key and JSON null are not set.
func HarnessesWithMemory(list []byte) ([]string, error) {
	items, err := decodeHarnesses(list)
	if err != nil {
		return nil, err
	}
	var found []string
	for _, item := range items {
		if m := strings.TrimSpace(string(item.Spec.Kagent.Memory)); m != "" && m != "null" {
			found = append(found, item.Metadata.Name)
		}
	}
	slices.Sort(found)
	return found, nil
}
