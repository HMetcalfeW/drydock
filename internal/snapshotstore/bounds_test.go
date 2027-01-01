package snapshotstore

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeProgram writes a script that a test runs. No process is started while the file is open: one would
// inherit it, and Linux then refuses to run the script ("text file busy").
func writeProgram(t *testing.T, path, script string) {
	t.Helper()
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	require.NoError(t, os.WriteFile(path, []byte(script), 0o700)) //nolint:gosec // it has to be runnable
}

// stubGit makes the store run script instead of git when the arguments hold on.
func (e *env) stubGit(t *testing.T, on, script string) {
	t.Helper()
	found, err := exec.LookPath("git")
	require.NoError(t, err)
	stub := filepath.Join(t.TempDir(), "git")
	text := "#!/bin/sh\ncase \"$*\" in\n*" + on + "*) " + script + " ;;\n*) exec '" + found + "' \"$@\" ;;\nesac\n"
	writeProgram(t, stub, text)
	// macOS is slow to start a new script the first time: not inside a deadline that a test sets.
	require.NoError(t, exec.CommandContext(t.Context(), stub, "version").Run()) //nolint:gosec // the stub
	e.store.git.path = stub
}

// wideTrees is a pack of nested trees of 6.7 MiB each, over empty files.
func wideTrees(t *testing.T, levels int) []byte {
	t.Helper()
	empty := blob("")
	fill := make([]entry, 1750)
	for i := range fill {
		fill[i] = entry{"100644", "b" + strconv.Itoa(10000+i) + strings.Repeat("n", 3994), empty.id()}
	}
	next := tree(entry{"100644", "x", empty.id()})
	objects := []object{empty, next}
	for range levels {
		next = tree(append([]entry{{"40000", "a", next.id()}}, fill...)...)
		objects = append(objects, next)
	}
	return pack(t, append(objects, commit(next))...)
}

// Every tree of the path ls-tree is on stays in its memory, however little the pack holds.
func TestUploadRefusesLargeTrees(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		levels, status int
	}{
		{"trees of 27 MiB together", 4, http.StatusOK},
		{"trees of 33 MiB together", 5, http.StatusUnprocessableEntity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, 250)
			body := wideTrees(t, tc.levels)
			assert.Less(t, len(body), testMiB)
			got := e.post(t, caller, body)
			require.Equal(t, tc.status, got.status, got.raw)
			if tc.status != http.StatusOK {
				assert.Equal(t, map[string]any{"error": "invalid_snapshot", "reason": reasonObjectTooLarge}, got.body)
			}
		})
	}
}

func TestGitAllocationLimit(t *testing.T) {
	t.Parallel()
	piece := blob(strings.Repeat("s", 0x10000))
	// The first is under the allocation limit, so git takes it and the store's own rule answers.
	for _, tc := range []struct {
		name   string
		copies int
		reason string
	}{
		{"a delta that makes 48 MiB", 768, reasonHasDelta},
		{"a delta that makes 100 MiB", 1600, reasonObjectTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			made := blob(strings.Repeat("s", tc.copies*0x10000))
			root := tree(entry{"100644", "f", made.id()}, entry{"100644", "g", piece.id()})
			got := newEnv(t, 200).post(t, caller, pack(t, piece, deltaBomb(piece, tc.copies), root, commit(root)))
			require.Equal(t, http.StatusUnprocessableEntity, got.status, got.raw)
			assert.Equal(t, map[string]any{"error": "invalid_snapshot", "reason": tc.reason}, got.body)
		})
	}
}

// core.bigFileThreshold lets a large file that is stored whole be checked and served without being held.
func TestUploadStreamsALargeWholeFile(t *testing.T) {
	t.Parallel()
	body, head := simple(t, map[string]string{"big": strings.Repeat("\x00", 70*testMiB)})
	e := newEnv(t, 100)
	got := e.post(t, caller, body)
	require.Equal(t, http.StatusOK, got.status, got.raw)

	server := httptest.NewServer(e.store.ReadHandler())
	t.Cleanup(server.Close)
	dir := t.TempDir()
	mustGit(t, dir, "clone", "--quiet", "--depth=1", server.URL+"/"+caller+"/"+head, "copy")
	info, err := os.Stat(filepath.Join(dir, "copy", "big"))
	require.NoError(t, err)
	assert.Equal(t, int64(70*testMiB), info.Size())
}

func TestRepositoryConfig(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "[core]\n\tbigFileThreshold = 1m\n\tdeltaBaseCacheLimit = 16m\n[pack]\n\twindow = 0\n\tthreads = 1\n",
		repositoryConfig)
	e := newEnv(t, 1)
	body, head := simple(t, map[string]string{"a": "alpha"})
	require.Equal(t, http.StatusOK, e.post(t, caller, body).status)
	kept, err := os.ReadFile(filepath.Join(e.root, caller, head, "config")) //nolint:gosec // test
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(string(kept), repositoryConfig))
}

func TestDiskIsCountedInBlocks(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	body, head := simple(t, map[string]string{"a": "alpha"})
	require.Equal(t, http.StatusOK, e.post(t, caller, body).status)
	var want, files, directories int64
	require.NoError(t, filepath.WalkDir(filepath.Join(e.root, caller, head), func(_ string, d fs.DirEntry, err error) error {
		require.NoError(t, err)
		if d.IsDir() {
			directories++
			want += 4096
			return nil
		}
		info, err := d.Info()
		require.NoError(t, err)
		files++
		want += (info.Size() + 4095) / 4096 * 4096
		return nil
	}))
	require.Greater(t, directories, int64(3))
	require.Greater(t, files, int64(3))
	assert.Equal(t, want, e.store.used)
}

func TestCheckDeadline(t *testing.T) {
	t.Parallel()
	for limit, want := range map[int]time.Duration{
		1: time.Minute + 50*time.Millisecond, 250: 72500 * time.Millisecond, 102400: time.Minute + 5120*time.Second,
	} {
		assert.Equal(t, want, newEnv(t, limit).store.checkTimeout, "%d MiB", limit)
	}

	e := newEnv(t, 1)
	body, _ := simple(t, map[string]string{"a": "alpha"})
	installed := e.store.git.path
	e.stubGit(t, "index-pack", "sleep 60")
	e.store.checkTimeout = 2 * time.Second
	got := e.post(t, caller, body)
	assert.Equal(t, http.StatusRequestEntityTooLarge, got.status, got.raw)
	assert.Empty(t, e.leftovers(t))

	// What a git that was cut off wrote of its last record judges nothing.
	e.store.git.path = installed
	e.stubGit(t, "ls-tree", "printf '100644 blob 0123'; sleep 60")
	got = e.post(t, caller, body)
	assert.Equal(t, http.StatusRequestEntityTooLarge, got.status, got.raw)

	e.store.git.path, e.store.checkTimeout = installed, time.Minute
	assert.Equal(t, http.StatusOK, e.post(t, caller, body).status, "the upload slot is free again")
}

// Only a git that gives up by itself says something about the snapshot. One that is not started, that a
// signal ends or that finds its disk or memory full is the store's own failure.
func TestCheckGitThatDoesNotFinish(t *testing.T) {
	t.Parallel()
	// Large enough beside the limit for the attributes to be read.
	body, _ := simple(t, map[string]string{".gitattributes": "*.c text\n", "big": strings.Repeat("b", 100<<10)})
	found, err := exec.LookPath("git")
	require.NoError(t, err)
	// Quoted for the stub's case patterns. No subtest name can hold one: it has no space.
	stages := []struct{ name, before, on string }{
		{"the pack", `"init --quiet"`, `"index-pack --fsck-objects"`},
		{"the objects", `"index-pack --fsck-objects"`, `"cat-file --batch-all-objects"`},
		{"the commit", `"cat-file --batch-all-objects"`, `"cat-file commit"`},
		{"the tree", `"cat-file commit"`, `"ls-tree -r"`},
		{"the attributes", `"ls-tree -r"`, `"cat-file blob"`},
	}
	const noRoom = "echo 'fatal: unable to write: No space left on device' >&2; exit 128"
	refused := map[string]any{"error": "invalid_snapshot", "reason": reasonBrokenObject}
	internal := map[string]any{"error": "internal"}
	full := map[string]any{"error": "store_full"}
	type failure struct {
		name, on, script string
		status           int
		want             map[string]any
	}
	cases := []failure{
		{"nothing fails", `"no such command"`, "exit 1", http.StatusOK, nil},
		{"no room for the repository", `"init --quiet"`, noRoom, http.StatusInsufficientStorage, full},
	}
	for _, s := range stages {
		cases = append(cases,
			failure{s.name + " gives up", s.on, "exit 128", http.StatusUnprocessableEntity, refused},
			failure{
				s.name + " killed", s.on, "echo 'fatal: quoted-content' >&2; kill -KILL $$",
				http.StatusInternalServerError, internal,
			},
			failure{
				s.name + " not started", s.before, "'" + found + `' "$@" && chmod -x "$0"`,
				http.StatusInternalServerError, internal,
			},
			failure{s.name + " with a full disk", s.on, noRoom, http.StatusInsufficientStorage, full},
			failure{
				s.name + " out of memory", s.on,
				"echo 'fatal: Out of memory, malloc failed (tried to allocate 64 bytes)' >&2; exit 128",
				http.StatusInternalServerError, internal,
			},
		)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, 1)
			e.stubGit(t, tc.on, tc.script)
			got := e.post(t, caller, body)
			require.Equal(t, tc.status, got.status, got.raw)
			if tc.want != nil {
				assert.Equal(t, tc.want, got.body)
				assert.Empty(t, e.leftovers(t))
			}
			logs := e.logs.String()
			if tc.status == http.StatusInternalServerError {
				assert.Contains(t, logs, `"level":"ERROR"`)
				assert.Contains(t, logs, `"reason":"git_did_not_finish"`)
			} else {
				assert.NotContains(t, logs, `"level":"ERROR"`)
			}
			assert.NotContains(t, logs, "quoted-content")
			assert.NotContains(t, logs+got.raw, "No space left")
		})
	}
}

// An upload sweeps first, so what has expired does not count against it.
func TestUploadSweepsFirst(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	body, head := simple(t, map[string]string{"a": "alpha"})
	require.Equal(t, http.StatusOK, e.post(t, caller, body).status)
	e.store.storage = e.store.used
	require.Equal(t, http.StatusInsufficientStorage, e.post(t, otherCaller, body).status)
	e.clock.advance(time.Hour)
	got := e.post(t, otherCaller, body)
	assert.Equal(t, http.StatusOK, got.status, got.raw)
	assert.NoDirExists(t, filepath.Join(e.root, caller, head))
}

func TestSweepThatCannotRemove(t *testing.T) {
	t.Parallel()
	require.NotZero(t, os.Getuid(), "root removes anything")
	body, head := simple(t, map[string]string{"a": "alpha"})
	lock := func(t *testing.T, dir string) {
		t.Helper()
		require.NoError(t, os.Chmod(dir, 0o500))       //nolint:gosec // a directory
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // a directory
	}
	expired := func(t *testing.T) (*env, int64) {
		t.Helper()
		e := newEnv(t, 1)
		require.Equal(t, http.StatusOK, e.post(t, caller, body).status)
		e.clock.advance(time.Hour)
		return e, e.store.used
	}

	t.Run("the removal fails", func(t *testing.T) {
		e, used := expired(t)
		dir := filepath.Join(e.root, caller, head)
		lock(t, filepath.Join(dir, "objects", "pack"))
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(e.root, "expired-1", "objects", "pack"), 0o700) }) //nolint:gosec // a directory
		e.store.Sweep()
		assert.NoDirExists(t, dir, "nothing is left to revive")
		assert.Empty(t, e.store.held)
		assert.Equal(t, used, e.store.used, "its bytes are still on the disk")
		assert.Contains(t, e.logs.String(), "an expired snapshot was not removed")

		got := e.post(t, caller, body)
		require.Equal(t, http.StatusOK, got.status, got.raw)
		assert.Equal(t, 2*used, e.store.used)
		assert.Equal(t, http.StatusOK, serve(t, e.store.ReadHandler(), httptest.NewRequestWithContext(t.Context(),
			http.MethodGet, "/"+caller+"/"+head+"/info/refs?service=git-upload-pack", nil)).status)
	})
	t.Run("the rename fails", func(t *testing.T) {
		e, used := expired(t)
		parent := filepath.Join(e.root, caller)
		lock(t, parent)
		e.store.Sweep()
		assert.DirExists(t, filepath.Join(parent, head))
		assert.Len(t, e.store.held, 1)
		assert.Equal(t, used, e.store.used)
		assert.Contains(t, e.logs.String(), "an expired snapshot was not removed")

		require.NoError(t, os.Chmod(parent, 0o700)) //nolint:gosec // a directory
		e.store.Sweep()
		assert.Empty(t, e.leftovers(t))
		assert.Zero(t, e.store.used)
	})
}

func TestReadsRunAtMostFour(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	body, head := simple(t, map[string]string{"a": "alpha"})
	require.Equal(t, http.StatusOK, e.post(t, caller, body).status)
	dir := t.TempDir()
	e.stubGit(t, "upload-pack", "mktemp '"+dir+"/started.XXXXXX' >/dev/null; n=0; while [ ! -e '"+dir+"/go' ] && [ $n -lt 3000 ]; do sleep 0.02; n=$((n+1)); done")
	started := func() int {
		names, err := filepath.Glob(filepath.Join(dir, "started.*"))
		require.NoError(t, err)
		return len(names)
	}
	read := func(ctx context.Context) answer {
		return serve(t, e.store.ReadHandler(), httptest.NewRequestWithContext(ctx, http.MethodPost,
			"/"+caller+"/"+head+"/git-upload-pack", strings.NewReader("0000")))
	}
	done := make(chan answer)
	for range 6 {
		go func() { done <- read(t.Context()) }()
	}
	require.Eventually(t, func() bool { return started() == 4 }, 30*time.Second, 10*time.Millisecond)
	assert.Never(t, func() bool { return started() > 4 }, 500*time.Millisecond, 20*time.Millisecond)

	gone, cancel := context.WithCancel(t.Context())
	cancel()
	assert.Equal(t, http.StatusServiceUnavailable, read(gone).status, "a request that ended stops waiting")

	require.NoError(t, os.WriteFile(filepath.Join(dir, "go"), nil, 0o600))
	for range 6 {
		assert.Equal(t, http.StatusOK, (<-done).status, "the others waited and were served")
	}
	assert.Equal(t, 6, started())
	assert.Empty(t, e.store.serving)

	t.Run("a wait past the deadline", func(t *testing.T) {
		for range cap(e.store.serving) {
			e.store.serving <- struct{}{}
		}
		e.store.serveTimeout = 100 * time.Millisecond
		got := read(t.Context())
		assert.Equal(t, http.StatusServiceUnavailable, got.status)
		assert.Equal(t, map[string]any{"error": "store_busy"}, got.body)
		assert.Contains(t, e.logs.String(), `"reason":"busy"`)
		assert.Equal(t, 6, started())
	})
}

func TestBrokenReadIsNotACleanAnswer(t *testing.T) {
	t.Parallel()
	body, head := simple(t, map[string]string{"a": "alpha"})
	refs, fetch := "/info/refs?service=git-upload-pack", "/git-upload-pack"
	for _, tc := range []struct {
		name, method, path, script, reason string
		// broken says part of an answer was out; otherwise the answer is 500.
		broken bool
	}{
		{"nothing written", "POST", fetch, "exit 1", "git_failed", false},
		{"no advertisement written", "GET", refs, "exit 1", "git_failed", false},
		{"nothing before the deadline", "POST", fetch, "sleep 60", "deadline", false},
		{"a few bytes", "POST", fetch, "printf partial; exit 1", "git_failed", true},
		{"more than a buffer", "POST", fetch, "head -c 100000 /dev/zero; exit 1", "git_failed", true},
		{"part of an advertisement", "GET", refs, "printf partial; exit 1", "git_failed", true},
		{"cut off by the deadline", "POST", fetch, "printf partial; sleep 60", "deadline", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, 1)
			require.Equal(t, http.StatusOK, e.post(t, caller, body).status)
			e.stubGit(t, "upload-pack", tc.script)
			if tc.reason == "deadline" {
				e.store.serveTimeout = 5 * time.Second
			}
			server := httptest.NewServer(e.store.ReadHandler())
			t.Cleanup(server.Close)
			r, err := http.NewRequestWithContext(t.Context(), tc.method, server.URL+"/"+caller+"/"+head+tc.path,
				bytes.NewReader(nil))
			require.NoError(t, err)
			// A new connection each time, so that the client does not send the request again.
			r.Close = true
			response, err := server.Client().Do(r)
			var got []byte
			if err == nil {
				got, err = io.ReadAll(response.Body)
				require.NoError(t, response.Body.Close())
			}
			if tc.broken {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, http.StatusInternalServerError, response.StatusCode)
				assert.JSONEq(t, `{"error":"internal"}`, string(got))
			}
			assert.Eventually(t, func() bool { return len(e.store.serving) == 0 }, 10*time.Second, 10*time.Millisecond)
			assert.Contains(t, e.logs.String(), `"reason":"`+tc.reason+`"`)
		})
	}
}

// The walk of a tree keeps object IDs and not the lines they came in, each of which holds a whole path. Not
// parallel: it reads the heap of the process.
func TestCheckDoesNotKeepPaths(t *testing.T) {
	const files, levels = 30000, 15
	var objects []object
	var entries []entry
	for i := range files {
		b := blob(strconv.Itoa(i))
		objects = append(objects, b)
		entries = append(entries, entry{"100644", "f" + strconv.Itoa(10000+i), b.id()})
	}
	root := tree(entries...)
	for range levels {
		objects = append(objects, root)
		root = tree(entry{"40000", strings.Repeat("d", 255), root.id()})
	}
	body := pack(t, append(objects, root, commit(root))...)
	e := newEnv(t, 150)

	var before, now runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	var most uint64
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			// The pause leaves the processor to the walk that is measured: collecting without one slows it many times.
			case <-time.After(10 * time.Millisecond):
				runtime.GC()
				runtime.ReadMemStats(&now)
				most = max(most, now.HeapAlloc)
			}
		}
	}()
	got := e.post(t, caller, body)
	close(stop)
	<-done

	require.Equal(t, http.StatusOK, got.status, got.raw)
	// The paths together are 110 MiB.
	assert.Less(t, most, before.HeapAlloc+50*testMiB)
}
