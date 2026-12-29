package orchestration

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	refCommitB = "b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0"
	refCommitC = "c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1"
	refCommitD = "d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2d2"
)

// refLine is one advertised ref as GitHub frames it: "<oid> <name>[ attr...]\n".
func refLine(oid, name string, attrs ...string) string {
	return pkt(strings.Join(append([]string{oid, name}, attrs...), " ") + "\n")
}

func refsReply(lines ...string) string { return strings.Join(lines, "") + "0000" }

// refsOfSize is a well-formed answer of exactly total bytes that begins with head: filler lines carry an
// attribute the parser ignores.
func refsOfSize(total int, head string) string {
	var b strings.Builder
	b.WriteString(head)
	rest := total - len(head) - len("0000")
	for rest > 0 {
		n := min(rest, 30000)
		base := refCommitD + " refs/heads/pad x:"
		b.WriteString(pkt(base + strings.Repeat("a", n-4-len(base)-1) + "\n"))
		rest -= n
	}
	b.WriteString("0000")
	return b.String()
}

func TestRefValid(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		ref  string
		ok   bool
	}{
		{"a branch", "main", true},
		{"HEAD", "HEAD", true},
		{"a name with a slash", "feat/branch-refs", true},
		{"a tag with dots", "v1.2.3", true},
		{"underscores and hyphens", "release_1-x", true},
		{"a name of exactly 200 bytes", "a" + strings.Repeat("b", 199), true},
		{"a name of 201 bytes", "a" + strings.Repeat("b", 200), false},
		{"an empty name", "", false},
		{"a 40-hex commit", testRepoCommit, false},
		{"an upper-case 40-hex commit", strings.ToUpper(testRepoCommit), false},
		{"a 64-hex commit", strings.Repeat("a", 64), false},
		{"a 39-hex name is only a name", testRepoCommit[:39], true},
		{"a full ref", "refs/heads/main", false},
		{"a refs prefix of a tag", "refs/tags/v1", false},
		{"two dots", "a..b", false},
		{"a leading hyphen", "-x", false},
		{"a leading dot", ".x", false},
		{"a leading slash", "/x", false},
		{"a trailing slash", "x/", false},
		{"an empty component", "a//b", false},
		{"a component that starts with a dot", "a/.b", false},
		{"a component that ends with a dot", "a./b", false},
		{"a trailing dot", "a.", false},
		{"a .lock suffix", "x.lock", false},
		{"a .lock component", "x.lock/y", false},
		{"a space", "a b", false},
		{"a newline", "a\nb", false},
		{"a colon", "a:b", false},
		{"a question mark", "a?b", false},
		{"a tilde", "a~1", false},
		{"a caret", "a^", false},
		{"a brace", "a@{1}", false},
		{"non-ASCII", "r\u00e9sum\u00e9", false},
		{"a pkt-line header smuggled in", "a\n0000", false},
		{"lower-case head is only a name", "head", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.ok, validRef(tc.ref))
		})
	}
}

func TestRefResolve(t *testing.T) {
	t.Parallel()
	heads := func(name string) string { return "refs/heads/" + name }
	tags := func(name string) string { return "refs/tags/" + name }
	for _, tc := range []struct {
		name   string
		ref    string
		status int
		body   string
		want   refOutcome
		commit string
		res    resolvedRef
	}{
		{"a branch", "main", 200, refsReply(refLine(testRepoCommit, heads("main"))), refResolved, testRepoCommit, resolvedRef{"main", "branch"}},
		{"a branch among others", "main", 200,
			refsReply(refLine(refCommitB, heads("main-old")), refLine(testRepoCommit, heads("main")), refLine(refCommitC, heads("main/x"))),
			refResolved, testRepoCommit, resolvedRef{"main", "branch"}},
		{"a name with a slash", "feat/x", 200, refsReply(refLine(refCommitB, heads("feat/x"))), refResolved, refCommitB, resolvedRef{"feat/x", "branch"}},
		{"a lightweight tag", "v1", 200, refsReply(refLine(refCommitB, tags("v1"))), refResolved, refCommitB, resolvedRef{"v1", "tag"}},
		{"an annotated tag, the peeled commit wins", "v1", 200,
			refsReply(refLine(refCommitC, tags("v1"), "peeled:"+refCommitB)), refResolved, refCommitB, resolvedRef{"v1", "tag"}},
		{"HEAD names its symref target", "HEAD", 200,
			refsReply(refLine(refCommitB, "HEAD", "symref-target:refs/heads/trunk")), refResolved, refCommitB, resolvedRef{"trunk", "branch"}},
		{"a ref that GitHub does not know", "nope", 200, refsReply(), refNotFound, "", resolvedRef{}},
		{"only a longer name matches (prefix is not a match)", "main", 200,
			refsReply(refLine(refCommitB, heads("main-old")), refLine(refCommitC, tags("main-1"))), refNotFound, "", resolvedRef{}},
		{"a name that is under the asked one", "feat", 200, refsReply(refLine(refCommitB, heads("feat/x"))), refNotFound, "", resolvedRef{}},
		{"a ref of another kind is not a match", "main", 200, refsReply(refLine(refCommitB, "refs/remotes/main")), refNotFound, "", resolvedRef{}},
		{"HEAD of an empty repository", "HEAD", 200, refsReply(), refNotFound, "", resolvedRef{}},
		{"a branch and a tag of one name", "v1", 200,
			refsReply(refLine(refCommitB, heads("v1")), refLine(refCommitC, tags("v1"))), refAmbiguous, "", resolvedRef{}},
		{"an ambiguous name with an annotated tag", "v1", 200,
			refsReply(refLine(refCommitB, heads("v1")), refLine(refCommitC, tags("v1"), "peeled:"+refCommitD)), refAmbiguous, "", resolvedRef{}},
		{"401", "main", 401, "Repository not found.", refNotFound, "", resolvedRef{}},
		{"404", "main", 404, "Not Found", refNotFound, "", resolvedRef{}},
		{"403", "main", 403, "forbidden", refUnresolved, "", resolvedRef{}},
		{"429", "main", 429, "slow down", refUnresolved, "", resolvedRef{}},
		{"500", "main", 500, "boom", refUnresolved, "", resolvedRef{}},
		{"503", "main", 503, "", refUnresolved, "", resolvedRef{}},
		{"a 201 with a good body", "main", 201, refsReply(refLine(testRepoCommit, heads("main"))), refUnresolved, "", resolvedRef{}},
		{"a 204", "main", 204, "", refUnresolved, "", resolvedRef{}},
		{"an empty body", "main", 200, "", refUnresolved, "", resolvedRef{}},
		{"html", "main", 200, "<html>rate limited</html>", refUnresolved, "", resolvedRef{}},
		{"no flush", "main", 200, refLine(testRepoCommit, heads("main")), refUnresolved, "", resolvedRef{}},
		{"a length beyond the body", "main", 200, "0fff" + testRepoCommit + " refs/heads/main\n0000", refUnresolved, "", resolvedRef{}},
		{"a length below the header", "main", 200, "0003x0000", refUnresolved, "", resolvedRef{}},
		{"a length that lies short", "main", 200, "0010" + testRepoCommit + " refs/heads/main\n0000", refUnresolved, "", resolvedRef{}},
		{"non-hex length", "main", 200, "zzzz" + testRepoCommit + " refs/heads/main\n0000", refUnresolved, "", resolvedRef{}},
		{"a delimiter in the answer", "main", 200, refLine(testRepoCommit, heads("main")) + "0001" + "0000", refUnresolved, "", resolvedRef{}},
		{"an ERR line", "main", 200, pkt("ERR upload-pack: internal error\n") + "0000", refUnresolved, "", resolvedRef{}},
		{"an ERR line after a match", "main", 200, refLine(testRepoCommit, heads("main")) + pkt("ERR x\n") + "0000", refUnresolved, "", resolvedRef{}},
		{"a 39-character id", "main", 200, refsReply(refLine(testRepoCommit[:39], heads("main"))), refUnresolved, "", resolvedRef{}},
		{"a 41-character id", "main", 200, refsReply(refLine(testRepoCommit+"a", heads("main"))), refUnresolved, "", resolvedRef{}},
		{"a 64-character id", "main", 200, refsReply(refLine(strings.Repeat("a", 64), heads("main"))), refUnresolved, "", resolvedRef{}},
		{"an upper-case id", "main", 200, refsReply(refLine(strings.ToUpper(testRepoCommit), heads("main"))), refUnresolved, "", resolvedRef{}},
		{"a malformed id on an unrelated ref", "main", 200,
			refsReply(refLine("nothex", heads("other")), refLine(testRepoCommit, heads("main"))), refUnresolved, "", resolvedRef{}},
		{"a peeled value that is not an id", "v1", 200, refsReply(refLine(refCommitB, tags("v1"), "peeled:xyz")), refUnresolved, "", resolvedRef{}},
		{"a line with no name", "main", 200, refsReply(pkt(testRepoCommit + "\n")), refUnresolved, "", resolvedRef{}},
		{"the same branch twice", "main", 200,
			refsReply(refLine(refCommitB, heads("main")), refLine(refCommitC, heads("main"))), refUnresolved, "", resolvedRef{}},
		{"HEAD with no symref", "HEAD", 200, refsReply(refLine(refCommitB, "HEAD")), refUnresolved, "", resolvedRef{}},
		{"HEAD with a symref outside refs/heads", "HEAD", 200,
			refsReply(refLine(refCommitB, "HEAD", "symref-target:refs/tags/v1")), refUnresolved, "", resolvedRef{}},
		{"HEAD with a symref that is not a short name", "HEAD", 200,
			refsReply(refLine(refCommitB, "HEAD", "symref-target:refs/heads/a\\x1b[31m")), refUnresolved, "", resolvedRef{}},
		{"HEAD twice", "HEAD", 200,
			refsReply(refLine(refCommitB, "HEAD", "symref-target:refs/heads/a"), refLine(refCommitC, "HEAD", "symref-target:refs/heads/a")), refUnresolved, "", resolvedRef{}},
		{"a reply of exactly 64 KiB", "main", 200, refsOfSize(maxRefReply, refLine(testRepoCommit, heads("main"))), refResolved, testRepoCommit, resolvedRef{"main", "branch"}},
		{"a reply of one byte more", "main", 200, refsOfSize(maxRefReply+1, refLine(testRepoCommit, heads("main"))), refUnresolved, "", resolvedRef{}},
		{"a long reply that is not pkt-lines", "main", 200, strings.Repeat("x", 100<<10), refUnresolved, "", resolvedRef{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, rec := newGitHub(t, reply(tc.status, tc.body))
			res, got, _ := c.resolve(t.Context(), "octocat", "Hello-World", tc.ref)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.commit, res.Commit)
			assert.Equal(t, tc.res, res.Ref)
			assert.Equal(t, 1, rec.count(), "one request, never a retry")
		})
	}
}

func TestRefResolveRequest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		ref  string
		body string
	}{
		{"a name asks for heads and tags", "main", "0014command=ls-refs\n" + "0001" + "0009peel\n" + "000csymrefs\n" +
			"001fref-prefix refs/heads/main\n" + "001eref-prefix refs/tags/main\n" + "0000"},
		{"HEAD asks for HEAD alone", "HEAD", "0014command=ls-refs\n" + "0001" + "0009peel\n" + "000csymrefs\n" +
			"0014ref-prefix HEAD\n" + "0000"},
		{"a name with a slash", "feat/x", "0014command=ls-refs\n" + "0001" + "0009peel\n" + "000csymrefs\n" +
			"0021ref-prefix refs/heads/feat/x\n" + "0020ref-prefix refs/tags/feat/x\n" + "0000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, rec := newGitHub(t, reply(200, refsReply()))
			_, outcome, _ := c.resolve(t.Context(), "octocat", "Hello-World", tc.ref)
			require.Equal(t, refNotFound, outcome)
			got := rec.all()
			require.Len(t, got, 1)
			assert.Equal(t, http.MethodPost, got[0].Method)
			assert.Equal(t, "/octocat/Hello-World.git/git-upload-pack", got[0].Path)
			assert.Empty(t, got[0].Query)
			assert.Empty(t, got[0].Authorization, "no credential is ever sent")
			assert.Equal(t, "application/x-git-upload-pack-request", got[0].ContentType)
			assert.Equal(t, "application/x-git-upload-pack-result", got[0].Accept)
			assert.Equal(t, tc.body, got[0].Body)
		})
	}
}

func TestRefResolveHeadersCarryNoCredential(t *testing.T) {
	t.Parallel()
	var withCredential atomic.Int32
	var protocol atomic.Value
	c, _ := newGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		for _, h := range []string{"Authorization", "Proxy-Authorization", "Cookie"} {
			if r.Header.Get(h) != "" {
				withCredential.Add(1)
			}
		}
		protocol.Store(r.Header.Get("Git-Protocol"))
		w.Header().Set("Set-Cookie", "session=1")
		_, _ = io.WriteString(w, refsReply(refLine(testRepoCommit, "refs/heads/main")))
	})
	for range 2 {
		_, outcome, _ := c.resolve(t.Context(), "octocat", "Hello-World", "main")
		assert.Equal(t, refResolved, outcome)
	}
	assert.Zero(t, withCredential.Load(), "no Authorization, Proxy-Authorization or cookie on any request, even after a Set-Cookie")
	assert.Equal(t, "version=2", protocol.Load())
}

func TestRefResolveNeverFollowsARedirect(t *testing.T) {
	t.Parallel()
	for _, status := range []int{301, 302, 307, 308} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()
			var hits atomic.Int32
			target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				_, _ = io.WriteString(w, refsReply(refLine(testRepoCommit, "refs/heads/main")))
			}))
			t.Cleanup(target.Close)
			c, rec := newGitHub(t, func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL+r.URL.Path, status) //nolint:gosec // the target is the test's own server
			})
			_, outcome, _ := c.resolve(t.Context(), "octocat", "Hello-World", "main")
			assert.Equal(t, refUnresolved, outcome)
			assert.Equal(t, 1, rec.count())
			assert.Zero(t, hits.Load(), "the redirect target is never contacted")
		})
	}
}

func TestRefResolveIsBoundedInTime(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		handler func(release <-chan struct{}) http.HandlerFunc
	}{
		{"no answer", func(release <-chan struct{}) http.HandlerFunc {
			return func(http.ResponseWriter, *http.Request) { <-release }
		}},
		{"a body that stalls", func(release <-chan struct{}) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "0030"+testRepoCommit)
				w.(http.Flusher).Flush()
				<-release
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			release := make(chan struct{})
			c, _ := newGitHub(t, tc.handler(release))
			t.Cleanup(func() { close(release) })
			c.timeout = 50 * time.Millisecond
			c.client.Timeout = 5 * time.Second
			start := time.Now()
			_, outcome, _ := c.resolve(t.Context(), "octocat", "Hello-World", "main")
			assert.Equal(t, refUnresolved, outcome, "it fails closed")
			assert.Less(t, time.Since(start), 4*time.Second, "bounded by its own deadline")
		})
	}
}

func TestRefResolveContextEnds(t *testing.T) {
	t.Parallel()
	c, rec := newGitHub(t, reply(200, refsReply(refLine(testRepoCommit, "refs/heads/main"))))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, outcome, _ := c.resolve(ctx, "octocat", "Hello-World", "main")
	assert.Equal(t, refUnresolved, outcome)
	assert.Zero(t, rec.count())
}

func TestRefResolveRefusesUnvalidatedSegments(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, owner, repo, ref string }{
		{"an owner with a slash", "a/b", "repo", "main"},
		{"an owner with traversal", "..", "repo", "main"},
		{"an empty owner", "", "repo", "main"},
		{"a repository with traversal", "octocat", "../x", "main"},
		{"a repository with a query", "octocat", "repo?x=1", "main"},
		{"a repository with a newline", "octocat", "repo\n", "main"},
		{"a repository over 100 characters", "octocat", "a" + strings.Repeat("b", 100), "main"},
		{"a ref that is a commit", "octocat", "repo", testRepoCommit},
		{"a full ref", "octocat", "repo", "refs/heads/main"},
		{"a ref with a newline", "octocat", "repo", "main\n0000"},
		{"an empty ref", "octocat", "repo", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, rec := newGitHub(t, reply(200, refsReply()))
			_, outcome, _ := c.resolve(t.Context(), tc.owner, tc.repo, tc.ref)
			assert.Equal(t, refUnresolved, outcome)
			assert.Zero(t, rec.count(), "nothing outside the validated segments reaches a path or a request")
		})
	}
}

func TestRefResolveUsesTheConstantOrigin(t *testing.T) {
	t.Parallel()
	c := newCommitChecker()
	assert.Equal(t, githubOrigin, c.origin, "the resolver shares the commit check's origin and client")
}

func TestRefPrepareInputValidate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   prepareWorkspaceInput
		ok   bool
	}{
		{"a commit", prepareWorkspaceInput{URL: testRepoURL, Commit: testRepoCommit}, true},
		{"a ref", prepareWorkspaceInput{URL: testRepoURL, Ref: "main"}, true},
		{"HEAD", prepareWorkspaceInput{URL: testRepoURL, Ref: "HEAD"}, true},
		{"both", prepareWorkspaceInput{URL: testRepoURL, Commit: testRepoCommit, Ref: "main"}, false},
		{"neither", prepareWorkspaceInput{URL: testRepoURL}, false},
		{"a bad URL with a ref", prepareWorkspaceInput{URL: testRepoURL + ".git", Ref: "main"}, false},
		{"a SHA as the ref", prepareWorkspaceInput{URL: testRepoURL, Ref: testRepoCommit}, false},
		{"a branch as the commit", prepareWorkspaceInput{URL: testRepoURL, Commit: "main"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			owner, repo, err := tc.in.validate()
			if tc.ok {
				require.NoError(t, err)
				assert.Equal(t, "octocat", owner)
				assert.Equal(t, "Hello-World", repo)
				return
			}
			assert.ErrorIs(t, err, errWorkspaceInvalid)
		})
	}
}

// gitHubRefs answers an ls-refs request with refs and counts them; any other request (the commit check
// before a create) is served.
func gitHubRefs(refs string, lsRefs *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "command=ls-refs") {
			_, _ = io.WriteString(w, pkt("shallow-info\n"))
			return
		}
		lsRefs.Add(1)
		_, _ = io.WriteString(w, refs)
	}
}

func refArg(ref string) map[string]any { return map[string]any{"url": testRepoURL, "ref": ref} }

func prepareArgs(ws map[string]any) map[string]any {
	return map[string]any{"agent": agentArg("sample"), "message": wsMessage, "workspace": ws}
}

func TestRefPrepare(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		ref  string
		body string
		want resolvedRef
		sha  string
	}{
		{"a branch", "main", refsReply(refLine(refCommitB, "refs/heads/main")), resolvedRef{"main", "branch"}, refCommitB},
		{"a lightweight tag", "v1", refsReply(refLine(refCommitB, "refs/tags/v1")), resolvedRef{"v1", "tag"}, refCommitB},
		{"an annotated tag", "v1", refsReply(refLine(refCommitC, "refs/tags/v1", "peeled:"+refCommitB)), resolvedRef{"v1", "tag"}, refCommitB},
		{"HEAD", "HEAD", refsReply(refLine(refCommitB, "HEAD", "symref-target:refs/heads/trunk")), resolvedRef{"trunk", "branch"}, refCommitB},
		{"a name with a slash", "feat/x", refsReply(refLine(refCommitB, "refs/heads/feat/x")), resolvedRef{"feat/x", "branch"}, refCommitB},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t)
			var ls atomic.Int32
			e.setGitHub(gitHubRefs(tc.body, &ls))
			prep := e.prepare(e.session(testTokenA), refArg(tc.ref))
			assert.Equal(t, &workspaceInput{URL: testRepoURL, Commit: tc.sha}, prep.Workspace, "the receipt pins the resolved commit")
			assert.Equal(t, &tc.want, prep.ResolvedRef)
			assert.Equal(t, "verified", prep.CommitCheck)
			assert.Equal(t, runAgentName(prep.PrincipalFingerprint, "sample", testRepoURL, tc.sha, false), prep.RunAgent)
			assert.Equal(t, int32(1), ls.Load())
			assert.Equal(t, 1, e.events.count("github"), "one request: no second commit check after a resolution")
			e.assertNothingSentOrWritten()
			assert.Zero(t, e.events.count("get"), "prepare is read-only: it never touches the cluster")
			id := makeTestIdentity(testSubject, testTokenA+"-uid")
			assert.True(t, validateAsyncMessageID(prep.MessageID, wsNow, prep.Origin, id, prep.Agent,
				workspaceScope(workspaceInput{URL: testRepoURL, Commit: tc.sha}, Definition{Model: "claude-sonnet-5-5", Provider: "mock"}), wsMessage),
				"the binding is the one a commit receipt has: the ref is information, not an input")
		})
	}
	t.Run("a commit receipt has no resolved_ref and its commit check stays as before", func(t *testing.T) {
		t.Parallel()
		e := newWSEnv(t)
		prep := e.prepare(e.session(testTokenA), wsArg())
		assert.Nil(t, prep.ResolvedRef)
		assert.Equal(t, "verified", prep.CommitCheck)
	})
}

func TestRefPrepareRefusals(t *testing.T) {
	t.Parallel()
	branchAndTag := refsReply(refLine(refCommitB, "refs/heads/v1"), refLine(refCommitC, "refs/tags/v1"))
	for _, tc := range []struct {
		name   string
		args   map[string]any
		status int
		body   string
		code   string
		github int
	}{
		{"ref and commit", prepareArgs(map[string]any{"url": testRepoURL, "ref": "main", "commit": testRepoCommit}), 200, "", "invalid_argument", 0},
		{"neither", prepareArgs(map[string]any{"url": testRepoURL}), 200, "", "invalid_argument", 0},
		{"a 40-hex ref", prepareArgs(refArg(testRepoCommit)), 200, "", "invalid_argument", 0},
		{"a 64-hex ref", prepareArgs(refArg(strings.Repeat("a", 64))), 200, "", "invalid_argument", 0},
		{"a full ref", prepareArgs(refArg("refs/heads/main")), 200, "", "invalid_argument", 0},
		{"two dots", prepareArgs(refArg("a..b")), 200, "", "invalid_argument", 0},
		{"a space", prepareArgs(refArg("a b")), 200, "", "invalid_argument", 0},
		{"non-ASCII", prepareArgs(refArg("r\u00e9sum\u00e9")), 200, "", "invalid_argument", 0},
		{"a ref over 200 bytes", prepareArgs(refArg("a" + strings.Repeat("b", 200))), 200, "", "invalid_argument", 0},
		{"a smuggled pkt-line", prepareArgs(refArg("a\n0000")), 200, "", "invalid_argument", 0},
		{"a bad URL with a ref", prepareArgs(map[string]any{"url": testRepoURL + ".git", "ref": "main"}), 200, "", "invalid_argument", 0},
		{"a session", map[string]any{"session_id": "sess-run", "message": wsMessage, "workspace": refArg("main")}, 200, "", "invalid_argument", 0},
		{"an agent that takes no workspace", map[string]any{"agent": agentArg("review"), "message": wsMessage, "workspace": refArg("main")}, 200, "", "permission_denied", 0},
		{"a per-request agent named by the caller", map[string]any{"agent": agentArg(testRunName), "message": wsMessage, "workspace": refArg("main")}, 200, "", "permission_denied", 0},
		{"an unknown ref", prepareArgs(refArg("nope")), 200, refsReply(), "workspace_not_found", 1},
		{"only a longer name", prepareArgs(refArg("main")), 200, refsReply(refLine(refCommitB, "refs/heads/main-old")), "workspace_not_found", 1},
		{"a missing repository", prepareArgs(refArg("main")), 404, "Not Found", "workspace_not_found", 1},
		{"a private repository", prepareArgs(refArg("main")), 401, "Repository not found.", "workspace_not_found", 1},
		{"a branch and a tag", prepareArgs(refArg("v1")), 200, branchAndTag, "workspace_ref_ambiguous", 1},
		{"429", prepareArgs(refArg("main")), 429, "slow down", "workspace_unresolved", 1},
		{"500", prepareArgs(refArg("main")), 500, "boom", "workspace_unresolved", 1},
		{"a malformed answer", prepareArgs(refArg("main")), 200, "<html>", "workspace_unresolved", 1},
		{"a truncated answer", prepareArgs(refArg("main")), 200, refLine(refCommitB, "refs/heads/main"), "workspace_unresolved", 1},
		{"an oversized answer", prepareArgs(refArg("main")), 200, refsOfSize(maxRefReply+1, refLine(refCommitB, "refs/heads/main")), "workspace_unresolved", 1},
		{"a redirect", prepareArgs(refArg("main")), 302, "", "workspace_unresolved", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t)
			e.setGitHub(reply(tc.status, tc.body))
			res := e.call(e.session(testTokenA), "prepare_invoke", tc.args)
			assertFailure(t, res, tc.code)
			assert.Nil(t, res.StructuredContent, "no receipt")
			assert.NotContains(t, resultText(t, res), "ddm-", "no message ID is minted")
			assert.Equal(t, tc.github, e.events.count("github"))
			e.assertNothingSentOrWritten()
		})
	}
}

func TestRefRefusalTextsNameNoCallerInput(t *testing.T) {
	t.Parallel()
	const distinctive = "zz-caller-chosen-name"
	for _, tc := range []struct {
		name string
		body string
		code string
	}{
		{"not found", refsReply(), "workspace_not_found"},
		{"ambiguous", refsReply(refLine(refCommitB, "refs/heads/"+distinctive), refLine(refCommitC, "refs/tags/"+distinctive)), "workspace_ref_ambiguous"},
		{"unresolved", "garbage", "workspace_unresolved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newWSEnv(t)
			e.setGitHub(reply(200, tc.body))
			res := e.call(e.session(testTokenA), "prepare_invoke", prepareArgs(refArg(distinctive)))
			assertFailure(t, res, tc.code)
			assert.NotContains(t, resultText(t, res), distinctive)
		})
	}
	t.Run("a refused name", func(t *testing.T) {
		t.Parallel()
		e := newWSEnv(t)
		res := e.call(e.session(testTokenA), "prepare_invoke", prepareArgs(refArg("bad name "+distinctive)))
		assertFailure(t, res, "invalid_argument")
		assert.NotContains(t, resultText(t, res), distinctive)
	})
}

func TestRefReceiptFeedsInvokeAndFind(t *testing.T) {
	t.Parallel()
	e := newWSEnv(t)
	var ls atomic.Int32
	e.setGitHub(gitHubRefs(refsReply(refLine(testRepoCommit, "refs/heads/main")), &ls))
	s := e.session(testTokenA)
	prep := e.prepare(s, refArg("main"))
	require.Equal(t, testRepoCommit, prep.Workspace.Commit)

	// The branch moves after the receipt. Nothing after the receipt resolves anything, so the run is on the
	// receipt's commit.
	e.setGitHub(gitHubRefs(refsReply(refLine(refCommitB, "refs/heads/main")), &ls))
	res := e.invoke(s, prep)
	require.False(t, res.IsError, "%+v", res)
	assert.Equal(t, int32(1), ls.Load(), "resolved once, at prepare; invoke_agent resolves nothing")
	wantSpec, err := json.Marshal(thinSpec("sample", testRepoURL, testRepoCommit, "", false))
	require.NoError(t, err)
	assert.JSONEq(t, string(wantSpec), mustJSON(t, e.kube.spec(prep.RunAgent)))
	ids, paths := e.sent()
	assert.Equal(t, []string{prep.MessageID}, ids)
	assert.Equal(t, []string{agentPathPrefix + prep.RunAgent}, paths)
	assert.Equal(t, 1, e.events.count("create"))

	// A repeat is the same message under the same commit; preparing again after the move is another commit,
	// so another message ID that a person must approve.
	again := e.prepare(s, refArg("main"))
	assert.Equal(t, refCommitB, again.Workspace.Commit)
	assert.NotEqual(t, prep.MessageID, again.MessageID)
	assert.NotEqual(t, prep.RunAgent, again.RunAgent)
	assert.Equal(t, int32(2), ls.Load())
}

func TestRefIsRefusedAfterTheReceipt(t *testing.T) {
	t.Parallel()
	e := newWSEnv(t)
	var ls atomic.Int32
	e.setGitHub(gitHubRefs(refsReply(refLine(testRepoCommit, "refs/heads/main")), &ls))
	s := e.session(testTokenA)
	prep := e.prepare(s, refArg("main"))
	require.Equal(t, int32(1), ls.Load())
	githubBefore := e.events.count("github")
	find := func(ws map[string]any) map[string]any {
		return map[string]any{
			"message_id": prep.MessageID, "agent": agentArg(prep.Agent.Name),
			"expected_principal_fingerprint": prep.PrincipalFingerprint, "expected_content_sha256": prep.ContentSHA256,
			"workspace": ws,
		}
	}
	both := map[string]any{"url": testRepoURL, "commit": testRepoCommit, "ref": "main"}
	for _, tc := range []struct {
		name, tool string
		args       map[string]any
	}{
		{"invoke_agent with a ref", "invoke_agent", invokeArgs(prep, refArg("main"))},
		{"invoke_agent with the commit and a ref", "invoke_agent", invokeArgs(prep, both)},
		{"find_invocation with a ref", "find_invocation", find(refArg("main"))},
		{"find_invocation with the commit and a ref", "find_invocation", find(both)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: tc.tool, Arguments: tc.args})
			// The SDK validates the arguments against the closed schema before any handler runs and reports
			// the failure as an error result with no kagent error code, never as a result the handler built.
			require.NoError(t, err)
			require.True(t, res.IsError, "the closed schema refuses a key it does not name")
			assert.Empty(t, res.Meta[kagentErrorCode], "a handler never ran, so no error code")
			require.Len(t, res.Content, 1)
			text, ok := res.Content[0].(*mcp.TextContent)
			require.True(t, ok)
			assert.Contains(t, text.Text, `unexpected additional properties ["ref"]`)
			e.assertNothingSentOrWritten()
		})
	}
	assert.Equal(t, int32(1), ls.Load(), "nothing resolves again")
	assert.Equal(t, githubBefore, e.events.count("github"), "no request reaches GitHub")
}

func TestRefCancelledDuringResolutionIsABackendError(t *testing.T) {
	t.Parallel()
	e := newWSEnv(t)
	ctx, stop := context.WithCancel(context.WithValue(context.WithValue(t.Context(), bearerKey{}, testTokenA),
		identityKey{}, makeTestIdentity(testSubject, testTokenA+"-uid")))
	t.Cleanup(stop)
	var inFlight atomic.Int32
	// The caller goes away while ls-refs is in flight: the origin never answers.
	e.setGitHub(func(_ http.ResponseWriter, r *http.Request) {
		inFlight.Add(1)
		_, _ = io.Copy(io.Discard, r.Body) // the server watches the connection only once the body is read
		stop()
		<-r.Context().Done()
	})
	_, out, err := e.edge.prepareInvoke(ctx, nil, prepareInvokeInput{
		Agent: &agentRef{agentNamespace, "sample"}, Message: wsMessage,
		Workspace: &prepareWorkspaceInput{URL: testRepoURL, Ref: "main"},
	})
	assert.Nil(t, out, "no receipt, so no message ID was minted")
	require.ErrorIs(t, err, errBackend, "a caller that went away gets the backend error, not workspace_unresolved")
	assert.Equal(t, int32(1), inFlight.Load(), "the resolution was in flight when the call ended")
	e.assertNothingSentOrWritten()
}

func TestRefWithRouting(t *testing.T) {
	t.Parallel()
	e := newRoutingEnv(t, choiceReply("sample", 0.9, ""), decisionsTimeout)
	var ls atomic.Int32
	e.setGitHub(gitHubRefs(refsReply(refLine(refCommitB, "refs/heads/main")), &ls))
	res := e.route(e.session(testTokenA), routeMessage, refArg("main"))
	require.False(t, res.IsError, "%+v", res)
	prep := decodeStructured[prepareInvokeOutput](t, res)
	assert.Equal(t, agentRef{agentNamespace, "sample"}, prep.Agent)
	require.NotNil(t, prep.Routing)
	assert.Equal(t, &workspaceInput{URL: testRepoURL, Commit: refCommitB}, prep.Workspace)
	assert.Equal(t, &resolvedRef{"main", "branch"}, prep.ResolvedRef)
	assert.Equal(t, int32(1), ls.Load())
	require.Equal(t, 1, e.gw.calls())
	body := e.gw.bodies[0]
	for _, banned := range []string{testRepoURL, refCommitB, "main", "workspace"} {
		assert.NotContains(t, body, banned, "the decision model never sees the repository, the ref or the commit")
	}
	e.assertNothingSentOrWritten()

	t.Run("an unresolved ref after routing creates nothing", func(t *testing.T) {
		t.Parallel()
		e := newRoutingEnv(t, choiceReply("sample", 0.9, ""), decisionsTimeout)
		e.setGitHub(reply(500, "boom"))
		failed := e.route(e.session(testTokenA), routeMessage, refArg("main"))
		assertFailure(t, failed, "workspace_unresolved")
		e.assertNothingSentOrWritten()
	})
}

func TestRefSchemaIsClosedAndSeparate(t *testing.T) {
	t.Parallel()
	tools, err := newWSEnv(t).session(testTokenA).ListTools(t.Context(), nil)
	require.NoError(t, err)
	keys := map[string][]string{}
	for _, tool := range tools.Tools {
		raw, err := json.Marshal(tool.InputSchema)
		require.NoError(t, err)
		var schema struct {
			Properties map[string]struct {
				Properties           map[string]json.RawMessage `json:"properties"`
				AdditionalProperties json.RawMessage            `json:"additionalProperties"`
				Required             []string                   `json:"required"`
			} `json:"properties"`
		}
		require.NoError(t, json.Unmarshal(raw, &schema))
		ws, ok := schema.Properties["workspace"]
		if !ok {
			continue
		}
		for k := range ws.Properties {
			keys[tool.Name] = append(keys[tool.Name], k)
		}
		assert.JSONEq(t, "false", string(ws.AdditionalProperties), "%s: the workspace object is closed", tool.Name)
		if tool.Name == "prepare_invoke" {
			assert.Equal(t, []string{"url"}, ws.Required, "commit and ref are each optional; the handler requires exactly one")
		}
	}
	assert.ElementsMatch(t, []string{"url", "commit", "ref"}, keys["prepare_invoke"])
	assert.ElementsMatch(t, []string{"url", "commit"}, keys["invoke_agent"])
	assert.ElementsMatch(t, []string{"url", "commit"}, keys["find_invocation"])
}
