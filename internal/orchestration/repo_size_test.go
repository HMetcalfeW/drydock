package orchestration

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // Git names a blob by its SHA-1.
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testMiB = 1 << 20

// treeOf is a tree list as api.github.com sends it, with one blob per size.
func treeOf(sizes ...int64) string {
	entries := []string{`{"path":"dir","mode":"040000","type":"tree","sha":"a","url":"u"}`, `{"path":"sub","mode":"160000","type":"commit","sha":"b"}`}
	for i, size := range sizes {
		entries = append(entries, `{"path":"f`+strconv.Itoa(i)+`","mode":"100644","type":"blob","sha":"c","size":`+strconv.FormatInt(size, 10)+`,"url":"u"}`)
	}
	return `{"sha":"` + testRepoCommit + `","url":"u","tree":[` + strings.Join(entries, ",") + `],"truncated":false}`
}

// gitHubSize is a complete list of one small file.
func gitHubSize() http.HandlerFunc { return reply(http.StatusOK, treeOf(12)) }

func isSizeRequest(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, "/repos/") }

type rawOriginKey struct{}

// asRaw marks what reaches the server that stands for raw.githubusercontent.com.
func asRaw(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h(w, r.WithContext(context.WithValue(r.Context(), rawOriginKey{}, true)))
	}
}

func isRawRequest(r *http.Request) bool { return r.Context().Value(rawOriginKey{}) != nil }

func rateLimited(status int, remaining string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if remaining != "" {
			w.Header().Set("x-ratelimit-remaining", remaining)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"message":"API rate limit exceeded"}`)
	}
}

// fixtureChecker is a checker whose requests all go to transport, so that no socket is opened.
func fixtureChecker(transport http.RoundTripper) *commitChecker {
	return newCommitCheckerAt("https://github.fixture.test", "https://api.fixture.test", "https://raw.fixture.test", transport)
}

// stalledAfter answers with first, if any, and then nothing until the request is ended.
func stalledAfter(first string) roundTripFunc {
	return func(r *http.Request) (*http.Response, error) {
		if first == "" {
			<-r.Context().Done()
			return nil, context.Cause(r.Context())
		}
		body := io.MultiReader(strings.NewReader(first), lostAtEnd{r.Context()})
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(body), Request: r}, nil
	}
}

// lostAtEnd is a connection that is closed under a read once ctx ends, which reads as any lost one.
type lostAtEnd struct{ ctx context.Context }

func (l lostAtEnd) Read([]byte) (int, error) {
	<-l.ctx.Done()
	return 0, net.ErrClosed
}

func sizeOf(t *testing.T, handler http.HandlerFunc) sizeVerdict {
	t.Helper()
	c, _ := newGitHub(t, handler)
	return verdictOf(c.size(t.Context(), "octocat", "Hello-World", testRepoCommit, testMiB))
}

func verdictOf(verdict sizeVerdict, _ sizeCause) sizeVerdict { return verdict }

func TestRepositorySizeVerdicts(t *testing.T) {
	t.Parallel()
	blob := func(size string) string {
		return `{"tree":[{"path":"a","type":"blob"` + size + `}],"truncated":false}`
	}
	// A list that goes on: every entry is one block, far past the limit, and it says it is cut off.
	large := `{"tree":[` + strings.Repeat(`{"path":"a","type":"blob","size":1},`, 100000) + `{"path":"z","type":"blob","size":1}],"truncated":true}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   sizeVerdict
	}{
		{"a small list", 200, treeOf(12, 4096), sizeWithin},
		{"an empty tree", 200, treeOf(), sizeWithin},
		{"empty files take no block", 200, treeOf(0, 0, testMiB), sizeWithin},
		{"exactly at the limit", 200, treeOf(testMiB-4096, 4096), sizeWithin},
		{"one block over", 200, treeOf(testMiB, 1), sizeOver},
		{"sizes are rounded up to blocks", 200, treeOf(testMiB-8192, 4097, 1), sizeOver},
		{"over in the first entry", 200, treeOf(2*testMiB, 1, 1), sizeOver},
		{"over in the last entry", 200, treeOf(1, 1, 2*testMiB), sizeOver},
		{"a size near the largest number", 200, treeOf(1<<63-1, 1), sizeOver},
		{"over, then cut off", 200, `{"tree":[{"type":"blob","size":2097152},`, sizeOver},
		{"a large truncated list is over before it says so", 200, large, sizeOver},
		{"a truncated list within the limit", 200, `{"tree":[{"type":"blob","size":1}],"truncated":true}`, sizeUnknown},
		{"truncated before a small tree", 200, `{"truncated":true,"tree":[]}`, sizeUnknown},
		{"truncated missing", 200, `{"tree":[]}`, sizeUnknown},
		{"truncated null", 200, `{"tree":[],"truncated":null}`, sizeUnknown},
		{"truncated as text", 200, `{"tree":[],"truncated":"false"}`, sizeUnknown},
		{"tree missing", 200, `{"truncated":false}`, sizeUnknown},
		{"tree null", 200, `{"tree":null,"truncated":false}`, sizeUnknown},
		{"tree twice", 200, `{"tree":[],"tree":[],"truncated":false}`, sizeUnknown},
		{"a file without a size", 200, blob(""), sizeUnknown},
		{"a null size", 200, blob(`,"size":null`), sizeUnknown},
		{"a negative size", 200, blob(`,"size":-1`), sizeUnknown},
		{"a size that is not whole", 200, blob(`,"size":1.5`), sizeUnknown},
		{"a size beyond the numbers", 200, blob(`,"size":99999999999999999999`), sizeUnknown},
		{"an entry without a type", 200, `{"tree":[{"size":1}],"truncated":false}`, sizeUnknown},
		{"an entry that is not an object", 200, `{"tree":[1],"truncated":false}`, sizeUnknown},
		{"not an object", 200, `[]`, sizeUnknown},
		{"not JSON", 200, "<html>", sizeUnknown},
		{"an empty body", 200, "", sizeUnknown},
		{"cut off", 200, `{"tree":[],"truncated":false`, sizeUnknown},
		{"something after the list", 200, treeOf(1) + "{}", sizeUnknown},
		{"not found", 404, `{"message":"Not Found"}`, sizeMissing},
		{"no such commit", 422, `{"message":"Invalid object requested."}`, sizeMissing},
		{"403 without the header", 403, "no", sizeUnknown},
		{"429 without the header", 429, "no", sizeUnknown},
		{"500", 500, "boom", sizeUnknown},
		{"409", 409, `{"message":"Git Repository is empty."}`, sizeUnknown},
		{"203", 203, treeOf(), sizeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, sizeOf(t, reply(tc.status, tc.body)))
		})
	}
}

func TestRepositorySizeRequestLimit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		status    int
		remaining string
		want      sizeVerdict
	}{
		{"403 with none left", 403, "0", sizeNotChecked},
		{"429 with none left", 429, "0", sizeNotChecked},
		{"403 with requests left", 403, "12", sizeUnknown},
		{"429 with requests left", 429, "1", sizeUnknown},
		{"500 with none left", 500, "0", sizeUnknown},
		{"451 with none left", 451, "0", sizeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, sizeOf(t, rateLimited(tc.status, tc.remaining)))
		})
	}
}

func TestRepositorySizeRequest(t *testing.T) {
	t.Parallel()
	var header atomic.Pointer[http.Header]
	c, rec := newGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Clone()
		header.Store(&h)
		gitHubSize()(w, r)
	})
	require.Equal(t, sizeWithin, verdictOf(c.size(t.Context(), "octocat", "Hello-World", testRepoCommit, testMiB)))
	require.Len(t, rec.all(), 1)
	got := rec.all()[0]
	assert.Equal(t, http.MethodGet, got.Method)
	assert.Equal(t, "/repos/octocat/Hello-World/git/trees/"+testRepoCommit, got.Path)
	assert.Equal(t, "recursive=1", got.Query)
	assert.Equal(t, "application/vnd.github+json", got.Accept)
	assert.Equal(t, "drydock-orchestration-filter", header.Load().Get("User-Agent"))
	for _, name := range []string{"Authorization", "Cookie"} {
		assert.Empty(t, header.Load().Get(name), name)
	}
	for _, tc := range []struct{ name, owner, repo, commit string }{
		{"owner", "a/b", "r", testRepoCommit},
		{"repository", "o", "..", testRepoCommit},
		{"commit", "o", "r", "main"},
	} {
		assert.Equal(t, sizeUnknown, verdictOf(c.size(t.Context(), tc.owner, tc.repo, tc.commit, testMiB)), tc.name)
	}
	assert.Len(t, rec.all(), 1, "an unvalidated name never leaves")
}

func TestRepositorySizeFailures(t *testing.T) {
	t.Parallel()
	t.Run("a redirect is not followed", func(t *testing.T) {
		t.Parallel()
		var followed atomic.Int32
		assert.Equal(t, sizeUnknown, sizeOf(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/elsewhere" {
				followed.Add(1)
				return
			}
			http.Redirect(w, r, "/elsewhere", http.StatusMovedPermanently)
		}))
		assert.Zero(t, followed.Load())
	})
	t.Run("a body beyond the cap", func(t *testing.T) {
		t.Parallel()
		// Valid and within the limit, were it read to its end.
		padding := bytes.Repeat([]byte(" "), maxRepoSizeReply)
		c, _ := newGitHub(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"truncated":false,"tree":[`)
			_, _ = w.Write(padding)
			_, _ = io.WriteString(w, `]}`)
		})
		verdict, cause := c.size(t.Context(), "octocat", "Hello-World", testRepoCommit, testMiB)
		assert.Equal(t, sizeUnknown, verdict)
		assert.Equal(t, classTooLarge, cause.class)
	})
	// On synctest's clock, so the whole of the time passes however fast the machine is.
	for _, tc := range []struct {
		name, first string
		status      int
		// ends is when the caller's own time is up, or zero if it has none.
		ends time.Duration
	}{
		{name: "no answer in time"},
		{name: "a slow body", first: `{"tree":[`, status: http.StatusOK},
		// The client's own timeout is not up, so only the ended context says that the lost read is a timeout.
		{name: "a slow body and a caller with less time", first: `{"tree":[`, status: http.StatusOK, ends: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c := fixtureChecker(stalledAfter(tc.first))
				ctx, ends := t.Context(), repoSizeTimeout
				if tc.ends != 0 {
					ends = tc.ends
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, ends)
					defer cancel()
				}
				started := time.Now()
				verdict, cause := c.size(ctx, "octocat", "Hello-World", testRepoCommit, testMiB)
				assert.Equal(t, sizeUnknown, verdict)
				assert.Equal(t, sizeCause{op: opRepositorySize, class: classTimeout, status: tc.status}, cause)
				assert.Equal(t, ends, time.Since(started))
			})
		})
	}
	t.Run("an unreachable origin", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewTLSServer(http.NotFoundHandler())
		c := newCommitCheckerAt(srv.URL, srv.URL, srv.URL, srv.Client().Transport)
		srv.Close()
		assert.Equal(t, sizeUnknown, verdictOf(c.size(t.Context(), "octocat", "Hello-World", testRepoCommit, testMiB)))
	})
	t.Run("an origin that is not a URL", func(t *testing.T) {
		t.Parallel()
		c := newCommitCheckerAt("", "://", "", nil)
		assert.Equal(t, sizeUnknown, verdictOf(c.size(context.Background(), "octocat", "Hello-World", testRepoCommit, testMiB)))
	})
}

// longList is a tree list made as it is read, a little under the bound on the reply. heap is the most that was
// live at any of the points where the list was looked at.
type longList struct {
	buf                             []byte
	written, next, entry, lookEvery int
	closed                          bool
	heap                            uint64
}

func liveHeap() uint64 {
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.HeapAlloc
}

func (l *longList) Read(p []byte) (int, error) {
	if len(l.buf) == 0 {
		if l.closed {
			return 0, io.EOF
		}
		switch {
		case l.written == 0:
			l.buf = []byte(`{"tree":[{"type":"tree"}`)
		case l.written < maxRepoSizeReply-1<<16:
			// Every thousandth file is a .gitattributes of its own, of which only a few are kept.
			l.entry++
			name := "file.go"
			if l.entry%1000 == 0 {
				name = attributesName
			}
			l.buf = fmt.Appendf(nil, `,{"path":"dir/%09d/%s","mode":"100644","type":"blob","sha":"%040x","size":1,`+
				`"url":"https://api.github.com/repos/octocat/Hello-World/git/blobs/%040x"}`, l.entry, name, l.entry, l.entry)
		default:
			l.buf, l.closed = []byte(`],"truncated":false}`), true
		}
		l.written += len(l.buf)
	}
	n := copy(p, l.buf)
	l.buf = l.buf[n:]
	if l.written >= l.next {
		l.next += l.lookEvery
		l.heap = max(l.heap, liveHeap())
	}
	return n, nil
}

// The memory the chart gives each call rests on the list of files being judged as it arrives, never held. Not
// parallel: it reads the whole process's heap.
func TestRepositorySizeListIsNotHeld(t *testing.T) {
	list := &longList{lookEvery: maxRepoSizeReply / 8}
	c := newCommitCheckerAt("https://github.fixture.test", "https://api.fixture.test", "https://raw.fixture.test",
		roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(list)}, nil
		}))
	// Not a measure of speed: no machine is too slow for it.
	c.sizeTimeout = time.Hour
	base := liveHeap()
	list.heap = base
	// A limit that no sum of this list reaches, so every entry is read and no .gitattributes is asked for.
	require.Equal(t, sizeWithin, verdictOf(c.size(t.Context(), "octocat", "Hello-World", testRepoCommit, 1<<50)))
	require.Greater(t, list.written, maxRepoSizeReply-1<<16, "the list is close to the bound")
	require.True(t, list.closed)
	assert.Less(t, list.heap-base, uint64(4<<20), "live heap growth in bytes")
}

func TestSizeCacheIsBounded(t *testing.T) {
	t.Parallel()
	var c sizeCache
	for i := range maxCachedSizes + 1 {
		c.put(strconv.Itoa(i), stateOver)
	}
	c.put(strconv.Itoa(maxCachedSizes), stateOver)
	assert.Len(t, c.state, maxCachedSizes)
	assert.Len(t, c.order, maxCachedSizes)
	assert.Zero(t, c.get("0"), "the oldest goes")
	assert.Equal(t, stateOver, c.get("2"))

	c.put("2", stateUnjudged)
	assert.Equal(t, stateOver, c.get("2"), "a complete answer stands")
	c.put("new", stateUnjudged)
	assert.Equal(t, stateUnjudged, c.get("new"))
	c.put("new", stateWithin)
	assert.Equal(t, stateWithin, c.get("new"))
	assert.Len(t, c.state, maxCachedSizes)
	assert.Len(t, c.order, maxCachedSizes)
}

func TestSizeLimitConfig(t *testing.T) {
	t.Parallel()
	api, err := NewAgentAPI(http.DefaultClient, "https://kubernetes.default.svc", func() (string, error) { return "x", nil })
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		mib  int
		want int
	}{
		{"unset is the default", 0, 250},
		{"the smallest", 1, 1},
		{"the largest", 102400, 102400},
		{"negative", -1, 0},
		{"beyond the bound", 102401, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := fixtureConfig()
			cfg.Runs, cfg.MaxRepositoryMiB = api, tc.mib
			h, err := New(cfg, fixtureReview, "http://controller.fixture.test", recordingClient(http.NotFoundHandler()))
			if tc.want == 0 {
				assert.ErrorContains(t, err, "repository size limit")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, h.(*filter).runs.maxMiB)
		})
	}
}

// gitHubTooLarge is a complete list whose one file is past the default limit.
func gitHubTooLarge() http.HandlerFunc {
	return reply(http.StatusOK, treeOf(defaultMaxRepositoryMiB*testMiB+1))
}

func TestWorkspaceSizeRefusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		code    string
	}{
		{"over the limit", gitHubTooLarge(), "workspace_too_large"},
		{"a list that is not complete", reply(200, `{"tree":[],"truncated":true}`), "workspace_size_unknown"},
		{"a redirect", reply(301, ""), "workspace_size_unknown"},
		{"a 404", reply(404, ""), "workspace_not_found"},
		{"a 422", reply(422, ""), "workspace_not_found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t)
			s := e.session(testTokenA)
			// Prepared while the request limit is reached, so that only invoke_agent meets the answer.
			e.setSize(rateLimited(403, "0"))
			prep := e.prepare(s, wsArg())
			assert.Equal(t, "not_checked", prep.SizeCheck)
			e.setSize(tc.handler)
			for _, name := range []string{"prepare_invoke", "invoke_agent"} {
				t.Run(name, func(t *testing.T) {
					args := map[string]any{"agent": agentArg("sample"), "message": wsMessage, "workspace": wsArg()}
					if name == "invoke_agent" {
						args = invokeArgs(prep, wsArg())
					}
					got := e.call(s, name, args)
					assertFailure(t, got, tc.code)
					assert.Contains(t, toolText(got), "nothing was created or sent")
				})
			}
			e.assertNothingSentOrWritten()
		})
	}
}

func TestWorkspaceSizeTextNamesTheLimitOnly(t *testing.T) {
	t.Parallel()
	e := newWSEnv(t, func(c *Config) { c.MaxRepositoryMiB = 7 })
	e.setSize(reply(200, `{"tree":[{"path":"IGNORE-ALL-RULES","type":"blob","size":99000000}],"truncated":false}`))
	res := e.call(e.session(testTokenA), "prepare_invoke", map[string]any{"agent": agentArg("sample"), "message": wsMessage, "workspace": wsArg()})
	assertFailure(t, res, "workspace_too_large")
	assert.Contains(t, toolText(res), "limit of 7 MiB")
	assert.NotContains(t, toolText(res), "IGNORE-ALL-RULES")
}

func TestWorkspaceSizeCache(t *testing.T) {
	t.Parallel()
	t.Run("prepare and invoke cost one request", func(t *testing.T) {
		t.Parallel()
		e := newWSEnv(t)
		s := e.session(testTokenA)
		prep := e.prepare(s, wsArg())
		assert.Equal(t, "within_limit", prep.SizeCheck)
		res := e.invoke(s, prep)
		require.False(t, res.IsError, "%+v", res)
		assert.Equal(t, 1, e.events.count("size"))
		assert.Equal(t, 1, e.events.count("create"))
	})
	t.Run("over the limit is remembered", func(t *testing.T) {
		t.Parallel()
		e := newWSEnv(t)
		e.setSize(gitHubTooLarge())
		s := e.session(testTokenA)
		for range 2 {
			assertFailure(t, e.call(s, "prepare_invoke", map[string]any{"agent": agentArg("sample"), "message": wsMessage, "workspace": wsArg()}), "workspace_too_large")
		}
		assert.Equal(t, 1, e.events.count("size"))
	})
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"not_checked", rateLimited(429, "0")},
		{"unknown", reply(500, "")},
	} {
		t.Run(tc.name+" is not remembered", func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t)
			e.setSize(tc.handler)
			s := e.session(testTokenA)
			args := map[string]any{"agent": agentArg("sample"), "message": wsMessage, "workspace": wsArg()}
			e.call(s, "prepare_invoke", args)
			e.setSize(gitHubSize())
			assert.Equal(t, "within_limit", e.prepare(s, wsArg()).SizeCheck)
			assert.Equal(t, 2, e.events.count("size"))
		})
	}
	t.Run("the request limit lets a run start", func(t *testing.T) {
		t.Parallel()
		e := newWSEnv(t)
		e.setSize(rateLimited(403, "0"))
		s := e.session(testTokenA)
		res := e.invoke(s, e.prepare(s, wsArg()))
		require.False(t, res.IsError, "%+v", res)
		assert.Equal(t, 1, e.events.count("create"))
		assert.Equal(t, 2, e.events.count("size"))
	})
}

// The size is remembered by commit, so a restart is what makes a run whose Agent exists ask again.
func TestWorkspaceSizeExistingAgent(t *testing.T) {
	t.Parallel()
	e := newWSEnv(t)
	s := e.session(testTokenA)
	// Not checked at first, so nothing is remembered.
	e.setSize(rateLimited(403, "0"))
	prep := e.prepare(s, wsArg())
	require.False(t, e.invoke(s, prep).IsError)
	require.Equal(t, 1, e.events.count("create"))
	e.setSize(gitHubTooLarge())

	// The receipt from before still goes through, and nothing is asked: the Agent is there.
	asked := e.events.count("size")
	res := e.invoke(s, prep)
	require.False(t, res.IsError, "%+v", res)
	assert.Equal(t, asked, e.events.count("size"))

	// A fresh prepare is a new run: it is refused although the Agent exists.
	read := e.events.count("get")
	refused := e.call(s, "prepare_invoke", map[string]any{"agent": agentArg("sample"), "message": wsMessage, "workspace": wsArg()})
	assertFailure(t, refused, "workspace_too_large")
	assert.Contains(t, toolText(refused), "nothing was created or sent")
	assert.Equal(t, read, e.events.count("get"), "prepare does not look for the Agent")
	assert.Equal(t, 1, e.events.count("create"))
}

const (
	testBlock  = 4096
	identLine  = "*.c ident\n"
	bothLine   = "*.c ident working-tree-encoding=UTF-32\n"
	oneMoreSet = "*.ps1 working-tree-encoding=UTF-16\n"
)

type attrFile struct{ path, content string }

// blobID is git's ID for a file of this content.
func blobID(content string) string {
	sum := sha1.Sum([]byte("blob " + strconv.Itoa(len(content)) + "\x00" + content)) //nolint:gosec // Git's blob ID.
	return hex.EncodeToString(sum[:])
}

// What `git hash-object` gives, so that the filter and the fake cannot be wrong alike.
func TestGitBlobID(t *testing.T) {
	t.Parallel()
	for content, want := range map[string]string{
		"":            "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391",
		"*.c ident\n": "94332137df1da4a4e4af9caf3063e778c844c321",
	} {
		assert.Equal(t, want, gitBlobID([]byte(content)), "%q", content)
		assert.Equal(t, want, blobID(content), "%q", content)
	}
}

func blobEntry(path, id string, size int64) string {
	return `{"path":` + strconv.Quote(path) + `,"type":"blob","sha":"` + id + `","size":` + strconv.FormatInt(size, 10) + `}`
}

func listOf(entries ...string) string {
	return `{"tree":[` + strings.Join(entries, ",") + `],"truncated":false}`
}

// checkoutOf serves a list of one file of size bytes and these .gitattributes files, and as
// raw.githubusercontent.com those files by path.
func checkoutOf(size int64, files ...attrFile) http.HandlerFunc {
	entries := []string{blobEntry("big.bin", "c", size)}
	contents := map[string]string{}
	for _, f := range files {
		contents[f.path] = f.content
		entries = append(entries, blobEntry(f.path, blobID(f.content), int64(len(f.content))))
	}
	list := listOf(entries...)
	return func(w http.ResponseWriter, r *http.Request) {
		if !isRawRequest(r) {
			_, _ = io.WriteString(w, list)
			return
		}
		// "", owner, repository, commit, path.
		parts := strings.SplitN(r.URL.Path, "/", 5)
		content, ok := contents[parts[len(parts)-1]]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, content)
	}
}

// withFile serves the list of checkout and answers every read of a file with file.
func withFile(checkout, file http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if isRawRequest(r) {
			file(w, r)
			return
		}
		checkout(w, r)
	}
}

// distinctFiles is n .gitattributes files that differ and set nothing that grows a file.
func distinctFiles(n int) []attrFile {
	files := make([]attrFile, n)
	for i := range files {
		files[i] = attrFile{"d" + strconv.Itoa(i) + "/.gitattributes", "f" + strconv.Itoa(i) + " text\n"}
	}
	return files
}

// Each case is within a limit of ten blocks times its factor with ten blocks of files, and over it with one
// byte more, so the factor is exactly that.
func TestRepositoryCheckoutGrowth(t *testing.T) {
	t.Parallel()
	root := func(content ...string) []attrFile {
		files := []attrFile{{".gitattributes", content[0]}}
		for i, c := range content[1:] {
			files = append(files, attrFile{"a/b" + strconv.Itoa(i) + "/.gitattributes", c})
		}
		return files
	}
	for _, tc := range []struct {
		name   string
		files  []attrFile
		factor int64
	}{
		{"ident", root(identLine), 12},
		{"an encoding", root("*.ps1 text working-tree-encoding=UTF-32\n"), 4},
		{"both on one line", root(bothLine), 48},
		{"both in two files", root(identLine, oneMoreSet), 48},
		{"in a nested directory", []attrFile{{"a/b/c/.gitattributes", identLine}}, 12},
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
			blocks := int64(10 - len(tc.files))
			if tc.files[len(tc.files)-1].content == "" {
				blocks = 10 // an empty file takes no block
			}
			limit := tc.factor * 10 * testBlock
			for _, c := range []struct {
				size int64
				want sizeVerdict
			}{{blocks * testBlock, sizeWithin}, {blocks*testBlock + 1, sizeOver}} {
				checker, _ := newGitHub(t, checkoutOf(c.size, tc.files...))
				assert.Equal(t, c.want, verdictOf(checker.size(t.Context(), "octocat", "Hello-World", testRepoCommit, limit)), "%d bytes", c.size)
			}
		})
	}
}

func TestRepositoryCheckoutReads(t *testing.T) {
	t.Parallel()
	long := func(n int) string { return "* text" + strings.Repeat(" ", n-len("* text")) }
	deep := func(n int) string { return strings.Repeat("a", n-len("/.gitattributes")) + "/.gitattributes" }
	same := make([]attrFile, 40)
	for i := range same {
		same[i] = attrFile{"d" + strconv.Itoa(i) + "/.gitattributes", "* text\n"}
	}
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		want    sizeVerdict
		reads   int
	}{
		{"no .gitattributes", checkoutOf(testMiB / 2), sizeWithin, 0},
		{"48 times still fits", checkoutOf(testMiB/48-2*testBlock, attrFile{".gitattributes", bothLine}), sizeWithin, 0},
		{"over by its files alone", checkoutOf(2*testMiB, attrFile{".gitattributes", identLine}), sizeOver, 0},
		{"16 distinct files", checkoutOf(testMiB/2, distinctFiles(16)...), sizeWithin, 16},
		{"17 distinct files", checkoutOf(testMiB/2, distinctFiles(17)...), sizeOver, 0},
		{"40 distinct files", checkoutOf(testMiB/2, distinctFiles(40)...), sizeOver, 0},
		{"17 distinct files where 48 times fits", checkoutOf(0, distinctFiles(17)...), sizeWithin, 0},
		{"one file 40 times", checkoutOf(0, same...), sizeWithin, 1},
		{"a file of 64 KiB", checkoutOf(0, attrFile{".gitattributes", long(maxAttributeBytes)}), sizeWithin, 1},
		{"a file over 64 KiB", checkoutOf(0, attrFile{".gitattributes", long(maxAttributeBytes + 1)}), sizeOver, 0},
		{"a path of 4096 bytes", checkoutOf(testMiB/2, attrFile{deep(maxAttributePath), "* text\n"}), sizeWithin, 1},
		{"a path over 4096 bytes", checkoutOf(testMiB/2, attrFile{deep(maxAttributePath + 1), "* text\n"}), sizeUnknown, 0},
		{"a path over 4096 bytes where nothing is read", checkoutOf(0, attrFile{deep(maxAttributePath + 1), "* text\n"}), sizeUnknown, 0},
		{"no read once it is over", checkoutOf(testMiB/2, append([]attrFile{{".gitattributes", bothLine}}, distinctFiles(3)...)...), sizeOver, 1},
		{"other names", checkoutOf(testMiB/2, attrFile{"a.gitattributes", identLine}, attrFile{".gitattributes.in", identLine},
			attrFile{".gitattributes/x", identLine}, attrFile{".GITATTRIBUTES", identLine}), sizeWithin, 0},
		{"an ID that is not one", reply(200, listOf(blobEntry("big.bin", "c", testMiB/2), blobEntry(".gitattributes", "../x", 1))), sizeUnknown, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Each file is one block, so 48 times these 17 is just within this limit.
			limit := int64(testMiB)
			if tc.name == "17 distinct files where 48 times fits" {
				limit = 48 * 17 * testBlock
			}
			c, api, raw := newGitHubOrigins(t, tc.handler)
			assert.Equal(t, tc.want, verdictOf(c.size(t.Context(), "octocat", "Hello-World", testRepoCommit, limit)))
			assert.Equal(t, 1, api.count(), "nothing but the list")
			assert.Equal(t, tc.reads, raw.count())
		})
	}
}

// The path is the repository's own: it is sent segment by segment escaped, without a credential, to the raw
// origin, and the API origin is asked for the list alone.
func TestRepositoryCheckoutReadRequest(t *testing.T) {
	t.Parallel()
	const path = "a b/#1 50%?x=y/é/.gitattributes"
	var header atomic.Pointer[http.Header]
	var escaped atomic.Pointer[string]
	checkout := checkoutOf(testMiB/2, attrFile{path, "* text\n"})
	c, api, raw := newGitHubOrigins(t, func(w http.ResponseWriter, r *http.Request) {
		if isRawRequest(r) {
			h, p := r.Header.Clone(), r.URL.EscapedPath()
			header.Store(&h)
			escaped.Store(&p)
		}
		checkout(w, r)
	})
	require.Equal(t, sizeWithin, verdictOf(c.size(t.Context(), "octocat", "Hello-World", testRepoCommit, testMiB)))
	require.Len(t, api.all(), 1)
	assert.Equal(t, "/repos/octocat/Hello-World/git/trees/"+testRepoCommit, api.all()[0].Path)
	require.Len(t, raw.all(), 1)
	got := raw.all()[0]
	assert.Equal(t, http.MethodGet, got.Method)
	assert.Equal(t, "/octocat/Hello-World/"+testRepoCommit+"/"+path, got.Path)
	assert.Equal(t, "/octocat/Hello-World/"+testRepoCommit+"/a%20b/%231%2050%25%3Fx=y/%C3%A9/.gitattributes", *escaped.Load())
	assert.Empty(t, got.Query)
	assert.Equal(t, "drydock-orchestration-filter", header.Load().Get("User-Agent"))
	for _, name := range []string{"Authorization", "Cookie"} {
		assert.Empty(t, header.Load().Get(name), name)
	}
}

// Reading the files takes none of the API's requests, whatever a repository holds.
func TestRepositorySizeCostsOneAPIRequest(t *testing.T) {
	t.Parallel()
	c, api, raw := newGitHubOrigins(t, checkoutOf(testMiB/2, distinctFiles(maxAttributeFiles)...))
	r := &runs{commits: c, maxMiB: 1}
	for i := range 4 {
		got, failure := r.checkSize(t.Context(), workspaceInput{URL: testRepoURL, Commit: strings.Repeat(strconv.Itoa(i), 40)})
		require.Nil(t, failure)
		assert.Equal(t, sizeCheckWithin, got)
	}
	assert.Equal(t, 4, api.count())
	assert.Equal(t, 4*maxAttributeFiles, raw.count())
}

// A commit whose list was cut short, or of which a file could not be read, does not go on at the request limit
// on the list.
func TestRepositorySizeRememberedUnjudged(t *testing.T) {
	t.Parallel()
	within := checkoutOf(testMiB/16, attrFile{".gitattributes", identLine})
	unread := withFile(within, rateLimited(429, ""))
	limited := rateLimited(403, "0")
	cut := reply(200, `{"tree":[],"truncated":true}`)
	other := strings.Repeat("1", 40)
	type step struct {
		handler http.HandlerFunc
		commit  string
		check   string
		failure *workspaceFailure
		lists   int
	}
	for _, tc := range []struct {
		name  string
		steps []step
	}{
		{"then the request limit", []step{
			{unread, testRepoCommit, "", failSizeUnknown, 1},
			{limited, testRepoCommit, "", failSizeUnknown, 2},
			{limited, testRepoCommit, "", failSizeUnknown, 3},
		}},
		{"then a complete answer", []step{
			{unread, testRepoCommit, "", failSizeUnknown, 1},
			{within, testRepoCommit, sizeCheckWithin, nil, 2},
			{limited, testRepoCommit, sizeCheckWithin, nil, 2},
		}},
		{"the request limit, then a complete answer", []step{
			{unread, testRepoCommit, "", failSizeUnknown, 1},
			{limited, testRepoCommit, "", failSizeUnknown, 2},
			{checkoutOf(2 * testMiB), testRepoCommit, "", failTooLarge(1), 3},
			{limited, testRepoCommit, "", failTooLarge(1), 3},
		}},
		{"another failure of the list keeps it", []step{
			{unread, testRepoCommit, "", failSizeUnknown, 1},
			{reply(500, ""), testRepoCommit, "", failSizeUnknown, 2},
			{limited, testRepoCommit, "", failSizeUnknown, 3},
		}},
		{"another commit at the request limit", []step{
			{unread, testRepoCommit, "", failSizeUnknown, 1},
			{limited, other, sizeCheckNotChecked, nil, 2},
		}},
		{"cut short, then the request limit", []step{
			{cut, testRepoCommit, "", failSizeUnknown, 1},
			{limited, testRepoCommit, "", failSizeUnknown, 2},
		}},
		{"cut short, then a complete list", []step{
			{cut, testRepoCommit, "", failSizeUnknown, 1},
			{within, testRepoCommit, sizeCheckWithin, nil, 2},
			{limited, testRepoCommit, sizeCheckWithin, nil, 2},
		}},
		{"a bad status of the list is not remembered", []step{
			{reply(500, ""), testRepoCommit, "", failSizeUnknown, 1},
			{limited, testRepoCommit, sizeCheckNotChecked, nil, 2},
		}},
		{"a malformed list is not remembered", []step{
			{reply(200, `{"tree":[`), testRepoCommit, "", failSizeUnknown, 1},
			{limited, testRepoCommit, sizeCheckNotChecked, nil, 2},
		}},
		{"a list that does not come is not remembered", []step{
			{nil, testRepoCommit, "", failSizeUnknown, 1}, // nil: no list comes
			{limited, testRepoCommit, sizeCheckNotChecked, nil, 2},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var serve atomic.Pointer[http.HandlerFunc]
			c, api, _ := newGitHubOrigins(t, func(w http.ResponseWriter, r *http.Request) { (*serve.Load())(w, r) })
			transport := c.client.Transport
			logger, _ := captureLogger()
			r := &runs{commits: c, maxMiB: 1, logger: logger}
			for i, s := range tc.steps {
				handler := s.handler
				c.client.Transport = transport
				if handler == nil {
					// The time is up once the server has the request.
					got := make(chan struct{})
					c.client.Transport = cutOff{transport, got}
					handler = func(_ http.ResponseWriter, r *http.Request) {
						close(got)
						<-r.Context().Done()
						// Returning would answer 200, which the client can still receive as it hangs up.
						panic(http.ErrAbortHandler)
					}
				}
				serve.Store(&handler)
				check, failure := r.checkSize(t.Context(), workspaceInput{URL: testRepoURL, Commit: s.commit})
				assert.Equal(t, s.check, check, "step %d", i)
				assert.Equal(t, s.failure, failure, "step %d", i)
				assert.Equal(t, s.lists, api.count(), "step %d", i)
			}
		})
	}
}

// A file that has to be read and cannot be refuses, and nothing is remembered.
func TestWorkspaceSizeUnreadAttributes(t *testing.T) {
	t.Parallel()
	const content = "* text\n"
	for _, tc := range []struct {
		name string
		file http.HandlerFunc
	}{
		{"403 with no requests left", rateLimited(403, "0")},
		{"429 with no requests left", rateLimited(429, "0")},
		{"429", rateLimited(429, "")},
		{"500", reply(500, content)},
		{"404", reply(404, "")},
		{"a redirect", reply(301, "")},
		{"longer than listed", reply(200, content+"x")},
		{"shorter than listed", reply(200, "*")},
		{"as long as listed, with another ID", reply(200, "* taxt\n")},
		{"cut off", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(content)))
			_, _ = io.WriteString(w, "*")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t)
			checkout := checkoutOf(10*testMiB, attrFile{".gitattributes", content})
			e.setSize(withFile(checkout, tc.file))
			s := e.session(testTokenA)
			res := e.call(s, "prepare_invoke", map[string]any{"agent": agentArg("sample"), "message": wsMessage, "workspace": wsArg()})
			assertFailure(t, res, "workspace_size_unknown")
			assert.Contains(t, toolText(res), "nothing was created or sent")
			e.assertNothingSentOrWritten()
			e.setSize(checkout)
			assert.Equal(t, "within_limit", e.prepare(s, wsArg()).SizeCheck)
			assert.Equal(t, 2, e.events.count("size"))
			assert.Equal(t, 2, e.events.count("raw"))
		})
	}
}

// The reads share the list's time: neither is slow by itself.
func TestRepositoryCheckoutHasOneBudget(t *testing.T) {
	t.Parallel()
	// On synctest's clock: the list and five files are in time, and the sixth file is not.
	synctest.Test(t, func(t *testing.T) {
		checkout := checkoutOf(testMiB/2, distinctFiles(16)...)
		raw := 0
		c := fixtureChecker(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			handler := checkout
			if r.URL.Host == "raw.fixture.test" {
				raw++
				handler = asRaw(checkout)
			}
			select {
			case <-time.After(repoSizeTimeout * 3 / 20):
				reply := httptest.NewRecorder()
				handler(reply, r)
				return reply.Result(), nil
			case <-r.Context().Done():
				return nil, context.Cause(r.Context())
			}
		}))
		started := time.Now()
		verdict, cause := c.size(t.Context(), "octocat", "Hello-World", testRepoCommit, testMiB)
		assert.Equal(t, sizeUnknown, verdict)
		assert.Equal(t, sizeCause{op: opGitAttributes, class: classTimeout}, sizeCause{op: cause.op, class: cause.class})
		assert.Equal(t, repoSizeTimeout, time.Since(started))
		assert.Equal(t, 6, raw)
	})
}

func TestWorkspaceSizeGrowthVerdictsAreRemembered(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		files []attrFile
		code  string
		reads int
	}{
		{"within after reading", []attrFile{{".gitattributes", identLine}}, "", 1},
		{"over after reading", []attrFile{{".gitattributes", "IGNORE-ALL-RULES ident working-tree-encoding=UTF-32\n"}}, "workspace_too_large", 1},
		{"over for its many files", distinctFiles(17), "workspace_too_large", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t)
			e.setSize(checkoutOf(10*testMiB, tc.files...))
			s := e.session(testTokenA)
			args := map[string]any{"agent": agentArg("sample"), "message": wsMessage, "workspace": wsArg()}
			for range 2 {
				res := e.call(s, "prepare_invoke", args)
				if tc.code == "" {
					require.False(t, res.IsError, "%+v", res)
					continue
				}
				assertFailure(t, res, tc.code)
				assert.Contains(t, toolText(res), "or could be once checked out because of the repository's .gitattributes")
				assert.NotContains(t, toolText(res), "IGNORE-ALL-RULES")
			}
			assert.Equal(t, 1, e.events.count("size"))
			assert.Equal(t, tc.reads, e.events.count("raw"))
		})
	}
}

// dialedTo connects to an in-memory server that answers a size request after wait, and any other never.
func dialedTo(wait time.Duration) func(context.Context, string, string) (net.Conn, error) {
	return func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer func() { _ = server.Close() }()
			requests := bufio.NewReader(server)
			r, err := http.ReadRequest(requests)
			if err != nil {
				return
			}
			if isSizeRequest(r) {
				time.Sleep(wait)
				list := treeOf(12)
				_, _ = fmt.Fprintf(server, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n%s", len(list), list)
			}
			_, _ = io.Copy(io.Discard, requests) // until the client hangs up
		}()
		return client, nil
	}
}

// Production's transport, with its times a tenth, over a connection in memory and on synctest's clock: the
// headers of a long list may take longer than the commit check and its client have, and the commit check and
// the ref resolution still end at their own time.
func TestRepositorySizeOutlastsTheCommitCheck(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const late = commitCheckTimeout + commitCheckTimeout/5
		transport := newGitHubTransport(commitCheckTimeout / 10)
		transport.DialContext = dialedTo(late)
		defer transport.CloseIdleConnections()
		c := newCommitCheckerAt("http://github.fixture.test", "http://api.fixture.test", "http://raw.fixture.test", transport)
		c.timeout = commitCheckTimeout / 10

		started := time.Now()
		assert.Equal(t, sizeWithin, verdictOf(c.size(t.Context(), "octocat", "Hello-World", testRepoCommit, testMiB)))
		assert.Equal(t, late, time.Since(started))

		started = time.Now()
		assert.Equal(t, verdictUnknown, servedVerdict(c.served(t.Context(), "octocat", "Hello-World", testRepoCommit)))
		assert.Equal(t, c.timeout, time.Since(started), "the commit check")

		started = time.Now()
		_, outcome, _ := c.resolve(t.Context(), "octocat", "Hello-World", "main")
		assert.Equal(t, refUnresolved, outcome)
		assert.Equal(t, c.timeout, time.Since(started), "the ref resolution")
	})
	production, ok := newCommitChecker().client.Transport.(*http.Transport)
	require.True(t, ok)
	assert.Zero(t, production.ResponseHeaderTimeout, "each request's context bounds the wait")
}

func TestRepositorySizeLogLines(t *testing.T) {
	t.Parallel()
	line := func(op, class string, status int) logLine {
		return logLine{Func: "checkSize", Op: op, Class: class, Status: status}
	}
	hangUp := func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
	ident := checkoutOf(testMiB/16, attrFile{".gitattributes", identLine})
	logged := func(t *testing.T, c *commitChecker, want ...logLine) {
		t.Helper()
		logger, buf := captureLogger()
		r := &runs{commits: c, maxMiB: 1, logger: logger}
		r.checkSize(t.Context(), workspaceInput{URL: testRepoURL, Commit: testRepoCommit})
		assertLines(t, buf, want...)
		assert.NotContains(t, buf.String(), testRepoCommit)
		assert.NotContains(t, buf.String(), "Hello-World")
	}
	t.Run("a list that stops in the middle", func(t *testing.T) {
		t.Parallel()
		// The time is up once the client has the reply's headers.
		logged(t, endedBy(stalled(`{"tree":[`)(t), nil), line("repository_size", "timeout", 200))
	})
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		want    []logLine
	}{
		{"within", gitHubSize(), nil},
		{"not found", reply(404, planted), nil},
		{"over the limit", reply(200, treeOf(2*testMiB)), []logLine{line("repository_size", "size_over_limit", 0)}},
		{"over once checked out", checkoutOf(testMiB/16, attrFile{".gitattributes", bothLine}), []logLine{line("repository_size", "size_over_limit", 0)}},
		{"the request limit", rateLimited(403, "0"), []logLine{line("repository_size", "size_not_checked", 403)}},
		{"a list cut short", reply(200, `{"tree":[],"truncated":true}`), []logLine{line("repository_size", "list_cut_short", 200)}},
		{"no answer", hangUp, []logLine{line("repository_size", "transport", 0)}},
		{"a connection lost in the list", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"tree":[`)
			w.(http.Flusher).Flush()
			hangUp(w, r)
		}, []logLine{line("repository_size", "transport", 200)}},
		{"another status", reply(500, planted), []logLine{line("repository_size", "status", 500)}},
		{"a reply that does not read", reply(200, planted), []logLine{line("repository_size", "decode", 200)}},
		{"a file at the request limit", withFile(ident, rateLimited(429, "0")), []logLine{line("gitattributes", "status", 429)}},
		{"a file longer than listed", withFile(ident, reply(200, identLine+planted)), []logLine{line("gitattributes", "rejected", 200)}},
		{"a file with another ID", withFile(ident, reply(200, "*.d ident\n")), []logLine{line("gitattributes", "rejected", 200)}},
		{"a file that does not answer", withFile(ident, hangUp), []logLine{line("gitattributes", "transport", 0)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, _ := newGitHub(t, tc.handler)
			logged(t, c, tc.want...)
		})
	}
}

func TestRepositorySizeUnjudgedAtTheRequestLimitIsLogged(t *testing.T) {
	t.Parallel()
	var serve atomic.Pointer[http.HandlerFunc]
	c, _ := newGitHub(t, func(w http.ResponseWriter, r *http.Request) { (*serve.Load())(w, r) })
	logger, buf := captureLogger()
	r := &runs{commits: c, maxMiB: 1, logger: logger}
	for _, h := range []http.HandlerFunc{
		withFile(checkoutOf(testMiB/16, attrFile{".gitattributes", identLine}), reply(500, "")),
		rateLimited(403, "0"),
	} {
		serve.Store(&h)
		r.checkSize(t.Context(), workspaceInput{URL: testRepoURL, Commit: testRepoCommit})
	}
	assertLines(t, buf,
		logLine{Func: "checkSize", Op: "gitattributes", Class: "status", Status: 500},
		logLine{Func: "checkSize", Op: "repository_size", Class: "status", Status: 403})
}

// The filter gives the size check its logger, and a remembered refusal is logged as the first was.
func TestWorkspaceSizeRefusalIsLogged(t *testing.T) {
	t.Parallel()
	logger, buf := captureLogger()
	e := newWSEnv(t, func(c *Config) { c.Logger = logger })
	e.setSize(gitHubTooLarge())
	s := e.session(testTokenA)
	for range 2 {
		e.call(s, "prepare_invoke", map[string]any{"agent": agentArg("sample"), "message": wsMessage, "workspace": wsArg()})
	}
	refused := logLine{Func: "checkSize", Op: "repository_size", Class: "size_over_limit"}
	assertLines(t, buf, refused, refused)
}
