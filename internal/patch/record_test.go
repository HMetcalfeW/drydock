package patch_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/patch"
)

const (
	session = "session-1"
	task    = "task-1"
	base    = "0123456789abcdef0123456789abcdef01234567"
	other   = "89abcdef0123456789abcdef0123456789abcdef"
	begin   = "-----BEGIN DRYDOCK PATCH-----\n"
	end     = "-----END DRYDOCK PATCH-----\n"
	diff    = "diff --git a/main.go b/main.go\n" +
		"index 1111111111111111111111111111111111111111..2222222222222222222222222222222222222222 100644\n" +
		"--- a/main.go\n+++ b/main.go\n@@ -1 +1 @@\n-a\n+b\n"
	maxBytes = 24 << 10
)

// frame is the block a sandbox prints for a patch against commit.
func frame(commit, body string) string {
	return header(commit, len(body), fmt.Sprintf("%x", sha256.Sum256([]byte(body)))) + body + end
}

func header(commit string, size int, sum string) string {
	return fmt.Sprintf("%sbase %s\nbytes %d\nsha256 %s\n\n", begin, commit, size, sum)
}

type object = map[string]any

func part(kind string, data any) object {
	return object{"data": data, "metadata": object{"kagent.dev/a2a/part-type": kind}}
}

// ran is the result of one call of a tool.
func ran(tool string, result any) object {
	return part("function_response", object{"id": "toolu_1", "name": tool, "response": object{"result": result}})
}

func bash(result any) object { return ran("Bash", result) }

func artifact(parts ...object) object { return object{"artifact": object{"parts": parts}} }

func message(role string, parts ...object) object {
	return object{"message": object{"role": role, "parts": parts}}
}

// answer is one whole page of get_task, holding the items from from on; with more, a next page follows.
func answer(from int, more bool, items ...object) object {
	for i, item := range items {
		item["index"] = from + i
	}
	total := from + len(items)
	p := object{"session_id": session, "task_id": task, "state": "TASK_STATE_COMPLETED", "from_item": from,
		"items": items}
	if more {
		total++
		p["next_item"], p["truncated"] = from+len(items), true
	}
	p["total_items"] = total
	return p
}

func encode(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

// read feeds pages to a new record and returns the patch against base that it finds.
func read(t *testing.T, pages ...object) ([]byte, error) {
	t.Helper()
	rec := patch.NewRecord(session, task)
	for i, p := range pages {
		done, err := rec.Add(encode(t, p))
		if err != nil {
			return nil, err
		}
		require.Equal(t, i == len(pages)-1, done, "page %d", i)
	}
	return rec.Patch(base, maxBytes)
}

func outputs(t *testing.T, results ...any) ([]byte, error) {
	t.Helper()
	items := make([]object, len(results))
	for i, r := range results {
		items[i] = artifact(bash(r))
	}
	return read(t, answer(0, false, items...))
}

func TestPatch_Found(t *testing.T) {
	t.Parallel()
	block := frame(base, diff)
	marker := diff + "+" + end // a line of a patch may hold the end marker's words
	for _, tc := range []struct {
		name    string
		results []any
		want    string
	}{
		{"one result", []any{block}, diff},
		{"among other output", []any{"ran the tests\n" + block + "done\n"}, diff},
		{"nothing after the end marker's newline", []any{strings.TrimSuffix(block, "\n")}, diff},
		{"a result given as text blocks", []any{[]object{{"type": "text", "text": block[:40]},
			{"type": "image"}, {"type": "text", "text": block[40:]}}}, diff},
		{"the same block twice in one result", []any{block + block}, diff},
		{"the same block in two results", []any{block, "again:\n" + block}, diff},
		{"a header that is not a block is passed over", []any{begin + "base <40 hex>\n" + block}, diff},
		{"a script's source is passed over", []any{"printf '%s\\n' '" + begin + "'\n" + block}, diff},
		{"a marker inside a line is passed over", []any{"echo " + frame(other, "x\n"), block}, diff},
		{"a block inside the patch is not another block", []any{frame(base, diff+frame(other, diff))},
			diff + frame(other, diff)},
		{"the end marker inside the patch does not cut it", []any{frame(base, marker)}, marker},
		{"the end marker at a line start inside the patch", []any{frame(base, diff+end+diff)}, diff + end + diff},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := outputs(t, tc.results...)
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(got))
		})
	}
}

func TestPatch_Refused(t *testing.T) {
	t.Parallel()
	block := frame(base, diff)
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(diff)))
	big := strings.Repeat("x", maxBytes) + "\n"
	for _, tc := range []struct {
		name    string
		results []any
		want    string
	}{
		{"no result", nil, "no patch block in a shell result that succeeded"},
		{"no marker", []any{"ok\n"}, "no patch block in a shell result that succeeded"},
		{"a header cut short", []any{block[:60]}, "no patch block in a shell result that succeeded"},
		{"a base that is not a commit", []any{strings.Replace(block, base, "\x1b[2Jx", 1)}, "no patch block in a shell result that succeeded"},
		{"a result that is not text", []any{object{"stdout": block}}, "no patch block in a shell result that succeeded"},
		{"two patches in one result", []any{block + frame(base, diff+"x\n")},
			"more than one patch block in the task"},
		{"two patches in two results", []any{block, frame(base, diff+"x\n")}, "more than one patch block in the task"},
		{"two bases", []any{block, frame(other, diff)}, "more than one patch block in the task"},
		{"two sizes", []any{block, header(base, len(diff)+1, sum) + diff + end},
			"more than one patch block in the task"},
		{"two sums", []any{block, header(base, len(diff), strings.Repeat("0", 64)) + diff + end},
			"more than one patch block in the task"},
		{"a whole block and a cut one", []any{block, block[:len(block)-40]}, "more than one patch block in the task"},
		{"another base", []any{frame(other, diff)}, "base is " + other + ", not the commit you gave"},
		{"more bytes than said", []any{header(base, len(diff)-3, sum) + diff + end},
			fmt.Sprintf("the patch is %d bytes, not the %d its header says", len(diff), len(diff)-3)},
		{"fewer bytes than said", []any{header(base, len(diff)+90, sum) + diff + end},
			fmt.Sprintf("the patch is %d bytes, not the %d its header says", len(diff), len(diff)+90)},
		{"cut short, with no end marker", []any{header(base, len(diff), sum) + diff[:30]},
			fmt.Sprintf("the patch is 30 bytes, not the %d its header says", len(diff))},
		{"more than said, with no end marker", []any{header(base, len(diff)-1, sum) + diff},
			fmt.Sprintf("the patch is %d bytes, not the %d its header says", len(diff), len(diff)-1)},
		{"nothing but the header", []any{header(base, len(diff), sum)},
			fmt.Sprintf("the patch is 0 bytes, not the %d its header says", len(diff))},
		{"an end marker and nothing before it", []any{header(base, 9, sum) + end},
			"the patch is 0 bytes, not the 9 its header says"},
		{"every byte and no end marker", []any{strings.TrimSuffix(block, end)}, "the patch has no end marker"},
		{"every byte and half an end marker", []any{strings.TrimSuffix(block, end) + end[:20]},
			fmt.Sprintf("the patch is %d bytes, not the %d its header says", len(diff)+20, len(diff))},
		{"an end marker with more on its line", []any{strings.TrimSuffix(block, "\n") + "x\n"},
			"the patch has no end marker"},
		{"another sum", []any{strings.Replace(block, "+b\n", "+c\n", 1)}, "sha256 does not match"},
		{"over the limit", []any{frame(base, big)}, "the patch is over --max-kib"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := outputs(t, tc.results...)
			require.EqualError(t, err, tc.want)
			assert.Nil(t, got)
		})
	}
}

func TestPatch_Limit(t *testing.T) {
	t.Parallel()
	exact := strings.Repeat("x", maxBytes-1) + "\n"
	got, err := outputs(t, frame(base, exact))
	require.NoError(t, err)
	assert.Len(t, got, maxBytes)
}

// Only what the agent's shell tool printed is read: never the model's words, nor what it asked a tool to do.
func TestPatch_OnlyTheShellToolsResults(t *testing.T) {
	t.Parallel()
	block, second := frame(base, diff), frame(base, diff+"x\n")
	for _, tc := range []struct {
		name string
		item object
	}{
		{"the model's text", artifact(object{"text": second})},
		{"the model's text in a message", message("ROLE_AGENT", object{"text": second})},
		{"the arguments of a call", artifact(part("function_call",
			object{"name": "Bash", "args": object{"command": second}}))},
		{"a call that carries a result", artifact(part("function_call",
			object{"name": "Bash", "response": object{"result": second}}))},
		{"another tool", artifact(ran("Read", second))},
		{"an MCP tool named like the shell", artifact(ran("mcp__x__Bash", second))},
		{"a part of no type", artifact(object{"data": object{"name": "Bash", "response": object{"result": second}}})},
		{"a block of a result that is not text", artifact(bash([]object{{"type": "thinking", "text": second}}))},
		{"data that is not a call", artifact(part("function_response", second))},
		{"the user's message", message("ROLE_USER", object{"text": second})},
		{"a shell result in the user's message", message("ROLE_USER", bash(second))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := read(t, answer(0, false, artifact(bash(block)), tc.item))
			require.NoError(t, err)
			assert.Equal(t, diff, string(got))
		})
	}
	t.Run("a shell result in a message", func(t *testing.T) {
		t.Parallel()
		got, err := read(t, answer(0, false, message("ROLE_AGENT", bash(block))))
		require.NoError(t, err)
		assert.Equal(t, diff, string(got))
	})
	t.Run("only the user's message holds a shell result", func(t *testing.T) {
		t.Parallel()
		got, err := read(t, answer(0, false, message("ROLE_USER", bash(block))))
		require.EqualError(t, err, "no patch block in a shell result that succeeded")
		assert.Nil(t, got)
	})
}

// A call that failed printed nothing that counts.
func TestPatch_FailedCalls(t *testing.T) {
	t.Parallel()
	block, second := frame(base, diff), frame(base, diff+"x\n")
	call := func(result string, failed bool) object {
		return artifact(part("function_response", object{"name": "Bash",
			"response": object{"result": result, "isError": failed}}))
	}
	for _, tc := range []struct {
		name  string
		items []object
		found bool
	}{
		{"a failed call alone", []object{call(block, true)}, false},
		{"a failed call, then a good one", []object{call(second, true), artifact(bash(block))}, true},
		{"a good call, then a failed one", []object{artifact(bash(block)), call(second, true)}, true},
		{"a call marked as not failed", []object{call(block, false)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := read(t, answer(0, false, tc.items...))
			if !tc.found {
				require.EqualError(t, err, "no patch block in a shell result that succeeded")
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, diff, string(got))
		})
	}
}

// The record is JSON, so a byte that is not UTF-8 arrives as the replacement character: the patch that is read
// is not the patch that was printed.
func TestPatch_NotUTF8(t *testing.T) {
	t.Parallel()
	printed := strings.Replace(diff, "+b\n", "+\xff\n", 1)
	got, err := outputs(t, frame(base, printed))
	require.EqualError(t, err, fmt.Sprintf("the patch is %d bytes, not the %d its header says",
		len(printed)+2, len(printed)))
	assert.Nil(t, got)
}

func TestRecord_Pages(t *testing.T) {
	t.Parallel()
	block := frame(base, diff)
	note := func() object { return artifact(object{"text": "working"}) }
	t.Run("the patch is on the last page", func(t *testing.T) {
		t.Parallel()
		rec := patch.NewRecord(session, task)
		assert.Equal(t, 0, rec.From())
		done, err := rec.Add(encode(t, answer(0, true, note(), note())))
		require.NoError(t, err)
		assert.False(t, done)
		assert.Equal(t, 2, rec.From())
		done, err = rec.Add(encode(t, answer(2, true, note())))
		require.NoError(t, err)
		assert.False(t, done)
		assert.Equal(t, 3, rec.From())
		done, err = rec.Add(encode(t, answer(3, false, artifact(bash(block)))))
		require.NoError(t, err)
		assert.True(t, done)
		got, err := rec.Patch(base, maxBytes)
		require.NoError(t, err)
		assert.Equal(t, diff, string(got))
	})
	// get_task pages whole items, so two results are never parts of one.
	t.Run("results are not joined across pages", func(t *testing.T) {
		t.Parallel()
		got, err := read(t, answer(0, true, artifact(bash(block[:len(block)-50]))),
			answer(1, false, artifact(bash(block[len(block)-50:]))))
		require.EqualError(t, err, fmt.Sprintf("the patch is %d bytes, not the %d its header says",
			len(block)-50-len(header(base, len(diff), strings.Repeat("0", 64))), len(diff)))
		assert.Nil(t, got)
	})
	t.Run("two patches on two pages", func(t *testing.T) {
		t.Parallel()
		_, err := read(t, answer(0, true, artifact(bash(block))), answer(1, false, artifact(bash(frame(other, diff)))))
		require.EqualError(t, err, "more than one patch block in the task")
	})
	t.Run("a task with no items", func(t *testing.T) {
		t.Parallel()
		_, err := read(t, answer(0, false))
		require.EqualError(t, err, "no patch block in a shell result that succeeded")
	})
}

func TestRecord_States(t *testing.T) {
	t.Parallel()
	ended := map[string]string{
		"TASK_STATE_COMPLETED": "", "TASK_STATE_FAILED": "failed", "TASK_STATE_CANCELED": "canceled",
		"TASK_STATE_REJECTED": "rejected",
	}
	for _, state := range []string{
		"TASK_STATE_COMPLETED", "TASK_STATE_FAILED", "TASK_STATE_CANCELED", "TASK_STATE_REJECTED",
		"TASK_STATE_SUBMITTED", "TASK_STATE_WORKING", "TASK_STATE_INPUT_REQUIRED", "TASK_STATE_AUTH_REQUIRED",
		"TASK_STATE_UNSPECIFIED", "", "completed",
	} {
		t.Run("state "+state, func(t *testing.T) {
			t.Parallel()
			p := answer(0, false, artifact(bash(frame(base, diff))))
			p["state"] = state
			rec := patch.NewRecord(session, task)
			done, err := rec.Add(encode(t, p))
			want, over := ended[state]
			assert.Equal(t, want, rec.Ended())
			if !over {
				require.EqualError(t, err, "the task has not finished")
				assert.False(t, done)
				return
			}
			require.NoError(t, err)
			assert.True(t, done)
		})
	}
	t.Run("a failed run stays failed", func(t *testing.T) {
		t.Parallel()
		first := answer(0, true, artifact(object{"text": "x"}))
		first["state"] = "TASK_STATE_FAILED"
		rec := patch.NewRecord(session, task)
		for _, p := range []object{first, answer(1, false)} {
			_, err := rec.Add(encode(t, p))
			require.NoError(t, err)
		}
		assert.Equal(t, "failed", rec.Ended())
	})
}

func TestRecord_RefusedPages(t *testing.T) {
	t.Parallel()
	const unreadable = "get_task gave an answer this command cannot read"
	one := func() object { return artifact(bash(frame(base, diff))) }
	with := func(change func(object)) object {
		p := answer(0, false, one())
		change(p)
		return p
	}
	following := func(change func(object)) object {
		p := answer(0, true, one())
		change(p)
		return p
	}
	omitted := func() object { return object{"omitted_bytes": 2 << 20} }
	for _, tc := range []struct {
		name string
		page object
		want string
	}{
		{"an item left out as too large", answer(0, false, one(), omitted()),
			"the task holds an item too large to read"},
		{"only an item left out", answer(0, false, omitted()), "the task holds an item too large to read"},
		{"another session", with(func(p object) { p["session_id"] = "session-2" }), unreadable},
		{"another task", with(func(p object) { p["task_id"] = "task-2" }), unreadable},
		{"not the page asked for", with(func(p object) { p["from_item"] = 1 }), unreadable},
		{"an item out of sequence", with(func(p object) { p["items"].([]object)[0]["index"] = 1 }), unreadable},
		{"an item with no index", with(func(p object) { delete(p["items"].([]object)[0], "index") }), unreadable},
		{"items missing from the last page", with(func(p object) { p["total_items"] = 2 }), unreadable},
		{"cut with no page to follow", with(func(p object) { p["truncated"] = true }), unreadable},
		{"a next page that skips items", following(func(p object) { p["next_item"] = 2; p["total_items"] = 5 }),
			unreadable},
		{"a next page that goes back", following(func(p object) { p["next_item"] = -1 }), unreadable},
		{"a next page past the items", following(func(p object) { p["total_items"] = 1 }), unreadable},
		{"a next page after nothing", following(func(p object) { p["items"], p["next_item"] = []object{}, 0 }),
			unreadable},
		{"items that are not items", with(func(p object) { p["items"] = "x" }), unreadable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			done, err := patch.NewRecord(session, task).Add(encode(t, tc.page))
			require.EqualError(t, err, tc.want)
			assert.False(t, done)
		})
	}
	for name, content := range map[string]string{"not JSON": "{", "null": "null", "empty": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := patch.NewRecord(session, task).Add([]byte(content))
			require.EqualError(t, err, unreadable)
		})
	}
	t.Run("a next page with no items", func(t *testing.T) {
		t.Parallel()
		p := answer(0, true)
		p["next_item"] = 0
		done, err := patch.NewRecord(session, task).Add(encode(t, p))
		require.EqualError(t, err, unreadable)
		assert.False(t, done)
	})
}

func TestRecord_TooManyPages(t *testing.T) {
	t.Parallel()
	rec := patch.NewRecord(session, task)
	for i := range 64 {
		done, err := rec.Add(encode(t, answer(i, true, artifact(object{"text": "x"}))))
		require.NoError(t, err, "page %d", i)
		require.False(t, done)
	}
	_, err := rec.Add(encode(t, answer(64, false)))
	require.EqualError(t, err, "the task's record is too long to read")
}
