package mockllm

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMemoryToolNames(t *testing.T) {
	tests := []struct {
		name   string
		counts map[string]int
		want   []string
	}{
		{name: "nil map", counts: nil, want: nil},
		{name: "clean persona tools", counts: map[string]int{"read_file": 2, "write_file": 2, "ask_user": 2}, want: nil},
		{name: "save_memory is flagged", counts: map[string]int{"read_file": 1, "save_memory": 1}, want: []string{"save_memory"}},
		{
			name:   "all three kagent names and a lookalike, sorted",
			counts: map[string]int{"save_memory": 1, "load_memory": 1, "preload_memory": 1, "Recall_Memory": 1, "read_file": 1},
			want:   []string{"Recall_Memory", "load_memory", "preload_memory", "save_memory"},
		},
		{name: "overflow bucket is not a memory name", counts: map[string]int{"other": 3}, want: nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, MemoryToolNames(tc.counts))
		})
	}
}

func TestHarnessesWithMemory(t *testing.T) {
	tests := []struct {
		name    string
		list    string
		want    []string
		wantErr bool
	}{
		{name: "empty list", list: `{"items":[]}`},
		{
			name: "no memory key",
			list: `{"items":[{"metadata":{"name":"kagent-default"},"spec":{"kagent":{"compaction":{"tokenThreshold":1}}}}]}`,
		},
		{name: "no kagent block", list: `{"items":[{"metadata":{"name":"kagent-default"},"spec":{}}]}`},
		{name: "null memory is off", list: `{"items":[{"metadata":{"name":"a"},"spec":{"kagent":{"memory":null}}}]}`},
		{
			name: "memory set is flagged by name",
			list: `{"items":[{"metadata":{"name":"b"},"spec":{"kagent":{"memory":{"modelConfigRef":{"name":"m"}}}}},` +
				`{"metadata":{"name":"clean"},"spec":{}},{"metadata":{"name":"a"},"spec":{"kagent":{"memory":{}}}}]}`,
			want: []string{"a", "b"},
		},
		{name: "malformed JSON", list: `{"items":`, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := HarnessesWithMemory([]byte(tc.list))
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestHarnessNames(t *testing.T) {
	tests := []struct {
		name    string
		list    string
		want    []string
		wantErr bool
	}{
		{name: "empty list", list: `{"items":[]}`},
		{
			name: "names are sorted and memory does not matter",
			list: `{"items":[{"metadata":{"name":"b"},"spec":{"kagent":{"memory":{}}}},{"metadata":{"name":"a"},"spec":{}}]}`,
			want: []string{"a", "b"},
		},
		{
			name: "a name only used as a reference is not an item",
			list: `{"items":[{"metadata":{"name":"claude-subscription"},"spec":{"substrate":{"workerPoolRef":{"name":"kagent-default"}}}}]}`,
			want: []string{"claude-subscription"},
		},
		{name: "malformed JSON", list: `{"items":`, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := HarnessNames([]byte(tc.list))
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
