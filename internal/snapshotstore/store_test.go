package snapshotstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	caller      = "0123456789abcdef"
	otherCaller = "fedcba9876543210"
	testMiB     = 1 << 20
)

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type env struct {
	store *Store
	root  string
	clock *clock
	logs  *logBuffer
}

func newEnv(t *testing.T, limitMiB int) *env {
	t.Helper()
	e := &env{root: t.TempDir(), clock: &clock{now: time.Unix(1_000_000, 0)}, logs: &logBuffer{}}
	store, err := New(Config{
		Root: e.root, LimitMiB: limitMiB, StorageMiB: 64, Keep: time.Hour,
		Logger: slog.New(slog.NewJSONHandler(e.logs, nil)), Now: e.clock.Now,
	})
	require.NoError(t, err)
	e.store = store
	return e
}

type answer struct {
	status int
	body   map[string]any
	raw    string
	header http.Header
}

func serve(t *testing.T, h http.Handler, r *http.Request) answer {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	a := answer{status: w.Code, raw: w.Body.String(), header: w.Header()}
	_ = json.Unmarshal(w.Body.Bytes(), &a.body)
	return a
}

func (e *env) post(t *testing.T, fingerprint string, body []byte) answer {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/snapshots/"+fingerprint, bytes.NewReader(body))
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return serve(t, e.store.WriteHandler(), r)
}

func (e *env) get(t *testing.T, path string) answer {
	t.Helper()
	return serve(t, e.store.WriteHandler(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
}

// leftovers is what the root holds beside git's home.
func (e *env) leftovers(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(e.root)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		if entry.Name() != "home" {
			names = append(names, entry.Name())
		}
	}
	return names
}

func TestUploadKeepsASnapshot(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	src := source(t, map[string]string{"a.txt": "alpha", "sub/dir/b.txt": strings.Repeat("b", 5000), "empty": ""})
	require.NoError(t, os.Symlink("a.txt", filepath.Join(src, "link")))
	mustGit(t, src, "add", "-A")
	mustGit(t, src, "update-index", "--chmod=+x", "a.txt")
	head := commitTree(t, src)

	got := e.post(t, caller, packObjects(t, src, nil, head))
	require.Equal(t, http.StatusOK, got.status, got.raw)
	// a.txt and the link take a block each, b.txt two, the empty file none.
	assert.Equal(t, map[string]any{"commit": head, "files": 4.0, "bytes": 4.0 * 4096}, got.body)
	assert.Equal(t, "application/json", got.header.Get("Content-Type"))

	meta := e.get(t, "/snapshots/"+caller+"/"+head)
	require.Equal(t, http.StatusOK, meta.status, meta.raw)
	assert.Equal(t, map[string]any{"files": 4.0, "bytes": 4.0 * 4096}, meta.body)
	for name, path := range map[string]string{
		"another caller": "/snapshots/" + otherCaller + "/" + head,
		"another commit": "/snapshots/" + caller + "/" + strings.Repeat("0", 40),
	} {
		missing := e.get(t, path)
		assert.Equal(t, http.StatusNotFound, missing.status, name)
		assert.Equal(t, map[string]any{"error": "not_found"}, missing.body, name)
	}
	assert.Equal(t, []string{caller}, e.leftovers(t))
	assert.Contains(t, e.logs.String(), head)
	assert.NotContains(t, e.logs.String(), "a.txt")
}

func TestUploadRefusesASnapshot(t *testing.T) {
	t.Parallel()
	const secret = "private-name"
	content := blob("content")
	root := tree(entry{"100644", secret, content.id()})
	good := commit(root)
	// named is a pack whose one file has this name and mode.
	named := func(mode, name string) []byte {
		r := tree(entry{mode, name, content.id()})
		return pack(t, content, r, commit(r))
	}
	src := source(t, map[string]string{secret: "first\n"})
	first := commitTree(t, src)
	stage(t, src, map[string]string{secret: "first\nsecond\n"})
	second := commitTree(t, src, first)
	mustGit(t, src, "tag", "-a", "-m", "tag", "v1", first)
	tagged := mustGit(t, src, "rev-parse", "v1")
	whole := packObjects(t, src, nil, first)

	// A thin pack leaves out the base of a delta.
	big := strings.Repeat("a line that a delta can copy\n", 2000)
	thinSrc := source(t, map[string]string{"f": big})
	base := commitTree(t, thinSrc)
	stage(t, thinSrc, map[string]string{"f": big + "one more\n"})
	thin := packObjects(t, thinSrc, []string{"--thin", "--window=10"}, commitTree(t, thinSrc, base), "^"+base)

	parent := strings.Repeat("1", 40)
	flipped := slices.Clone(whole)
	flipped[len(flipped)-1] ^= 1
	version := slices.Clone(whole[:len(whole)-20])
	version[7] = 9

	spare := blob("spare")
	small := blob(strings.Repeat("s", 0x10000))
	bombRoot := tree(entry{"100644", "bomb", strings.Repeat("2", 40)})

	for _, tc := range []struct {
		name, reason string
		pack         []byte
	}{
		{"nothing", reasonNotAPack, nil},
		{"not a pack", reasonNotAPack, bytes.Repeat([]byte("x"), 100)},
		{"a truncated pack", reasonNotAPack, whole[:len(whole)-30]},
		{"a wrong checksum", reasonNotAPack, flipped},
		{"an unknown version", reasonNotAPack, sealed(version)},
		{"a cut pack with a right checksum", reasonBrokenObject, sealed(slices.Clone(whole[:len(whole)-40]))},
		{"a thin pack", reasonBrokenObject, thin},
		{"a missing blob", reasonBrokenObject, pack(t, root, good)},
		{"a missing tree", reasonBrokenObject, pack(t, content, good)},
		{"a missing subtree", reasonBrokenObject, func() []byte {
			r := tree(entry{"40000", "d", root.id()})
			return pack(t, r, commit(r))
		}()},
		{"a file entry that is a tree", reasonBrokenObject, func() []byte {
			r := tree(entry{"100644", "f", root.id()})
			return pack(t, content, root, r, commit(r))
		}()},
		{"a .git entry", reasonBrokenObject, named("100644", ".git")},
		{"a .GIT entry", reasonBrokenObject, named("100644", ".GIT")},
		{"a short name of .git", reasonBrokenObject, named("100644", "git~1")},
		{"a .. entry", reasonBrokenObject, named("100644", "..")},
		{"a . entry", reasonBrokenObject, named("100644", ".")},
		{"a path as a name", reasonBrokenObject, named("100644", "a/b")},
		{"a name twice", reasonBrokenObject, func() []byte {
			r := tree(entry{"100644", "a", content.id()}, entry{"100644", "a", content.id()})
			return pack(t, content, r, commit(r))
		}()},
		{"a name too long for one line", reasonBrokenObject, named("100644", strings.Repeat("n", 64<<10))},
		// fsck allows each name; together they pass the line that is read from git.
		{"a path too long for one line", reasonBrokenObject, func() []byte {
			objects := []object{content}
			id, mode := content.id(), "100644"
			for range maxRecord/4000 + 1 {
				r := tree(entry{mode, strings.Repeat("n", 4000), id})
				objects = append(objects, r)
				id, mode = r.id(), "40000"
			}
			return pack(t, append(objects, commit(objects[len(objects)-1]))...)
		}()},
		// cat-file lists one of the two, so a delta of the other would not be seen.
		{"an object twice", reasonBrokenObject, pack(t, content, content, root, good)},
		{"a commit too large to read", reasonBrokenObject, func() []byte {
			c := good
			c.data = append(slices.Clone(c.data), bytes.Repeat([]byte("m"), maxCommitBytes)...)
			return pack(t, content, root, c)
		}()},
		{"no commit", reasonNotOneCommit, pack(t, content, root)},
		{"two commits", reasonNotOneCommit, packObjects(t, src, nil, second)},
		{"a parent left out", reasonHasParent, pack(t, content, root, commit(root, parent))},
		{"a parent that git left out", reasonHasParent, packObjects(t, src, nil, second, "^"+first)},
		{"a tag", reasonHasTag, packObjects(t, src, nil, tagged)},
		{"a gitlink", reasonBadMode, func() []byte {
			r := tree(entry{"100644", "a", content.id()}, entry{"160000", "module", parent})
			return pack(t, content, r, commit(r))
		}()},
		{"a blob nothing names", reasonUnreferenced, pack(t, content, spare, root, good)},
		{"a tree nothing names", reasonUnreferenced, pack(t, content, root, tree(entry{"100644", "x", content.id()}), good)},
		{"an empty tree nothing names", reasonUnreferenced, pack(t, content, tree(), root, good)},
		{"an empty tree left out", reasonBrokenObject, pack(t, commit(tree()))},
		{"a huge tree", reasonObjectTooLarge, pack(t, object{kind: packTree, declared: 1 << 30, data: []byte("x")})},
		{"a delta that expands past the allocation limit", reasonObjectTooLarge,
			pack(t, small, deltaBomb(small, 3000), bombRoot, commit(bombRoot))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, 2)
			got := e.post(t, caller, tc.pack)
			assert.Equal(t, http.StatusUnprocessableEntity, got.status, got.raw)
			assert.Equal(t, map[string]any{"error": "invalid_snapshot", "reason": tc.reason}, got.body)
			assert.Empty(t, e.leftovers(t))
			assert.NotContains(t, e.logs.String(), secret)
			assert.Contains(t, e.logs.String(), tc.reason)
		})
	}
}

func TestUploadRefusesWhatIsTooLarge(t *testing.T) {
	t.Parallel()
	// fan is a tree that repeats its one subtree: a few small objects that a checkout turns into a great many.
	fan := func(leaf object, leafMode string, levels int) []byte {
		objects := []object{leaf}
		mode, id := leafMode, leaf.id()
		for range levels {
			var entries []entry
			for i := range 20 {
				entries = append(entries, entry{mode, "n" + strconv.Itoa(100+i), id})
			}
			next := tree(entries...)
			objects = append(objects, next)
			mode, id = "40000", next.id()
		}
		root := objects[len(objects)-1]
		return pack(t, append(objects, commit(root))...)
	}
	of := func(files map[string]string) []byte {
		p, _ := simple(t, files)
		return p
	}
	zeros := strings.Repeat("\x00", 64*testMiB)
	many := []object{}
	for i := range 600 {
		many = append(many, blob(strconv.Itoa(i)))
	}

	for _, tc := range []struct {
		name     string
		pack     []byte
		estimate float64
		// small says the pack is far smaller than what it would unpack to.
		small bool
	}{
		{"a body over the limit", bytes.Repeat([]byte("x"), 2*testMiB), 2, false},
		{"files that add up to more", of(map[string]string{"a": strings.Repeat("a", testMiB/2), "b": strings.Repeat("b", testMiB/2+1)}), 2, false},
		{"a small pack of a huge blob", of(map[string]string{"zeros": zeros}), 64, true},
		{"a tree of repeated subtrees", fan(blob(""), "100644", 4), 2, true},
		{"a tree of empty directories", fan(tree(), "40000", 4), 2, true},
		{"more objects than a checkout could use", pack(t, many...), 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, 1)
			got := e.post(t, caller, tc.pack)
			assert.Equal(t, http.StatusRequestEntityTooLarge, got.status, got.raw)
			assert.Equal(t, map[string]any{"error": "too_large", "limit_mib": 1.0, "estimate_mib": tc.estimate}, got.body)
			assert.Empty(t, e.leftovers(t))
			if tc.small {
				assert.Less(t, len(tc.pack), testMiB/4, "the pack itself is small")
			}
		})
	}
}

// A pack that git made of one commit passes, however often an object appears in its tree.
func TestUploadKeepsAnHonestPack(t *testing.T) {
	t.Parallel()
	const empty = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
	same := strings.Repeat("the same content\n", 500)
	src := source(t, map[string]string{
		"a": same, "copy": same, "nearly": same + "more\n", "one/x": "x", "one/y": same,
		"two/x": "x", "two/y": same, "deep/one/x": "x", "deep/one/y": same, "names-a": "a",
	})
	require.NoError(t, os.Symlink("a", filepath.Join(src, "link")))
	require.NoError(t, os.Symlink("one", filepath.Join(src, "to-a-directory")))
	mustGit(t, src, "add", "-A")
	staged := mustGit(t, src, "write-tree")
	listed := mustGit(t, src, "ls-tree", staged)
	// git's index holds no empty directory: the tree that does is made by hand, with it twice.
	withEmpty, err := runGit(t, src, nil, listed+"\n040000 tree "+empty+"\tnone\n040000 tree "+empty+"\tnothing\n", "mktree")
	require.NoError(t, err, withEmpty)

	for _, tc := range []struct {
		name, tree string
		files      float64
	}{
		{"repeated files and directories, links", staged, 12},
		{"empty directories", strings.TrimSpace(withEmpty), 12},
		{"nothing at all", empty, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			head := mustGit(t, src, "commit-tree", "-m", "snapshot", tc.tree)
			got := newEnv(t, 1).post(t, caller, packObjects(t, src, nil, head))
			require.Equal(t, http.StatusOK, got.status, got.raw)
			assert.InDelta(t, tc.files, got.body["files"], 0)
		})
	}
}

// The longest path that Linux opens passes, and no longer one, of a file or of a directory.
func TestUploadRefusesLongPaths(t *testing.T) {
	t.Parallel()
	content := blob("content")
	// nested is a pack of the entry at the end of levels directories with names of length bytes.
	nested := func(levels, length int, last entry, sent ...object) []byte {
		root := tree(last)
		for range levels {
			sent = append(sent, root)
			root = tree(entry{"40000", strings.Repeat("d", length), root.id()})
		}
		return pack(t, append(sent, root, commit(root))...)
	}
	// 15 names of 255 bytes, each with its slash, leave 255 bytes to 4,095.
	file := func(length int) []byte {
		return nested(15, 255, entry{"100644", strings.Repeat("f", length), content.id()}, content)
	}
	directory := func(length int) []byte {
		return nested(15, 255, entry{"40000", strings.Repeat("e", length), tree().id()}, tree())
	}
	for _, tc := range []struct {
		name    string
		pack    []byte
		refused bool
	}{
		{"a file path of 4,095 bytes", file(255), false},
		{"a file path of 4,096 bytes", file(256), true},
		{"a directory path of 4,095 bytes", directory(255), false},
		{"a directory path of 4,096 bytes", directory(256), true},
		{"a deep tree with long paths", nested(1900, 30, entry{"100644", "f", content.id()}, content), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, 8)
			got := e.post(t, caller, tc.pack)
			if !tc.refused {
				require.Equal(t, http.StatusOK, got.status, got.raw)
				return
			}
			assert.Equal(t, http.StatusUnprocessableEntity, got.status, got.raw)
			assert.Equal(t, map[string]any{"error": "invalid_snapshot", "reason": reasonBrokenObject}, got.body)
			assert.Empty(t, e.leftovers(t))
		})
	}
}

// A pack holds every object whole: a clone rebuilds an object of a chain of deltas from its bases.
func TestUploadRefusesDeltas(t *testing.T) {
	t.Parallel()
	one, two := blob(strings.Repeat("a line of a file\n", 100)), blob(strings.Repeat("a line of a file\n", 101))
	root := tree(entry{"100644", "one", one.id()}, entry{"100644", "two", two.id()})
	head := commit(root)
	byID := deltaTo(one, two)
	byOffset := byID
	byOffset.kind = packOfsDelta
	for _, tc := range []struct {
		name, reason string
		sent         []object
	}{
		{"every object whole", "", []object{one, two}},
		{"a delta that names its base", reasonHasDelta, []object{one, byID}},
		{"a delta that says where its base is", reasonHasDelta, []object{one, byOffset}},
		// cat-file lists the file once, and may say that it is whole.
		{"a second copy that is a delta", reasonBrokenObject, []object{one, two, byID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, 2)
			got := e.post(t, caller, pack(t, append(slices.Clone(tc.sent), root, head)...))
			if tc.reason == "" {
				require.Equal(t, http.StatusOK, got.status, got.raw)
				return
			}
			assert.Equal(t, http.StatusUnprocessableEntity, got.status, got.raw)
			assert.Equal(t, map[string]any{"error": "invalid_snapshot", "reason": tc.reason}, got.body)
			assert.Empty(t, e.leftovers(t))
		})
	}
}

// The growth factors of internal/orchestration/repo_size_test.go: each case is within a limit of ten blocks
// times its factor with ten blocks of files, and over it with one byte more, so the factor is exactly that.
func TestCheckoutGrowth(t *testing.T) {
	t.Parallel()
	const (
		identLine  = "*.c ident\n"
		bothLine   = "*.c ident working-tree-encoding=UTF-32\n"
		oneMoreSet = "*.ps1 working-tree-encoding=UTF-16\n"
	)
	root := func(content ...string) map[string]string {
		files := map[string]string{".gitattributes": content[0]}
		for i, c := range content[1:] {
			files["a/b"+strconv.Itoa(i)+"/.gitattributes"] = c
		}
		return files
	}
	for _, tc := range []struct {
		name   string
		files  map[string]string
		factor int64
	}{
		{"ident", root(identLine), 12},
		{"an encoding", root("*.ps1 text working-tree-encoding=UTF-32\n"), 4},
		{"both on one line", root(bothLine), 48},
		{"both in two files", root(identLine, oneMoreSet), 48},
		{"in a nested directory", map[string]string{"a/b/c/.gitattributes": identLine}, 12},
		{"through a macro", root("[attr]big ident working-tree-encoding=UTF-32\n*.c big\n"), 48},
		{"a macro of one file used in another", root("[attr]big ident\n", "*.c big\n"), 12},
		{"each setting counts once", root(identLine, "*.h ident\n"), 12},
		{"tabs and CRLF", root("*.c\tident\r\n"), 12},
		{"after a quoted pattern with no blank", root("\"a b.c\"ident\n"), 12},
		{"before a NUL, where git ends the line", root("*.c ident\x00junk\n"), 12},
		{"a pattern with the word in it", root("identity/*.go text\nsrc/ident.c text\n"), 1},
		{"unset", root("*.c -ident !ident -working-tree-encoding\n"), 1},
		{"a value, not set", root("*.c ident=no\n*.d working-tree-encoding\n"), 1},
		{"line endings", root("* text=auto eol=crlf\n"), 1},
		{"no words", root(""), 1},
		{"a comment", root("# *.c ident working-tree-encoding=UTF-32\n"), 1},
		{"a comment after blanks", root(" \t #ident ident\n"), 1},
		{"a comment after a CR", root("\r# *.c ident\r\n"), 1},
		{"#ident as a pattern after a blank line", root("\n#ident ident\n"), 1},
		{"a CR does not end a comment", root("# note\r*.c ident\n"), 1},
		{"the line after a comment", root("# note\n*.c ident\n"), 12},
		{"a quoted pattern that starts with #", root("\"#a\" ident\n"), 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, 1)
			e.store.limit = tc.factor * 10 * diskBlock
			blocks := 10
			for _, content := range tc.files {
				if content != "" {
					blocks-- // an empty file takes no block
				}
			}
			for _, c := range []struct{ size, status int }{
				{blocks * diskBlock, http.StatusOK},
				{blocks*diskBlock + 1, http.StatusRequestEntityTooLarge},
			} {
				files := map[string]string{"big.bin": strings.Repeat("x", c.size)}
				maps.Copy(files, tc.files)
				got := e.post(t, caller, nested(t, files))
				assert.Equal(t, c.status, got.status, "%d bytes: %s", c.size, got.raw)
			}
		})
	}
}

// nested is a pack of one commit with files at these slash paths.
func nested(t *testing.T, files map[string]string) []byte {
	t.Helper()
	src := source(t, files)
	return packObjects(t, src, nil, commitTree(t, src))
}

func TestCheckoutReadsOfAttributes(t *testing.T) {
	t.Parallel()
	// long is n bytes of short lines: git refuses a line of .gitattributes over 2048 bytes.
	long := func(n int) string { return strings.Repeat("#\n", n)[:n] }
	distinctFiles := func(n int) map[string]string {
		files := map[string]string{}
		for i := range n {
			files["d"+strconv.Itoa(i)+"/.gitattributes"] = "f" + strconv.Itoa(i) + " text\n"
		}
		return files
	}
	same := map[string]string{}
	for i := range 40 {
		same["d"+strconv.Itoa(i)+"/.gitattributes"] = "* text\n"
	}
	big := func(n int, files map[string]string) map[string]string {
		files = maps.Clone(files)
		files["big.bin"] = strings.Repeat("x", n)
		return files
	}
	for _, tc := range []struct {
		name   string
		files  map[string]string
		status int
		// limit in bytes, when not 1 MiB.
		limit int64
	}{
		{"48 times still fits", big(testMiB/48-2*diskBlock, map[string]string{".gitattributes": "*.c ident working-tree-encoding=UTF-32\n"}), 200, 0},
		{"16 distinct files", big(testMiB/2, distinctFiles(16)), 200, 0},
		{"17 distinct files", big(testMiB/2, distinctFiles(17)), 413, 0},
		// Each file is one block, so 48 times these 17 is just within this limit.
		{"17 distinct files where 48 times fits", big(0, distinctFiles(17)), 200, 48 * 17 * diskBlock},
		{"one file 40 times", big(testMiB/4, same), 200, 0},
		{"a file of 64 KiB", big(0, map[string]string{".gitattributes": long(maxAttributeBytes)}), 200, 0},
		{"a file over 64 KiB", big(0, map[string]string{".gitattributes": long(maxAttributeBytes + 1)}), 413, 0},
		{"other names", big(testMiB/2, map[string]string{"a.gitattributes": "*.c ident\n", ".gitattributes.in": "*.c ident\n", "x/.gitattributes.d/y": "*.c ident\n"}), 200, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, 1)
			if tc.limit != 0 {
				e.store.limit = tc.limit
			}
			got := e.post(t, caller, nested(t, tc.files))
			assert.Equal(t, tc.status, got.status, got.raw)
		})
	}
}

func TestUploadAgain(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	body, head := simple(t, map[string]string{"a": "alpha"})
	first := e.post(t, caller, body)
	require.Equal(t, http.StatusOK, first.status, first.raw)
	dir := filepath.Join(e.root, caller, head)
	before, err := os.Stat(dir)
	require.NoError(t, err)
	used := e.store.used

	e.clock.advance(50 * time.Minute)
	second := e.post(t, caller, body)
	require.Equal(t, http.StatusOK, second.status, second.raw)
	assert.Equal(t, first.body, second.body)
	after, err := os.Stat(dir)
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after), "the kept repository is the first one")
	assert.Equal(t, used, e.store.used)
	assert.Equal(t, []string{caller}, e.leftovers(t))

	// The keep time started again.
	e.clock.advance(50 * time.Minute)
	assert.Equal(t, http.StatusOK, e.get(t, "/snapshots/"+caller+"/"+head).status)

	t.Run("a full store still takes a held one", func(t *testing.T) {
		e.store.storage = 1
		assert.Equal(t, http.StatusOK, e.post(t, caller, body).status)
		full := e.post(t, otherCaller, body)
		assert.Equal(t, http.StatusInsufficientStorage, full.status)
		assert.Equal(t, map[string]any{"error": "store_full"}, full.body)
		assert.Equal(t, []string{caller}, e.leftovers(t))
	})
}

func TestExpiry(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	body, head := simple(t, map[string]string{"a": "alpha"})
	other, otherHead := simple(t, map[string]string{"b": "beta"})
	require.Equal(t, http.StatusOK, e.post(t, caller, body).status)
	e.clock.advance(30 * time.Minute)
	require.Equal(t, http.StatusOK, e.post(t, caller, other).status)
	meta := "/snapshots/" + caller + "/" + head

	e.clock.advance(30*time.Minute - time.Nanosecond)
	e.store.Sweep()
	assert.Equal(t, http.StatusOK, e.get(t, meta).status, "not yet")

	e.clock.advance(time.Nanosecond)
	assert.Equal(t, http.StatusNotFound, e.get(t, meta).status, "expired before any sweep")
	assert.Equal(t, http.StatusNotFound, serve(t, e.store.ReadHandler(), httptest.NewRequestWithContext(t.Context(),
		http.MethodGet, "/"+caller+"/"+head+"/info/refs?service=git-upload-pack", nil)).status)
	e.store.Sweep()
	assert.NoDirExists(t, filepath.Join(e.root, caller, head))
	assert.DirExists(t, filepath.Join(e.root, caller, otherHead))

	e.clock.advance(time.Hour)
	e.store.Sweep()
	assert.Empty(t, e.leftovers(t))
	assert.Zero(t, e.store.used)
	assert.Empty(t, e.store.held)
}

// A request that is being served keeps its snapshot past the keep time.
func TestSweepWaitsForARunningClone(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	body, head := simple(t, map[string]string{"a": "alpha"})
	require.Equal(t, http.StatusOK, e.post(t, caller, body).status)

	reading := make(chan struct{})
	pipe, send := io.Pipe()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/"+caller+"/"+head+"/git-upload-pack",
		&signalling{Reader: pipe, started: reading})
	request.Header.Set("Git-Protocol", "version=2")
	done := make(chan answer)
	go func() { done <- serve(t, e.store.ReadHandler(), request) }()
	<-reading

	e.clock.advance(2 * time.Hour)
	e.store.Sweep()
	assert.DirExists(t, filepath.Join(e.root, caller, head))

	line := func(s string) string {
		const digits = "0123456789abcdef"
		n := len(s) + 4
		return string([]byte{digits[n>>12&15], digits[n>>8&15], digits[n>>4&15], digits[n&15]}) + s
	}
	_, err := io.WriteString(send, line("command=fetch\n")+"0001"+line("want "+head+"\n")+line("done\n")+"0000")
	require.NoError(t, err)
	require.NoError(t, send.Close())
	got := <-done
	assert.Equal(t, http.StatusOK, got.status)
	assert.Contains(t, got.raw, "PACK")

	e.store.Sweep()
	assert.NoDirExists(t, filepath.Join(e.root, caller, head))
}

type signalling struct {
	io.Reader
	once    sync.Once
	started chan struct{}
}

func (s *signalling) Read(p []byte) (int, error) {
	s.once.Do(func() { close(s.started) })
	return s.Reader.Read(p)
}

func TestUploadOneAtATime(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	body, _ := simple(t, map[string]string{"a": "alpha"})
	reading := make(chan struct{})
	pipe, send := io.Pipe()
	slow := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/snapshots/"+caller,
		&signalling{Reader: pipe, started: reading})
	slow.ContentLength = int64(len(body))
	slow.Header.Set("Content-Length", strconv.Itoa(len(body)))
	done := make(chan answer)
	go func() { done <- serve(t, e.store.WriteHandler(), slow) }()
	<-reading

	busy := e.post(t, otherCaller, body)
	assert.Equal(t, http.StatusServiceUnavailable, busy.status)
	assert.Equal(t, map[string]any{"error": "store_busy"}, busy.body)

	_, err := send.Write(body)
	require.NoError(t, err)
	require.NoError(t, send.Close())
	assert.Equal(t, http.StatusOK, (<-done).status)
	assert.Equal(t, http.StatusOK, e.post(t, otherCaller, body).status)
}

func TestWriteRoutes(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	commit := strings.Repeat("a", 40)
	for _, tc := range []struct {
		method, path string
		status       int
		code         string
	}{
		{http.MethodGet, "/readyz", 200, ""},
		{http.MethodPost, "/readyz", 405, "method_not_allowed"},
		{http.MethodGet, "/snapshots/" + caller, 405, "method_not_allowed"},
		{http.MethodPut, "/snapshots/" + caller, 405, "method_not_allowed"},
		{http.MethodPost, "/snapshots/" + caller + "/" + commit, 405, "method_not_allowed"},
		{http.MethodDelete, "/snapshots/" + caller + "/" + commit, 405, "method_not_allowed"},
		{http.MethodPost, "/snapshots", 404, "not_found"},
		{http.MethodPost, "/snapshots/", 404, "not_found"},
		{http.MethodPost, "/snapshots/" + caller[1:], 404, "not_found"},
		{http.MethodPost, "/snapshots/" + strings.ToUpper(caller), 404, "not_found"},
		{http.MethodPost, "/snapshots/" + caller + "?x=1", 404, "not_found"},
		{http.MethodPost, "/snapshots/%30" + caller[1:], 404, "not_found"},
		{http.MethodGet, "/snapshots/" + caller + "/../" + caller, 404, "not_found"},
		{http.MethodGet, "/" + caller + "/" + commit + "/info/refs?service=git-upload-pack", 404, "not_found"},
		{http.MethodPost, "/" + caller + "/" + commit + "/git-upload-pack", 404, "not_found"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			got := serve(t, e.store.WriteHandler(), httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, nil))
			assert.Equal(t, tc.status, got.status, got.raw)
			if tc.code != "" {
				assert.Equal(t, map[string]any{"error": tc.code}, got.body)
			}
		})
	}
}

func TestUploadNeedsALength(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	server := httptest.NewServer(e.store.WriteHandler())
	t.Cleanup(server.Close)
	for name, request := range map[string]string{
		"no length": "POST /snapshots/" + caller + " HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n",
		"chunked":   "POST /snapshots/" + caller + " HTTP/1.1\r\nHost: x\r\nConnection: close\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", server.Listener.Addr().String())
			require.NoError(t, err)
			defer func() { _ = conn.Close() }()
			_, err = io.WriteString(conn, request)
			require.NoError(t, err)
			reply, err := io.ReadAll(conn)
			require.NoError(t, err)
			assert.Contains(t, string(reply), "411 Length Required")
			assert.Contains(t, string(reply), `{"error":"length_required"}`)
		})
	}
}

func TestUploadThatStopsShort(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	body, _ := simple(t, map[string]string{"a": "alpha"})
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/snapshots/"+caller, bytes.NewReader(body))
	r.ContentLength = int64(len(body)) + 1
	r.Header.Set("Content-Length", strconv.Itoa(len(body)+1))
	got := serve(t, e.store.WriteHandler(), r)
	assert.Equal(t, map[string]any{"error": "invalid_snapshot", "reason": reasonNotAPack}, got.body)
	assert.Empty(t, e.leftovers(t))
}

func TestUploadCheckDeadline(t *testing.T) {
	t.Parallel()
	e := newEnv(t, 1)
	e.store.checkTimeout = time.Nanosecond
	body, _ := simple(t, map[string]string{"a": "alpha"})
	got := e.post(t, caller, body)
	assert.Equal(t, http.StatusRequestEntityTooLarge, got.status, got.raw)
	assert.Empty(t, e.leftovers(t))
}

func TestStoreFailures(t *testing.T) {
	t.Parallel()
	body, _ := simple(t, map[string]string{"private-name": "alpha"})
	t.Run("the root is gone", func(t *testing.T) {
		e := newEnv(t, 1)
		require.NoError(t, os.RemoveAll(e.root))
		got := e.post(t, caller, body)
		assert.Equal(t, http.StatusInternalServerError, got.status)
		assert.Equal(t, map[string]any{"error": "internal"}, got.body)
	})
	t.Run("git is gone", func(t *testing.T) {
		e := newEnv(t, 1)
		e.store.git.path = filepath.Join(e.root, "absent")
		assert.Equal(t, http.StatusInternalServerError, e.post(t, caller, body).status)
		assert.Empty(t, e.leftovers(t))
	})
	t.Run("a full disk is a full store", func(t *testing.T) {
		e := newEnv(t, 1)
		assert.Equal(t, refuseFull, e.store.internal("x", &fs.PathError{Op: "write", Err: syscall.ENOSPC}))
	})
	t.Run("git's words are never written", func(t *testing.T) {
		e := newEnv(t, 1)
		failed := &gitError{err: errors.New("exit status 128"), stderr: "fatal: private-name"}
		assert.Equal(t, refuseInternal, e.store.internal("x", failed))
		assert.Contains(t, e.logs.String(), "exit status 128")
		assert.NotContains(t, e.logs.String(), "private-name")
		assert.NotContains(t, failed.Error(), "private-name")
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		assert.Equal(t, refuseInternal, e.store.failedCheck(ctx, failed), "a caller that went away")
	})
}

func TestNew(t *testing.T) {
	config := func(root string) Config {
		return Config{Root: root, LimitMiB: 1, StorageMiB: 64, Keep: time.Hour, Logger: slog.New(slog.DiscardHandler)}
	}
	t.Run("the root is emptied of leftovers", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(root, caller, "old", "objects"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(root, "incoming-1"), []byte("x"), 0o600))
		s, err := New(config(root))
		require.NoError(t, err)
		assert.NotNil(t, s.now, "the clock defaults")
		entries, err := os.ReadDir(root)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Equal(t, "home", entries[0].Name())
	})
	t.Run("a root that cannot be made", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(file, nil, 0o600))
		_, err := New(config(filepath.Join(file, "root")))
		assert.ErrorContains(t, err, "empty the root")
	})
	t.Run("no git", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		_, err := New(config(t.TempDir()))
		assert.ErrorContains(t, err, "git")
	})
}

// The deadline ends what git started too.
func TestGitDeadlineKillsTheGroup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	child := filepath.Join(dir, "child")
	fake := filepath.Join(dir, "git")
	script := "#!/bin/sh\nsleep 60 &\necho $! >\"" + child + "\"\necho started\nwait\n"
	require.NoError(t, os.WriteFile(fake, []byte(script), 0o700)) //nolint:gosec // a test stub
	g := git{path: fake, home: dir}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.NoError(t, g.each(ctx, '\n', func(string) bool { return false }), "a visit that stops kills git")

	data, err := os.ReadFile(child) //nolint:gosec // test
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	assert.Eventually(t, func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }, 10*time.Second, 10*time.Millisecond)

	short, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	assert.Error(t, g.run(short, nil, io.Discard, nil))
}

func TestGitEnvironment(t *testing.T) {
	t.Parallel()
	g := git{path: "/usr/bin/git", home: "/nowhere"}
	assert.Equal(t, []string{
		"PATH=/usr/bin:/usr/bin:/bin", "LANG=C", "HOME=/nowhere", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_ALLOC_LIMIT=64m",
	}, g.command(t.Context()).Env)
	var kept tail
	_, _ = kept.Write(bytes.Repeat([]byte("a"), maxStderr))
	_, _ = kept.Write([]byte("end"))
	assert.Len(t, kept, maxStderr)
	assert.True(t, strings.HasSuffix(string(kept), "aend"))
}
