package orchestration

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const stateInputRequired = "TASK_STATE_INPUT_REQUIRED"

type listRunsInput struct{}

// listedRun is a session of the caller's with its newest task. Nothing in it is text that an agent or a
// repository wrote: no reply, title or session name.
type listedRun struct {
	// Agent is the definition that ran, or the generated name when the per-request Agent can no longer be
	// proven to be the caller's.
	Agent     agentRef `json:"agent"`
	SessionID string   `json:"session_id"`
	TaskID    string   `json:"task_id"`
	State     string   `json:"state"`
	ToolCalls *int     `json:"tool_calls,omitempty"`
	CreatedAt string   `json:"created_at,omitempty"`
	UpdatedAt string   `json:"updated_at,omitempty"`
	// Workspace and Effort are absent on an ordinary run.
	Workspace *workspaceInput `json:"workspace,omitempty"`
	Effort    string          `json:"effort,omitempty"`
}

// preparingRun is a per-request Agent of the caller's that is not Ready and has no session yet.
type preparingRun struct {
	Agent     agentRef       `json:"agent"`
	RunAgent  string         `json:"run_agent"`
	CreatedAt string         `json:"created_at"`
	Workspace workspaceInput `json:"workspace"`
	// Effort is absent for the agent's default level.
	Effort string `json:"effort,omitempty"`
}

type runList struct {
	Runs      []listedRun    `json:"runs"`
	Preparing []preparingRun `json:"preparing"`
	// Truncated is set when some runs are left out.
	Truncated bool `json:"truncated"`
}

// ownRunAgent is a per-request Agent that ownedRun proved to be the caller's.
type ownRunAgent struct {
	agentState
	definition, level string
}

func (a ownRunAgent) workspace() workspaceInput {
	repo := a.Spec.Workspace.Repositories[0]
	return workspaceInput{URL: repo.URL, Commit: repo.Ref}
}

// sessionRow is what list_runs takes from a session in the controller's list.
type sessionRow struct {
	ID        string `json:"id"`
	Agent     string `json:"agent"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

// allSessionsInput is what the controller's list_sessions takes to list the sessions of every agent.
type allSessionsInput struct {
	PageSize  int    `json:"page_size"`
	PageToken string `json:"page_token,omitempty"`
	AllStates bool   `json:"all_states"`
}

func (h *filter) listRunsDescription() string {
	return "List your runs, of every admitted agent, with or without a workspace, without starting anything: the " +
		strconv.Itoa(h.listRuns) + " newest at most (by about when each started, not by its last message), those " +
		"waiting for input first, each with the session_id and task_id that get_task takes, the state, and " +
		"tool_calls when the controller counts them. preparing lists workspace runs whose agent is not ready and " +
		"has no session yet: repeat the identical invoke_agent call. truncated means that runs are left out, " +
		"possibly ones waiting for input; with more than 1,000 sessions the newest may be among them. " +
		"It cannot show: an invocation " +
		"whose outcome is unknown (use find_invocation); a session that has no task yet; " +
		"a run still preparing before its agent exists, one whose " +
		"agent is ready but whose request was not repeated yet, or a second request waiting for the same agent; " +
		"a run whose session has expired, about a day after its last activity; " +
		"or the runs of another principal, while clients that share one identity see one list. An error means that " +
		"nothing could be listed: call again."
}

// listOwnRuns answers list_runs. A list is never partial: any read that fails, or the runs read budget running
// out, fails the whole call.
func (h *filter) listOwnRuns(ctx context.Context, _ *mcp.CallToolRequest, _ listRunsInput) (*mcp.CallToolResult, *runList, error) {
	callCtx, cancel := deriveCallContext(ctx)
	defer cancel()
	if callCtx.Err() != nil {
		return nil, nil, errBackend
	}
	id, ok := callerIdentity(callCtx)
	if !ok {
		return nil, nil, errBackend
	}
	readCtx, stop := context.WithTimeout(callCtx, h.runsReadBudget)
	defer stop()
	list, failed := h.readRunList(readCtx, principalFingerprint(h.publicOrigin, id))
	if callCtx.Err() != nil {
		return nil, nil, errBackend
	}
	return failed, list, nil
}

// readRunList reads the caller's runs: the per-request Agents, every session the controller lists for the
// caller's bearer, and the newest turn of each session shown, all in one controller session.
func (h *filter) readRunList(ctx context.Context, fingerprint string) (*runList, *mcp.CallToolResult) {
	mine, err := h.ownRunAgents(ctx, fingerprint)
	if err != nil {
		h.logCallError(ctx, "listRuns", "agent_list", err)
		return nil, toolFailure(errBackend, "")
	}
	session, err := h.connectMCP(ctx)
	if err != nil {
		return nil, toolFailure(errBackend, "")
	}
	defer func() { _ = session.Close() }()
	rows, more, failed := h.allSessions(ctx, session)
	if failed != nil {
		return nil, failed
	}
	list := &runList{Runs: []listedRun{}, Preparing: []preparingRun{}, Truncated: more}
	// With a page left unread, any waiting Agent may have its session there.
	if !more {
		list.Preparing = h.preparingRuns(mine, rows)
	}
	slices.SortFunc(rows, func(a, b sessionRow) int {
		return cmp.Or(b.at().Compare(a.at()), strings.Compare(a.ID, b.ID))
	})
	if len(rows) > h.listRuns {
		rows, list.Truncated = rows[:h.listRuns], true
	}
	for _, row := range rows {
		ref, turn, omitted, failed := h.readNewestTurn(ctx, session, row.ID)
		switch {
		case failed != nil && failed.Meta[kagentErrorCode] == "not_found":
			// The session expired after it was listed.
		case failed != nil:
			return nil, failed
		case omitted:
			list.Truncated = true
		case turn.TaskID != "":
			list.Runs = append(list.Runs, newListedRun(ref, row, turn, mine))
		}
	}
	// Stable, so that each group stays newest first.
	slices.SortStableFunc(list.Runs, func(a, b listedRun) int { return cmp.Compare(waitingLast(a), waitingLast(b)) })
	return list, nil
}

func waitingLast(run listedRun) int {
	if run.State == stateInputRequired {
		return 0
	}
	return 1
}

func newListedRun(ref agentRef, row sessionRow, turn sessionTurn, mine map[string]ownRunAgent) listedRun {
	run := listedRun{
		Agent: ref, SessionID: row.ID, TaskID: turn.TaskID, State: turn.State,
		ToolCalls: newTaskSummary(row.ID, turn).ToolCalls, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
	if own, ok := mine[ref.Name]; ok {
		workspace := own.workspace()
		run.Agent.Name, run.Workspace, run.Effort = own.definition, &workspace, own.level
	}
	return run
}

// ownRunAgents is the caller's per-request Agents by name; none when the filter runs no per-request Agents.
func (h *filter) ownRunAgents(ctx context.Context, fingerprint string) (map[string]ownRunAgent, error) {
	mine := map[string]ownRunAgent{}
	if h.runs == nil {
		return mine, nil
	}
	agents, err := h.runs.api.list(ctx)
	if err != nil {
		return nil, err
	}
	for _, a := range agents {
		if definition, level, ok := ownedRun(a, h.runs.private, h.runs.build, fingerprint); ok {
			mine[a.Name] = ownRunAgent{agentState: a, definition: definition, level: level}
		}
	}
	return mine, nil
}

// preparingRuns is the caller's Agents with no session that a repeated request would answer as still preparing
// (see await), newest first. One being removed, or never Ready past its deadline, is not coming.
func (h *filter) preparingRuns(mine map[string]ownRunAgent, rows []sessionRow) []preparingRun {
	used := map[string]bool{}
	for _, row := range rows {
		used[row.Agent] = true
	}
	var waiting []ownRunAgent
	for name, a := range mine {
		if used[canonicalAgentName(agentRef{agentNamespace, name})] || a.Ready || a.Deleting ||
			a.NeverReady && h.runs.now().Sub(a.Created) >= h.runs.readyDeadline {
			continue
		}
		waiting = append(waiting, a)
	}
	slices.SortFunc(waiting, func(a, b ownRunAgent) int {
		return cmp.Or(b.Created.Compare(a.Created), strings.Compare(a.Name, b.Name))
	})
	preparing := []preparingRun{}
	for _, a := range waiting {
		preparing = append(preparing, preparingRun{
			Agent: agentRef{agentNamespace, a.definition}, RunAgent: a.Name,
			CreatedAt: a.Created.UTC().Format(time.RFC3339), Workspace: a.workspace(), Effort: a.level,
		})
	}
	return preparing
}

// allSessions reads every page of the caller's sessions, since the controller orders them by ID and not by time,
// and keeps those get_task would read: of an admitted agent or of a per-request one. It reports more when a page
// is left after the page cap.
func (h *filter) allSessions(ctx context.Context, session *controllerSession) (rows []sessionRow, more bool, failed *mcp.CallToolResult) {
	seenTokens, seenSessions := map[string]bool{}, map[string]bool{}
	token := ""
	for pages := 1; ; pages++ {
		result, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "list_sessions",
			Arguments: allSessionsInput{PageSize: findSessionsPageSize, PageToken: token, AllStates: true},
		})
		if err != nil || result == nil || result.InputRequests != nil {
			return nil, false, toolFailure(errBackend, "")
		}
		if result.IsError {
			refused := safeToolError(result)
			session.reportResult(ctx, "list_sessions", result, refused)
			return nil, false, refused
		}
		var page struct {
			Sessions      []sessionRow `json:"sessions"`
			NextPageToken string       `json:"next_page_token"`
		}
		if !session.decode(ctx, "list_sessions", result, &page) {
			return nil, false, toolFailure(errBackend, "")
		}
		token = page.NextPageToken
		unreadable := func(row sessionRow) bool { return !row.valid() }
		if page.Sessions == nil || len(token) > 1024 || seenTokens[token] || slices.ContainsFunc(page.Sessions, unreadable) {
			session.report(ctx, "listRuns", "list_sessions", classRejected, 0)
			return nil, false, toolFailure(errBackend, "")
		}
		seenTokens[token] = true
		for _, row := range page.Sessions {
			namespace, name, _ := strings.Cut(row.Agent, "/")
			ref := agentRef{Namespace: namespace, Name: name}
			if !seenSessions[row.ID] && (h.allowed(ref) || isRunRef(ref)) {
				seenSessions[row.ID] = true
				rows = append(rows, row)
			}
		}
		if token == "" || pages >= h.maxFindSessionPages() {
			return rows, token != "", nil
		}
	}
}

// at is the time that orders the rows: updated_at, or created_at without one. kagent does not move updated_at
// when a message continues a run or a turn ends, so for most runs it is about when the run started.
func (r sessionRow) at() time.Time {
	// valid has read both.
	at, _ := time.Parse(time.RFC3339Nano, cmp.Or(r.UpdatedAt, r.CreatedAt))
	return at
}

// valid reports whether the row names a session and an agent, with times that read.
func (r sessionRow) valid() bool {
	for _, value := range []string{r.CreatedAt, r.UpdatedAt} {
		if _, err := time.Parse(time.RFC3339Nano, value); value != "" && err != nil {
			return false
		}
	}
	return resourceID.MatchString(r.ID) && r.Agent != ""
}

// readNewestTurn reads a session's agent, refusing one that is neither admitted nor per-request, and its newest
// turn, which is zero when the session has none yet. omitted reports a turn that the reply could not hold.
func (h *filter) readNewestTurn(ctx context.Context, session *controllerSession, id string) (
	ref agentRef, turn sessionTurn, omitted bool, failed *mcp.CallToolResult,
) {
	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "get_session", Arguments: turnsInput{SessionID: id, LastTurns: 1, MaxBytes: minMCPResult},
	})
	if err != nil {
		return agentRef{}, sessionTurn{}, false, toolFailure(errBackend, "")
	}
	ref, failed = h.parseSessionAgentResult(result, id)
	if failed != nil {
		session.reportResult(ctx, "get_session", result, failed)
		return agentRef{}, sessionTurn{}, false, failed
	}
	var read struct {
		sessionTurns
		OmittedTurns int `json:"omitted_turns"`
	}
	if !session.decode(ctx, "get_session", result, &read) {
		return agentRef{}, sessionTurn{}, false, toolFailure(errBackend, "")
	}
	if len(read.Turns) == 0 {
		return ref, sessionTurn{}, read.OmittedTurns > 0, nil
	}
	turn = read.Turns[0]
	if len(read.Turns) > 1 || !resourceID.MatchString(turn.TaskID) || turn.State == "" || !validState(turn.State) {
		session.report(ctx, "readNewestTurn", "get_session", classRejected, 0)
		return agentRef{}, sessionTurn{}, false, toolFailure(errBackend, "")
	}
	return ref, turn, false, nil
}
