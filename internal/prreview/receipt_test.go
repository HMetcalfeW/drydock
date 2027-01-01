package prreview

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testReceipt() Receipt {
	return Receipt{
		Version: ReceiptVersion, GatewayOrigin: "https://gateway.example.invalid", Reviewer: "reviewer", MessageID: "review-message",
		PromptSHA256: strings.Repeat("d", 64), State: "unresolved", Snapshot: testSnapshot(),
	}
}

// The tests in this file are not parallel. A program that another test starts holds a copy of every open
// descriptor until its exec, the receipt directory's lock included, so an unlock could seem not to work. Go runs
// the parallel tests of the package only after these.

func TestReceiptLifecycle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "receipt.json")
	initial := testReceipt()
	initial.Snapshot.prompt = "private review material supplied only to the reviewer"
	unlock, err := LockReceipt(path)
	require.NoError(t, err)
	t.Cleanup(unlock)
	_, err = LockReceipt(filepath.Join(dir, "other.json"))
	require.ErrorContains(t, err, "directory lock")
	require.NoError(t, CreateReceipt(path, initial))
	require.ErrorIs(t, CreateReceipt(path, initial), os.ErrExist)
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	loaded, err := LoadReceipt(path)
	require.NoError(t, err)
	assert.Equal(t, initial.Snapshot.Paths, loaded.Snapshot.Paths)
	assert.Equal(t, initial.PromptSHA256, loaded.PromptSHA256)
	_, err = loaded.Snapshot.Prompt()
	require.ErrorContains(t, err, "newly prepared")
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	data, err := root.ReadFile(filepath.Base(path))
	require.NoError(t, err)
	assert.NotContains(t, string(data), "private review material")
	loaded.State = "TASK_STATE_WORKING"
	loaded.ContextID = "context-1"
	loaded.TaskID = "task-1"
	require.NoError(t, SaveReceipt(path, loaded))
	working, err := LoadReceipt(path)
	require.NoError(t, err)
	assert.Equal(t, loaded, working)
	working.State = "TASK_STATE_COMPLETED"
	working.Result = &Result{Base: loaded.Snapshot.Base, Head: loaded.Snapshot.Head, Findings: []Finding{}}
	require.NoError(t, SaveReceipt(path, working))
	got, err := LoadReceipt(path)
	require.NoError(t, err)
	assert.Equal(t, working, got)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "receipt.json", entries[0].Name())
	unlock()
	unlockAgain, err := LockReceipt(path)
	require.NoError(t, err)
	t.Cleanup(unlockAgain)
}

func TestReceiptRoundTripsLargeEscapedResult(t *testing.T) {
	path := filepath.Join(t.TempDir(), "receipt.json")
	receipt := testReceipt()
	receipt.Snapshot.Paths["source.go"] = maxFindings
	require.NoError(t, CreateReceipt(path, receipt))

	const snippet = "<T> & <U> "
	reasoning := strings.Repeat(snippet, maxReasonBytes/len(snippet))
	result := Result{
		Base: receipt.Snapshot.Base, Head: receipt.Snapshot.Head,
		Findings: make([]Finding, maxFindings),
	}
	for i := range result.Findings {
		result.Findings[i] = Finding{Severity: "medium", Path: "source.go", Line: i + 1, Reasoning: reasoning}
	}
	var raw bytes.Buffer
	encoder := json.NewEncoder(&raw)
	encoder.SetEscapeHTML(false)
	require.NoError(t, encoder.Encode(result))
	require.Less(t, raw.Len(), maxResultBytes)
	validated, err := receipt.Snapshot.Validate(raw.Bytes())
	require.NoError(t, err)

	receipt.State, receipt.TaskID, receipt.ContextID = "TASK_STATE_COMPLETED", "task", "context"
	receipt.Result = &validated
	require.NoError(t, SaveReceipt(path, receipt))
	loaded, err := LoadReceipt(path)
	require.NoError(t, err)
	assert.Equal(t, receipt, loaded)
}

func TestCreateReceiptConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "receipt.json")
	type attempt struct {
		message string
		err     error
	}
	attempts := make(chan attempt, 8)
	for i := range cap(attempts) {
		go func() {
			receipt := testReceipt()
			receipt.MessageID = "message-" + strconv.Itoa(i)
			attempts <- attempt{message: receipt.MessageID, err: CreateReceipt(path, receipt)}
		}()
	}
	var successful []string
	for range cap(attempts) {
		a := <-attempts
		if errors.Is(a.err, os.ErrExist) {
			continue
		}
		require.NoError(t, a.err)
		successful = append(successful, a.message)
	}
	require.Len(t, successful, 1)
	got, err := LoadReceipt(path)
	require.NoError(t, err)
	assert.Equal(t, successful[0], got.MessageID)
}

func TestReceiptRejectsInvalidMetadata(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*Receipt)
		match  string
	}{
		{name: "version", change: func(r *Receipt) { r.Version++ }, match: "unsupported receipt version"},
		{name: "missing origin", change: func(r *Receipt) { r.GatewayOrigin = "" }, match: "invalid AgentGateway origin"},
		{name: "noncanonical origin", change: func(r *Receipt) { r.GatewayOrigin += "/" }, match: "invalid AgentGateway origin"},
		{name: "prompt identity", change: func(r *Receipt) { r.PromptSHA256 = "mismatch" }, match: "review identity"},
		{name: "message identity", change: func(r *Receipt) { r.MessageID = "contains space" }, match: "review identity"},
		{name: "revision", change: func(r *Receipt) { r.Snapshot.Base = "main" }, match: "full lowercase"},
		{name: "missing paths", change: func(r *Receipt) { r.Snapshot.Paths = nil }, match: "snapshot anchors"},
		{name: "unsafe path", change: func(r *Receipt) { r.Snapshot.Paths["../outside"] = 1 }, match: "invalid snapshot anchors"},
		{name: "invalid range", change: func(r *Receipt) { r.Snapshot.Paths["source.go"] = -1 }, match: "invalid snapshot anchors"},
		{name: "unresolved has task", change: func(r *Receipt) { r.TaskID = "task-1" }, match: "unresolved receipt contains task data"},
		{name: "invalid state", change: func(r *Receipt) { r.State = "done" }, match: "invalid receipt task state"},
		{name: "task identity", change: func(r *Receipt) { r.State = "TASK_STATE_COMPLETED" }, match: "task identity is incomplete"},
		{name: "result prematurely present", change: func(r *Receipt) {
			r.State, r.TaskID, r.ContextID = "TASK_STATE_WORKING", "task", "context"
			r.Result = &Result{}
		}, match: "result for an incomplete task"},
		{name: "result has wrong revisions", change: func(r *Receipt) {
			r.State, r.TaskID, r.ContextID = "TASK_STATE_COMPLETED", "task", "context"
			r.Result = &Result{}
		}, match: "do not match"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			receipt := testReceipt()
			tt.change(&receipt)
			path := filepath.Join(t.TempDir(), "receipt.json")
			require.ErrorContains(t, CreateReceipt(path, receipt), tt.match)
			_, err := os.Stat(path)
			require.ErrorIs(t, err, os.ErrNotExist)
			data, err := json.Marshal(receipt)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, data, 0o600))
			_, err = LoadReceipt(path)
			assert.ErrorContains(t, err, tt.match)
		})
	}
}

func TestReceiptRejectsUnsafeFilesAndAllowsCompletedWithoutResult(t *testing.T) {
	dir := t.TempDir()
	r := testReceipt()
	r.State, r.TaskID, r.ContextID = "TASK_STATE_COMPLETED", "task", "context"
	path := filepath.Join(dir, "missing.json")
	require.ErrorIs(t, SaveReceipt(path, r), os.ErrNotExist)
	require.NoError(t, CreateReceipt(path, r))
	_, err := LoadReceipt(path)
	require.NoError(t, err)

	link := filepath.Join(dir, "linked.json")
	require.NoError(t, os.Symlink(filepath.Base(path), link))
	_, err = LoadReceipt(link)
	require.Error(t, err)
	require.ErrorIs(t, CreateReceipt(link, r), os.ErrExist)
	require.ErrorContains(t, SaveReceipt(link, r), "regular file")
	linkDir := filepath.Join(t.TempDir(), "linked-dir")
	require.NoError(t, os.Symlink(dir, linkDir))
	_, err = LockReceipt(filepath.Join(linkDir, filepath.Base(path)))
	require.ErrorContains(t, err, "without following symlinks")

	//nolint:gosec // The test deliberately makes this receipt readable by other users.
	require.NoError(t, os.Chmod(path, 0o644))
	_, err = LoadReceipt(path)
	require.ErrorContains(t, err, "required permissions")
	require.ErrorContains(t, SaveReceipt(path, r), "mode 0600")
	for _, tt := range []struct {
		name string
		data string
		want string
	}{
		{name: "invalid JSON", data: "not JSON", want: "invalid receipt JSON"},
		{name: "unknown key", data: "{\"private\":\"extra\"}", want: "invalid receipt JSON"},
		{name: "trailing", data: "{} {}", want: "unexpected data"},
		{name: "large", data: strings.Repeat("X", maxReceiptBytes+1), want: "byte limit"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			malformed := filepath.Join(t.TempDir(), "receipt.json")
			require.NoError(t, os.WriteFile(malformed, []byte(tt.data), 0o600))
			_, err := LoadReceipt(malformed)
			assert.ErrorContains(t, err, tt.want)
		})
	}
}

func TestReceiptKeepsDrydockConfigPathsReadable(t *testing.T) {
	configDir := filepath.Join(t.TempDir(), ".config", "drydock")
	require.NoError(t, os.MkdirAll(configDir, 0o700))
	for _, tt := range []struct {
		name string
		path string
	}{
		{name: "top level", path: ".config/drydock/values.yaml"},
		{name: "nested", path: "sub/.config/drydock/nested/values.yaml"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			receipt := testReceipt()
			receipt.Snapshot.Paths = map[string]int{tt.path: 3}
			path := filepath.Join(configDir, tt.name+".json")
			unlock, err := LockReceipt(path)
			require.NoError(t, err)
			t.Cleanup(unlock)
			require.NoError(t, CreateReceipt(path, receipt))
			got, err := LoadReceipt(path)
			require.NoError(t, err)
			assert.Equal(t, map[string]int{tt.path: 3}, got.Snapshot.Paths)
			got.State, got.TaskID, got.ContextID = "TASK_STATE_COMPLETED", "task", "context"
			require.NoError(t, SaveReceipt(path, got))
			_, err = LoadReceipt(path)
			assert.NoError(t, err)
		})
	}
}

func TestReceiptWithPrivateKeyReasoningFailsClosed(t *testing.T) {
	configDir := filepath.Join(t.TempDir(), ".config", "drydock")
	require.NoError(t, os.MkdirAll(configDir, 0o700))
	header := "-----BEGIN PGP " + "PRIVATE KEY BLOCK-----"
	for _, tt := range []struct {
		name      string
		reasoning string
		deny      bool
	}{
		{name: "header line", reasoning: "Stored:\n" + header + "\nrest", deny: true},
		{name: "indented header line", reasoning: "  " + header, deny: true},
		{name: "header mentioned inline", reasoning: "The file names " + header + " in prose."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			receipt := testReceipt()
			receipt.State, receipt.TaskID, receipt.ContextID = "TASK_STATE_COMPLETED", "task", "context"
			receipt.Snapshot.Paths = map[string]int{".config/drydock/values.yaml": 3}
			receipt.Result = &Result{Base: receipt.Snapshot.Base, Head: receipt.Snapshot.Head, Findings: []Finding{
				{Severity: "low", Path: ".config/drydock/values.yaml", Line: 1, Reasoning: tt.reasoning},
			}}
			data, err := json.Marshal(receipt)
			require.NoError(t, err)
			path := filepath.Join(configDir, "stored.json")
			require.NoError(t, os.WriteFile(path, data, 0o600))
			t.Cleanup(func() { _ = os.Remove(path) })

			got, err := LoadReceipt(path)
			if tt.deny {
				require.ErrorContains(t, err, "nonempty bounded plain UTF-8 text")
				assert.Equal(t, Receipt{}, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, receipt, got)
		})
	}
}
