package orchestration

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// maxRunAgents bounds the per-request Agents one list_sessions call asks the controller about.
	maxRunAgents = 20
	// maxRunRows bounds the runs in one reply: 20 Agents of 100 sessions each would make one over 1 MB.
	maxRunRows = 200
	// defaultRunsReadBudget bounds the whole runs read, so that a slow one ends in runs_unavailable while the
	// request still has time to return the sessions it has already read.
	defaultRunsReadBudget = 20 * time.Second
)

// runSession is a session of one of the caller's per-request Agents: these fields of the controller's row, and
// the repository and commit of the Agent's spec.
type runSession struct {
	ID        string         `json:"id"`
	Agent     string         `json:"agent"`
	State     string         `json:"state"`
	CreatedAt string         `json:"created_at,omitempty"`
	UpdatedAt string         `json:"updated_at,omitempty"`
	Workspace workspaceInput `json:"workspace"`
	// Effort is the level the run was started at, when it chose one; read from the Agent's template name.
	Effort string `json:"effort,omitempty"`
}

// runListing is what list_sessions adds for the caller's runs: the runs, with Truncated when some are left out,
// or Unavailable alone when they could not all be read. A list never looks complete when it is not.
type runListing struct {
	Runs        []runSession `json:"runs,omitzero"`
	Truncated   bool         `json:"runs_truncated,omitempty"`
	Unavailable bool         `json:"runs_unavailable,omitempty"`
}

// listRunSessions adds to the first page of a definition's sessions those of the caller's per-request Agents,
// under runs. The controller's page has been read, so a failure to read the runs, or a read over its budget,
// keeps it and says so with runs_unavailable; only a cancelled or expired request still fails the call.
func (h *filter) listRunSessions(ctx context.Context, definition string, page *mcp.CallToolResult) (*mcp.CallToolResult, any, error) {
	callCtx, cancel := deriveCallContext(ctx)
	defer cancel()
	id, ok := callerIdentity(callCtx)
	if !ok {
		return nil, nil, errBackend
	}
	readCtx, stop := context.WithTimeout(callCtx, h.runsReadBudget)
	defer stop()
	listing, read := h.callerRuns(readCtx, principalFingerprint(h.publicOrigin, id), definition)
	if callCtx.Err() != nil {
		return nil, nil, errBackend
	}
	if !read {
		// Whatever was read before the failure is dropped with it.
		listing = runListing{Unavailable: true}
	}
	if len(listing.Runs) == 0 && !listing.Truncated && !listing.Unavailable {
		return page, nil, nil
	}
	return h.withRuns(callCtx, page, listing)
}

// callerRuns reads the sessions of the caller's per-request Agents of definition, at every level. An Agent is
// the caller's only when its name recomputes from the live caller's fingerprint and its own spec, and no other
// Agent is queried or mentioned. It reports false, with the failure logged, when the runs could not all be read.
func (h *filter) callerRuns(ctx context.Context, fingerprint, definition string) (runListing, bool) {
	var listing runListing
	agents, err := h.runs.api.list(ctx)
	if err != nil {
		h.logCallError(ctx, "listRunSessions", "agent_list", err)
		return listing, false
	}
	owned := ownedRuns(agents, h.runs.private, h.runs.build, fingerprint, definition)
	if len(owned) == 0 {
		return listing, true
	}
	if len(owned) > maxRunAgents {
		owned, listing.Truncated = owned[:maxRunAgents], true
	}
	listing.Runs = []runSession{}
	return listing, h.readRuns(ctx, owned, &listing)
}

// ownedRun reports whether a is a per-request Agent of the caller's, with the definition it runs and the level it
// was started at. Its name must recompute from the live caller's fingerprint and its own spec: that of the
// definition's own template or of <definition>.<level>, whether or not the level is still listed, since the name
// proves the owner. One that names a credential counts only while private gives that one for its repository.
func ownedRun(a agentState, private map[string]string, build map[string]bool, fingerprint string) (definition, level string, ok bool) {
	ws := a.Spec.Workspace
	if ws == nil || len(ws.Repositories) != 1 {
		return "", "", false
	}
	repo, template := ws.Repositories[0], a.Spec.Template.Ref.Name
	definition, level, chosen := strings.Cut(template, ".")
	secret := ""
	if repo.CredentialRef != nil {
		// An Agent created without a credential stays as it was, also when its repository is listed now.
		secret = private[repo.URL]
	}
	ok = (!chosen || effortLevel.MatchString(level)) && a.matches(template, repo.URL, repo.Ref, secret, build[template]) &&
		a.Name == runAgentName(fingerprint, template, repo.URL, repo.Ref, build[template])
	return definition, level, ok
}

// ownedRuns is the per-request Agents of definition that are the caller's (ownedRun), newest first. One that is
// being deleted or is not Ready counts: its sessions can still be read.
func ownedRuns(agents []agentState, private map[string]string, build map[string]bool, fingerprint, definition string) []agentState {
	var owned []agentState
	for _, a := range agents {
		if name, _, ok := ownedRun(a, private, build, fingerprint); ok && name == definition {
			owned = append(owned, a)
		}
	}
	slices.SortFunc(owned, func(a, b agentState) int {
		return cmp.Or(b.Created.Compare(a.Created), strings.Compare(a.Name, b.Name))
	})
	return owned
}

// readRuns adds each owned Agent's sessions to listing, all in one controller session with the caller's bearer,
// until the listing holds maxRunRows. An Agent left unread may hold more, so the listing is then truncated.
func (h *filter) readRuns(ctx context.Context, owned []agentState, listing *runListing) bool {
	session, err := h.connectMCP(ctx)
	if err != nil {
		return false
	}
	defer func() { _ = session.Close() }()
	for _, run := range owned {
		if len(listing.Runs) >= maxRunRows {
			listing.Truncated = true
			break
		}
		// A query after the context has ended fails in the call, which logs it.
		if !readRun(ctx, session, run, listing) {
			return false
		}
	}
	if len(listing.Runs) > maxRunRows {
		listing.Runs, listing.Truncated = listing.Runs[:maxRunRows], true
	}
	return true
}

// readRun adds one page of an owned Agent's sessions, in every state. A row of another agent, or one with no
// session ID, is refused.
func readRun(ctx context.Context, session *controllerSession, run agentState, listing *runListing) bool {
	ref := agentRef{agentNamespace, run.Name}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "list_sessions", Arguments: sessionListInput{Agent: ref, PageSize: findSessionsPageSize, AllStates: true},
	})
	if err != nil {
		return false
	}
	var page struct {
		Sessions      []runSession `json:"sessions"`
		NextPageToken string       `json:"next_page_token"`
	}
	if !session.decode(ctx, "list_sessions", result, &page) {
		return false
	}
	want := canonicalAgentName(ref)
	refused := func(s runSession) bool { return s.Agent != want || !resourceID.MatchString(s.ID) }
	if page.Sessions == nil || slices.ContainsFunc(page.Sessions, refused) {
		session.report(ctx, "listRunSessions", "list_sessions", classRejected, 0)
		return false
	}
	repo := run.Spec.Workspace.Repositories[0]
	// An agent's name holds no dot, so what follows one is the level. Both members replace the controller's.
	_, effort, _ := strings.Cut(run.Spec.Template.Ref.Name, ".")
	for _, row := range page.Sessions {
		row.Workspace, row.Effort = workspaceInput{URL: repo.URL, Commit: repo.Ref}, effort
		listing.Runs = append(listing.Runs, row)
	}
	listing.Truncated = listing.Truncated || page.NextPageToken != ""
	return true
}

// withRuns returns page with listing's keys added to its structured content and repeated as a second text
// block, since the controller's own text does not know of the runs. The controller's keys and text are
// untouched. A page with no structured object fails the call: it has nowhere to say what is missing.
func (h *filter) withRuns(ctx context.Context, page *mcp.CallToolResult, listing runListing) (*mcp.CallToolResult, any, error) {
	structured, ok := page.StructuredContent.(map[string]any)
	text, err := json.Marshal(listing)
	var added map[string]json.RawMessage
	if !ok || err != nil || json.Unmarshal(text, &added) != nil {
		h.logFailure(ctx, "listRunSessions", "list_sessions", classDecode, 0)
		return nil, nil, errBackend
	}
	structured = maps.Clone(structured)
	for key, value := range added {
		structured[key] = value
	}
	content := append(slices.Clone(page.Content), &mcp.TextContent{Text: string(text)})
	return &mcp.CallToolResult{Content: content, StructuredContent: structured}, nil, nil
}
