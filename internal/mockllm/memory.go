package mockllm

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// MemoryToolNames returns, sorted, every tool name in a /stats "tools" map that
// names a kagent memory tool (save_memory, load_memory, preload_memory, or any
// other name containing "memory"). The overflow bucket "other" hides names, so
// a caller that relies on an empty result must also require counts["other"] to
// be zero.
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

// HarnessesWithMemory takes the JSON of a Harness list (kubectl get harnesses
// -o json) and returns, sorted, the names of the Harnesses whose
// spec.kagent.memory is set. An absent key and JSON null are not set.
func HarnessesWithMemory(list []byte) ([]string, error) {
	var doc struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Kagent struct {
					Memory json.RawMessage `json:"memory"`
				} `json:"kagent"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(list, &doc); err != nil {
		return nil, fmt.Errorf("decode harness list: %w", err)
	}
	var found []string
	for _, item := range doc.Items {
		if m := strings.TrimSpace(string(item.Spec.Kagent.Memory)); m != "" && m != "null" {
			found = append(found, item.Metadata.Name)
		}
	}
	slices.Sort(found)
	return found, nil
}
