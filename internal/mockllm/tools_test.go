package mockllm

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// toolEntries builds a tools array of function tools with the given names.
func toolEntries(names ...string) string {
	entries := make([]string, len(names))
	for i, name := range names {
		entries[i] = fmt.Sprintf(`{"type":"function","function":{"name":%q,"description":"d","parameters":{}}}`, name)
	}
	return "[" + strings.Join(entries, ",") + "]"
}

func TestToolNames(t *testing.T) {
	longName := strings.Repeat("x", maxModelNameLen+1)
	tests := []struct {
		name string
		raw  string
		want []string
	}{
		{"absent", ``, nil},
		{"null", `null`, nil},
		{"empty array", `[]`, nil},
		{"not an array", `"bash"`, nil},
		{"object instead of array", `{"function":{"name":"bash"}}`, nil},
		{"truncated JSON", `[{"function":{"name":"ba`, nil},
		{"one tool", toolEntries("read_file"), []string{"read_file"}},
		{"several, in order", toolEntries("read_file", "bash", "write_file"), []string{"read_file", "bash", "write_file"}},
		{"duplicates collapse", toolEntries("bash", "bash"), []string{"bash"}},
		{"entry without function", `[{"type":"function"},{"function":{"name":"edit_file"}}]`, []string{"edit_file"}},
		{"entry that is not an object", `["bash",3,null,{"function":{"name":"edit_file"}}]`, []string{"edit_file"}},
		{"name that is not a string", `[{"function":{"name":7}},{"function":{"name":"edit_file"}}]`, []string{"edit_file"}},
		{"empty name", toolEntries("", "edit_file"), []string{"edit_file"}},
		{"function that is not an object", `[{"function":"bash"}]`, nil},
		{"oversize name is passed on for the counter to bucket", toolEntries(longName), []string{longName}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, dropped := toolNames(json.RawMessage(tc.raw))
			assert.Equal(t, tc.want, got)
			assert.Zero(t, dropped)
		})
	}

	t.Run("entries past the bound are not read", func(t *testing.T) {
		names := make([]string, maxToolEntries+10)
		for i := range names {
			names[i] = fmt.Sprintf("tool_%d", i)
		}
		got, dropped := toolNames(json.RawMessage(toolEntries(names...)))
		require.Len(t, got, maxToolEntries)
		assert.Equal(t, 10, dropped, "the entries past the bound are counted, not lost")
		assert.Equal(t, "tool_0", got[0])
		assert.Equal(t, fmt.Sprintf("tool_%d", maxToolEntries-1), got[maxToolEntries-1])
	})
}

func TestToolCounters(t *testing.T) {
	t.Run("absent until a tool is seen", func(t *testing.T) {
		var c toolCounters
		c.record(nil, 0)
		assert.Nil(t, c.snapshot())
	})

	t.Run("counts requests per name", func(t *testing.T) {
		var c toolCounters
		c.record([]string{"read_file", "bash"}, 0)
		c.record([]string{"read_file"}, 0)
		assert.Equal(t, map[string]int{"read_file": 2, "bash": 1}, c.snapshot())
	})

	t.Run("oversize name goes to other", func(t *testing.T) {
		var c toolCounters
		c.record([]string{strings.Repeat("x", maxModelNameLen+1), strings.Repeat("y", maxModelNameLen)}, 0)
		got := c.snapshot()
		assert.Equal(t, 1, got[otherModelBucket])
		assert.Equal(t, 1, got[strings.Repeat("y", maxModelNameLen)])
	})

	t.Run("names past the cap go to other", func(t *testing.T) {
		var c toolCounters
		for i := range maxTrackedModels + 5 {
			c.record([]string{fmt.Sprintf("tool_%d", i)}, 0)
		}
		c.record([]string{"tool_0"}, 0)
		got := c.snapshot()
		assert.Len(t, got, maxTrackedModels+1)
		assert.Equal(t, 5, got[otherModelBucket])
		assert.Equal(t, 2, got["tool_0"], "a name already tracked keeps counting")
	})

	t.Run("entries past the tool bound go to other", func(t *testing.T) {
		var c toolCounters
		c.record([]string{"read_file"}, 3)
		got := c.snapshot()
		assert.Equal(t, 3, got[otherModelBucket])
		assert.Equal(t, 1, got["read_file"])
	})

	t.Run("only dropped entries still show in the snapshot", func(t *testing.T) {
		var c toolCounters
		c.record(nil, 2)
		assert.Equal(t, map[string]int{otherModelBucket: 2}, c.snapshot())
	})

	t.Run("snapshot is a copy", func(t *testing.T) {
		var c toolCounters
		c.record([]string{"bash"}, 0)
		c.snapshot()["bash"] = 99
		assert.Equal(t, 1, c.snapshot()["bash"])
	})
}

func TestChatRoutesRecordTools(t *testing.T) {
	// maxToolEntries copies of one name, then three entries the mock does not read: they show as other.
	overBound := make([]string, maxToolEntries+3)
	for i := range overBound {
		overBound[i] = "read_file"
		if i >= maxToolEntries {
			overBound[i] = "edit_file"
		}
	}
	routes := []struct {
		name    string
		url     string
		headers map[string]string
	}{
		{"chat completions", "/v1/chat/completions", nil},
		{"openrouter", orURL, orAuth()},
	}
	bodies := []struct {
		name     string
		tools    string // the raw tools member, or "" to leave it out
		want     map[string]int
		wantCode int
	}{
		{"no tools member", "", nil, http.StatusOK},
		{"tools null", `null`, nil, http.StatusOK},
		{"tools empty", `[]`, nil, http.StatusOK},
		{"tools malformed type", `"bash"`, nil, http.StatusOK},
		{"tools with unusable entries", `[1,{"function":{}}]`, nil, http.StatusOK},
		{"six tools, no bash", toolEntries("read_file", "write_file", "edit_file", "list_files", "grep_file", "ask_user"),
			map[string]int{"read_file": 1, "write_file": 1, "edit_file": 1, "list_files": 1, "grep_file": 1, "ask_user": 1}, http.StatusOK},
		{"bash among tools", toolEntries("read_file", "bash"), map[string]int{"read_file": 1, "bash": 1}, http.StatusOK},
		{"oversize name", toolEntries(strings.Repeat("z", maxModelNameLen+1)), map[string]int{otherModelBucket: 1}, http.StatusOK},
		{"entries past the bound", toolEntries(overBound...), map[string]int{"read_file": 1, otherModelBucket: 3}, http.StatusOK},
	}
	for _, route := range routes {
		for _, tc := range bodies {
			t.Run(route.name+"/"+tc.name, func(t *testing.T) {
				ts, _ := newTestServer(t)
				body := `{"model":"m","messages":[{"role":"user","content":"hi"}]`
				if tc.tools != "" {
					body += `,"tools":` + tc.tools
				}
				body += `}`
				resp := do(t, http.MethodPost, ts.URL+route.url, body, route.headers)
				require.Equal(t, tc.wantCode, resp.StatusCode, resp.body)
				assert.Equal(t, tc.want, getStats(t, ts.URL).Tools)
			})
		}
	}
}

func TestToolsStatsWireShape(t *testing.T) {
	t.Run("key is absent without tools", func(t *testing.T) {
		ts, _ := newTestServer(t)
		do(t, http.MethodPost, ts.URL+"/v1/chat/completions", chatBody("m", ""), nil)
		assert.NotContains(t, rawStats(t, ts.URL), "tools")
	})

	t.Run("key carries names and counts only", func(t *testing.T) {
		ts, _ := newTestServer(t)
		body := `{"model":"m","messages":[{"role":"user","content":"SECRET-PROMPT"}],"tools":` + toolEntries("bash") + `}`
		do(t, http.MethodPost, ts.URL+"/v1/chat/completions", body, map[string]string{"Authorization": "Bearer SECRET-HEADER"})
		doc := do(t, http.MethodGet, ts.URL+"/stats", "", nil)
		assert.JSONEq(t, `{"bash":1}`, string(rawStats(t, ts.URL)["tools"]))
		assert.NotContains(t, doc.body, "SECRET-PROMPT")
		assert.NotContains(t, doc.body, "SECRET-HEADER")
	})
}
