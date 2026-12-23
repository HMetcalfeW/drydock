package orchestration

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cutOff ends a request's time when the test says and not by the clock, so that a busy machine cannot end it
// in an earlier phase: once at is closed, or, with no at, once the reply's headers are here. The request's
// context ends as at a time limit, with context.DeadlineExceeded as its cause.
type cutOff struct {
	next http.RoundTripper
	at   <-chan struct{}
}

func (c cutOff) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	end := func() { cancel(context.DeadlineExceeded) }
	if c.at != nil {
		go func() {
			select {
			case <-c.at:
				end()
			case <-ctx.Done():
			}
		}()
	}
	resp, err := c.next.RoundTrip(req.WithContext(ctx))
	if c.at == nil {
		end()
	}
	return resp, err
}

// endedBy is c with its requests ended by cutOff, and its time limits far out of the way.
func endedBy(c *commitChecker, at <-chan struct{}) *commitChecker {
	c.timeout, c.sizeTimeout, c.client.Timeout = time.Minute, time.Minute, time.Minute
	c.client.Transport = cutOff{c.client.Transport, at}
	return c
}

// checkerAt is a checker that asks origin every question, with production's limits.
func checkerAt(origin string, transport http.RoundTripper) *commitChecker {
	return newCommitCheckerAt(origin, origin, origin, transport)
}

// loggingRuns is a runs whose questions go to c and whose lines are captured.
func loggingRuns(c *commitChecker) (*runs, *syncBuffer) {
	logger, buf := captureLogger()
	return &runs{commits: c, logger: logger}, buf
}

// resolvingChecker is production's transport with a resolver of the test's own, for a name only it answers.
func resolvingChecker(t *testing.T, dial func(context.Context, <-chan struct{}) (net.Conn, error)) *commitChecker {
	t.Helper()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	transport := newGitHubTransport(commitCheckTimeout)
	transport.DialContext = (&net.Dialer{Resolver: &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dial(ctx, release)
		},
	}}).DialContext
	return checkerAt("http://github.fixture.test", transport)
}

func handled(handler http.HandlerFunc) func(*testing.T) *commitChecker {
	return func(t *testing.T) *commitChecker {
		t.Helper()
		c, _ := newGitHub(t, handler)
		return c
	}
}

// stalled answers with begin, if any, and then nothing. The time is up once the server has the request, or,
// with a begin, once the client has the reply's headers.
func stalled(begin string) func(*testing.T) *commitChecker {
	return func(t *testing.T) *commitChecker {
		t.Helper()
		release, got := make(chan struct{}), make(chan struct{})
		arrived := sync.OnceFunc(func() { close(got) })
		c, _ := newGitHub(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if begin == "" {
				arrived()
			} else {
				_, _ = io.WriteString(w, begin)
				w.(http.Flusher).Flush()
			}
			<-release
		})
		t.Cleanup(func() { close(release) })
		if begin != "" {
			return endedBy(c, nil)
		}
		return endedBy(c, got)
	}
}

// failures is every way a question to GitHub gets no usable answer, whichever question it is.
var failures = []struct {
	name    string
	checker func(*testing.T) *commitChecker
	class   string
	status  int
}{
	{"the name is not resolved", func(t *testing.T) *commitChecker {
		t.Helper()
		return resolvingChecker(t, func(context.Context, <-chan struct{}) (net.Conn, error) { return nil, errors.New(planted) })
	}, classDNS, 0},
	{"the resolver does not answer in time", func(t *testing.T) *commitChecker {
		t.Helper()
		asked := make(chan struct{})
		ask := sync.OnceFunc(func() { close(asked) })
		c := resolvingChecker(t, func(ctx context.Context, release <-chan struct{}) (net.Conn, error) {
			ask()
			select {
			case <-ctx.Done():
			case <-release:
			}
			return nil, errors.New(planted)
		})
		return endedBy(c, asked)
	}, classDNS, 0},
	{"the connection is refused", func(t *testing.T) *commitChecker {
		t.Helper()
		var lc net.ListenConfig
		listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		require.NoError(t, listener.Close())
		return checkerAt("http://"+listener.Addr().String(), newGitHubTransport(commitCheckTimeout))
	}, classConnect, 0},
	{"the certificate is not trusted", func(t *testing.T) *commitChecker {
		t.Helper()
		srv := httptest.NewTLSServer(http.NotFoundHandler())
		t.Cleanup(srv.Close)
		return checkerAt(srv.URL, newGitHubTransport(commitCheckTimeout))
	}, classConnect, 0},
	{"the TLS handshake does not end", func(t *testing.T) *commitChecker {
		t.Helper()
		var lc net.ListenConfig
		listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		// Accepted and never read: the connection opens and nothing answers the handshake.
		accepted, conns := make(chan struct{}), make(chan net.Conn, 1)
		go func() {
			if conn, err := listener.Accept(); err == nil {
				conns <- conn
				close(accepted)
			}
		}()
		t.Cleanup(func() {
			_ = listener.Close()
			select {
			case conn := <-conns:
				_ = conn.Close()
			default:
			}
		})
		return endedBy(checkerAt("https://"+listener.Addr().String(), newGitHubTransport(commitCheckTimeout)), accepted)
	}, classConnect, 0},
	{"no reply in time", stalled(""), classTimeout, 0},
	{"a body that stalls", stalled("00"), classTimeout, http.StatusOK},
	{"the connection is lost before the reply", handled(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}), classTransport, 0},
	{"the connection is lost in the reply", handled(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, "00")
	}), classTransport, http.StatusOK},
	{"a server error", handled(reply(http.StatusInternalServerError, planted)), classStatus, http.StatusInternalServerError},
	{"a redirect", handled(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/"+planted, http.StatusFound)
	}), classStatus, http.StatusFound},
	{"the request limit", handled(reply(http.StatusTooManyRequests, planted)), classStatus, http.StatusTooManyRequests},
	{"an unreadable reply", handled(reply(http.StatusOK, "<html>"+planted)), classDecode, http.StatusOK},
}

func TestRefLookupFailuresAreLogged(t *testing.T) {
	t.Parallel()
	line := func(class string, status int) logLine {
		return logLine{Func: "resolve", Op: opRefLookup, Class: class, Status: status}
	}
	check := func(t *testing.T, c *commitChecker, ref string, want logLine) {
		t.Helper()
		r, buf := loggingRuns(c)
		_, failure := r.resolve(t.Context(), "octocat", "Hello-World", ref)
		assert.Equal(t, failRefUnresolved, failure)
		assertLines(t, buf, want)
		for _, value := range []string{"127.0.0.1", "Hello-World", testRepoCommit} {
			assert.NotContains(t, buf.String(), value)
		}
	}
	for _, tc := range failures {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// The ref is the planted text, which no line may hold.
			check(t, tc.checker(t), planted, line(tc.class, tc.status))
		})
	}
	t.Run("a reply over the bound", func(t *testing.T) {
		t.Parallel()
		c, _ := newGitHub(t, reply(http.StatusOK, strings.Repeat("a", maxRefReply+1)))
		check(t, c, planted, line(classTooLarge, http.StatusOK))
	})
	t.Run("a reply that reads and fails a check", func(t *testing.T) {
		t.Parallel()
		c, _ := newGitHub(t, reply(http.StatusOK, refsReply(refLine(testRepoCommit, headRef))))
		check(t, c, headRef, line(classRejected, http.StatusOK))
	})
}

func TestAnsweredRefLookupLogsNothing(t *testing.T) {
	t.Parallel()
	branch, tag := refLine(testRepoCommit, "refs/heads/main"), refLine(testRepoCommit, "refs/tags/main")
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		want    *workspaceFailure
	}{
		{"a resolved ref", reply(http.StatusOK, refsReply(branch)), nil},
		{"no such name", reply(http.StatusOK, refsReply()), failRefNotFound},
		{"no such repository", reply(http.StatusNotFound, planted), failRefNotFound},
		{"both a branch and a tag", reply(http.StatusOK, refsReply(branch, tag)), failRefAmbiguous},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, _ := newGitHub(t, tc.handler)
			r, buf := loggingRuns(c)
			_, failure := r.resolve(t.Context(), "octocat", "Hello-World", "main")
			assert.Equal(t, tc.want, failure)
			assert.Empty(t, buf.String())
		})
	}
}

func TestCommitCheckWithoutAnAnswerIsLogged(t *testing.T) {
	t.Parallel()
	in := workspaceInput{URL: testRepoURL, Commit: testRepoCommit}
	for _, tc := range failures {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, buf := loggingRuns(tc.checker(t))
			verdict, err := r.check(t.Context(), in)
			require.NoError(t, err)
			assert.Equal(t, verdictUnknown, verdict)
			assertLines(t, buf, logLine{Func: "check", Op: opCommitCheck, Class: tc.class, Status: tc.status})
			assert.NotContains(t, buf.String(), "127.0.0.1")
		})
	}
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		want    commitVerdict
	}{
		{"a served commit", reply(http.StatusOK, pkt("shallow-info\n")), verdictServed},
		{"a missing commit", reply(http.StatusNotFound, planted), verdictMissing},
	} {
		t.Run(tc.name+" logs nothing", func(t *testing.T) {
			t.Parallel()
			c, _ := newGitHub(t, tc.handler)
			r, buf := loggingRuns(c)
			verdict, err := r.check(t.Context(), in)
			require.NoError(t, err)
			assert.Equal(t, tc.want, verdict)
			assert.Empty(t, buf.String())
		})
	}
}

// The size check asks api.github.com for the list and raw.githubusercontent.com for a file, and classes a
// question that gets no reply as the other two questions are classed.
func TestSizeCheckWithoutAReplyIsLogged(t *testing.T) {
	t.Parallel()
	listed := checkoutOf(testMiB/16, attrFile{".gitattributes", identLine})
	for _, tc := range failures {
		if tc.status != 0 {
			continue
		}
		for _, q := range []struct {
			name, op string
			// listed serves the list elsewhere, so that the question that fails is the file's.
			listed bool
		}{
			{"the list", opRepositorySize, false},
			{"a file", opGitAttributes, true},
		} {
			t.Run(tc.name+", "+q.name, func(t *testing.T) {
				t.Parallel()
				c := tc.checker(t)
				if q.listed {
					api := httptest.NewServer(listed)
					t.Cleanup(api.Close)
					c.apiOrigin = api.URL
				}
				r, buf := loggingRuns(c)
				r.maxMiB = 1
				_, failure := r.checkSize(t.Context(), workspaceInput{URL: testRepoURL, Commit: testRepoCommit})
				assert.Equal(t, failSizeUnknown, failure)
				assertLines(t, buf, logLine{Func: "checkSize", Op: q.op, Class: tc.class})
				assert.NotContains(t, buf.String(), "127.0.0.1")
				assert.NotContains(t, buf.String(), "Hello-World")
			})
		}
	}
}

// A caller that goes away is not an error of the lookup.
func TestLookupOfACallerThatWentAway(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	c, _ := newGitHub(t, func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		cancel()
		<-r.Context().Done()
		// Returning would answer 200, and the client can still receive it while it closes the connection.
		panic(http.ErrAbortHandler)
	})
	r, buf := loggingRuns(c)
	_, failure := r.resolve(ctx, "octocat", "Hello-World", "main")
	assert.Equal(t, failRefUnresolved, failure)
	assertLines(t, buf, logLine{Level: "DEBUG", Func: "resolve", Op: opRefLookup, Class: classCanceled})
}
