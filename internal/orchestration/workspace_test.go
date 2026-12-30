package orchestration

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const admissionPolicyFile = "../../charts/drydock/templates/security/admission.yaml"

// The admission policy's patterns as they are written in the YAML (inside a CEL string, so a backslash
// is doubled). TestWorkspacePatternsPinPolicy fails when the policy's text changes: the filter's own
// rules (workspace.go) must then be re-checked against it.
const (
	policyURLText = `^https://github\\.com/[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`
	// A folder snapshot's URL, the policy's second form, is admitted only with ref equal to its last segment.
	policySnapshotRef = `r.url.endsWith('/' + r.ref)`
	policyRefText     = `^([0-9a-f]{40}|[0-9a-f]{64})$`
	policyNameText    = `^dd-run-[0-9a-f]{20}$`
	testFingerprint   = "fp0123456789abcd"
	testDefinition    = "sample"
	otherDefinition   = "triage"
	ownerLimitFiller  = "abcdefghijklmnopqrstuvwxyz0123456789ABC" // 39 characters
)

type policyRules struct{ name, url, ref, snapshot *regexp.Regexp }

// loadPolicy compiles the patterns that the policy file holds, after the CEL string unescape. The policy
// holds two URL forms, github's and then a folder snapshot's; the second is compared with the filter's own
// pattern by TestSnapshotWorkspaceNeverWiderThanPolicy.
func loadPolicy(t *testing.T) policyRules {
	t.Helper()
	data, err := os.ReadFile(admissionPolicyFile)
	require.NoError(t, err)
	text := string(data)
	compile := func(quoted string) *regexp.Regexp {
		t.Helper()
		re, err := regexp.Compile(strings.ReplaceAll(quoted, `\\`, `\`))
		require.NoError(t, err)
		return re
	}
	find := func(pattern, pinned string) *regexp.Regexp {
		t.Helper()
		matches := regexp.MustCompile(pattern).FindAllStringSubmatch(text, -1)
		require.Len(t, matches, 1, "the policy must carry exactly one %s", pattern)
		require.Equal(t, pinned, matches[0][1], "the policy's pattern changed: re-check workspace.go against it")
		return compile(matches[0][1])
	}
	var urls []string
	for _, m := range regexp.MustCompile(`r\.url\.matches\('([^']+)'\)`).FindAllStringSubmatch(text, -1) {
		urls = append(urls, m[1])
	}
	require.Len(t, urls, 2, "the policy's URL patterns changed: re-check the filter against them")
	require.Equal(t, policyURLText, urls[0], "the policy's pattern changed: re-check workspace.go against it")
	require.Contains(t, text, policySnapshotRef, "a snapshot's ref is its last segment")
	rules := policyRules{
		name:     find(`request\.name\.matches\('([^']+)'\)`, policyNameText),
		url:      compile(urls[0]),
		snapshot: compile(urls[1]),
		ref:      find(`r\.ref\.matches\('([^']+)'\)`, policyRefText),
	}
	assert.Contains(t, text, `expression: "['`+runHarness+`']"`, "the policy's Harness list is the filter's constant")
	assert.Contains(t, text, `expression: request.namespace == '`+agentNamespace+`'`, "the policy's namespace is the filter's")
	return rules
}

func TestWorkspacePatternsPinPolicy(t *testing.T) {
	t.Parallel()
	rules := loadPolicy(t)
	assert.Equal(t, rules.name.String(), runNamePattern.String(), "the run-name pattern is the policy's")
	assert.Equal(t, agentsPath, "/apis/api.kagent.dev/v1alpha3/namespaces/kagent/agents")
}

type wsCase struct {
	name   string
	url    string
	commit string
	// extra is a key the JSON object carries beside url and commit.
	extra  map[string]any
	policy bool // the admission policy admits it
	ours   bool // the filter admits it
}

// workspaceCases mirror the cases of TestPerRequestAgentAdmission (test/e2e/security_test.go), then add
// the ones the filter refuses on purpose.
func workspaceCases() []wsCase {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	const repo = "https://github.com/HMetcalfeW/drydock"
	return []wsCase{
		{"canonical", repo, sha, nil, true, true},
		{"the sample repository", testRepoURL, testRepoCommit, nil, true, true},
		{"dots, hyphens and underscores", "https://github.com/a-b/c_d.e-f", sha, nil, true, true},
		{"a one-character owner and repository", "https://github.com/a/b", sha, nil, true, true},
		{"an owner of 39 characters", "https://github.com/" + ownerLimitFiller + "/r", sha, nil, true, true},
		{"a repository of 100 characters", "https://github.com/o/a" + strings.Repeat("b", 99), sha, nil, true, true},
		{"a repository that contains .git inside", "https://github.com/o/a.github.io", sha, nil, true, true},

		// Refused by the policy and by the filter.
		{"a non-GitHub host", "https://gitlab.com/a/b", sha, nil, false, false},
		{"a lookalike host", "https://github.com.evil.example/a/b", sha, nil, false, false},
		{"a port on github.com", "https://github.com:8443/a/b", sha, nil, false, false},
		{"an upper-case host", "https://GitHub.com/a/b", sha, nil, false, false},
		{"a path traversal as owner", "https://github.com/../b", sha, nil, false, false},
		{"a path traversal as repository", "https://github.com/a/..", sha, nil, false, false},
		{"a third path segment", "https://github.com/a/b/c", sha, nil, false, false},
		{"a trailing slash", repo + "/", sha, nil, false, false},
		{"an empty owner", "https://github.com//b", sha, nil, false, false},
		{"an empty repository", "https://github.com/a/", sha, nil, false, false},
		{"the http scheme", "http://github.com/a/b", sha, nil, false, false},
		{"user info", "https://user@github.com/a/b", sha, nil, false, false},
		{"user info with a password", "https://user:pass@github.com/a/b", sha, nil, false, false},
		{"a query", repo + "?x=1", sha, nil, false, false},
		{"a fragment", repo + "#x", sha, nil, false, false},
		{"a trailing newline", repo + "\n", sha, nil, false, false},
		{"an owner that starts with a hyphen", "https://github.com/-a/b", sha, nil, false, false},
		{"a repository that starts with a dot", "https://github.com/a/.b", sha, nil, false, false},
		{"a space in the repository", "https://github.com/a/b c", sha, nil, false, false},
		{"an ssh URL", "git@github.com:a/b.git", sha, nil, false, false},
		{"an empty URL", "", sha, nil, false, false},
		{"a branch name", repo, "main", nil, false, false},
		{"a short SHA", repo, "a9e8ca5", nil, false, false},
		{"a 39-character SHA", repo, sha[:39], nil, false, false},
		{"a 41-character SHA", repo, sha + "a", nil, false, false},
		{"an upper-case SHA", repo, strings.ToUpper(sha), nil, false, false},
		{"a SHA with a trailing newline", repo, sha + "\n", nil, false, false},
		{"an empty commit", repo, "", nil, false, false},
		{"a credentialRef", repo, sha, map[string]any{"credentialRef": map[string]any{"name": "x", "key": "token"}}, false, false},
		{"a credentialProvider", repo, sha, map[string]any{"credentialProvider": map[string]any{"name": "git.example", "path": "a"}}, false, false},
		{"a credential key with a null", repo, sha, map[string]any{"credentialRef": nil}, false, false},
		{"another key", repo, sha, map[string]any{"branch": "main"}, false, false},

		// Admitted by the policy, refused by the filter on purpose: tighter, never wider.
		{"a .git suffix", repo + ".git", sha, nil, true, false},
		{"a 64-hex commit", repo, strings.Repeat("a", 64), nil, true, false},
		{"an owner of 40 characters", "https://github.com/" + ownerLimitFiller + "a/r", sha, nil, true, false},
		{"a repository of 101 characters", "https://github.com/o/a" + strings.Repeat("b", 100), sha, nil, true, false},
	}
}

func (c wsCase) json(t *testing.T) []byte {
	t.Helper()
	obj := map[string]any{"url": c.url, "commit": c.commit}
	for k, v := range c.extra {
		obj[k] = v
	}
	data, err := json.Marshal(obj)
	require.NoError(t, err)
	return data
}

// policyAdmits evaluates the policy's workspace rule on the Agent's repository entry (keys url and ref).
func (r policyRules) admits(c wsCase) bool {
	snapshot := r.snapshot.MatchString(c.url) && strings.HasSuffix(c.url, "/"+c.commit)
	return len(c.extra) == 0 && (r.url.MatchString(c.url) || snapshot) && r.ref.MatchString(c.commit)
}

// With a store, what the filter admits of the second URL form is exactly what the policy does.
func TestSnapshotWorkspaceNeverWiderThanPolicy(t *testing.T) {
	t.Parallel()
	rules := loadPolicy(t)
	assert.Equal(t, strings.Replace(snapshotURLPattern.String(), "([0-9a-f]{16})", "[0-9a-f]{16}", 1), rules.snapshot.String())
	store := &runs{snapshots: &snapshotStore{}}
	const fp = "0123456789abcdef"
	const sha = "0123456789abcdef0123456789abcdef01234567"
	long := strings.Repeat("a", 64)
	url := snapshotURLPrefix + fp + "/" + sha
	for _, tc := range []wsCase{
		{name: "the admitted form", url: url, commit: sha, policy: true},
		{name: "another commit", url: url, commit: strings.Repeat("b", 40)},
		{name: "a branch", url: url, commit: "main"},
		{name: "a 64-hex commit", url: snapshotURLPrefix + fp + "/" + long, commit: long},
		{name: "a trailing slash", url: url + "/", commit: sha},
		{name: "a port", url: "https://drydock-snapshots.kagent.svc:8443/" + fp + "/" + sha, commit: sha},
		{name: "a suffix", url: "https://drydock-snapshots.kagent.svc.example.com/" + fp + "/" + sha, commit: sha},
		{name: "a third segment", url: url + "/" + sha, commit: sha},
		{name: "a 15-hex fingerprint", url: snapshotURLPrefix + fp[1:] + "/" + sha, commit: sha},
		{name: "upper-case hex", url: snapshotURLPrefix + strings.ToUpper(fp) + "/" + sha, commit: sha},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.policy, rules.admits(tc), "the table mirrors the policy")
			err := store.validate(workspaceInput{URL: tc.url, Commit: tc.commit})
			assert.Equal(t, tc.policy, err == nil, "%v", err)
		})
	}
}

func TestWorkspaceValidation(t *testing.T) {
	t.Parallel()
	rules := loadPolicy(t)
	for _, tc := range workspaceCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.policy, rules.admits(tc), "the table mirrors the policy")
			in, err := decodeWorkspace(tc.json(t))
			if !tc.ours {
				assert.ErrorIs(t, err, errWorkspaceInvalid)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, workspaceInput{URL: tc.url, Commit: tc.commit}, in, "nothing is normalised")
			owner, repo, err := in.validate()
			require.NoError(t, err)
			assert.Equal(t, tc.url, githubURLPrefix+owner+"/"+repo)
		})
	}
}

// TestWorkspaceNeverWiderThanPolicy is the subset property: whatever the filter admits, the policy admits.
func TestWorkspaceNeverWiderThanPolicy(t *testing.T) {
	t.Parallel()
	rules := loadPolicy(t)
	tighter := 0
	for _, tc := range workspaceCases() {
		_, err := decodeWorkspace(tc.json(t))
		if err == nil {
			assert.True(t, rules.admits(tc), "the filter admits %q but the policy does not", tc.name)
		}
		if rules.admits(tc) && err != nil {
			tighter++
		}
	}
	assert.Equal(t, 4, tighter, ".git, 64 hex and the two length bounds are the only places the filter is tighter")
}

func TestWorkspaceDecodeShape(t *testing.T) {
	t.Parallel()
	good := `{"url":"` + testRepoURL + `","commit":"` + testRepoCommit + `"}`
	for _, tc := range []struct {
		name string
		data string
		ok   bool
	}{
		{"exact", good, true},
		{"reordered", `{"commit":"` + testRepoCommit + `","url":"` + testRepoURL + `"}`, true},
		{"trailing data", good + ` {}`, false},
		{"an array", `[]`, false},
		{"null", `null`, false},
		{"a string", `"x"`, false},
		{"empty", ``, false},
		{"empty object", `{}`, false},
		{"a wrong type", `{"url":1,"commit":2}`, false},
		{"a missing commit", `{"url":"` + testRepoURL + `"}`, false},
		{"a missing url", `{"commit":"` + testRepoCommit + `"}`, false},
		{"case-different key is a different key to the filter", `{"URL":"` + testRepoURL + `","Commit":"` + testRepoCommit + `"}`, true},
		{"an unknown key", `{"url":"` + testRepoURL + `","commit":"` + testRepoCommit + `","ref":"main"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := decodeWorkspace([]byte(tc.data))
			if tc.ok {
				assert.NoError(t, err)
				return
			}
			assert.ErrorIs(t, err, errWorkspaceInvalid)
		})
	}
}

func TestRunAgentName(t *testing.T) {
	t.Parallel()
	// The vector is the SHA-256 of the six values joined by NUL, computed independently (shasum).
	assert.Equal(t, testRunName, runAgentName(testFingerprint, testDefinition, testRepoURL, testRepoCommit, false))

	base := runAgentName(testFingerprint, testDefinition, testRepoURL, testRepoCommit, false)
	names := map[string]string{
		"the fingerprint": runAgentName("fp0123456789abcde", testDefinition, testRepoURL, testRepoCommit, false),
		"the definition":  runAgentName(testFingerprint, otherDefinition, testRepoURL, testRepoCommit, false),
		"the URL":         runAgentName(testFingerprint, testDefinition, testRepoURL+"2", testRepoCommit, false),
		"the URL case":    runAgentName(testFingerprint, testDefinition, strings.ToLower(testRepoURL), testRepoCommit, false),
		"the commit":      runAgentName(testFingerprint, testDefinition, testRepoURL, strings.Repeat("a", 40), false),
	}
	seen := map[string]string{base: "the base"}
	for what, name := range names {
		assert.NotEqual(t, base, name, "a change in %s changes the name", what)
		assert.Regexp(t, runNamePattern, name)
		assert.NotContains(t, seen, name, "%s collides with %s", what, seen[name])
		seen[name] = what
	}

	// The harness is part of the digest: the same hash with another harness is another name.
	sum := func(parts ...string) string {
		h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
		return "dd-run-" + hex.EncodeToString(h[:])[:20]
	}
	assert.Equal(t, sum("drydock-run-v1", testFingerprint, testDefinition, "kagent-default", testRepoURL, testRepoCommit), base)
	assert.NotEqual(t, sum("drydock-run-v1", testFingerprint, testDefinition, "claude-default", testRepoURL, testRepoCommit), base)

	// NUL separators: moving a character across a boundary changes the name.
	assert.NotEqual(t, runAgentName("ab", "c", testRepoURL, testRepoCommit, false), runAgentName("a", "bc", testRepoURL, testRepoCommit, false))
	assert.Equal(t, base, runAgentName(testFingerprint, testDefinition, testRepoURL, testRepoCommit, false), "deterministic")
}

func TestRunAgentNamePattern(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   string
		want bool
	}{
		{"canonical", "dd-run-0123456789abcdef0123", true},
		{"the vector", testRunName, true},
		{"19 hex", "dd-run-0123456789abcdef012", false},
		{"21 hex", "dd-run-0123456789abcdef01234", false},
		{"upper-case hex", "dd-run-0123456789ABCDEF0123", false},
		{"non-hex", "dd-run-0123456789abcdefghij", false},
		{"no prefix", "0123456789abcdef0123", false},
		{"a longer prefix", "xdd-run-0123456789abcdef0123", false},
		{"a trailing newline", "dd-run-0123456789abcdef0123\n", false},
		{"a suffix", "dd-run-0123456789abcdef0123-x", false},
		{"a release agent", "sample", false},
		{"only the prefix", "dd-run-", false},
		{"empty", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, isRunAgentName(tc.in))
		})
	}
}

func TestWorkspaceScope(t *testing.T) {
	t.Parallel()
	in := workspaceInput{URL: testRepoURL, Commit: testRepoCommit}
	d := Definition{Model: "claude-haiku-5-5", Provider: "mock"}
	assert.Equal(t, "workspace\x00"+testRepoURL+"\x00"+testRepoCommit+"\x00claude-haiku-5-5\x00mock", workspaceScope(in, d))
	base := workspaceScope(in, d)
	for what, scope := range map[string]string{
		"the URL":      workspaceScope(workspaceInput{URL: testRepoURL + "x", Commit: testRepoCommit}, d),
		"the commit":   workspaceScope(workspaceInput{URL: testRepoURL, Commit: strings.Repeat("a", 40)}, d),
		"the model":    workspaceScope(in, Definition{Model: "claude-opus-5-6", Provider: "mock"}),
		"the provider": workspaceScope(in, Definition{Model: "claude-haiku-5-5", Provider: "openrouter"}),
	} {
		assert.NotEqual(t, base, scope, "a change in %s changes the scope", what)
	}
	assert.NotEqual(t, "fresh", base)
	assert.False(t, strings.HasPrefix(base, "session:"))
	assert.NotEqual(t, workspaceScope(in, Definition{Model: "ab", Provider: "c"}), workspaceScope(in, Definition{Model: "a", Provider: "bc"}))
}

func TestWorkspaceFailureTexts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		failure *workspaceFailure
		code    string
		text    string
	}{
		{failPreparing, "workspace_preparing", "the per-request agent is still preparing; nothing was sent. Repeat this exact invoke_agent call with the same message_id after about 15 seconds; do not prepare a new message_id"},
		{failFailed(5*time.Minute, false), "workspace_failed", "the per-request agent was not ready 5 minutes after it was created and has been removed; nothing was sent. The commit may not be pushed, the repository may not be public, or the worker pool was full. A person decides whether to try again"},
		{failNotFound, "workspace_not_found", "github.com does not serve that repository or commit to an anonymous client; nothing was created or sent"},
		{failGone, "workspace_gone", "this session's per-request agent has been removed; nothing was sent. Its results stay readable with list_tasks and get_task until the session expires, about a day after its last activity; start a new run with prepare_invoke and a workspace"},
		{failBuildChanged, "permission_denied", "this session's build agent was switched off or changed by the operator; nothing was sent. Its results stay readable with list_tasks and get_task until the session expires, about a day after its last activity"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.code, tc.failure.Code)
			assert.Equal(t, tc.text, tc.failure.Text)
		})
	}
}

func TestWorkspaceErrorTexts(t *testing.T) {
	t.Parallel()
	var quota string
	for _, e := range workspaceErrors {
		if errors.Is(e.err, errAgentQuota) {
			quota = e.text
		}
	}
	assert.Equal(t, "the per-request Agent quota is full; nothing was created or sent. The gateway removes older per-request agents after they reach a minimum age; try again later with the same message_id", quota)
}

// ---- ensure -----------------------------------------------------------------------------------------

// fakeClock is the runs' clock. sleep advances it, and onSleep (if set) runs after the nth sleep.
type fakeClock struct {
	mu      sync.Mutex
	t       time.Time
	sleeps  int
	onSleep func(n int)
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.sleeps++
	n, hook := c.sleeps, c.onSleep
	c.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	return ctx.Err()
}

type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(e string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, e)
}

func (l *eventLog) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

func (l *eventLog) count(e string) int {
	n := 0
	for _, got := range l.list() {
		if got == e {
			n++
		}
	}
	return n
}

// clusterAgent is the one Agent the fake API server holds.
type clusterAgent struct {
	uid     string
	created time.Time
	// changed is when Ready last changed (zero: at creation); deleting sets deletionTimestamp.
	changed time.Time
	// everReady records status.latestSuccessfulRevision: the Agent was Ready once (a Ready Agent always was).
	everReady bool
	deleting  bool
	ready     bool
	spec      any
}

// fakeCluster is a minimal kagent Agent API: one name, a dry-run canary, create, get and delete.
type fakeCluster struct {
	mu     sync.Mutex
	clock  *fakeClock
	events *eventLog
	agent  *clusterAgent
	// canary is the status and body the dry-run create answers with.
	canaryStatus int
	canaryBody   string
	// createStatus: 0 installs the Agent and answers 201; 409 answers "exists" after installing racing, if set.
	createStatus int
	createBody   string
	racing       *clusterAgent
	// name is the Agent that GET serves; "" is testRunName.
	name         string
	getStatus    int
	deleteStatus int
	deletedUID   string
}

func (c *fakeCluster) set(a *clusterAgent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.agent = a
}

func (c *fakeCluster) setReady() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.agent != nil {
		c.agent.ready = true
	}
}

func (c *fakeCluster) current() *clusterAgent {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.agent == nil {
		return nil
	}
	a := *c.agent
	return &a
}

func (c *fakeCluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	write := func(status int, body string) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body) //nolint:gosec // a test server echoes its own fixture text
	}
	body, _ := io.ReadAll(r.Body)
	switch {
	case r.Method == http.MethodPost && r.URL.RawQuery == "dryRun=All":
		c.events.add("canary")
		write(c.canaryStatus, c.canaryBody)
	case r.Method == http.MethodPost:
		c.events.add("create")
		var obj struct {
			Spec any `json:"spec"`
		}
		_ = json.Unmarshal(body, &obj)
		if c.racing != nil {
			c.agent = c.racing
		}
		if c.createStatus != 0 {
			write(c.createStatus, c.createBody)
			return
		}
		c.agent = &clusterAgent{uid: "uid-created", created: c.clock.now().Truncate(time.Second), spec: obj.Spec}
		write(http.StatusCreated, `{}`)
	case r.Method == http.MethodGet && r.URL.Path == agentsPath+"/"+cmp.Or(c.name, testRunName):
		c.events.add("get")
		switch {
		case c.getStatus != 0:
			write(c.getStatus, statusBody(c.getStatus, "InternalError", "boom"))
		case c.agent == nil:
			write(http.StatusNotFound, statusBody(404, "NotFound", "not found"))
		default:
			write(http.StatusOK, agentObjectWith(cmp.Or(c.name, testRunName), c.agent.uid, c.agent.created, c.agent.changed, c.agent.deleting, c.agent.everReady || c.agent.ready, &c.agent.ready, c.agent.spec))
		}
	case r.Method == http.MethodDelete && r.URL.Path == agentsPath+"/"+testRunName:
		var opts struct {
			Preconditions struct {
				UID string `json:"uid"`
			} `json:"preconditions"`
		}
		_ = json.Unmarshal(body, &opts)
		c.events.add("delete")
		c.deletedUID = opts.Preconditions.UID
		if c.deleteStatus != 0 {
			write(c.deleteStatus, statusBody(c.deleteStatus, "InternalError", "boom"))
			return
		}
		c.agent = nil
		write(http.StatusOK, `{}`)
	default:
		c.events.add("unexpected " + r.Method + " " + r.URL.Path)
		write(http.StatusNotFound, statusBody(404, "NotFound", "not found"))
	}
}

// ensureEnv wires a runs to a fake API server, a fake GitHub and a fake clock.
type ensureEnv struct {
	cluster *fakeCluster
	clock   *fakeClock
	events  *eventLog
	runs    *runs
	start   time.Time
}

// newEnsureEnv starts a cluster whose canary is enforcing and a GitHub that serves the commit.
func newEnsureEnv(t *testing.T, github http.HandlerFunc) *ensureEnv {
	t.Helper()
	start := time.Now().Truncate(time.Second)
	clock := &fakeClock{t: start}
	events := &eventLog{}
	cluster := &fakeCluster{
		clock: clock, events: events,
		canaryStatus: http.StatusUnprocessableEntity, canaryBody: policyDenial("found: labels"),
	}
	kube := httptest.NewTLSServer(cluster)
	t.Cleanup(kube.Close)
	api, err := NewAgentAPI(kube.Client(), kube.URL, func() (string, error) { return testKubeToken, nil })
	require.NoError(t, err)
	if github == nil {
		github = reply(200, pkt("shallow-info\n"))
	}
	size := gitHubSize()
	gh := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isSizeRequest(r) {
			events.add("size")
			size(w, r)
			return
		}
		events.add("github")
		github(w, r)
	}))
	t.Cleanup(gh.Close)
	return &ensureEnv{cluster: cluster, clock: clock, events: events, start: start, runs: &runs{
		api: api, commits: unhurried(newCommitCheckerAt(gh.URL, gh.URL, gh.URL, gh.Client().Transport)), maxMiB: defaultMaxRepositoryMiB, readyDeadline: 5 * time.Minute,
		now: clock.now, sleep: clock.sleep, poll: time.Second,
	}}
}

func (e *ensureEnv) ctx(t *testing.T, budget time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithDeadline(t.Context(), e.start.Add(budget))
	t.Cleanup(cancel)
	return ctx
}

func (e *ensureEnv) ensure(ctx context.Context) (string, *workspaceFailure, error) {
	return e.runs.ensure(ctx, testFingerprint, testDefinition, workspaceInput{URL: testRepoURL, Commit: testRepoCommit})
}

func (e *ensureEnv) thinAgent(age time.Duration, ready bool) *clusterAgent {
	return &clusterAgent{uid: "uid-existing", created: e.start.Add(-age), ready: ready, spec: thinSpec(testDefinition, testRepoURL, testRepoCommit, "", false)}
}

func TestEnsureRunCreatesThenWaitsForReady(t *testing.T) {
	t.Parallel()
	e := newEnsureEnv(t, nil)
	e.clock.onSleep = func(n int) {
		if n == 3 {
			e.cluster.setReady()
		}
	}
	name, failure, err := e.ensure(e.ctx(t, 90*time.Second))
	require.NoError(t, err)
	assert.Nil(t, failure)
	assert.Equal(t, testRunName, name)
	assert.Equal(t, []string{"get", "github", "size", "canary", "create", "get", "get", "get", "get"}, e.events.list(),
		"absent, then the commit check, the canary, one create, then polls until Ready")
	assert.Equal(t, 3, e.clock.sleeps)
	assert.Equal(t, 3*time.Second, e.clock.now().Sub(e.start))
	got := e.cluster.current()
	require.NotNil(t, got)
	assert.Equal(t, thinSpec(testDefinition, testRepoURL, testRepoCommit, "", false), decodeSpec(t, got.spec))
}

func decodeSpec(t *testing.T, v any) agentSpec {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	var s agentSpec
	require.NoError(t, json.Unmarshal(data, &s))
	return s
}

func TestEnsureRunPresentAndReady(t *testing.T) {
	t.Parallel()
	e := newEnsureEnv(t, nil)
	e.cluster.set(e.thinAgent(time.Hour, true))
	name, failure, err := e.ensure(e.ctx(t, 90*time.Second))
	require.NoError(t, err)
	assert.Nil(t, failure)
	assert.Equal(t, testRunName, name)
	assert.Equal(t, []string{"get"}, e.events.list(), "no create, no canary, no GitHub call, no wait")
	assert.Zero(t, e.clock.sleeps)
}

func TestEnsureRunWaitEndsInPreparing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		budget  time.Duration // 0: no deadline on the context
		absent  bool
		elapsed time.Duration
	}{
		{"absent, a fresh 90 s request", 90 * time.Second, true, 25 * time.Second},
		{"present and young, a fresh 90 s request", 90 * time.Second, false, 25 * time.Second},
		{"65 s are reserved for the send even after time was spent", 70 * time.Second, false, 5 * time.Second},
		{"nothing left to wait", 65 * time.Second, false, 0},
		{"less than the reserve left", 30 * time.Second, false, 0},
		{"no deadline on the context", 0, false, waitCap},
		{"a deadline that is not a whole second", 90*time.Second + 400*time.Millisecond, false, 25*time.Second + 400*time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnsureEnv(t, nil)
			if !tc.absent {
				e.cluster.set(e.thinAgent(10*time.Second, false))
			}
			ctx := t.Context()
			if tc.budget != 0 {
				ctx = e.ctx(t, tc.budget)
			}
			name, failure, err := e.ensure(ctx)
			require.NoError(t, err)
			assert.Equal(t, failPreparing, failure)
			assert.Equal(t, testRunName, name)
			assert.Equal(t, tc.elapsed, e.clock.now().Sub(e.start), "the wait stops 65 s before the context's deadline")
			assert.Zero(t, e.events.count("delete"), "the Agent is left in place")
			assert.Equal(t, 0, e.events.count("unexpected"))
			if tc.absent {
				assert.Equal(t, 1, e.events.count("create"))
			} else {
				assert.Zero(t, e.events.count("create"))
			}
		})
	}
}

func TestEnsureRunReadyDeadline(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		age       time.Duration
		deleted   bool
		immediate bool
	}{
		{"well under 5 minutes", 4 * time.Minute, false, false},
		{"under 5 minutes, but the wait crosses the deadline", 5*time.Minute - 3*time.Second, true, false},
		{"exactly 5 minutes", 5 * time.Minute, true, true},
		{"over 5 minutes", 6 * time.Minute, true, true},
		{"a day old", 24 * time.Hour, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnsureEnv(t, nil)
			e.cluster.set(e.thinAgent(tc.age, false))
			_, failure, err := e.ensure(e.ctx(t, 90*time.Second))
			require.NoError(t, err)
			if !tc.deleted {
				assert.Equal(t, failPreparing, failure)
				assert.Zero(t, e.events.count("delete"))
				return
			}
			assert.Equal(t, failFailed(5*time.Minute, false), failure)
			assert.Equal(t, 1, e.events.count("delete"))
			assert.Equal(t, "uid-existing", e.cluster.deletedUID, "the delete carries the uid it read")
			assert.Nil(t, e.cluster.current())
			if tc.immediate {
				assert.Zero(t, e.clock.sleeps, "no wait before the verdict")
			}
			assert.Zero(t, e.events.count("create"), "never recreated in the same call")
		})
	}
}

func TestEnsureRunDeleteFailureIsABackendError(t *testing.T) {
	t.Parallel()
	e := newEnsureEnv(t, nil)
	e.cluster.set(e.thinAgent(10*time.Minute, false))
	e.cluster.deleteStatus = http.StatusInternalServerError
	_, failure, err := e.ensure(e.ctx(t, 90*time.Second))
	assert.Nil(t, failure)
	assert.ErrorIs(t, err, errBackend)
}

func TestEnsureRunSpecMismatch(t *testing.T) {
	t.Parallel()
	spec := func(mutate func(m map[string]any)) any {
		raw, _ := json.Marshal(thinSpec(testDefinition, testRepoURL, testRepoCommit, "", false))
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		mutate(m)
		return m
	}
	repo := func(m map[string]any) map[string]any {
		return m["workspace"].(map[string]any)["repositories"].([]any)[0].(map[string]any)
	}
	for _, tc := range []struct {
		name  string
		agent any
	}{
		{"another definition", thinSpec(otherDefinition, testRepoURL, testRepoCommit, "", false)},
		{"another URL", thinSpec(testDefinition, "https://github.com/octocat/Spoon-Knife", testRepoCommit, "", false)},
		{"another commit", thinSpec(testDefinition, testRepoURL, strings.Repeat("a", 40), "", false)},
		{"another harness", spec(func(m map[string]any) { m["harnessRef"] = map[string]any{"name": "claude-default"} })},
		{"an extra spec key", spec(func(m map[string]any) { m["egressPolicyRefs"] = []any{map[string]any{"name": "x"}} })},
		{"an inline template", spec(func(m map[string]any) { m["template"] = map[string]any{"inline": map[string]any{"systemPrompt": "x"}} })},
		{"a credential on the repository", spec(func(m map[string]any) { repo(m)["credentialRef"] = map[string]any{"name": "x"} })},
		{"a second repository", spec(func(m map[string]any) {
			ws := m["workspace"].(map[string]any)
			ws["repositories"] = append(ws["repositories"].([]any), repo(m))
		})},
		{"no workspace", spec(func(m map[string]any) { delete(m, "workspace") })},
		{"no spec", map[string]any{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnsureEnv(t, nil)
			e.cluster.set(&clusterAgent{uid: "uid-planted", created: e.start.Add(-time.Minute), ready: true, spec: tc.agent})
			_, failure, err := e.ensure(e.ctx(t, 90*time.Second))
			assert.Nil(t, failure)
			require.ErrorIs(t, err, errNameConflict)
			assert.Equal(t, []string{"get"}, e.events.list(), "no delete, no create, no canary, no GitHub call")
		})
	}

	t.Run("a mismatch is refused even when the Agent is old and not Ready", func(t *testing.T) {
		t.Parallel()
		e := newEnsureEnv(t, nil)
		e.cluster.set(&clusterAgent{uid: "uid-planted", created: e.start.Add(-time.Hour), spec: thinSpec(otherDefinition, testRepoURL, testRepoCommit, "", false)})
		_, _, err := e.ensure(e.ctx(t, 90*time.Second))
		require.ErrorIs(t, err, errNameConflict)
		assert.Zero(t, e.events.count("delete"), "an Agent the filter did not make for these inputs is never deleted")
	})
}

func TestEnsureRunCreateRace(t *testing.T) {
	t.Parallel()
	t.Run("a 409 continues as exists", func(t *testing.T) {
		t.Parallel()
		e := newEnsureEnv(t, nil)
		e.cluster.createStatus = http.StatusConflict
		e.cluster.createBody = statusBody(409, "AlreadyExists", "already exists")
		e.cluster.racing = e.thinAgent(0, true)
		name, failure, err := e.ensure(e.ctx(t, 90*time.Second))
		require.NoError(t, err)
		assert.Nil(t, failure)
		assert.Equal(t, testRunName, name)
		assert.Equal(t, 1, e.events.count("create"))
		assert.Zero(t, e.events.count("delete"))
	})
	t.Run("a 409 for an Agent that is not the thin shape is a conflict", func(t *testing.T) {
		t.Parallel()
		e := newEnsureEnv(t, nil)
		e.cluster.createStatus = http.StatusConflict
		e.cluster.createBody = statusBody(409, "AlreadyExists", "already exists")
		e.cluster.racing = &clusterAgent{uid: "uid-other", created: e.start, ready: true, spec: thinSpec(otherDefinition, testRepoURL, testRepoCommit, "", false)}
		_, _, err := e.ensure(e.ctx(t, 90*time.Second))
		require.ErrorIs(t, err, errNameConflict)
		assert.Zero(t, e.events.count("delete"))
	})
}

func TestEnsureRunRefusals(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		setup   func(*ensureEnv)
		err     error
		failure *workspaceFailure
		events  []string
	}{
		{"the quota is full", func(e *ensureEnv) {
			e.cluster.createStatus, e.cluster.createBody = 403, statusBody(403, "Forbidden", quotaMessage)
		}, errAgentQuota, nil, []string{"get", "github", "size", "canary", "create"}},
		{"another refusal of the create", func(e *ensureEnv) {
			e.cluster.createStatus, e.cluster.createBody = 403, statusBody(403, "Forbidden", "cannot create")
		}, errAgentRefused, nil, []string{"get", "github", "size", "canary", "create"}},
		{"the policy denies the real create", func(e *ensureEnv) {
			e.cluster.createStatus, e.cluster.createBody = 422, policyDenial("found: labels")
		}, errAgentRefused, nil, []string{"get", "github", "size", "canary", "create"}},
		{"the create fails", func(e *ensureEnv) { e.cluster.createStatus = 500 }, errBackend, nil, []string{"get", "github", "size", "canary", "create"}},
		{"admission is not enforcing", func(e *ensureEnv) { e.cluster.canaryStatus, e.cluster.canaryBody = 201, `{}` }, errAdmissionOpen, nil,
			[]string{"get", "github", "size", "canary"}},
		{"the canary is denied by another policy", func(e *ensureEnv) {
			e.cluster.canaryBody = statusBody(422, "Invalid", "spec: Required value")
		}, errAdmissionOpen, nil, []string{"get", "github", "size", "canary"}},
		{"the canary errors", func(e *ensureEnv) { e.cluster.canaryStatus, e.cluster.canaryBody = 500, `` }, errBackend, nil,
			[]string{"get", "github", "size", "canary"}},
		{"the canary meets the quota", func(e *ensureEnv) {
			e.cluster.canaryStatus, e.cluster.canaryBody = 403, statusBody(403, "Forbidden", quotaMessage)
		}, errAgentQuota, nil, []string{"get", "github", "size", "canary"}},
		{"the first read fails", func(e *ensureEnv) { e.cluster.getStatus = 500 }, errBackend, nil, []string{"get"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnsureEnv(t, nil)
			tc.setup(e)
			_, failure, err := e.ensure(e.ctx(t, 90*time.Second))
			assert.Equal(t, tc.failure, failure)
			require.ErrorIs(t, err, tc.err)
			assert.Equal(t, tc.events, e.events.list())
			assert.Nil(t, e.cluster.current(), "nothing was created")
		})
	}
}

func TestEnsureRunCommitCheck(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		github  http.HandlerFunc
		failure *workspaceFailure
		events  []string
	}{
		{"a commit GitHub does not have", reply(200, pkt("ERR upload-pack: not our ref "+testRepoCommit)), failNotFound, []string{"get", "github"}},
		{"a repository that is missing", reply(401, "Repository not found."), failNotFound, []string{"get", "github"}},
		{"GitHub fails", reply(500, "boom"), nil, []string{"get", "github", "size", "canary", "create", "get"}},
		{"GitHub answers with a redirect", reply(302, ""), nil, []string{"get", "github", "size", "canary", "create", "get"}},
		{"GitHub is rate limited", reply(429, ""), nil, []string{"get", "github", "size", "canary", "create", "get"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnsureEnv(t, tc.github)
			e.clock.onSleep = func(int) { e.cluster.setReady() }
			// Not Ready at first, so the call waits once and the events show the create.
			_, failure, err := e.ensure(e.ctx(t, 90*time.Second))
			require.NoError(t, err)
			assert.Equal(t, tc.failure, failure)
			events := e.events.list()
			if tc.failure != nil {
				assert.Equal(t, tc.events, events, "a missing commit makes no canary and no create")
				assert.Nil(t, e.cluster.current())
				return
			}
			assert.Equal(t, tc.events[:5], events[:5], "an unknown answer fails open: the Agent is created")
			assert.Equal(t, 1, e.events.count("create"))
		})
	}
}

func TestEnsureRunContextEndsMidWait(t *testing.T) {
	t.Parallel()
	e := newEnsureEnv(t, nil)
	e.cluster.set(e.thinAgent(10*time.Second, false))
	ctx, cancel := context.WithCancel(e.ctx(t, 90*time.Second))
	e.clock.onSleep = func(n int) {
		if n == 2 {
			cancel()
		}
	}
	_, failure, err := e.ensure(ctx)
	assert.Nil(t, failure)
	require.ErrorIs(t, err, errBackend)
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, e.events.count("delete"), "a cancelled wait deletes nothing")
	assert.Zero(t, e.events.count("create"))
}

func TestEnsureRunContextAlreadyEnded(t *testing.T) {
	t.Parallel()
	e := newEnsureEnv(t, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, failure, err := e.ensure(ctx)
	assert.Nil(t, failure)
	require.ErrorIs(t, err, errBackend)
	assert.Empty(t, e.events.list())
}

func TestEnsureRunRefusesAnInvalidWorkspace(t *testing.T) {
	t.Parallel()
	for _, in := range []workspaceInput{
		{URL: testRepoURL + ".git", Commit: testRepoCommit},
		{URL: "https://gitlab.com/a/b", Commit: testRepoCommit},
		{URL: testRepoURL, Commit: "main"},
		{},
	} {
		t.Run(in.URL+" "+in.Commit, func(t *testing.T) {
			t.Parallel()
			e := newEnsureEnv(t, nil)
			name, failure, err := e.runs.ensure(e.ctx(t, 90*time.Second), testFingerprint, testDefinition, in)
			assert.Empty(t, name)
			assert.Nil(t, failure)
			require.ErrorIs(t, err, errWorkspaceInvalid)
			assert.Empty(t, e.events.list(), "no request of any kind")
		})
	}
}

// withUnknownKey is spec with one key that the gateway does not write.
func withUnknownKey(t *testing.T, spec agentSpec) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(mustJSON(t, spec)), &out))
	out["extra"] = true
	return out
}

func TestEnsureRunPresent(t *testing.T) {
	t.Parallel()
	const private = "https://github.com/example-org/private-repo"
	// on puts the Agent that the gateway makes for testFingerprint from these values, under its own name, and
	// of one that does not build.
	on := func(template, url, secret string, build bool) func(*ensureEnv) {
		return func(e *ensureEnv) {
			a := e.thinAgent(time.Hour, true)
			a.spec = thinSpec(template, url, testRepoCommit, secret, build)
			e.cluster.name = runAgentName(testFingerprint, template, url, testRepoCommit, build)
			e.cluster.set(a)
		}
	}
	of := func(template, url, secret string) func(*ensureEnv) { return on(template, url, secret, false) }
	as := func(spec any) func(*ensureEnv) {
		return func(e *ensureEnv) {
			a := e.thinAgent(time.Hour, true)
			a.spec = spec
			e.cluster.set(a)
		}
	}
	changed := func(secret string) func(*ensureEnv) {
		return as(withUnknownKey(t, thinSpec(testDefinition, testRepoURL, testRepoCommit, secret, false)))
	}
	for _, tc := range []struct {
		name  string
		setup func(*ensureEnv)
		want  *workspaceFailure
		err   error
	}{
		{"present", func(e *ensureEnv) { e.cluster.set(e.thinAgent(time.Hour, true)) }, nil, nil},
		{"present and not Ready", func(e *ensureEnv) { e.cluster.set(e.thinAgent(time.Hour, false)) }, nil, nil},
		{"of a shape that shows no Harness", func(e *ensureEnv) {
			a := e.thinAgent(time.Hour, true)
			a.spec = map[string]any{"harnessRef": map[string]any{"name": runHarness}, "other": true}
			e.cluster.set(a)
		}, failChanged, nil},
		{"absent", func(*ensureEnv) {}, failGone, nil},
		{"with a spec that is not the thin shape", changed(""), failChanged, nil},
		{"with a changed spec and a credential that is not listed", changed(testRefName), failChanged, nil},
		{"under a name that its spec does not give", as(thinSpec("review", testRepoURL, testRepoCommit, "", false)), failChanged, nil},
		{"with a credential that is not listed", of(testDefinition, private, testRefName), failDelisted, nil},
		{"at an effort level of an offered agent", of(testDefinition+".high", testRepoURL, ""), nil, nil},
		{"of an agent that is not offered", of("review", testRepoURL, ""), failNotOffered, nil},
		{"at an effort level of an agent that is not offered", of("review.high", testRepoURL, ""), failNotOffered, nil},
		{"of an agent that no longer builds", on(testDefinition, testRepoURL, "", true), failBuildChanged, nil},
		{"of a build agent that is not offered", on("review", testRepoURL, "", true), failNotOffered, nil},
		{"an API error", func(e *ensureEnv) { e.cluster.getStatus = 500 }, nil, errBackend},
		{"a refusal", func(e *ensureEnv) { e.cluster.getStatus = 403 }, nil, errAgentRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnsureEnv(t, nil)
			tc.setup(e)
			name := cmp.Or(e.cluster.name, testRunName)
			got, err := e.runs.present(t.Context(), name, testFingerprint, map[string]bool{testDefinition: true})
			assert.Equal(t, tc.want, got)
			if tc.err == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.err)
			}
			assert.Equal(t, []string{"get"}, e.events.list(), "a continuation reads one Agent and writes nothing")
		})
	}
	t.Run("a release agent's name is never read", func(t *testing.T) {
		t.Parallel()
		e := newEnsureEnv(t, nil)
		_, err := e.runs.present(t.Context(), "sample", testFingerprint, nil)
		require.ErrorIs(t, err, errNotRunAgent)
		assert.Empty(t, e.events.list())
	})
}

func TestEnsureRunCheck(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		github http.HandlerFunc
		in     workspaceInput
		want   commitVerdict
		err    error
		calls  int
	}{
		{"served", nil, workspaceInput{URL: testRepoURL, Commit: testRepoCommit}, verdictServed, nil, 1},
		{"missing", reply(200, pkt("ERR upload-pack: not our ref x")), workspaceInput{URL: testRepoURL, Commit: testRepoCommit}, verdictMissing, nil, 1},
		{"unknown", reply(500, ""), workspaceInput{URL: testRepoURL, Commit: testRepoCommit}, verdictUnknown, nil, 1},
		{"an invalid workspace is not sent to GitHub", nil, workspaceInput{URL: testRepoURL + ".git", Commit: testRepoCommit}, verdictUnknown, errWorkspaceInvalid, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnsureEnv(t, tc.github)
			got, err := e.runs.check(t.Context(), tc.in)
			assert.Equal(t, tc.want, got)
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.calls, e.events.count("github"))
		})
	}
}

func TestEnsureRunConstruction(t *testing.T) {
	t.Parallel()
	api, err := NewAgentAPI(http.DefaultClient, "https://kubernetes.default.svc", func() (string, error) { return "x", nil })
	require.NoError(t, err)
	r := newRuns(api)
	assert.Equal(t, githubOrigin, r.commits.origin)
	assert.Equal(t, "https://api.github.com", r.commits.apiOrigin)
	assert.Equal(t, "https://raw.githubusercontent.com", r.commits.rawOrigin)
	assert.Equal(t, 10*time.Second, r.commits.sizeTimeout)
	assert.Equal(t, 250, r.maxMiB)
	assert.Equal(t, time.Second, r.poll)
	assert.NotPanics(t, r.closeIdleConnections)
	require.NoError(t, r.sleep(t.Context(), time.Millisecond))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, r.sleep(ctx, time.Hour), context.Canceled)
}

func TestWorkspaceNoSecretInErrors(t *testing.T) {
	t.Parallel()
	e := newEnsureEnv(t, nil)
	e.cluster.createStatus = 403
	e.cluster.createBody = statusBody(403, "Forbidden", "leaked "+testKubeToken)
	_, _, err := e.ensure(e.ctx(t, 90*time.Second))
	require.Error(t, err)
	assert.NotContains(t, fmt.Sprint(err), testKubeToken)
	assert.NotContains(t, fmt.Sprint(err), "leaked")

	// Nor does the Secret name of a listed private repository.
	e.runs.private = map[string]string{testRepoURL: testRefName}
	e.cluster.createBody = statusBody(403, "Forbidden", "leaked "+testRefName)
	_, _, err = e.ensure(e.ctx(t, 90*time.Second))
	require.Error(t, err)
	assert.NotContains(t, fmt.Sprint(err), testRefName)
}

func TestEnsureRunSparesAnAgentThatWasReady(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		changed time.Duration // when Ready last changed, after creation
	}{
		{"it went not Ready hours after it was created", 24 * time.Hour},
		{"it went not Ready minutes after it was created", 2 * time.Minute},
		{"it went not Ready seconds after it was created, inside any grace", 20 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnsureEnv(t, nil)
			a := e.thinAgent(48*time.Hour, false)
			a.changed = a.created.Add(tc.changed)
			a.everReady = true
			e.cluster.set(a)
			_, failure, err := e.ensure(e.ctx(t, 90*time.Second))
			require.NoError(t, err)
			assert.Equal(t, failPreparing, failure, "it is waited for, not removed: its sessions stay usable")
			assert.Zero(t, e.events.count("delete"))
			assert.NotNil(t, e.cluster.current())
			assert.Zero(t, e.events.count("create"))
			assert.Positive(t, e.clock.sleeps)
		})
	}
	t.Run("it recovers during the wait and is used", func(t *testing.T) {
		t.Parallel()
		e := newEnsureEnv(t, nil)
		a := e.thinAgent(48*time.Hour, false)
		a.changed = a.created.Add(24 * time.Hour)
		a.everReady = true
		e.cluster.set(a)
		e.clock.onSleep = func(int) { e.cluster.setReady() }
		name, failure, err := e.ensure(e.ctx(t, 90*time.Second))
		require.NoError(t, err)
		assert.Nil(t, failure)
		assert.Equal(t, testRunName, name)
	})
}

func TestEnsureRunNeverUsesADeletingAgent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		age   time.Duration
		ready bool
	}{
		{"Ready", time.Hour, true},
		{"not Ready and past the deadline", time.Hour, false},
		{"young", time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newEnsureEnv(t, nil)
			a := e.thinAgent(tc.age, tc.ready)
			a.deleting = true
			e.cluster.set(a)
			_, failure, err := e.ensure(e.ctx(t, 90*time.Second))
			require.NoError(t, err)
			assert.Equal(t, failPreparing, failure, "nothing is sent; the repeat finds the Agent gone")
			assert.Equal(t, []string{"get"}, e.events.list(), "no create, no delete, no GitHub call")
			assert.Zero(t, e.clock.sleeps)
		})
	}
	t.Run("a continuation sees it as gone", func(t *testing.T) {
		t.Parallel()
		e := newEnsureEnv(t, nil)
		a := e.thinAgent(time.Hour, true)
		a.deleting = true
		e.cluster.set(a)
		refused, err := e.runs.present(t.Context(), testRunName, testFingerprint, map[string]bool{testDefinition: true})
		require.NoError(t, err)
		assert.Equal(t, failGone, refused)
	})
}
