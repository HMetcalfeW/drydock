package orchestration

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// githubOrigin is the only host the commit check ever contacts. It is a constant: only a test in this
	// package, through newCommitCheckerAt, can point a checker elsewhere.
	githubOrigin       = "https://github.com"
	commitCheckTimeout = 5 * time.Second
	maxCommitReply     = 4 << 10
	// The questions to github.com, as a log line names them.
	opCommitCheck = "commit_check"
	opRefLookup   = "ref_lookup"
)

// commitVerdict is the answer to "does GitHub serve this commit?".
type commitVerdict int

const (
	// verdictUnknown is a timeout, a redirect, any other status or an unreadable body: the caller goes on.
	verdictUnknown commitVerdict = iota
	// verdictServed is an anonymous fetch that GitHub answers with the commit.
	verdictServed
	// verdictMissing is a repository that is not public or does not exist, or a commit it does not have.
	verdictMissing
)

// lookupCause says, for the log alone, why a question to github.com got no usable answer. An answer has none.
type lookupCause struct {
	class  string
	status int
}

// lookupTrace notes how far a request got. A request that ends at its time limit returns only that limit's
// error, wherever it was.
type lookupTrace struct{ resolving, connecting, connected atomic.Bool }

func (t *lookupTrace) context(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		DNSStart:     func(httptrace.DNSStartInfo) { t.resolving.Store(true) },
		ConnectStart: func(string, string) { t.connecting.Store(true) },
		GotConn:      func(httptrace.GotConnInfo) { t.connected.Store(true) },
	})
}

// class is the class of a request that got no reply.
func (t *lookupTrace) class(err error) string {
	var dns *net.DNSError
	switch {
	case errors.As(err, &dns):
		return classDNS
	case t.connected.Load():
		return transportClass(err)
	case t.connecting.Load():
		return classConnect
	case t.resolving.Load():
		return classDNS
	}
	return transportClass(err)
}

// readClass is the class of a reply that could not be read. The connection is closed under a read when the
// time is up, which reads as any lost one.
func readClass(ctx context.Context, err error) string {
	if ctx.Err() != nil {
		return classTimeout
	}
	return transportClass(err)
}

// commitChecker asks github.com the question a clone asks. It is an early refusal, not a control: it
// fails open, because admission bounds what is created and the Ready deadline bounds a build that cannot
// finish. Its client also asks api.github.com how large a commit is, and raw.githubusercontent.com for its
// .gitattributes files (size), which is not fail-open.
type commitChecker struct {
	origin  string
	client  *http.Client
	timeout time.Duration
	// apiOrigin, rawOrigin and sizeTimeout are the size check's.
	apiOrigin   string
	rawOrigin   string
	sizeTimeout time.Duration
}

func newCommitChecker() *commitChecker {
	return newCommitCheckerAt(githubOrigin, githubAPIOrigin, githubRawOrigin, newGitHubTransport(commitCheckTimeout))
}

// newGitHubTransport is production's transport, its times taken from connect so that a test can scale them.
// It does not bound the wait for a reply's headers: each request's context does, and the size check has
// longer than the other two.
func newGitHubTransport(connect time.Duration) *http.Transport {
	return &http.Transport{
		// No proxy from the environment: the call goes to GitHub directly or not at all.
		Proxy:               nil,
		DialContext:         (&net.Dialer{Timeout: connect}).DialContext,
		TLSHandshakeTimeout: connect,
		MaxIdleConns:        2,
		IdleConnTimeout:     30 * time.Second,
		DisableCompression:  true,
	}
}

// newCommitCheckerAt is the test seam: the same client rules against other origins and another transport.
func newCommitCheckerAt(origin, apiOrigin, rawOrigin string, transport http.RoundTripper) *commitChecker {
	return &commitChecker{origin: origin, apiOrigin: apiOrigin, rawOrigin: rawOrigin, timeout: commitCheckTimeout, sizeTimeout: repoSizeTimeout, client: &http.Client{
		Transport: transport,
		Timeout:   commitCheckTimeout,
		Jar:       nil,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

func (c *commitChecker) closeIdleConnections() { c.client.CloseIdleConnections() }

// served sends a Git protocol v2 fetch for one commit (shallow, no trees, no objects) and reads the first
// pkt-line of the answer. No credential is ever sent. Inputs that are not the validated owner, repository
// and commit are never put in a path.
func (c *commitChecker) served(ctx context.Context, owner, repo, commit string) (commitVerdict, lookupCause) {
	if !ownerPattern.MatchString(owner) || !repoPattern.MatchString(repo) || !commitPattern.MatchString(commit) {
		return verdictUnknown, lookupCause{class: classRejected}
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	trace := &lookupTrace{}
	req, err := http.NewRequestWithContext(trace.context(ctx), http.MethodPost, c.origin+"/"+owner+"/"+repo+".git/git-upload-pack",
		bytes.NewReader(fetchRequest(commit)))
	if err != nil {
		return verdictUnknown, lookupCause{class: classRejected}
	}
	req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	req.Header.Set("Accept", "application/x-git-upload-pack-result")
	req.Header.Set("Git-Protocol", "version=2")
	req.Header.Set("User-Agent", "drydock-orchestration-filter")
	resp, err := c.client.Do(req)
	if err != nil {
		return verdictUnknown, lookupCause{class: trace.class(err)}
	}
	defer func() { _ = resp.Body.Close() }()
	cause := lookupCause{status: resp.StatusCode}
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusNotFound:
		return verdictMissing, lookupCause{}
	case http.StatusOK:
		head, err := io.ReadAll(io.LimitReader(resp.Body, maxCommitReply))
		if err != nil {
			cause.class = readClass(ctx, err)
			return verdictUnknown, cause
		}
		if verdict := firstPacket(head); verdict != verdictUnknown {
			return verdict, lookupCause{}
		}
		cause.class = classDecode
	default:
		cause.class = classStatus
	}
	return verdictUnknown, cause
}

// fetchRequest frames the v2 command: capabilities, a delimiter, the arguments, a flush.
func fetchRequest(commit string) []byte {
	var b bytes.Buffer
	pkt := func(s string) { fmt.Fprintf(&b, "%04x%s", len(s)+4, s) }
	pkt("command=fetch\n")
	b.WriteString("0001")
	pkt("want " + commit + "\n")
	pkt("deepen 1\n")
	pkt("filter tree:0\n")
	pkt("no-progress\n")
	pkt("done\n")
	b.WriteString("0000")
	return b.Bytes()
}

// firstPacket judges the first pkt-line of a 200 answer: shallow-info or packfile is the commit, an ERR
// naming "not our ref" is its absence, anything else is unknown.
func firstPacket(data []byte) commitVerdict {
	if len(data) < 4 {
		return verdictUnknown
	}
	n, err := strconv.ParseUint(string(data[:4]), 16, 16)
	if err != nil || n < 5 || int(n) > len(data) {
		return verdictUnknown
	}
	line := strings.TrimSuffix(string(data[4:n]), "\n")
	switch {
	case line == "shallow-info" || line == "packfile":
		return verdictServed
	case strings.HasPrefix(line, "ERR ") && strings.Contains(line, "not our ref"):
		return verdictMissing
	default:
		return verdictUnknown
	}
}
