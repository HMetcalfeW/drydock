package orchestration

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func servedVerdict(v commitVerdict, _ lookupCause) commitVerdict { return v }

// pkt frames one pkt-line.
func pkt(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

// unhurried gives c time limits that no machine is too slow for, for a test that is not about time. A test
// that is sets its own. Production's are pinned by TestCommitServedProduction and TestEnsureRunConstruction.
func unhurried(c *commitChecker) *commitChecker {
	c.timeout, c.sizeTimeout, c.client.Timeout = time.Minute, time.Minute, time.Minute
	return c
}

// newGitHub serves handler over TLS and returns a checker pointed at it through the test seam. The record is
// of what github.com and api.github.com are asked.
func newGitHub(t *testing.T, handler http.HandlerFunc) (*commitChecker, *recorder) {
	t.Helper()
	c, api, _ := newGitHubOrigins(t, handler)
	return c, api
}

// newGitHubOrigins serves handler as github.com and api.github.com, and from a second server, its requests
// marked, as raw.githubusercontent.com.
func newGitHubOrigins(t *testing.T, handler http.HandlerFunc) (c *commitChecker, api, raw *recorder) {
	t.Helper()
	serve := func(rec *recorder, h http.HandlerFunc) *httptest.Server {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec.add(r)
			h(w, r)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	api, raw = &recorder{}, &recorder{}
	apiSrv := serve(api, handler)
	rawSrv := serve(raw, asRaw(handler))
	return unhurried(newCommitCheckerAt(apiSrv.URL, apiSrv.URL, rawSrv.URL, apiSrv.Client().Transport)), api, raw
}

func TestCommitServed(t *testing.T) {
	t.Parallel()
	notOurRef := pkt("ERR upload-pack: not our ref " + testRepoCommit)
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   commitVerdict
	}{
		{"the commit is served (shallow-info)", 200, pkt("shallow-info\n") + pkt("shallow "+testRepoCommit+"\n") + "0001", verdictServed},
		{"the commit is served (packfile)", 200, pkt("packfile\n"), verdictServed},
		{"a well-formed missing commit", 200, notOurRef, verdictMissing},
		{"the repository is missing", 401, "Repository not found.", verdictMissing},
		{"the repository is not found", 404, "Not Found", verdictMissing},
		{"another ERR", 200, pkt("ERR upload-pack: internal error"), verdictUnknown},
		{"an ERR that merely mentions refs", 200, pkt("ERR something about a ref"), verdictUnknown},
		{"an unexpected first line", 200, pkt("acknowledgments\n"), verdictUnknown},
		{"a flush packet", 200, "0000", verdictUnknown},
		{"an empty body", 200, "", verdictUnknown},
		{"a body that is not a pkt-line", 200, "<html>rate limited</html>", verdictUnknown},
		{"a length beyond the body", 200, "0fffshallow-info", verdictUnknown},
		{"a length below the header", 200, "0003x", verdictUnknown},
		{"403", 403, "forbidden", verdictUnknown},
		{"429", 429, "slow down", verdictUnknown},
		{"500", 500, "boom", verdictUnknown},
		{"503", 503, "", verdictUnknown},
		{"a 204", 204, "", verdictUnknown},
		{"a 201 with a served body", 201, pkt("shallow-info\n"), verdictUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, rec := newGitHub(t, reply(tc.status, tc.body))
			assert.Equal(t, tc.want, servedVerdict(c.served(t.Context(), "octocat", "Hello-World", testRepoCommit)))
			assert.Equal(t, 1, rec.count())
		})
	}
}

func TestCommitServedRequest(t *testing.T) {
	t.Parallel()
	c, rec := newGitHub(t, reply(200, pkt("shallow-info\n")))
	require.Equal(t, verdictServed, servedVerdict(c.served(t.Context(), "octocat", "Hello-World", testRepoCommit)))
	got := rec.all()
	require.Len(t, got, 1)
	assert.Equal(t, http.MethodPost, got[0].Method)
	assert.Equal(t, "/octocat/Hello-World.git/git-upload-pack", got[0].Path)
	assert.Empty(t, got[0].Query)
	assert.Empty(t, got[0].Authorization, "no credential is ever sent")
	assert.Equal(t, "application/x-git-upload-pack-request", got[0].ContentType)
	assert.Equal(t, "application/x-git-upload-pack-result", got[0].Accept)
	want := "0012command=fetch\n" + "0001" + "0032want " + testRepoCommit + "\n" + "000ddeepen 1\n" +
		"0012filter tree:0\n" + "0010no-progress\n" + "0009done\n" + "0000"
	assert.Equal(t, want, got[0].Body)
}

func TestCommitServedHeadersCarryNoCredential(t *testing.T) {
	t.Parallel()
	var withCredential atomic.Int32
	c, _ := newGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		for _, h := range []string{"Authorization", "Proxy-Authorization", "Cookie"} {
			if r.Header.Get(h) != "" {
				withCredential.Add(1)
			}
		}
		w.Header().Set("Set-Cookie", "session=1")
		_, _ = io.WriteString(w, pkt("shallow-info\n"))
	})
	for range 2 {
		assert.Equal(t, verdictServed, servedVerdict(c.served(t.Context(), "octocat", "Hello-World", testRepoCommit)))
	}
	assert.Zero(t, withCredential.Load(), "no Authorization, Proxy-Authorization or cookie on any request, even after a Set-Cookie")
}

func TestCommitServedNeverFollowsARedirect(t *testing.T) {
	t.Parallel()
	for _, status := range []int{301, 302, 307, 308} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()
			var hits atomic.Int32
			target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				_, _ = io.WriteString(w, pkt("shallow-info\n"))
			}))
			t.Cleanup(target.Close)
			c, rec := newGitHub(t, func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL+r.URL.Path, status) //nolint:gosec // the target is the test's own server
			})
			assert.Equal(t, verdictUnknown, servedVerdict(c.served(t.Context(), "octocat", "Hello-World", testRepoCommit)))
			assert.Equal(t, 1, rec.count())
			assert.Zero(t, hits.Load(), "the redirect target is never contacted")
		})
	}
}

func TestCommitServedTimeoutFailsOpen(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	c, _ := newGitHub(t, func(http.ResponseWriter, *http.Request) { <-release })
	t.Cleanup(func() { close(release) })
	c.timeout = 50 * time.Millisecond
	c.client.Timeout = 5 * time.Second
	start := time.Now()
	assert.Equal(t, verdictUnknown, servedVerdict(c.served(t.Context(), "octocat", "Hello-World", testRepoCommit)))
	assert.Less(t, time.Since(start), 4*time.Second, "the check is bounded by its own deadline")
}

func TestCommitServedContextEnds(t *testing.T) {
	t.Parallel()
	c, rec := newGitHub(t, reply(200, pkt("shallow-info\n")))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.Equal(t, verdictUnknown, servedVerdict(c.served(ctx, "octocat", "Hello-World", testRepoCommit)))
	assert.Zero(t, rec.count())
}

func TestCommitServedReadsAtMostFourKiB(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		body string
		want commitVerdict
	}{
		{"a long reply with a served first line", pkt("shallow-info\n") + strings.Repeat("x", 5<<10), verdictServed},
		{"a long reply with a missing first line", pkt("ERR upload-pack: not our ref "+testRepoCommit) + strings.Repeat("x", 5<<10), verdictMissing},
		{"a first line longer than the read", "1fff" + strings.Repeat("x", 5<<10), verdictUnknown},
		{"a long reply that is not a pkt-line", strings.Repeat("x", 5<<10), verdictUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, _ := newGitHub(t, reply(200, tc.body))
			assert.Equal(t, tc.want, servedVerdict(c.served(t.Context(), "octocat", "Hello-World", testRepoCommit)))
		})
	}
}

func TestCommitServedRefusesUnvalidatedSegments(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, owner, repo, commit string }{
		{"an owner with a slash", "a/b", "repo", testRepoCommit},
		{"an owner with traversal", "..", "repo", testRepoCommit},
		{"an empty owner", "", "repo", testRepoCommit},
		{"a repository with traversal", "octocat", "../x", testRepoCommit},
		{"a repository with a query", "octocat", "repo?x=1", testRepoCommit},
		{"a repository with a space", "octocat", "re po", testRepoCommit},
		{"a repository with a newline", "octocat", "repo\n", testRepoCommit},
		{"a repository over 100 characters", "octocat", "a" + strings.Repeat("b", 100), testRepoCommit},
		{"an owner over 39 characters", "a" + strings.Repeat("b", 39), "repo", testRepoCommit},
		{"an upper-case commit", "octocat", "repo", strings.ToUpper(testRepoCommit)},
		{"a short commit", "octocat", "repo", "7fd1a60"},
		{"a commit with a newline in it", "octocat", "repo", testRepoCommit[:39] + "\n"},
		{"a 64-hex commit", "octocat", "repo", strings.Repeat("a", 64)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, rec := newGitHub(t, reply(200, pkt("shallow-info\n")))
			assert.Equal(t, verdictUnknown, servedVerdict(c.served(t.Context(), tc.owner, tc.repo, tc.commit)))
			assert.Zero(t, rec.count(), "nothing outside the validated segments reaches a path")
		})
	}
}

func TestCommitServedProduction(t *testing.T) {
	t.Parallel()
	c := newCommitChecker()
	assert.Equal(t, "https://github.com", c.origin)
	assert.Equal(t, commitCheckTimeout, c.timeout)
	assert.Equal(t, 5*time.Second, c.client.Timeout)
	assert.Nil(t, c.client.Jar, "no cookie jar")
	transport, ok := c.client.Transport.(*http.Transport)
	require.True(t, ok)
	assert.Nil(t, transport.Proxy, "no proxy from the environment")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://github.com/", nil)
	require.NoError(t, err)
	require.ErrorIs(t, c.client.CheckRedirect(req, []*http.Request{req}), http.ErrUseLastResponse, "a redirect is never followed")
	assert.NotPanics(t, c.closeIdleConnections)
}

func TestCommitServedFirstPacket(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		data string
		want commitVerdict
	}{
		{"shallow-info without a newline", pkt("shallow-info"), verdictServed},
		{"not our ref", "0049ERR upload-pack: not our ref " + testRepoCommit, verdictMissing},
		{"fewer than four bytes", "00", verdictUnknown},
		{"non-hex length", "zzzzshallow-info", verdictUnknown},
		{"a delimiter", "0001", verdictUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, firstPacket([]byte(tc.data)))
		})
	}
}

// A resolver's error is DNS, however far the request had got. Any other is named for how far it got.
func TestLookupTraceClass(t *testing.T) {
	t.Parallel()
	dns := &net.DNSError{Err: "no such host", Name: "github.fixture.test"}
	other := errors.New("broken")
	for _, tc := range []struct {
		name                             string
		resolving, connecting, connected bool
		err                              error
		want                             string
	}{
		{name: "a resolver's error on a connection", resolving: true, connecting: true, connected: true, err: dns, want: classDNS},
		{name: "a wrapped one", connected: true, err: &url.Error{Op: "Get", Err: dns}, want: classDNS},
		{name: "another error on a connection", resolving: true, connecting: true, connected: true, err: other, want: classTransport},
		{name: "a time limit on a connection", connected: true, err: context.DeadlineExceeded, want: classTimeout},
		{name: "while connecting", resolving: true, connecting: true, err: context.DeadlineExceeded, want: classConnect},
		{name: "while resolving", resolving: true, err: context.DeadlineExceeded, want: classDNS},
		{name: "before all of them", err: other, want: classTransport},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			trace := &lookupTrace{}
			trace.resolving.Store(tc.resolving)
			trace.connecting.Store(tc.connecting)
			trace.connected.Store(tc.connected)
			assert.Equal(t, tc.want, trace.class(tc.err))
		})
	}
}
