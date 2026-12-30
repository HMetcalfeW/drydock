package orchestration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
)

const (
	runNameDomain = "drydock-run-v1"
	runNamePrefix = "dd-run-"
	// sendReserve is what the wait leaves of the request for the send, which Substrate can park for 60 s.
	sendReserve = 65 * time.Second
	// waitCap bounds the wait when the context has no deadline.
	waitCap      = 25 * time.Second
	pollInterval = time.Second
)

// The filter's patterns are subsets of the admission policy's (charts/drydock/templates/security/admission.yaml):
// GitHub's own length bounds, 40 hex only, and no ".git" suffix (checked separately). TestWorkspacePatternsPinPolicy
// fails when the policy's text changes.
var (
	runNamePattern = regexp.MustCompile(`^dd-run-[0-9a-f]{20}$`)
	ownerPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,38}$`)
	repoPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,99}$`)
	commitPattern  = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

const githubURLPrefix = "https://github.com/"

var (
	errWorkspaceInvalid = errors.New("the workspace is not valid")
	errNameConflict     = errors.New("per-request agent name conflict")
	errCommitNotValid   = fmt.Errorf("%w: commit must be a full 40-character lowercase hex SHA", errWorkspaceInvalid)
)

// Definition is what a receipt shows of a declared agent: where its requests go.
type Definition struct {
	Model    string `json:"model"`
	Provider string `json:"provider"`
}

// AgentEfforts is the reasoning effort levels a caller may choose for a repository run of an agent. A run at
// an allowed level uses the AgentTemplate "<agent>.<level>"; Default is the level of the agent's own
// template, "" when none is set.
type AgentEfforts struct {
	Default string   `json:"default,omitempty"`
	Allowed []string `json:"allowed"`
}

// workspaceInput is the one repository of a request, as the caller supplied it.
type workspaceInput struct {
	URL    string `json:"url"`
	Commit string `json:"commit"`
}

// decodeWorkspace reads a workspace object, refusing any key but url and commit (so a credential key is
// never ignored), and validates it.
func decodeWorkspace(data []byte) (workspaceInput, error) {
	var in workspaceInput
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil || dec.More() {
		return workspaceInput{}, errWorkspaceInvalid
	}
	if _, _, err := in.validate(); err != nil {
		return workspaceInput{}, err
	}
	return in, nil
}

// prepareWorkspaceInput is the workspace of prepare_invoke: a URL and exactly one of a commit or a ref. It is
// a separate type so that the receipt's workspace, which invoke_agent and find_invocation take back, stays
// url and commit only, and a ref there is refused by the tool's closed schema.
type prepareWorkspaceInput struct {
	URL    string `json:"url" jsonschema:"https://github.com/<owner>/<repo> of a public repository, or of a private one that the operator listed. A private one takes commit, not ref, and its commit and size are not checked."`
	Commit string `json:"commit,omitempty" jsonschema:"The full 40-character lowercase hex SHA. Give this or ref, not both. A private repository needs it: get it with git ls-remote."`
	Ref    string `json:"ref,omitempty" jsonschema:"A branch name, a tag name or HEAD, resolved once now to a commit that the receipt pins. Give this or commit, not both. invoke_agent and find_invocation take the receipt's commit and never a ref."`
}

// validate checks the URL and that exactly one of commit and ref is given and well formed.
func (in prepareWorkspaceInput) validate() (owner, repo string, err error) {
	if owner, repo, err = parseWorkspaceURL(in.URL); err != nil {
		return "", "", err
	}
	switch {
	case in.Commit != "" && in.Ref != "":
		return "", "", fmt.Errorf("%w: give a commit or a ref, not both", errWorkspaceInvalid)
	case in.Ref != "":
		if !validRef(in.Ref) {
			return "", "", errRefNotValid
		}
	case !commitPattern.MatchString(in.Commit):
		return "", "", errCommitNotValid
	}
	return owner, repo, nil
}

// parseWorkspaceURL returns the owner and repository of a canonical https://github.com/<owner>/<repo> URL.
// Nothing is normalised: the bytes validated are the bytes that reach the Agent.
func parseWorkspaceURL(url string) (owner, repo string, err error) {
	rest, ok := strings.CutPrefix(url, githubURLPrefix)
	if ok {
		owner, repo, ok = strings.Cut(rest, "/")
	}
	if !ok || !ownerPattern.MatchString(owner) || !repoPattern.MatchString(repo) || strings.HasSuffix(repo, ".git") {
		return "", "", fmt.Errorf("%w: url must be https://github.com/<owner>/<repo>, without .git", errWorkspaceInvalid)
	}
	return owner, repo, nil
}

// validate returns the owner and repository of a canonical https://github.com/<owner>/<repo> URL and a
// full 40-hex commit.
func (in workspaceInput) validate() (owner, repo string, err error) {
	if owner, repo, err = parseWorkspaceURL(in.URL); err != nil {
		return "", "", err
	}
	if !commitPattern.MatchString(in.Commit) {
		return "", "", errCommitNotValid
	}
	return owner, repo, nil
}

func isRunAgentName(name string) bool { return runNamePattern.MatchString(name) }

// runAgentName derives the per-request Agent's name from the verified caller and the inputs, so no state
// is kept: dd-run- plus the first 20 hex of SHA-256 over the five inputs and the harness.
func runAgentName(fingerprint, definition, url, commit string, build bool) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{runNameDomain, fingerprint, definition, harnessName(build), url, commit}, "\x00")))
	return runNamePrefix + hex.EncodeToString(sum[:])[:20]
}

// asMade reports whether s is exactly the Agent that the gateway makes for the caller with this fingerprint from
// s's own template, repository and commit, with the credential Secret named secret ("" for none), on buildHarness
// when build is set and on runHarness otherwise: its spec is the thin shape and its name recomputes.
func (s agentState) asMade(fingerprint, secret string, build bool) bool {
	if s.Spec.Workspace == nil || len(s.Spec.Workspace.Repositories) != 1 {
		return false
	}
	repo, template := s.Spec.Workspace.Repositories[0], s.Spec.Template.Ref.Name
	return s.matches(template, repo.URL, repo.Ref, secret, build) &&
		s.Name == runAgentName(fingerprint, template, repo.URL, repo.Ref, build)
}

// credentialName is the Secret that the Agent's one repository names, or "".
func (s agentState) credentialName() string {
	ws := s.Spec.Workspace
	if ws == nil || len(ws.Repositories) != 1 || ws.Repositories[0].CredentialRef == nil {
		return ""
	}
	return ws.Repositories[0].CredentialRef.Name
}

// workspaceScope is the bind scope of a workspace request, beside "fresh" and "session:<id>".
func workspaceScope(in workspaceInput, d Definition) string {
	return strings.Join([]string{"workspace", in.URL, in.Commit, d.Model, d.Provider}, "\x00")
}

// workspaceFailure is an outcome in which nothing was sent: the code and fixed text of the error result.
type workspaceFailure struct {
	Code string
	Text string
}

var (
	failPreparing = &workspaceFailure{"workspace_preparing", "the per-request agent is still preparing; nothing was sent. Repeat this exact invoke_agent call with the same message_id after about 15 seconds; do not prepare a new message_id"}
	failNotFound  = &workspaceFailure{"workspace_not_found", "github.com does not serve that repository or commit to an anonymous client; nothing was created or sent"}
	// The ref failures say nothing of the name: no caller text is echoed.
	failRefNotFound   = &workspaceFailure{"workspace_not_found", "github.com does not serve that repository, or it has no branch or tag with that name, to an anonymous client; nothing was created or sent"}
	failRefAmbiguous  = &workspaceFailure{"workspace_ref_ambiguous", "that name is both a branch and a tag, so no commit was chosen; nothing was created or sent. Pass the commit you mean as commit"}
	failRefUnresolved = &workspaceFailure{"workspace_unresolved", "github.com did not give an answer the gateway can trust to the question which commit that name is; nothing was created or sent. A person decides whether to try again, or to pass the commit as commit"}
	failGone          = &workspaceFailure{"workspace_gone", "this session's per-request agent has been removed; nothing was sent. Its results stay readable with list_tasks and get_task until the session expires, about a day after its last activity; start a new run with prepare_invoke and a workspace"}
	failDelisted      = &workspaceFailure{"permission_denied", "this session's private repository is no longer listed by the operator, or its entry changed; nothing was sent. Its results stay readable with list_tasks and get_task until the session expires, about a day after its last activity"}
	failBuildChanged  = &workspaceFailure{"permission_denied", "this session's build agent was switched off or changed by the operator; nothing was sent. Its results stay readable with list_tasks and get_task until the session expires, about a day after its last activity"}
	failChanged       = &workspaceFailure{"internal", "this session's per-request agent is no longer as the gateway made it for you; nothing was sent. Its results stay readable with list_tasks and get_task until the session expires, about a day after its last activity; tell the operator"}
	failNotOffered    = &workspaceFailure{"permission_denied", "this session's agent is no longer offered by the gateway; nothing was sent. Its results stay readable with list_tasks and get_task until the session expires, about a day after its last activity"}
)

// failFailed is the failure of an Agent that was not Ready by its deadline. private is for a listed private
// repository, whose credential nothing has checked before the run.
func failFailed(deadline time.Duration, private bool) *workspaceFailure {
	causes := "the repository may not be public, or the worker pool was full"
	if private {
		causes = "the worker pool was full, or the operator's repository credential is missing or has expired"
	}
	return failNotReady(deadline, "The commit may not be pushed, "+causes)
}

func failNotReady(deadline time.Duration, causes string) *workspaceFailure {
	after := fmt.Sprintf("%d minutes", int(deadline.Minutes()))
	if deadline == time.Minute {
		after = "1 minute"
	}
	return &workspaceFailure{"workspace_failed", "the per-request agent was not ready " + after + " after it was created and has been removed; nothing was sent. " + causes + ". A person decides whether to try again"}
}

// runs creates, reuses and waits for per-request Agents. It keeps no state between calls, apart from the
// sizes of commits, which never change.
type runs struct {
	api     *AgentAPI
	commits *commitChecker
	// private maps the URL of a listed private repository to its credential Secret's name (see secretFor).
	private map[string]string
	// build names the build agents, whose runs are on buildHarness.
	build map[string]bool
	// snapshots is the store of folder snapshots, or nil.
	snapshots *snapshotStore
	// maxMiB is the largest repository that may be checked out, and sizes what is known of commits.
	maxMiB int
	sizes  sizeCache
	// readyDeadline is how long a created Agent may stay not Ready before a returning caller removes it.
	readyDeadline time.Duration
	// logger takes the lines of the questions to GitHub; nil is slog.Default.
	logger *slog.Logger
	now    func() time.Time
	// sleep waits d or until ctx ends.
	sleep func(ctx context.Context, d time.Duration) error
	poll  time.Duration
}

func newRuns(api *AgentAPI) *runs {
	return &runs{api: api, commits: newCommitChecker(), maxMiB: defaultMaxRepositoryMiB, readyDeadline: Limits{}.startDeadline(), now: time.Now, sleep: sleepContext, poll: pollInterval}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (r *runs) closeIdleConnections() { r.commits.closeIdleConnections() }

// check asks GitHub whether the repository and commit are served, after validating them. It is what
// prepare_invoke shows as commit_check.
func (r *runs) check(ctx context.Context, in workspaceInput) (commitVerdict, error) {
	if _, _, err := in.validate(); err == nil && r.secretFor(in.URL) != "" {
		return verdictUnknown, nil // GitHub is told nothing of a listed private repository.
	}
	owner, repo, err := in.validate()
	if err != nil {
		return verdictUnknown, err
	}
	verdict, cause := r.commits.served(ctx, owner, repo, in.Commit)
	if verdict == verdictUnknown {
		writeFailure(ctx, r.logger, "check", opCommitCheck, cause.class, cause.status)
	}
	return verdict, nil
}

// resolve asks GitHub which commit a branch, tag or HEAD is, after validating the repository. The
// failure is nil only for a resolved name.
func (r *runs) resolve(ctx context.Context, owner, repo, ref string) (refResolution, *workspaceFailure) {
	res, outcome, cause := r.commits.resolve(ctx, owner, repo, ref)
	switch outcome {
	case refResolved:
		return res, nil
	case refNotFound:
		return refResolution{}, failRefNotFound
	case refAmbiguous:
		return refResolution{}, failRefAmbiguous
	}
	writeFailure(ctx, r.logger, "resolve", opRefLookup, cause.class, cause.status)
	return refResolution{}, failRefUnresolved
}

// present reads the per-request Agent for a continuation of its session. The failure says why nothing may be
// sent: the Agent is gone, it is not as the gateway made it for the caller with this fingerprint, its credential
// is not the one the operator's list gives now, the agent it runs is not in agents, those the gateway offers now,
// or it is not on the Harness that its template gets now.
func (r *runs) present(ctx context.Context, name, fingerprint string, agents map[string]bool) (*workspaceFailure, error) {
	cur, err := r.api.get(ctx, name)
	switch {
	case errors.Is(err, errAgentNotFound):
		return failGone, nil
	case err != nil:
		return nil, err
	case cur.Deleting:
		return failGone, nil
	case !cur.asMade(fingerprint, cur.credentialName(), cur.Spec.HarnessRef.Name == buildHarness):
		return failChanged, nil
	case !cur.credentialCurrent(r.private):
		return failDelisted, nil
	case !offered(cur.Spec.Template.Ref.Name, agents):
		return failNotOffered, nil
	// An Agent made before the operator switched building off, or on, would keep the shell it had, or lack it.
	case cur.Spec.HarnessRef.Name != harnessName(r.build[cur.Spec.Template.Ref.Name]):
		return failBuildChanged, nil
	}
	return nil, nil
}

// offered says whether an AgentTemplate is one of an agent in agents: the agent's own, or "<agent>.<level>"
// of a run at a chosen effort.
func offered(template string, agents map[string]bool) bool {
	i := strings.LastIndexByte(template, '.')
	return agents[template] || i > 0 && effortLevel.MatchString(template[i+1:]) && agents[template[:i]]
}

// ensure makes the per-request Agent for these inputs exist and be Ready, creating it only when absent
// and reusing it only when its spec is exactly the thin shape asked for. A nil failure and a nil error
// mean name is Ready and the caller may send. A failure means nothing was sent; an error is one of the
// fixed errors above (errBackend for an API or context failure, in which nothing is deleted).
func (r *runs) ensure(ctx context.Context, fingerprint, definition string, in workspaceInput) (string, *workspaceFailure, error) {
	if err := r.validate(in); err != nil {
		return "", nil, err
	}
	name := runAgentName(fingerprint, definition, in.URL, in.Commit, r.build[definition])
	cur, err := r.api.get(ctx, name)
	switch {
	case err == nil:
	case errors.Is(err, errAgentNotFound):
		if failure, err := r.createRun(ctx, fingerprint, name, definition, in); failure != nil || err != nil {
			return name, failure, err
		}
		cur = agentState{}
	default:
		return name, nil, err
	}
	failure, err := r.await(ctx, name, definition, in, cur)
	return name, failure, err
}

// verify asks whether there is something to check out: the store for a snapshot, GitHub for a repository and
// its size.
func (r *runs) verify(ctx context.Context, fingerprint string, in workspaceInput) (*workspaceFailure, error) {
	if r.isSnapshot(in.URL) {
		_, failure := r.held(ctx, fingerprint, in)
		return failure, nil
	}
	verdict, err := r.check(ctx, in)
	if err != nil {
		return nil, err
	}
	if verdict == verdictMissing {
		return failNotFound, nil
	}
	_, failure := r.checkSize(ctx, in)
	return failure, nil
}

// createRun verifies the workspace, proves admission is enforcing, then posts the Agent. A 409 is "exists":
// another call created it first and the wait that follows verifies what it made.
func (r *runs) createRun(ctx context.Context, fingerprint, name, definition string, in workspaceInput) (*workspaceFailure, error) {
	if failure, err := r.verify(ctx, fingerprint, in); failure != nil || err != nil {
		return failure, err
	}
	secret := r.secretFor(in.URL)
	if err := r.api.admissionEnforcing(ctx, name, definition, in.URL, in.Commit, secret, r.build[definition]); err != nil {
		return nil, err
	}
	if err := r.api.create(ctx, name, definition, in.URL, in.Commit, secret, r.build[definition]); err != nil && !errors.Is(err, errAgentExists) {
		return nil, err
	}
	return nil, nil
}

// await polls the Agent until it is Ready, its Ready deadline passes (it is then removed) or the wait
// ends. cur is the Agent as already read; a zero value means read it first.
func (r *runs) await(ctx context.Context, name, definition string, in workspaceInput, cur agentState) (*workspaceFailure, error) {
	until := r.waitUntil(ctx)
	for {
		if cur.UID == "" {
			var err error
			if cur, err = r.api.get(ctx, name); err != nil {
				return nil, err
			}
		}
		switch {
		case cur.Deleting:
			// On its way out: not reused, not sent to, not deleted again. The repeat finds it gone.
			return failPreparing, nil
		case !cur.matches(definition, in.URL, in.Commit, r.secretFor(in.URL), r.build[definition]):
			return nil, errNameConflict
		case cur.Ready:
			return nil, nil
		case cur.NeverReady && r.now().Sub(cur.Created) >= r.readyDeadline:
			if err := r.api.remove(ctx, name, cur.UID); err != nil {
				return nil, err
			}
			if r.isSnapshot(in.URL) {
				return failSnapshotFailed(r.readyDeadline), nil
			}
			return failFailed(r.readyDeadline, r.secretFor(in.URL) != ""), nil
		}
		left := until.Sub(r.now())
		if left <= 0 {
			return failPreparing, nil
		}
		if err := r.sleep(ctx, min(r.poll, left)); err != nil {
			return nil, fmt.Errorf("%w: %w", errBackend, err)
		}
		cur = agentState{}
	}
}

// waitUntil is when to stop waiting: sendReserve before the context's deadline, or waitCap from now when
// it has none.
func (r *runs) waitUntil(ctx context.Context) time.Time {
	if deadline, ok := ctx.Deadline(); ok {
		return deadline.Add(-sendReserve)
	}
	return r.now().Add(waitCap)
}
