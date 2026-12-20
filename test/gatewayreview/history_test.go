package gatewayreview

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/orchestration"
)

const (
	maxFixtureSessionPages = 16
	maxMCPTaskItemPages    = 16
	maxOwnerSeedBytes      = 4 << 10
	mcpFullMaxBytes        = 128 << 10
	mcpSmallMaxBytes       = 4 << 10
	mcpListBudgetSlack     = 128
	kagentMinTaskShare     = 256
	clippedTasksHint       = "Tasks were clipped to fit max_bytes; call get_task for full content."
	fixtureOwnerRenewed    = "owner-renewed-fixture"

	turn2Prompt = `{"base":"` + baseSHA + `","head":"` + headSHA + `","criteria":"Report only defects in the changed code. Second synthetic public turn.",` +
		`"diff":"--- a/sub.go\n+++ b/sub.go\n@@ -1 +1 @@\n-func sub(a, b int) int { return a + b }\n+func sub(a, b int) int { return a - b }\n",` +
		`"head_files":[{"path":"sub.go","numbered_lines":"1 | func sub(a, b int) int { return a - b }\n"}]}`

	inFlightDelayPrompt = `{"base":"` + baseSHA + `","head":"` + headSHA + `","criteria":"Report only defects in the changed code. DRYDOCK-MOCK-FAULT delay=9s. Synthetic public in-flight input.",` +
		`"diff":"--- a/mul.go\n+++ b/mul.go\n@@ -1 +1 @@\n-func mul(a, b int) int { return a + b }\n+func mul(a, b int) int { return a * b }\n",` +
		`"head_files":[{"path":"mul.go","numbered_lines":"1 | func mul(a, b int) int { return a * b }\n"}]}`

	asyncFreshPrompt = `{"base":"` + baseSHA + `","head":"` + headSHA + `","criteria":"Report only defects in the changed code. Synthetic public async MCP fresh turn.",` +
		`"diff":"--- a/div.go\n+++ b/div.go\n@@ -1 +1 @@\n-func div(a, b int) int { return a + b }\n+func div(a, b int) int { return a / b }\n",` +
		`"head_files":[{"path":"div.go","numbered_lines":"1 | func div(a, b int) int { return a / b }\n"}]}`

	asyncContPrompt = `{"base":"` + baseSHA + `","head":"` + headSHA + `","criteria":"Report only defects in the changed code. Synthetic public async MCP continuation turn.",` +
		`"diff":"--- a/mod.go\n+++ b/mod.go\n@@ -1 +1 @@\n-func mod(a, b int) int { return a + b }\n+func mod(a, b int) int { return a % b }\n",` +
		`"head_files":[{"path":"mod.go","numbered_lines":"1 | func mod(a, b int) int { return a % b }\n"}]}`
)

func paddedReviewPrompt() string {
	var numbered strings.Builder
	for i := 1; i <= 110; i++ {
		numbered.WriteString(strconv.Itoa(i))
		numbered.WriteString(" | // synthetic public review padding line for truncation test\n")
	}
	numbered.WriteString("111 | func padded(a, b int) int { return a + b }\n")
	envelope := map[string]any{
		"base":     baseSHA,
		"head":     headSHA,
		"criteria": "Report only defects in the changed code. Third synthetic public padded turn.",
		"diff":     "--- a/padded.go\n+++ b/padded.go\n@@ -111 +111 @@\n-func padded(a, b int) int { return a - b }\n+func padded(a, b int) int { return a + b }\n",
		"head_files": []map[string]string{{
			"path":           "padded.go",
			"numbered_lines": numbered.String(),
		}},
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

type ownerSeed struct {
	taskRef
	MessageID string `json:"messageId"`
}

func (s ownerSeed) valid() bool {
	return s.taskRef.valid() && seedID.MatchString(s.ID) && seedID.MatchString(s.ContextID) && seedID.MatchString(s.MessageID)
}

func writeOwnerSeed(path string, seed ownerSeed) error {
	if !seed.valid() {
		return errors.New("owner task handoff is invalid")
	}
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // private output path supplied by the CI bootstrap
	if err != nil {
		return errors.New("could not create owner task handoff file")
	}
	writeErr := json.NewEncoder(out).Encode(seed)
	closeErr := out.Close()
	if writeErr != nil || closeErr != nil {
		return errors.New("could not write owner task handoff file")
	}
	return nil
}

func readOwnerSeed(path string) (ownerSeed, error) {
	if path == "" {
		return ownerSeed{}, errors.New("DRYDOCK_GATEWAY_CI_OWNER_REF_PATH is required")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0) //nolint:gosec // private input path supplied by the CI bootstrap
	if err != nil {
		return ownerSeed{}, errors.New("could not open owner task handoff file")
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxOwnerSeedBytes {
		return ownerSeed{}, errors.New("owner task handoff file must be a bounded regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxOwnerSeedBytes+1))
	if err != nil || len(raw) > maxOwnerSeedBytes {
		return ownerSeed{}, errors.New("could not read bounded owner task handoff file")
	}
	var seed ownerSeed
	if jsonv2.Unmarshal(raw, &seed, jsonv2.RejectUnknownMembers(true)) != nil || !seed.valid() {
		return ownerSeed{}, errors.New("owner task handoff file is invalid")
	}
	return seed, nil
}

type historyCheck struct {
	owner      gateway
	other      gateway
	control    taskRef
	seed       ownerSeed
	interval   time.Duration
	retryDelay time.Duration
	nextID     func() string
}

type expectedTurn struct {
	ref   taskRef
	input message
}

func loadHistoryCheck(lookup func(string) string, rt http.RoundTripper, runID string) (historyCheck, error) {
	if lookup("DRYDOCK_GATEWAY_REVIEW") != mockMode || lookup("DRYDOCK_GATEWAY_CI_MOCK") != "true" {
		return historyCheck{}, errors.New("history completeness check requires the hosted CI mock mode")
	}
	origin, err := gatewayOrigin(lookup("DRYDOCK_GATEWAY_URL"))
	if err != nil {
		return historyCheck{}, err
	}
	owner := lookup("DRYDOCK_GATEWAY_TOKEN")
	other := lookup("DRYDOCK_GATEWAY_OTHER_TOKEN")
	if len(owner) > maxBearer || len(other) > maxBearer || !bearerValue.MatchString(owner) || !bearerValue.MatchString(other) || owner == other {
		return historyCheck{}, errors.New("DRYDOCK_GATEWAY_TOKEN and DRYDOCK_GATEWAY_OTHER_TOKEN must be distinct bearer values")
	}
	control := taskRef{ID: lookup("DRYDOCK_GATEWAY_OTHER_TASK_ID"), ContextID: lookup("DRYDOCK_GATEWAY_OTHER_CONTEXT_ID")}
	if !control.valid() {
		return historyCheck{}, errors.New("DRYDOCK_GATEWAY_OTHER_TASK_ID and DRYDOCK_GATEWAY_OTHER_CONTEXT_ID must identify the other caller's completed review")
	}
	seed, err := readOwnerSeed(lookup("DRYDOCK_GATEWAY_CI_OWNER_REF_PATH"))
	if err != nil {
		return historyCheck{}, err
	}
	if seed.ID == control.ID || seed.ContextID == control.ContextID {
		return historyCheck{}, errors.New("owner task handoff collided with the other caller's control task")
	}
	return historyCheck{
		owner:      gateway{origin: origin, http: gatewayClient(rt, origin, owner, runID)},
		other:      gateway{origin: origin, http: gatewayClient(rt, origin, other, runID)},
		control:    control,
		seed:       seed,
		interval:   2 * time.Second,
		retryDelay: time.Second,
		nextID:     rand.Text,
	}, nil
}

func TestGatewayReviewHistoryCompleteness(t *testing.T) {
	ownerRefPath := os.Getenv("DRYDOCK_GATEWAY_CI_OWNER_REF_PATH")
	if ownerRefPath == "" {
		t.Skip("requires the hosted CI mock fixture")
	}
	origin := os.Getenv("DRYDOCK_GATEWAY_URL")
	require.True(t, hostedFixture(origin) && os.Getenv("DRYDOCK_GATEWAY_REVIEW") == mockMode &&
		os.Getenv("DRYDOCK_GATEWAY_CI_MOCK") == "true",
		"history completeness verification is reserved for the hosted CI mock fixture")

	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	runID := "drydock-acceptance-" + hex.EncodeToString(nonce[:])
	transport := &http.Transport{
		ForceAttemptHTTP2:      true,
		TLSClientConfig:        gatewayTLSConfig(t),
		MaxResponseHeaderBytes: 64 << 10,
	}
	t.Cleanup(transport.CloseIdleConnections)
	cfg, err := loadHistoryCheck(os.Getenv, transport, runID)
	require.NoError(t, err)
	t.Logf("Gateway access-log correlation ID %s", runID)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	require.NoError(t, cfg.verify(ctx))
	t.Log("Verified renewed-identity recovery, multi-turn history completeness, in-flight MCP visibility, and MCP listing contracts")
	t.Run("async MCP recovery and two-caller isolation", func(t *testing.T) {
		require.NoError(t, cfg.verifyAsyncMCPRecovery(ctx))
	})
}

func (h historyCheck) verify(ctx context.Context) error {
	if err := h.verifyRenewedRecovery(ctx); err != nil {
		return fmt.Errorf("renewed recovery: %w", err)
	}
	turns, err := h.verifyMultiTurnHistoryCompleteness(ctx)
	if err != nil {
		return fmt.Errorf("multi-turn history completeness: %w", err)
	}
	inFlightRef, err := h.verifyInFlightA2AToMCP(ctx, turns)
	if err != nil {
		return fmt.Errorf("in-flight A2A to MCP visibility: %w", err)
	}
	if err := h.verifyMCPSessionListing(ctx, h.seed.ContextID, inFlightRef.ContextID); err != nil {
		return fmt.Errorf("MCP session listing: %w", err)
	}
	if err := h.verifyMCPTaskListingAndTruncation(ctx, turns); err != nil {
		return fmt.Errorf("MCP task listing and truncation: %w", err)
	}
	return nil
}

func newUserMessage(id, text string) message {
	return message{ID: id, Role: "ROLE_USER", Parts: []part{{Text: &text}}}
}

func containsUserMessage(history []message, want message) bool {
	matched := 0
	for _, msg := range history {
		if msg.Role != "ROLE_USER" || msg.ID != want.ID {
			continue
		}
		if len(msg.Parts) != 1 || !textOnly(msg.Parts[0]) || *msg.Parts[0].Text != *want.Parts[0].Text {
			return false
		}
		matched++
	}
	return matched == 1
}

func isInFlightState(state string) bool {
	return state == "TASK_STATE_SUBMITTED" || state == "TASK_STATE_WORKING"
}

func (h historyCheck) awaitCompleted(ctx context.Context, ref taskRef) (reviewTask, error) {
	for {
		t, err := h.owner.readA2A(ctx, ref)
		if err != nil {
			return reviewTask{}, err
		}
		switch t.Status.State {
		case completed:
			return t, nil
		case "TASK_STATE_SUBMITTED", "TASK_STATE_WORKING":
		default:
			return reviewTask{}, errors.New("review task ended without completing")
		}
		select {
		case <-ctx.Done():
			return reviewTask{}, errors.New("review task did not complete within the retrieval deadline")
		case <-time.After(h.interval):
		}
	}
}

func listAllA2ATasks(ctx context.Context, g gateway, contextID string, pageSize int) ([]reviewTask, error) {
	seenTasks, seenTokens := map[string]bool{}, map[string]bool{}
	var tasks []reviewTask
	total := 0
	token := ""
	for pageNum := 1; pageNum <= maxFixtureTaskPages; pageNum++ {
		page, err := g.listA2ATasks(ctx, contextID, pageSize, token, nil)
		if err != nil {
			return nil, fmt.Errorf("A2A ListTasks page %d: %w", pageNum, err)
		}
		if pageNum == 1 {
			total = page.TotalSize
		}
		if total < 1 || total > maxFixtureTaskPages*pageSize {
			return nil, errors.New("A2A ListTasks returned an invalid or excessive totalSize")
		}
		if page.TotalSize != total || page.PageSize != pageSize || page.NextPageToken == nil ||
			len(page.Tasks) == 0 || len(page.Tasks) > pageSize {
			return nil, errors.New("A2A ListTasks returned an incomplete page")
		}
		next := *page.NextPageToken
		if next != "" && len(page.Tasks) != pageSize {
			return nil, errors.New("A2A ListTasks returned a short non-final page")
		}
		for _, task := range page.Tasks {
			if !task.valid() || seenTasks[task.ID] {
				return nil, errors.New("A2A ListTasks returned an invalid or duplicate task")
			}
			if contextID != "" && task.ContextID != contextID {
				return nil, errors.New("scoped A2A ListTasks returned a task outside the requested context")
			}
			seenTasks[task.ID] = true
			tasks = append(tasks, task)
		}
		if next == "" {
			if len(tasks) != total {
				return nil, errors.New("A2A ListTasks ended before returning totalSize tasks")
			}
			return tasks, nil
		}
		if len(tasks) >= total || len(next) > 1024 || seenTokens[next] {
			return nil, errors.New("A2A ListTasks returned an invalid continuation token")
		}
		seenTokens[next] = true
		token = next
	}
	return nil, errors.New("A2A ListTasks exceeded its page limit")
}

func validHistoryOwnership(task reviewTask) bool {
	for _, msg := range task.History {
		if (msg.TaskID != "" && msg.TaskID != task.ID) || (msg.ContextID != "" && msg.ContextID != task.ContextID) {
			return false
		}
	}
	return true
}

func (h historyCheck) sendTurnInContext(ctx context.Context, contextID string, input message) (taskRef, error) {
	const maxAttempts = 3
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		ref, err := h.owner.sendInContext(ctx, contextID, input)
		if err == nil || !errors.Is(err, errSendNotAccepted) || attempt == maxAttempts {
			return ref, err
		}
		select {
		case <-ctx.Done():
			return taskRef{}, ctx.Err()
		case <-time.After(h.retryDelay):
		}
	}
	return taskRef{}, errSendNotAccepted
}

func (h historyCheck) verifyRenewedRecovery(ctx context.Context) error {
	seedInput := newUserMessage(h.seed.MessageID, prompt)
	tasks, err := listAllA2ATasks(ctx, h.owner, "", 1)
	if err != nil {
		return err
	}
	var matches []reviewTask
	for _, task := range tasks {
		if task.ID == h.control.ID || task.ContextID == h.control.ContextID {
			return errors.New("owner unscoped ListTasks disclosed another caller's task")
		}
		if !validHistoryOwnership(task) {
			return errors.New("owner unscoped ListTasks returned a history message with mismatched taskId or contextId")
		}
		if containsUserMessage(task.History, seedInput) {
			matches = append(matches, task)
		}
	}
	if len(matches) != 1 {
		return errors.New("renewed-identity recovery did not uniquely match the prior task by messageId and prompt")
	}
	recovered := matches[0]
	if recovered.taskRef != h.seed.taskRef || recovered.Status.State != completed {
		return errors.New("recovered task did not match the completed owner seed")
	}
	fetched, err := h.owner.readA2A(ctx, recovered.taskRef)
	if err != nil {
		return fmt.Errorf("owner GetTask after renewed recovery: %w", err)
	}
	if !validHistoryOwnership(fetched) {
		return errors.New("owner GetTask returned a history message with mismatched taskId or contextId")
	}
	if !reflect.DeepEqual(recovered.History, fetched.History) {
		return errors.New("A2A ListTasks without historyLength did not match GetTask history")
	}
	if !containsUserMessage(fetched.History, seedInput) {
		return errors.New("GetTask history omitted the recovered user submission")
	}
	text, err := reviewArtifactText(fetched)
	if err != nil || text != mockReply {
		return errors.New("recovered task did not carry the expected mock artifact")
	}
	return requireHidden(ctx, h.other, h.seed.taskRef)
}

func (h historyCheck) verifyMultiTurnHistoryCompleteness(ctx context.Context) ([]expectedTurn, error) {
	s0 := h.seed.ContextID
	m0 := newUserMessage(h.seed.MessageID, prompt)
	m1 := newUserMessage(h.nextID(), turn2Prompt)
	m2 := newUserMessage(h.nextID(), paddedReviewPrompt())
	if m1.ID == m0.ID || m2.ID == m0.ID || m2.ID == m1.ID {
		return nil, errors.New("generated message IDs collided")
	}

	t1, err := h.sendTurnInContext(ctx, s0, m1)
	if err != nil {
		return nil, fmt.Errorf("turn 2 SendMessage: %w", err)
	}
	if t1.ID == h.seed.ID || t1.ID == h.control.ID {
		return nil, errors.New("turn 2 reused an existing task ID")
	}
	if _, err := h.awaitCompleted(ctx, t1); err != nil {
		return nil, fmt.Errorf("turn 2 completion: %w", err)
	}

	t2, err := h.sendTurnInContext(ctx, s0, m2)
	if err != nil {
		return nil, fmt.Errorf("turn 3 SendMessage: %w", err)
	}
	if t2.ID == h.seed.ID || t2.ID == t1.ID || t2.ID == h.control.ID {
		return nil, errors.New("turn 3 reused an existing task ID")
	}
	if _, err := h.awaitCompleted(ctx, t2); err != nil {
		return nil, fmt.Errorf("turn 3 completion: %w", err)
	}

	turns := []expectedTurn{
		{ref: h.seed.taskRef, input: m0},
		{ref: t1, input: m1},
		{ref: t2, input: m2},
	}

	scoped, err := listAllA2ATasks(ctx, h.owner, s0, 1)
	if err != nil {
		return nil, fmt.Errorf("context-scoped ListTasks: %w", err)
	}
	if len(scoped) != len(turns) {
		return nil, errors.New("context-scoped ListTasks did not return all three session turns")
	}
	for i, want := range turns {
		if scoped[i].taskRef != want.ref {
			return nil, fmt.Errorf("context-scoped ListTasks turn %d did not preserve oldest-first order", i+1)
		}
		if !validHistoryOwnership(scoped[i]) {
			return nil, fmt.Errorf("context-scoped ListTasks turn %d returned a history message with mismatched taskId or contextId", i+1)
		}
	}

	unscoped, err := listAllA2ATasks(ctx, h.owner, "", 1)
	if err != nil {
		return nil, fmt.Errorf("unscoped owner ListTasks: %w", err)
	}
	fetchedByID := make(map[string]reviewTask, len(unscoped))
	unscopedByID := make(map[string]reviewTask, len(unscoped))
	for _, listed := range unscoped {
		if listed.ID == h.control.ID || listed.ContextID == h.control.ContextID {
			return nil, errors.New("unscoped owner ListTasks disclosed another caller's task")
		}
		if !validHistoryOwnership(listed) {
			return nil, errors.New("unscoped owner ListTasks returned a history message with mismatched taskId or contextId")
		}
		fetched, err := h.owner.readA2A(ctx, listed.taskRef)
		if err != nil {
			return nil, fmt.Errorf("owner GetTask during completeness check: %w", err)
		}
		if !validHistoryOwnership(fetched) {
			return nil, errors.New("owner GetTask returned a history message with mismatched taskId or contextId")
		}
		if !reflect.DeepEqual(listed.History, fetched.History) {
			return nil, errors.New("unscoped ListTasks history differed from GetTask history")
		}
		fetchedByID[listed.ID] = fetched
		unscopedByID[listed.ID] = listed
	}

	for i, want := range turns {
		listedScoped := scoped[i]
		listedUnscoped, ok := unscopedByID[want.ref.ID]
		if !ok || listedUnscoped.taskRef != want.ref {
			return nil, fmt.Errorf("unscoped owner ListTasks omitted owned session turn %d", i+1)
		}
		fetched := fetchedByID[want.ref.ID]
		if !reflect.DeepEqual(listedScoped.History, fetched.History) {
			return nil, fmt.Errorf("context-scoped ListTasks history differed from GetTask history on turn %d", i+1)
		}
		if listedScoped.Status.State != completed || fetched.Status.State != completed {
			return nil, fmt.Errorf("expected completed state for multi-turn task %d", i+1)
		}
		if !containsUserMessage(listedScoped.History, want.input) {
			return nil, fmt.Errorf("task history omitted the exact original user message on turn %d", i+1)
		}
		text, err := reviewArtifactText(fetched)
		if err != nil || text != mockReply {
			return nil, fmt.Errorf("multi-turn task %d did not return the expected mock artifact", i+1)
		}
	}

	if err := h.verifyOtherMultiTurnIsolation(ctx, turns); err != nil {
		return nil, err
	}
	return turns, nil
}

func (h historyCheck) verifyOtherMultiTurnIsolation(ctx context.Context, ownerTurns []expectedTurn) error {
	ownerIDs := make(map[string]bool, len(ownerTurns))
	s0 := ownerTurns[0].ref.ContextID
	for _, turn := range ownerTurns {
		ownerIDs[turn.ref.ID] = true
	}
	otherTasks, err := listAllA2ATasks(ctx, h.other, "", 1)
	if err != nil {
		return fmt.Errorf("unscoped other ListTasks: %w", err)
	}
	foundControl := false
	for _, listed := range otherTasks {
		if listed.ContextID == s0 || ownerIDs[listed.ID] {
			return errors.New("other caller's unscoped ListTasks disclosed an owner task")
		}
		if !validHistoryOwnership(listed) {
			return errors.New("other caller's ListTasks returned a history message with mismatched taskId or contextId")
		}
		if listed.taskRef == h.control {
			foundControl = true
			if listed.Status.State != completed {
				return errors.New("other caller's control task was not completed")
			}
			fetched, err := h.other.readA2A(ctx, h.control)
			if err != nil {
				return fmt.Errorf("other caller GetTask for control: %w", err)
			}
			if !validHistoryOwnership(fetched) {
				return errors.New("other caller's GetTask returned a history message with mismatched taskId or contextId")
			}
			if !reflect.DeepEqual(listed.History, fetched.History) {
				return errors.New("other caller's ListTasks history differed from GetTask history")
			}
		}
	}
	if !foundControl {
		return errors.New("other caller's unscoped ListTasks omitted its control task")
	}
	for _, turn := range ownerTurns[1:] {
		if err := requireHidden(ctx, h.other, turn.ref); err != nil {
			return err
		}
	}
	return nil
}

func (h historyCheck) verifyInFlightA2AToMCP(ctx context.Context, priorTurns []expectedTurn) (taskRef, error) {
	delayMsg := newUserMessage(h.nextID(), inFlightDelayPrompt)
	ref, err := h.owner.send(ctx, delayMsg)
	if err != nil {
		return taskRef{}, fmt.Errorf("in-flight SendMessage: %w", err)
	}
	if ref.ContextID == h.seed.ContextID || ref.ContextID == h.control.ContextID || ref.ID == h.control.ID {
		return taskRef{}, errors.New("in-flight submission reused an existing session or control task")
	}
	for _, prior := range priorTurns {
		if ref.ID == prior.ref.ID {
			return taskRef{}, errors.New("in-flight submission reused a prior owner task ID")
		}
	}

	sessions, err := listAllMCPSessions(ctx, h.owner, "review", 50, true)
	if err != nil {
		return taskRef{}, fmt.Errorf("in-flight MCP list_sessions: %w", err)
	}
	if !hasSessionID(sessions, ref.ContextID) {
		return taskRef{}, errors.New("in-flight session was not visible in MCP list_sessions")
	}

	taskPage, err := h.owner.listMCPTasks(ctx, ref.ContextID, 10, "", mcpFullMaxBytes)
	if err != nil {
		return taskRef{}, fmt.Errorf("in-flight MCP list_tasks: %w", err)
	}
	var inFlightTurn *mcpTurn
	for i := range taskPage.Tasks {
		if taskPage.Tasks[i].TaskID == ref.ID {
			inFlightTurn = &taskPage.Tasks[i]
			break
		}
	}
	if inFlightTurn == nil {
		return taskRef{}, errors.New("in-flight task was not visible in MCP list_tasks")
	}
	if !isInFlightState(inFlightTurn.State) {
		return taskRef{}, errors.New("in-flight task was not in a non-terminal state in MCP list_tasks")
	}
	if inFlightTurn.User != inFlightDelayPrompt {
		return taskRef{}, errors.New("in-flight MCP list_tasks turn did not match the submitted prompt")
	}

	tl, err := h.owner.readMCPTaskPage(ctx, ref, 0, mcpFullMaxBytes)
	if err != nil {
		return taskRef{}, fmt.Errorf("in-flight MCP get_task: %w", err)
	}
	if !isInFlightState(tl.State) {
		return taskRef{}, errors.New("in-flight task was not in a non-terminal state in MCP get_task")
	}
	if tl.Truncated || tl.Next != 0 {
		return taskRef{}, errors.New("in-flight MCP get_task timeline was unexpectedly truncated")
	}
	if !containsUserMessage(timelineMessages(tl), delayMsg) {
		return taskRef{}, errors.New("in-flight MCP get_task omitted the original user message")
	}

	if _, err := h.other.readA2A(ctx, ref); !errors.Is(err, errTaskHidden) {
		return taskRef{}, errors.New("A2A did not deny another caller reading an in-flight task")
	}
	if _, err := h.other.listMCPTasks(ctx, ref.ContextID, 10, "", mcpFullMaxBytes); !errors.Is(err, errTaskHidden) {
		return taskRef{}, errors.New("MCP list_tasks did not deny another caller on an in-flight session")
	}
	if _, err := h.other.readMCPTaskPage(ctx, ref, 0, mcpFullMaxBytes); !errors.Is(err, errTaskHidden) {
		return taskRef{}, errors.New("MCP get_task did not deny another caller on an in-flight task")
	}

	// Bracket the foreign probes to ensure the task remained in-flight throughout all three cross-subject denials.
	afterForeign, err := h.owner.readMCPTaskPage(ctx, ref, 0, mcpFullMaxBytes)
	if err != nil {
		return taskRef{}, fmt.Errorf("post-foreign in-flight MCP get_task: %w", err)
	}
	if !isInFlightState(afterForeign.State) {
		return taskRef{}, errors.New("in-flight task completed before the cross-subject probes finished")
	}

	a2aDone, err := h.awaitCompleted(ctx, ref)
	if err != nil {
		return taskRef{}, fmt.Errorf("in-flight task completion: %w", err)
	}
	if !validHistoryOwnership(a2aDone) {
		return taskRef{}, errors.New("completed delayed task over A2A returned a history message with mismatched taskId or contextId")
	}
	a2aArt, err := reviewArtifactText(a2aDone)
	if err != nil || a2aArt != mockReply || !containsUserMessage(a2aDone.History, delayMsg) {
		return taskRef{}, errors.New("completed delayed task over A2A did not match the expected mock artifact and user message")
	}

	donePage, err := h.owner.readMCPTaskPage(ctx, ref, 0, mcpFullMaxBytes)
	if err != nil {
		return taskRef{}, fmt.Errorf("completed delayed MCP get_task: %w", err)
	}
	mcpDone, err := timelineToTask(donePage, ref)
	if err != nil {
		return taskRef{}, err
	}
	if !validHistoryOwnership(mcpDone) {
		return taskRef{}, errors.New("completed delayed task over MCP returned a history message with mismatched taskId or contextId")
	}
	mcpArt, err := reviewArtifactText(mcpDone)
	if err != nil || mcpArt != mockReply || !containsUserMessage(mcpDone.History, delayMsg) {
		return taskRef{}, errors.New("completed delayed task over MCP did not match A2A artifact and user message")
	}
	return ref, nil
}

func listAllMCPSessions(ctx context.Context, g gateway, agentName string, pageSize int, allStates bool) ([]sessionSummary, error) {
	seenIDs, seenTokens := map[string]bool{}, map[string]bool{}
	var sessions []sessionSummary
	wantAgent := "kagent/" + agentName
	prevID := ""
	havePrev := false
	token := ""
	for pageNum := 1; pageNum <= maxFixtureSessionPages; pageNum++ {
		page, err := g.listMCPSessions(ctx, agentName, pageSize, token, allStates)
		if err != nil {
			return nil, fmt.Errorf("MCP list_sessions page %d: %w", pageNum, err)
		}
		if len(page.Sessions) > pageSize {
			return nil, errors.New("MCP list_sessions returned more sessions than requested")
		}
		if allStates && len(page.Sessions) == 0 && page.NextPageToken != "" {
			return nil, errors.New("MCP list_sessions returned an empty intermediate page with all_states=true")
		}
		for _, s := range page.Sessions {
			if !seedID.MatchString(s.ID) || seenIDs[s.ID] {
				return nil, errors.New("MCP list_sessions returned an invalid or duplicate session ID")
			}
			if s.Agent != wantAgent {
				return nil, errors.New("MCP list_sessions returned a session for an unexpected agent")
			}
			if !strings.HasPrefix(s.State, "RUNTIME_STATE_") {
				return nil, errors.New("MCP list_sessions returned an invalid session state")
			}
			if !allStates && s.State != "RUNTIME_STATE_READY" {
				return nil, errors.New("MCP list_sessions with all_states=false returned a non-ready session")
			}
			if s.CreatedAt == "" {
				return nil, errors.New("MCP list_sessions omitted created_at")
			}
			if _, err := time.Parse(time.RFC3339Nano, s.CreatedAt); err != nil {
				return nil, errors.New("MCP list_sessions returned a non-RFC3339 created_at timestamp")
			}
			if s.UpdatedAt != "" {
				if _, err := time.Parse(time.RFC3339Nano, s.UpdatedAt); err != nil {
					return nil, errors.New("MCP list_sessions returned a non-RFC3339 updated_at timestamp")
				}
			}
			if havePrev && prevID >= s.ID {
				return nil, errors.New("MCP list_sessions did not return sessions in ascending ID order")
			}
			seenIDs[s.ID] = true
			prevID = s.ID
			havePrev = true
			sessions = append(sessions, s)
		}
		if page.NextPageToken == "" {
			return sessions, nil
		}
		if len(page.NextPageToken) > 1024 || seenTokens[page.NextPageToken] {
			return nil, errors.New("MCP list_sessions returned an invalid or repeated next_page_token")
		}
		seenTokens[page.NextPageToken] = true
		token = page.NextPageToken
	}
	return nil, errors.New("MCP list_sessions exceeded its page limit")
}

func hasSessionID(sessions []sessionSummary, id string) bool {
	for _, s := range sessions {
		if s.ID == id {
			return true
		}
	}
	return false
}

func findSession(sessions []sessionSummary, id string) (sessionSummary, bool) {
	for _, s := range sessions {
		if s.ID == id {
			return s, true
		}
	}
	return sessionSummary{}, false
}

func (h historyCheck) verifyMCPSessionListing(ctx context.Context, s0ID, s1ID string) error {
	allOwner, err := listAllMCPSessions(ctx, h.owner, "review", 1, true)
	if err != nil {
		return fmt.Errorf("owner all_states=true: %w", err)
	}
	if hasSessionID(allOwner, h.control.ContextID) {
		return errors.New("owner MCP list_sessions disclosed another caller's session")
	}
	s0, ok := findSession(allOwner, s0ID)
	if !ok {
		return errors.New("owner MCP list_sessions omitted the first session")
	}
	s1, ok := findSession(allOwner, s1ID)
	if !ok {
		return errors.New("owner MCP list_sessions omitted the second session")
	}
	t0, err := time.Parse(time.RFC3339Nano, s0.CreatedAt)
	if err != nil {
		return errors.New("could not parse first session created_at")
	}
	t1, err := time.Parse(time.RFC3339Nano, s1.CreatedAt)
	if err != nil {
		return errors.New("could not parse second session created_at")
	}
	if t1.Before(t0) {
		return errors.New("second session created_at preceded first session created_at")
	}

	var wantReadyIDs []string
	for _, s := range allOwner {
		if s.State == "RUNTIME_STATE_READY" {
			wantReadyIDs = append(wantReadyIDs, s.ID)
		}
	}
	if !slices.Contains(wantReadyIDs, s0ID) || !slices.Contains(wantReadyIDs, s1ID) {
		return errors.New("owner all_states=true did not report both sessions as RUNTIME_STATE_READY")
	}

	readyOwner, err := listAllMCPSessions(ctx, h.owner, "review", 1, false)
	if err != nil {
		return fmt.Errorf("owner all_states=false: %w", err)
	}
	if hasSessionID(readyOwner, h.control.ContextID) {
		return errors.New("owner ready MCP list_sessions disclosed another caller's session")
	}
	gotReadyIDs := make([]string, 0, len(readyOwner))
	for _, s := range readyOwner {
		if s.State != "RUNTIME_STATE_READY" {
			return errors.New("owner ready MCP list_sessions returned a non-ready session")
		}
		gotReadyIDs = append(gotReadyIDs, s.ID)
	}
	if !slices.Equal(wantReadyIDs, gotReadyIDs) {
		return errors.New("owner all_states=false did not match the exact RUNTIME_STATE_READY sessions from all_states=true")
	}

	otherSessions, err := listAllMCPSessions(ctx, h.other, "review", 1, true)
	if err != nil {
		return fmt.Errorf("other all_states=true: %w", err)
	}
	if hasSessionID(otherSessions, s0ID) || hasSessionID(otherSessions, s1ID) {
		return errors.New("other caller's MCP list_sessions disclosed an owner session")
	}
	if !hasSessionID(otherSessions, h.control.ContextID) {
		return errors.New("other caller's MCP list_sessions omitted its control session")
	}
	return nil
}

func listAllMCPTasks(ctx context.Context, g gateway, sessionID string) ([]mcpTurn, int, error) {
	seenIDs, seenTokens := map[string]bool{}, map[string]bool{}
	var turns []mcpTurn
	total := 0
	token := ""
	for pageNum := 1; pageNum <= maxFixtureTaskPages; pageNum++ {
		page, err := g.listMCPTasks(ctx, sessionID, 1, token, mcpFullMaxBytes)
		if err != nil {
			return nil, 0, fmt.Errorf("MCP list_tasks page %d: %w", pageNum, err)
		}
		if pageNum == 1 {
			total = page.TotalSize
		}
		if total < 1 || total > maxFixtureTaskPages {
			return nil, 0, errors.New("MCP list_tasks returned an invalid or excessive total_size")
		}
		if page.TotalSize != total || page.Truncated || len(page.Tasks) != 1 {
			return nil, 0, errors.New("MCP list_tasks returned an incomplete or truncated full-budget page")
		}
		turn := page.Tasks[0]
		if !seedID.MatchString(turn.TaskID) || seenIDs[turn.TaskID] {
			return nil, 0, errors.New("MCP list_tasks returned an invalid or duplicate task_id")
		}
		seenIDs[turn.TaskID] = true
		turns = append(turns, turn)
		if page.NextPageToken == "" {
			if len(turns) != total {
				return nil, 0, errors.New("MCP list_tasks ended before returning total_size tasks")
			}
			return turns, total, nil
		}
		if len(turns) >= total || len(page.NextPageToken) > 1024 || seenTokens[page.NextPageToken] {
			return nil, 0, errors.New("MCP list_tasks returned an invalid or repeated next_page_token")
		}
		seenTokens[page.NextPageToken] = true
		token = page.NextPageToken
	}
	return nil, 0, errors.New("MCP list_tasks exceeded its page limit")
}

func (h historyCheck) verifyMCPTaskListingAndTruncation(ctx context.Context, turns []expectedTurn) error {
	s0 := turns[0].ref.ContextID
	t2 := turns[2].ref
	m2 := turns[2].input

	listed, total, err := listAllMCPTasks(ctx, h.owner, s0)
	if err != nil {
		return err
	}
	if total != len(turns) || len(listed) != len(turns) {
		return errors.New("MCP list_tasks returned an unexpected total_size")
	}
	for i, want := range turns {
		got := listed[i]
		if got.TaskID != want.ref.ID {
			return fmt.Errorf("MCP list_tasks turn %d did not preserve oldest-first order", i+1)
		}
		if got.State != completed || got.Clipped {
			return fmt.Errorf("MCP list_tasks turn %d was non-completed or unexpectedly clipped", i+1)
		}
		if got.User != *want.input.Parts[0].Text || got.Reply != mockReply {
			return fmt.Errorf("MCP list_tasks turn %d text did not match the prompt and mock reply", i+1)
		}
	}

	clipped, err := h.owner.listMCPTasks(ctx, s0, 4, "", mcpSmallMaxBytes)
	if err != nil {
		return fmt.Errorf("MCP list_tasks small budget: %w", err)
	}
	if clipped.SessionID != s0 || clipped.TotalSize != len(turns) || !clipped.Truncated || len(clipped.Tasks) != len(turns) {
		return errors.New("MCP list_tasks at 4096 bytes did not report truncation across all three turns")
	}
	for i, want := range turns {
		if clipped.Tasks[i].TaskID != want.ref.ID {
			return fmt.Errorf("MCP list_tasks at 4096 bytes changed turn %d ordering", i+1)
		}
	}
	if !clipped.Tasks[2].Clipped || len(clipped.Tasks[2].User) >= len(*m2.Parts[0].Text) {
		return errors.New("MCP list_tasks at 4096 bytes did not clip the 6 KiB turn")
	}
	if clipped.rawBytes > mcpSmallMaxBytes+mcpListBudgetSlack {
		return errors.New("MCP list_tasks at 4096 bytes exceeded its max_bytes budget slack")
	}

	truncPage, err := h.owner.readMCPTaskPage(ctx, t2, 0, mcpSmallMaxBytes)
	if err != nil {
		return fmt.Errorf("MCP get_task small budget: %w", err)
	}
	if truncPage.State != completed || !truncPage.Truncated || truncPage.Total < 2 {
		return errors.New("MCP get_task at 4096 bytes did not report truncation on the 6 KiB task")
	}
	hasOmitted := len(truncPage.Items) > 0 && truncPage.Items[0].Omitted > 0
	if !hasOmitted && truncPage.Next == 0 {
		return errors.New("MCP get_task at 4096 bytes reported neither omitted_bytes nor next_item")
	}
	var resumedPages []taskTimeline
	if truncPage.Next > 0 {
		resumedPages, err = h.resumeTaskPages(ctx, t2, truncPage.Next, mcpSmallMaxBytes)
		if err != nil {
			return err
		}
	}

	fromOne, err := h.owner.readMCPTaskPage(ctx, t2, 1, mcpFullMaxBytes)
	if err != nil {
		return fmt.Errorf("MCP get_task from_item=1: %w", err)
	}
	if fromOne.State != completed || fromOne.From != 1 || fromOne.Truncated || fromOne.Next != 0 || fromOne.Total < 2 ||
		len(fromOne.Items) != fromOne.Total-1 || fromOne.Items[0].Index != 1 {
		return errors.New("MCP get_task with from_item=1 did not return the expected tail slice")
	}
	for _, item := range fromOne.Items {
		if item.Omitted != 0 {
			return errors.New("MCP get_task with from_item=1 unexpectedly omitted item bytes")
		}
	}

	fullPage, err := h.owner.readMCPTaskPage(ctx, t2, 0, mcpFullMaxBytes)
	if err != nil {
		return fmt.Errorf("MCP get_task full budget: %w", err)
	}
	if fromOne.Total != fullPage.Total || !reflect.DeepEqual(fromOne.Items, fullPage.Items[1:]) {
		return errors.New("MCP get_task with from_item=1 did not match the exact suffix of the full timeline")
	}
	for _, page := range append([]taskTimeline{truncPage}, resumedPages...) {
		if page.State != completed || page.Total != fullPage.Total {
			return errors.New("MCP get_task truncated page metadata disagreed with the full timeline")
		}
		for _, item := range page.Items {
			if item.Omitted > 0 {
				continue
			}
			if item.Index >= len(fullPage.Items) || !reflect.DeepEqual(item, fullPage.Items[item.Index]) {
				return errors.New("MCP get_task truncated page item disagreed with the full timeline")
			}
		}
	}
	mcpTask, err := timelineToTask(fullPage, t2)
	if err != nil {
		return err
	}
	if !validHistoryOwnership(mcpTask) {
		return errors.New("full MCP get_task returned a history message with mismatched taskId or contextId")
	}
	mcpArt, err := reviewArtifactText(mcpTask)
	if err != nil || mcpArt != mockReply || !containsUserMessage(mcpTask.History, m2) {
		return errors.New("full MCP get_task did not preserve the 6 KiB user message and mock artifact")
	}
	a2aTask, err := h.owner.readA2A(ctx, t2)
	if err != nil {
		return fmt.Errorf("owner A2A GetTask for 6 KiB turn: %w", err)
	}
	if !validHistoryOwnership(a2aTask) {
		return errors.New("owner A2A GetTask for 6 KiB turn returned a history message with mismatched taskId or contextId")
	}
	a2aArt, err := reviewArtifactText(a2aTask)
	if err != nil || a2aArt != mcpArt || !containsUserMessage(a2aTask.History, m2) {
		return errors.New("full MCP get_task and A2A GetTask disagreed on the 6 KiB turn")
	}

	if _, err := h.other.listMCPTasks(ctx, s0, 10, "", mcpFullMaxBytes); !errors.Is(err, errTaskHidden) {
		return errors.New("MCP list_tasks did not deny another caller on the multi-turn session")
	}
	if _, err := h.other.readMCPTaskPage(ctx, t2, 0, mcpFullMaxBytes); !errors.Is(err, errTaskHidden) {
		return errors.New("MCP get_task did not deny another caller on the 6 KiB task")
	}
	return nil
}

func (h historyCheck) awaitCompletedMCP(ctx context.Context, ref taskRef) (reviewTask, error) {
	for {
		task, err := h.owner.readMCP(ctx, ref)
		if err != nil {
			return reviewTask{}, err
		}
		switch task.Status.State {
		case completed:
			return task, nil
		case "TASK_STATE_SUBMITTED", "TASK_STATE_WORKING":
		default:
			return reviewTask{}, errors.New("async MCP task ended without completing")
		}
		select {
		case <-ctx.Done():
			return reviewTask{}, errors.New("async MCP task did not complete within the retrieval deadline")
		case <-time.After(h.interval):
		}
	}
}

func (h historyCheck) verifyAsyncMCPRecovery(ctx context.Context) error {
	reviewAgent := map[string]string{"namespace": "kagent", "name": "review"}
	dropper := newDroppedAckClient(h.owner)

	var freshPrep prepareReceipt
	if _, err := h.owner.callMCPTool(ctx, "prepare_invoke", map[string]any{
		"agent":   reviewAgent,
		"message": asyncFreshPrompt,
	}, &freshPrep); err != nil {
		return fmt.Errorf("fresh prepare_invoke: %w", err)
	}
	if !strings.HasPrefix(freshPrep.MessageID, "ddm-") || freshPrep.Origin != h.owner.origin ||
		freshPrep.SessionMode != "fresh" || freshPrep.SessionID != "" ||
		freshPrep.Agent.Namespace != "kagent" || freshPrep.Agent.Name != "review" ||
		len(freshPrep.PrincipalFingerprint) != 16 || len(freshPrep.ContentSHA256) != 64 {
		return errors.New("fresh prepare_invoke returned an invalid receipt")
	}

	if err := dropper.invokeExpectDrop(ctx, map[string]any{
		"agent":              reviewAgent,
		"message":            asyncFreshPrompt,
		"message_id":         freshPrep.MessageID,
		"return_immediately": true,
	}); err != nil {
		return fmt.Errorf("fresh dropped-ack invoke_agent: %w", err)
	}

	var freshRecovered asyncTaskReply
	if _, err := h.owner.callMCPTool(ctx, "find_invocation", findInvocationArgs(freshPrep), &freshRecovered); err != nil {
		return fmt.Errorf("fresh find_invocation: %w", err)
	}
	if freshRecovered.Kind != "task" || freshRecovered.SessionID == "" ||
		freshRecovered.ContextID != freshRecovered.SessionID || freshRecovered.TaskID == "" ||
		freshRecovered.MessageID != freshPrep.MessageID {
		return errors.New("fresh find_invocation returned an invalid task handle")
	}
	if freshRecovered.SessionID == h.seed.ContextID || freshRecovered.SessionID == h.control.ContextID {
		return errors.New("fresh async invocation reused an existing session")
	}

	freshRef := taskRef{ID: freshRecovered.TaskID, ContextID: freshRecovered.SessionID}
	freshDone, err := h.awaitCompletedMCP(ctx, freshRef)
	if err != nil {
		return fmt.Errorf("fresh get_task completion: %w", err)
	}
	if !containsUserMessage(freshDone.History, newUserMessage(freshPrep.MessageID, asyncFreshPrompt)) {
		return errors.New("fresh recovered task omitted the prepared user message")
	}
	if text, err := reviewArtifactText(freshDone); err != nil || text != mockReply {
		return errors.New("fresh recovered task did not carry the expected mock artifact")
	}

	var contPrep prepareReceipt
	if _, err := h.owner.callMCPTool(ctx, "prepare_invoke", map[string]any{
		"session_id": freshRef.ContextID,
		"message":    asyncContPrompt,
	}, &contPrep); err != nil {
		return fmt.Errorf("continuation prepare_invoke: %w", err)
	}
	if !strings.HasPrefix(contPrep.MessageID, "ddm-") || contPrep.MessageID == freshPrep.MessageID ||
		contPrep.Origin != h.owner.origin || contPrep.SessionMode != "continue" ||
		contPrep.SessionID != freshRef.ContextID ||
		contPrep.Agent.Namespace != "kagent" || contPrep.Agent.Name != "review" ||
		contPrep.PrincipalFingerprint != freshPrep.PrincipalFingerprint || len(contPrep.ContentSHA256) != 64 {
		return errors.New("continuation prepare_invoke returned an invalid receipt")
	}

	// Single-send contract: never auto-resubmit on outcome_unknown or any failed continuation dispatch.
	if err := dropper.invokeExpectDrop(ctx, map[string]any{
		"session_id":         freshRef.ContextID,
		"message":            asyncContPrompt,
		"message_id":         contPrep.MessageID,
		"return_immediately": true,
	}); err != nil {
		return fmt.Errorf("continuation dropped-ack invoke_agent: %w", err)
	}

	var contRecovered asyncTaskReply
	if _, err := h.owner.callMCPTool(ctx, "find_invocation", findInvocationArgs(contPrep), &contRecovered); err != nil {
		return fmt.Errorf("continuation find_invocation: %w", err)
	}
	if contRecovered.Kind != "task" || contRecovered.SessionID != freshRef.ContextID ||
		contRecovered.ContextID != freshRef.ContextID || contRecovered.TaskID == "" ||
		contRecovered.TaskID == freshRef.ID || contRecovered.MessageID != contPrep.MessageID {
		return errors.New("continuation find_invocation returned an invalid task handle")
	}

	contRef := taskRef{ID: contRecovered.TaskID, ContextID: contRecovered.SessionID}
	contDone, err := h.awaitCompletedMCP(ctx, contRef)
	if err != nil {
		return fmt.Errorf("continuation get_task completion: %w", err)
	}
	if !containsUserMessage(contDone.History, newUserMessage(contPrep.MessageID, asyncContPrompt)) {
		return errors.New("continuation recovered task omitted the prepared user message")
	}
	if text, err := reviewArtifactText(contDone); err != nil || text != mockReply {
		return errors.New("continuation recovered task did not carry the expected mock artifact")
	}

	// Scope substitution: omitting session_id on a continuation receipt must return outcome_unknown.
	scopeSub := findInvocationArgs(contPrep)
	delete(scopeSub, "session_id")
	if err := requireMCPToolErrorCode(ctx, h.owner, "find_invocation", scopeSub, "outcome_unknown"); err != nil {
		return fmt.Errorf("scope substitution: %w", err)
	}

	// Second caller isolation: direct get_task/list_tasks return not_found, find_invocation returns outcome_unknown,
	// and submitting owner's prepared message_id returns invalid_argument.
	if _, err := h.other.readMCP(ctx, contRef); !errors.Is(err, errTaskHidden) {
		return errors.New("other caller get_task did not return not_found")
	}
	if _, err := h.other.listMCPTasks(ctx, contRef.ContextID, 10, "", mcpFullMaxBytes); !errors.Is(err, errTaskHidden) {
		return errors.New("other caller list_tasks did not return not_found")
	}
	if err := requireMCPToolErrorCode(ctx, h.other, "find_invocation", findInvocationArgs(freshPrep), "outcome_unknown"); err != nil {
		return fmt.Errorf("other caller fresh find_invocation: %w", err)
	}
	if err := requireMCPToolErrorCode(ctx, h.other, "find_invocation", findInvocationArgs(contPrep), "outcome_unknown"); err != nil {
		return fmt.Errorf("other caller continuation find_invocation: %w", err)
	}
	if err := requireMCPToolErrorCode(ctx, h.other, "invoke_agent", map[string]any{
		"agent":              reviewAgent,
		"message":            asyncFreshPrompt,
		"message_id":         freshPrep.MessageID,
		"return_immediately": true,
	}, "invalid_argument"); err != nil {
		return fmt.Errorf("other caller submitting owner message_id: %w", err)
	}
	return nil
}

func (h historyCheck) resumeTaskPages(ctx context.Context, ref taskRef, next, maxBytes int) ([]taskTimeline, error) {
	var pages []taskTimeline
	for step := 0; step < maxMCPTaskItemPages; step++ {
		page, err := h.owner.readMCPTaskPage(ctx, ref, next, maxBytes)
		if err != nil {
			return nil, fmt.Errorf("MCP get_task resume from_item=%d: %w", next, err)
		}
		pages = append(pages, page)
		if page.Next == 0 {
			return pages, nil
		}
		next = page.Next
	}
	return nil, errors.New("MCP get_task resumption exceeded its page limit")
}

func timelineMessages(tl taskTimeline) []message {
	var msgs []message
	for _, item := range tl.Items {
		if item.Message != nil {
			msgs = append(msgs, *item.Message)
		}
	}
	return msgs
}

func timelineToTask(tl taskTimeline, ref taskRef) (reviewTask, error) {
	if tl.From != 0 || tl.Truncated || tl.Next != 0 || tl.Total != len(tl.Items) {
		return reviewTask{}, errors.New("MCP task timeline is incomplete")
	}
	t := reviewTask{taskRef: ref}
	t.Status.State = tl.State
	for _, item := range tl.Items {
		if item.Omitted != 0 {
			return reviewTask{}, errors.New("MCP task timeline omitted item bytes")
		}
		if item.Artifact != nil {
			t.Artifacts = append(t.Artifacts, *item.Artifact)
		} else {
			t.History = append(t.History, *item.Message)
		}
	}
	return t, nil
}

// --- In-memory kagent v1.1.0 multi-turn/multi-session stub and unit tests ---

type stubTask struct {
	ref                taskRef
	owner              bool
	state              string
	history            []message
	artifacts          []artifact
	delayPolls         int
	delayed            bool
	createdAt          time.Time
	listDropFirst      bool
	listDropScopedOnly bool
}

type stubSession struct {
	id        string
	owner     bool
	agent     string
	state     string
	createdAt time.Time
}

type historyStub struct {
	t                        *testing.T
	controller               bool
	fault                    string
	ownerToken               string
	allowInitialOwner        bool
	asyncContRejectOnce      bool
	asyncContCreateAndReject bool
	seed                     ownerSeed

	mu                  sync.Mutex
	nextTask            int
	sendCalls           int
	otherPaddedReads    int
	turn2SendAttempts   int
	turn2FirstMsgID     string
	asyncContAttempts   int
	asyncContFirstMsgID string
	asyncContSessionID  string
	omittedReadCount    int
	clock               time.Time
	sessions            map[string]*stubSession
	tasks               map[string]*stubTask
	taskOrder           []string
	omitTaskIDs         map[string]bool
}

func newHistoryStub(t *testing.T, controller bool, fault string) *historyStub {
	t.Helper()
	baseTime := time.Now().UTC().Truncate(time.Second).Add(-30 * time.Second)
	seed := ownerSeed{taskRef: firstTask, MessageID: "seed-msg-0001"}
	reply := mockReply
	ctrlText := "other caller control review"
	ctrlMsg := newUserMessage("control-msg-0001", ctrlText)
	ctrlMsg.TaskID = controlTask.ID
	ctrlMsg.ContextID = controlTask.ContextID
	seedMsg := newUserMessage(seed.MessageID, prompt)
	seedMsg.TaskID = firstTask.ID
	seedMsg.ContextID = firstTask.ContextID
	seedReply := reply
	if fault == "recovered_artifact_mismatch" {
		seedReply = "unexpected-artifact"
	}
	s := &historyStub{
		t:          t,
		controller: controller,
		fault:      fault,
		ownerToken: fixtureOwnerRenewed,
		seed:       seed,
		nextTask:   1,
		clock:      baseTime.Add(10 * time.Second),
		sessions: map[string]*stubSession{
			controlTask.ContextID: {
				id: controlTask.ContextID, owner: false, agent: "kagent/review",
				state: "RUNTIME_STATE_READY", createdAt: baseTime,
			},
			firstTask.ContextID: {
				id: firstTask.ContextID, owner: true, agent: "kagent/review",
				state: "RUNTIME_STATE_READY", createdAt: baseTime.Add(5 * time.Second),
			},
		},
		tasks: map[string]*stubTask{
			controlTask.ID: {
				ref:       controlTask,
				owner:     false,
				state:     completed,
				history:   []message{ctrlMsg},
				artifacts: []artifact{{Parts: []part{{Text: &reply}}}},
				createdAt: baseTime,
			},
			firstTask.ID: {
				ref:       firstTask,
				owner:     true,
				state:     completed,
				history:   []message{seedMsg},
				artifacts: []artifact{{Parts: []part{{Text: &seedReply}}}},
				createdAt: baseTime.Add(5 * time.Second),
			},
		},
		taskOrder: []string{controlTask.ID, firstTask.ID},
	}
	if fault == "list_tasks_drops_earlier_turn" {
		earlier := newUserMessage("earlier-msg-0000", "earlier synthetic turn")
		earlier.TaskID = firstTask.ID
		earlier.ContextID = firstTask.ContextID
		s.tasks[firstTask.ID].history = []message{earlier, seedMsg}
		s.tasks[firstTask.ID].listDropFirst = true
	}
	if fault == "other_control_history_mismatch" {
		earlier := newUserMessage("earlier-ctrl-0000", "earlier control turn")
		earlier.TaskID = controlTask.ID
		earlier.ContextID = controlTask.ContextID
		s.tasks[controlTask.ID].history = []message{earlier, ctrlMsg}
		s.tasks[controlTask.ID].listDropFirst = true
	}
	if fault == "list_tasks_duplicates_seed" {
		dupRef := taskRef{ID: "duplicate-seed-task-id", ContextID: "duplicate-seed-context-id"}
		dupMsg := newUserMessage(seed.MessageID, prompt)
		dupMsg.TaskID = dupRef.ID
		dupMsg.ContextID = dupRef.ContextID
		s.sessions[dupRef.ContextID] = &stubSession{
			id: dupRef.ContextID, owner: true, agent: "kagent/review",
			state: "RUNTIME_STATE_READY", createdAt: baseTime.Add(6 * time.Second),
		}
		s.tasks[dupRef.ID] = &stubTask{
			ref: dupRef, owner: true, state: completed,
			history:   []message{dupMsg},
			artifacts: []artifact{{Parts: []part{{Text: &reply}}}},
			createdAt: baseTime.Add(6 * time.Second),
		}
		s.taskOrder = append(s.taskOrder, dupRef.ID)
	}
	if fault == "sessions_empty_intermediate_ready_page" {
		// Sorts between S1 ("11111111-...") and S0 ("a98978af-..."), filtered out when all_states=false.
		midID := "55555555-4736-43a0-8dfb-d2d61f07da09"
		s.sessions[midID] = &stubSession{
			id: midID, owner: true, agent: "kagent/review",
			state: "RUNTIME_STATE_STOPPED", createdAt: baseTime.Add(7 * time.Second),
		}
	}
	return s
}

func (s *historyStub) RoundTrip(r *http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.controller {
		assert.Equal(s.t, fixtureControllerHost, r.URL.Host)
		assert.Equal(s.t, "http", r.URL.Scheme)
		assert.Empty(s.t, r.Header.Get(runHeader))
	} else {
		assert.Equal(s.t, fixtureHost, r.URL.Host)
		assert.Equal(s.t, "https", r.URL.Scheme)
		assert.Equal(s.t, fixtureRun, r.Header.Get(runHeader))
	}
	auth := r.Header.Get("Authorization")
	owner := auth == "Bearer "+s.ownerToken || (s.allowInitialOwner && auth == "Bearer "+fixtureOwner)
	if !owner {
		assert.Equal(s.t, "Bearer "+fixtureOther, auth)
	}
	assert.Equal(s.t, http.MethodPost, r.Method)
	defer func() { _ = r.Body.Close() }()
	var call fixtureRequest
	if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
		return nil, err
	}
	switch r.URL.Path {
	case reviewerRoute:
		assert.Equal(s.t, "1.0", r.Header.Get("A2A-Version"))
		return s.handleA2A(call, owner)
	case mcpRoute:
		return s.handleMCP(call, owner)
	default:
		return nil, errors.New("unexpected history stub request path")
	}
}

func (s *historyStub) handleA2A(call fixtureRequest, owner bool) (*http.Response, error) {
	switch call.Method {
	case "SendMessage":
		return s.handleSendMessage(call, owner)
	case "GetTask":
		return s.handleGetTask(call, owner)
	case "ListTasks":
		return s.handleListTasks(call, owner)
	default:
		return nil, errors.New("unexpected history stub A2A method")
	}
}

func (s *historyStub) handleSendMessage(call fixtureRequest, owner bool) (*http.Response, error) {
	s.sendCalls++
	var params struct {
		Message       message         `json:"message"`
		Configuration map[string]bool `json:"configuration"`
	}
	if err := json.Unmarshal(call.Params, &params); err != nil {
		return nil, err
	}
	assert.True(s.t, params.Configuration["returnImmediately"])
	text := ""
	if len(params.Message.Parts) > 0 && params.Message.Parts[0].Text != nil {
		text = *params.Message.Parts[0].Text
	}
	ctxID := params.Message.ContextID
	if ctxID == firstTask.ContextID && text == turn2Prompt {
		s.turn2SendAttempts++
		if s.turn2SendAttempts == 1 {
			s.turn2FirstMsgID = params.Message.ID
		} else {
			assert.Equal(s.t, s.turn2FirstMsgID, params.Message.ID, "retry must reuse the exact same messageId")
		}
		if s.fault == "send_not_accepted_retries_once" && s.turn2SendAttempts == 1 {
			return wireResponse(call.ID, "error", map[string]any{
				"code":    -32004,
				"message": "send not accepted",
				"data":    []map[string]any{{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "KAGENT_SEND_NOT_ACCEPTED"}},
			}, false)
		}
		if s.fault == "send_other_error_does_not_retry" {
			return wireResponse(call.ID, "error", map[string]any{
				"code":    -32004,
				"message": "other error",
				"data":    []map[string]any{{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "OTHER_REASON"}},
			}, false)
		}
	}
	if ctxID != "" && text == asyncContPrompt {
		s.asyncContAttempts++
		if s.asyncContAttempts == 1 {
			s.asyncContFirstMsgID = params.Message.ID
			s.asyncContSessionID = ctxID
		}
		if s.asyncContRejectOnce && s.asyncContAttempts == 1 {
			return wireResponse(call.ID, "error", map[string]any{
				"code":    -32004,
				"message": "send not accepted",
				"data":    []map[string]any{{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "KAGENT_SEND_NOT_ACCEPTED"}},
			}, false)
		}
	}
	if ctxID == "" {
		// Give the new in-flight session a UUID that sorts BEFORE S0 ("a98978af-...")
		// while having a LATER created_at, exercising kagent's ORDER BY i.id contract.
		ctxID = fmt.Sprintf("1111111%d-4736-43a0-8dfb-d2d61f07da09", s.nextTask)
		s.clock = s.clock.Add(5 * time.Second)
		created := s.clock
		if s.fault == "sessions_inverted_created_at" {
			created = s.sessions[firstTask.ContextID].createdAt.Add(-time.Second)
		}
		s.sessions[ctxID] = &stubSession{
			id:        ctxID,
			owner:     owner,
			agent:     "kagent/review",
			state:     "RUNTIME_STATE_READY",
			createdAt: created,
		}
	} else {
		sess, ok := s.sessions[ctxID]
		if !ok || sess.owner != owner {
			return s.denyA2A(call.ID)
		}
	}
	s.nextTask++
	taskID := fmt.Sprintf("task-0000-0000-0000-%012d", s.nextTask)
	ref := taskRef{ID: taskID, ContextID: ctxID}
	delayed := strings.Contains(text, "DRYDOCK-MOCK-FAULT delay=")
	state := completed
	var arts []artifact
	reply := mockReply
	if delayed && s.fault != "inflight_already_completed" {
		state = "TASK_STATE_WORKING"
	} else {
		arts = []artifact{{Parts: []part{{Text: &reply}}}}
	}
	s.clock = s.clock.Add(time.Second)
	storedMsg := params.Message
	storedMsg.TaskID = taskID
	storedMsg.ContextID = ctxID
	hist := []message{storedMsg}
	dropFirst := false
	dropScopedOnly := false
	if ctxID == firstTask.ContextID && text == turn2Prompt {
		switch s.fault {
		case "multi_turn_list_tasks_drops_earlier_turn":
			earlier := newUserMessage("earlier-turn2-msg", "earlier synthetic turn 2 context")
			earlier.TaskID = taskID
			earlier.ContextID = ctxID
			hist = []message{earlier, storedMsg}
			dropFirst = true
		case "context_scoped_list_tasks_drops_earlier_turn":
			earlier := newUserMessage("earlier-scoped-turn2-msg", "earlier synthetic scoped turn 2 context")
			earlier.TaskID = taskID
			earlier.ContextID = ctxID
			hist = []message{earlier, storedMsg}
			dropScopedOnly = true
		}
	}
	s.tasks[taskID] = &stubTask{
		ref:                ref,
		owner:              owner,
		state:              state,
		history:            hist,
		artifacts:          arts,
		delayed:            delayed,
		createdAt:          s.clock,
		listDropFirst:      dropFirst,
		listDropScopedOnly: dropScopedOnly,
	}
	s.taskOrder = append(s.taskOrder, taskID)
	if ctxID != "" && text == asyncContPrompt && s.asyncContCreateAndReject && s.asyncContAttempts == 1 {
		if s.omitTaskIDs == nil {
			s.omitTaskIDs = make(map[string]bool)
		}
		s.omitTaskIDs[taskID] = true
		return wireResponse(call.ID, "error", map[string]any{
			"code":    -32004,
			"message": "send not accepted after task creation",
			"data":    []map[string]any{{"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": "KAGENT_SEND_NOT_ACCEPTED"}},
		}, false)
	}
	out := s.buildReviewTask(s.tasks[taskID], nil, false, false)
	return wireResponse(call.ID, "result", map[string]any{"task": out}, false)
}

func (s *historyStub) handleGetTask(call fixtureRequest, owner bool) (*http.Response, error) {
	var params struct {
		ID            string `json:"id"`
		HistoryLength *int   `json:"historyLength"`
	}
	if err := json.Unmarshal(call.Params, &params); err != nil {
		return nil, err
	}
	task, ok := s.tasks[params.ID]
	if !ok {
		return s.denyA2A(call.ID)
	}
	leakInFlight := !owner && task.delayed && task.state != completed && s.fault == "inflight_other_not_denied_a2a"
	if task.owner != owner && !leakInFlight {
		return s.denyA2A(call.ID)
	}
	if owner && task.delayed && task.state != completed {
		task.delayPolls++
		if task.delayPolls >= 2 {
			task.state = completed
			reply := mockReply
			task.artifacts = []artifact{{Parts: []part{{Text: &reply}}}}
		}
	}
	return wireResponse(call.ID, "result", s.buildReviewTask(task, params.HistoryLength, false, false), false)
}

func (s *historyStub) handleListTasks(call fixtureRequest, owner bool) (*http.Response, error) {
	var params struct {
		ContextID     string `json:"contextId"`
		PageSize      int    `json:"pageSize"`
		PageToken     string `json:"pageToken"`
		HistoryLength *int   `json:"historyLength"`
	}
	if err := json.Unmarshal(call.Params, &params); err != nil {
		return nil, err
	}
	if params.PageSize <= 0 {
		params.PageSize = 50
	}
	if params.ContextID != "" {
		sess, ok := s.sessions[params.ContextID]
		if !ok || sess.owner != owner {
			return s.denyA2A(call.ID)
		}
	}
	var matching []*stubTask
	for _, id := range s.taskOrder {
		task := s.tasks[id]
		if params.ContextID != "" && task.ref.ContextID != params.ContextID {
			continue
		}
		if task.owner != owner {
			if !owner && params.ContextID == "" && task.ref == firstTask && s.fault == "other_list_tasks_leaks_owner" {
				matching = append(matching, task)
			}
			continue
		}
		if owner && params.ContextID == "" && task.ref == firstTask && s.fault == "list_tasks_hides_seed" {
			dummy := *task
			dummy.ref = taskRef{ID: "unrelated-owner-task", ContextID: "unrelated-owner-ctx"}
			dummy.history = []message{newUserMessage("other-msg", "other prompt")}
			matching = append(matching, &dummy)
			continue
		}
		matching = append(matching, task)
	}
	offset := 0
	if params.PageToken != "" {
		n, err := strconv.Atoi(params.PageToken)
		if err != nil || n < 0 || n > len(matching) {
			return nil, errors.New("invalid stub ListTasks pageToken")
		}
		offset = n
	}
	end := min(offset+params.PageSize, len(matching))
	items := make([]reviewTask, 0, end-offset)
	scoped := params.ContextID != ""
	for _, task := range matching[offset:end] {
		items = append(items, s.buildReviewTask(task, params.HistoryLength, true, scoped))
	}
	next := ""
	if end < len(matching) {
		next = strconv.Itoa(end)
	}
	return wireResponse(call.ID, "result", taskPage{
		Tasks:         items,
		TotalSize:     len(matching),
		PageSize:      params.PageSize,
		NextPageToken: &next,
	}, false)
}

func (s *historyStub) buildReviewTask(task *stubTask, historyLength *int, forList, scoped bool) reviewTask {
	out := reviewTask{taskRef: task.ref}
	out.Status.State = task.state
	hist := slices.Clone(task.history)
	if forList && len(hist) > 1 && (task.listDropFirst || (scoped && task.listDropScopedOnly)) {
		hist = hist[1:]
	}
	if forList && task.ref == firstTask && s.fault == "list_tasks_flips_message_task_id" && len(hist) > 0 {
		hist[0].TaskID = "wrong-task-id"
	}
	if task.ref == firstTask && s.fault == "task_flips_message_context_id" && len(hist) > 0 {
		hist[0].ContextID = "wrong-context-id"
	}
	if historyLength != nil {
		if *historyLength == 0 {
			hist = nil
		} else if len(hist) > *historyLength {
			hist = hist[len(hist)-*historyLength:]
		}
	}
	out.History = hist
	out.Artifacts = slices.Clone(task.artifacts)
	return out
}

func (s *historyStub) denyA2A(id json.RawMessage) (*http.Response, error) {
	return wireResponse(id, "error", map[string]any{
		"code": -32001, "message": "task not found", "data": json.RawMessage(a2aTaskNotFoundData),
	}, false)
}

func (s *historyStub) handleMCP(call fixtureRequest, owner bool) (*http.Response, error) {
	switch call.Method {
	case "server/discover":
		if s.controller {
			return wireResponse(call.ID, "error", map[string]any{"code": -32601, "message": "Method not found"}, false)
		}
		return wireResponse(call.ID, "result", map[string]any{
			"supportedVersions": []string{"2026-07-28"}, "capabilities": map[string]any{"tools": map[string]any{}},
		}, false)
	case "initialize":
		assert.True(s.t, s.controller)
		return wireResponse(call.ID, "result", map[string]any{
			"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": "kagent", "version": "v1.0.1"},
		}, true)
	case "notifications/initialized":
		return fixtureResponse(http.StatusAccepted, "", ""), nil
	case "tools/call":
		return s.handleMCPTool(call, owner)
	default:
		return nil, errors.New("unexpected history stub MCP method")
	}
}

func (s *historyStub) handleMCPTool(call fixtureRequest, owner bool) (*http.Response, error) {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(call.Params, &params); err != nil {
		return nil, err
	}
	switch params.Name {
	case "get_session":
		return s.handleMCPGetSession(call.ID, params.Arguments, owner)
	case "list_sessions":
		return s.handleMCPListSessions(call.ID, params.Arguments, owner)
	case "list_tasks":
		return s.handleMCPListTasks(call.ID, params.Arguments, owner)
	case "get_task":
		return s.handleMCPGetTask(call.ID, params.Arguments, owner)
	default:
		return nil, errors.New("unexpected history stub MCP tool")
	}
}

func (s *historyStub) handleMCPGetSession(id, rawArgs json.RawMessage, owner bool) (*http.Response, error) {
	var args struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, err
	}
	sess, ok := s.sessions[args.SessionID]
	if !ok {
		return mcpDenial(id, "not_found", "Session not found")
	}
	allowLeak := !owner && (s.fault == "inflight_other_not_denied_list_tasks" ||
		s.fault == "inflight_other_not_denied_get_task" ||
		s.fault == "mcp_list_tasks_other_not_denied" ||
		s.fault == "mcp_get_task_other_not_denied")
	if sess.owner != owner && !allowLeak {
		return mcpDenial(id, "not_found", "Session not found")
	}
	return wireResponse(id, "result", map[string]any{
		"structuredContent": map[string]any{"session": map[string]string{"id": sess.id, "agent": sess.agent}},
	}, true)
}

func (s *historyStub) handleMCPListSessions(id, rawArgs json.RawMessage, owner bool) (*http.Response, error) {
	var args struct {
		Agent struct {
			Namespace string `json:"namespace"`
			Name      string `json:"name"`
		} `json:"agent"`
		PageSize  int    `json:"page_size"`
		PageToken string `json:"page_token"`
		AllStates bool   `json:"all_states"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, err
	}
	if args.PageSize <= 0 {
		args.PageSize = 50
	}
	wantAgent := args.Agent.Namespace + "/" + args.Agent.Name
	var rows []*stubSession
	for _, sess := range s.sessions {
		if sess.agent != wantAgent {
			continue
		}
		if sess.owner != owner {
			if !owner && sess.id == firstTask.ContextID && s.fault == "sessions_leak_to_other" {
				rows = append(rows, sess)
			}
			if owner && args.PageSize == 1 && sess.id == controlTask.ContextID && s.fault == "sessions_owner_discloses_control" {
				rows = append(rows, sess)
			}
			continue
		}
		if !owner && sess.id == controlTask.ContextID && s.fault == "sessions_other_omits_control" {
			continue
		}
		if s.fault == "inflight_missing_from_sessions" && s.hasInFlightTask(sess.id) {
			continue
		}
		rows = append(rows, sess)
	}
	slices.SortFunc(rows, func(a, b *stubSession) int {
		if s.fault == "sessions_out_of_order" {
			return strings.Compare(b.id, a.id)
		}
		return strings.Compare(a.id, b.id)
	})

	offset := 0
	if args.PageToken != "" {
		n, err := strconv.Atoi(args.PageToken)
		if err != nil || n < 0 || n > len(rows) {
			return nil, errors.New("invalid stub list_sessions page_token")
		}
		offset = n
	}
	end := min(offset+args.PageSize, len(rows))
	next := ""
	if end < len(rows) {
		next = strconv.Itoa(end)
	}
	if owner && args.PageSize == 1 && s.fault == "sessions_duplicate_across_pages" && offset > 0 && len(rows) > 0 {
		end = offset + 1
		rows = append([]*stubSession{rows[0]}, rows...)
	}
	if owner && args.PageSize == 1 && s.fault == "sessions_repeated_token" && len(rows) > 1 {
		next = "1"
	}

	out := make([]sessionSummary, 0, end-offset)
	for _, sess := range rows[offset:end] {
		// Mirror kagent v1.1.0: filter non-READY states in Go after SQL LIMIT.
		if !args.AllStates && sess.state != "RUNTIME_STATE_READY" {
			continue
		}
		if !args.AllStates && owner && sess.id == firstTask.ContextID && s.fault == "sessions_ready_omits_ready_session" {
			continue
		}
		created := sess.createdAt.Format(time.RFC3339)
		if sess.id == firstTask.ContextID {
			switch s.fault {
			case "sessions_missing_created_at":
				created = ""
			case "sessions_invalid_created_at":
				created = "not-a-timestamp"
			}
		}
		shortID := sess.id
		if len(shortID) > 8 {
			shortID = shortID[:8]
		}
		out = append(out, sessionSummary{
			ID:        sess.id,
			Agent:     sess.agent,
			Name:      "session-" + shortID,
			State:     sess.state,
			CreatedAt: created,
			UpdatedAt: sess.createdAt.Format(time.RFC3339),
		})
	}
	return wireResponse(id, "result", map[string]any{
		"structuredContent": sessionListPage{Sessions: out, NextPageToken: next},
	}, true)
}

func (s *historyStub) hasInFlightTask(sessionID string) bool {
	for _, task := range s.tasks {
		if task.ref.ContextID == sessionID && isInFlightState(task.state) {
			return true
		}
	}
	return false
}

func (s *historyStub) handleMCPListTasks(id, rawArgs json.RawMessage, owner bool) (*http.Response, error) {
	var args struct {
		SessionID string `json:"session_id"`
		PageSize  int    `json:"page_size"`
		PageToken string `json:"page_token"`
		MaxBytes  int    `json:"max_bytes"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, err
	}
	sess, ok := s.sessions[args.SessionID]
	if !ok {
		return mcpDenial(id, "not_found", "session or task not found")
	}
	allowLeak := !owner && ((s.hasInFlightTask(args.SessionID) && s.fault == "inflight_other_not_denied_list_tasks") ||
		(args.SessionID == firstTask.ContextID && s.fault == "mcp_list_tasks_other_not_denied"))
	if sess.owner != owner && !allowLeak {
		return mcpDenial(id, "not_found", "session or task not found")
	}
	if args.PageSize <= 0 {
		args.PageSize = 50
	}
	if args.MaxBytes <= 0 {
		args.MaxBytes = mcpFullMaxBytes
	}
	// Mirror kagent v1.1.0 minTaskShare = 256 budget formula.
	const listEnvelope = 128
	budget := args.MaxBytes - listEnvelope - len(clippedTasksHint) - mcpListBudgetSlack
	if budget/args.PageSize < kagentMinTaskShare {
		return mcpDenial(id, "invalid_argument", "max_bytes too small for page_size")
	}
	var sessionTasks []*stubTask
	for _, tid := range s.taskOrder {
		task := s.tasks[tid]
		if task.ref.ContextID != args.SessionID {
			continue
		}
		if s.fault == "inflight_missing_from_tasks" && isInFlightState(task.state) {
			continue
		}
		sessionTasks = append(sessionTasks, task)
	}
	if s.fault == "mcp_list_tasks_wrong_order" && args.SessionID == firstTask.ContextID && args.PageSize == 1 {
		slices.Reverse(sessionTasks)
	}
	if s.fault == "mcp_list_tasks_clipped_wrong_order" && args.SessionID == firstTask.ContextID && args.MaxBytes == mcpSmallMaxBytes {
		slices.Reverse(sessionTasks)
	}
	offset := 0
	if args.PageToken != "" {
		n, err := strconv.Atoi(args.PageToken)
		if err != nil || n < 0 || n > len(sessionTasks) {
			return nil, errors.New("invalid stub list_tasks page_token")
		}
		offset = n
	}
	end := min(offset+args.PageSize, len(sessionTasks))
	next := ""
	if end < len(sessionTasks) {
		next = strconv.Itoa(end)
	}

	perTaskShare := max(kagentMinTaskShare, budget/args.PageSize)
	truncated := s.fault == "mcp_list_tasks_full_budget_truncated" && args.MaxBytes == mcpFullMaxBytes && args.SessionID == firstTask.ContextID
	turns := make([]mcpTurn, 0, end-offset)
	for _, task := range sessionTasks[offset:end] {
		userText := ""
		for _, msg := range task.history {
			if msg.Role == "ROLE_USER" && len(msg.Parts) > 0 && msg.Parts[0].Text != nil {
				userText = *msg.Parts[0].Text
				break
			}
		}
		if isInFlightState(task.state) && s.fault == "inflight_user_text_mismatch" {
			userText = "mismatched in-flight user text"
		}
		replyText := ""
		if len(task.artifacts) > 0 && len(task.artifacts[0].Parts) > 0 && task.artifacts[0].Parts[0].Text != nil {
			replyText = *task.artifacts[0].Parts[0].Text
		}
		clipped := false
		if len(userText) > perTaskShare {
			if s.fault != "mcp_list_tasks_clipped_not_shorter" {
				userText = userText[:perTaskShare]
			}
			clipped = true
			truncated = true
		}
		if args.MaxBytes == mcpSmallMaxBytes {
			if s.fault == "mcp_list_tasks_no_truncated" {
				truncated = false
			}
			if s.fault == "mcp_list_tasks_no_clipped" {
				clipped = false
			}
		}
		turns = append(turns, mcpTurn{
			TaskID:    task.ref.ID,
			State:     task.state,
			Timestamp: task.createdAt.Format(time.RFC3339),
			User:      userText,
			Reply:     replyText,
			Artifacts: len(task.artifacts),
			Clipped:   clipped,
		})
	}
	hint := ""
	if truncated {
		hint = clippedTasksHint
		if s.fault == "mcp_list_tasks_clipped_exceeds_budget" && args.MaxBytes == mcpSmallMaxBytes {
			hint = strings.Repeat("x", mcpSmallMaxBytes)
		}
	}
	totalSize := len(sessionTasks)
	if s.fault == "mcp_list_tasks_wrong_total" && args.SessionID == firstTask.ContextID {
		totalSize++
	}
	return wireResponse(id, "result", map[string]any{
		"structuredContent": mcpTaskListPage{
			SessionID:     args.SessionID,
			TotalSize:     totalSize,
			NextPageToken: next,
			Truncated:     truncated,
			Hint:          hint,
			Tasks:         turns,
		},
	}, true)
}

func (s *historyStub) handleMCPGetTask(id, rawArgs json.RawMessage, owner bool) (*http.Response, error) {
	var args struct {
		SessionID string `json:"session_id"`
		TaskID    string `json:"task_id"`
		FromItem  int    `json:"from_item"`
		MaxBytes  int    `json:"max_bytes"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return nil, err
	}
	task, ok := s.tasks[args.TaskID]
	if !ok || task.ref.ContextID != args.SessionID {
		return mcpDenial(id, "not_found", "session or task not found")
	}
	isPadded := len(task.history) > 0 && len(task.history[0].Parts) > 0 &&
		task.history[0].Parts[0].Text != nil && len(*task.history[0].Parts[0].Text) > mcpSmallMaxBytes
	leakPadded := false
	if !owner && isPadded && s.fault == "mcp_get_task_other_not_denied" {
		s.otherPaddedReads++
		leakPadded = s.otherPaddedReads >= 2
	}
	allowLeak := !owner && ((isInFlightState(task.state) && s.fault == "inflight_other_not_denied_get_task") || leakPadded)
	if task.owner != owner && !allowLeak {
		if task.delayed && isInFlightState(task.state) && s.fault == "in_flight_completes_during_foreign_probes" {
			task.state = completed
			reply := mockReply
			task.artifacts = []artifact{{Parts: []part{{Text: &reply}}}}
		}
		return mcpDenial(id, "not_found", "session or task not found")
	}
	if args.MaxBytes <= 0 {
		args.MaxBytes = mcpFullMaxBytes
	}

	type rawItem struct {
		msg *message
		art *artifact
	}
	var all []rawItem
	for i := range task.history {
		if isInFlightState(task.state) && s.fault == "inflight_missing_user_message" {
			continue
		}
		m := task.history[i]
		if s.fault == "mcp_get_task_missing_user" && args.FromItem == 0 && args.MaxBytes == mcpFullMaxBytes && isPadded {
			wrong := "unexpected user message"
			m.Parts = []part{{Text: &wrong}}
		}
		all = append(all, rawItem{msg: &m})
	}
	for i := range task.artifacts {
		a := task.artifacts[i]
		if isPadded && args.FromItem == 1 && s.fault == "mcp_get_task_from_one_mismatch" {
			altered := "altered-from-one-artifact"
			a = artifact{Parts: []part{{Text: &altered}}}
		}
		if isPadded && s.fault == "mcp_get_task_a2a_mismatch_padded" {
			altered := "mismatched-mcp-artifact"
			a = artifact{Parts: []part{{Text: &altered}}}
		}
		all = append(all, rawItem{art: &a})
	}
	total := len(all)
	from := args.FromItem
	if from > total {
		from = total
	}
	budget := max(512, args.MaxBytes-447)
	used := 0
	truncated := false
	nextItem := 0
	outItems := make([]map[string]any, 0, total-from)
	for idx := from; idx < total; idx++ {
		if s.omitTaskIDs[args.TaskID] && idx == 0 {
			s.omittedReadCount++
			truncated = true
			outItems = append(outItems, map[string]any{"index": idx, "omitted_bytes": 1024})
			continue
		}
		var itemObj map[string]any
		if all[idx].msg != nil {
			itemObj = map[string]any{"index": idx, "message": all[idx].msg}
		} else {
			itemObj = map[string]any{"index": idx, "artifact": all[idx].art}
		}
		encoded, err := json.Marshal(itemObj)
		if err != nil {
			return nil, err
		}
		if len(outItems) == 0 && len(encoded) > budget {
			truncated = true
			outItems = append(outItems, map[string]any{"index": idx, "omitted_bytes": len(encoded)})
			if (s.fault == "mcp_get_task_resumes_next_item" || s.fault == "mcp_get_task_stalled_next_item") && idx+1 < total {
				nextItem = idx + 1
				break
			}
			continue
		}
		if used+len(encoded) > budget {
			truncated = true
			nextItem = idx
			break
		}
		used += len(encoded)
		outItems = append(outItems, itemObj)
	}
	if args.MaxBytes == mcpSmallMaxBytes && s.fault == "mcp_get_task_no_truncated" {
		truncated = false
	}
	if args.FromItem == 1 && s.fault == "mcp_get_task_wrong_from_index" && len(outItems) > 0 {
		outItems[0]["index"] = 0
	}
	if args.FromItem == 1 && args.MaxBytes == mcpSmallMaxBytes && s.fault == "mcp_get_task_stalled_next_item" {
		nextItem = 1
	}
	return wireResponse(id, "result", map[string]any{
		"structuredContent": map[string]any{
			"session_id":  task.ref.ContextID,
			"task_id":     task.ref.ID,
			"state":       task.state,
			"timestamp":   task.createdAt.Format(time.RFC3339),
			"total_items": total,
			"from_item":   from,
			"next_item":   nextItem,
			"truncated":   truncated,
			"items":       outItems,
		},
	}, true)
}

func makeHistoryCheck(t *testing.T, rt http.RoundTripper, seed ownerSeed) historyCheck {
	t.Helper()
	seedPath := filepath.Join(t.TempDir(), "owner.json")
	require.NoError(t, writeOwnerSeed(seedPath, seed))
	lookup := func(key string) string {
		switch key {
		case "DRYDOCK_GATEWAY_REVIEW":
			return mockMode
		case "DRYDOCK_GATEWAY_CI_MOCK":
			return "true"
		case "DRYDOCK_GATEWAY_TOKEN":
			return fixtureOwnerRenewed
		case "DRYDOCK_GATEWAY_CI_OWNER_REF_PATH":
			return seedPath
		default:
			return fixtureEnv(key)
		}
	}
	cfg, err := loadHistoryCheck(lookup, rt, fixtureRun)
	require.NoError(t, err)
	cfg.interval = 0
	cfg.retryDelay = 0
	return cfg
}

func TestHistoryCompletenessFixture(t *testing.T) {
	for _, tc := range []struct {
		name              string
		fault             string
		wantErr           string
		wantTurn2Attempts int
	}{
		{name: "complete happy path", wantTurn2Attempts: 1},
		{name: "ready session listing handles empty intermediate page", fault: "sessions_empty_intermediate_ready_page", wantTurn2Attempts: 1},
		{name: "get_task resumes next_item pages at 4096 bytes", fault: "mcp_get_task_resumes_next_item", wantTurn2Attempts: 1},
		{name: "KAGENT_SEND_NOT_ACCEPTED retries once with identical messageId", fault: "send_not_accepted_retries_once", wantTurn2Attempts: 2},
		{name: "other SendMessage error does not retry", fault: "send_other_error_does_not_retry", wantErr: "turn 2 SendMessage", wantTurn2Attempts: 1},
		{name: "ListTasks silently drops earlier turn while leaving later valid user turn", fault: "list_tasks_drops_earlier_turn", wantErr: "did not match GetTask history"},
		{name: "ListTasks flips message taskId on listed task", fault: "list_tasks_flips_message_task_id", wantErr: "mismatched taskId or contextId"},
		{name: "task flips message contextId on both ListTasks and GetTask", fault: "task_flips_message_context_id", wantErr: "mismatched taskId or contextId"},
		{name: "recovered task artifact mismatch", fault: "recovered_artifact_mismatch", wantErr: "expected mock artifact"},
		{name: "multi-turn unscoped ListTasks silently drops earlier turn while leaving later valid user turn", fault: "multi_turn_list_tasks_drops_earlier_turn", wantErr: "unscoped ListTasks history differed from GetTask history"},
		{name: "context-scoped ListTasks silently drops earlier turn while leaving later valid user turn", fault: "context_scoped_list_tasks_drops_earlier_turn", wantErr: "context-scoped ListTasks history differed from GetTask history"},
		{name: "other caller control task history mismatch", fault: "other_control_history_mismatch", wantErr: "other caller's ListTasks history differed from GetTask history"},
		{name: "ListTasks hides ownerSeed messageId", fault: "list_tasks_hides_seed", wantErr: "did not uniquely match"},
		{name: "ListTasks duplicates ownerSeed match across tasks", fault: "list_tasks_duplicates_seed", wantErr: "did not uniquely match"},
		{name: "other sees owner task in unscoped ListTasks", fault: "other_list_tasks_leaks_owner", wantErr: "disclosed an owner task"},
		{name: "in-flight task already completed before MCP check", fault: "inflight_already_completed", wantErr: "not in a non-terminal state"},
		{name: "in-flight session missing from list_sessions", fault: "inflight_missing_from_sessions", wantErr: "not visible in MCP list_sessions"},
		{name: "in-flight task missing from list_tasks", fault: "inflight_missing_from_tasks", wantErr: "not visible in MCP list_tasks"},
		{name: "in-flight list_tasks user text mismatch", fault: "inflight_user_text_mismatch", wantErr: "did not match the submitted prompt"},
		{name: "in-flight task missing original user message in get_task", fault: "inflight_missing_user_message", wantErr: "omitted the original user message"},
		{name: "other not denied on in-flight A2A GetTask", fault: "inflight_other_not_denied_a2a", wantErr: "A2A did not deny another caller reading an in-flight task"},
		{name: "other not denied on in-flight MCP list_tasks", fault: "inflight_other_not_denied_list_tasks", wantErr: "MCP list_tasks did not deny another caller on an in-flight session"},
		{name: "other not denied on in-flight MCP get_task", fault: "inflight_other_not_denied_get_task", wantErr: "MCP get_task did not deny another caller on an in-flight task"},
		{name: "in-flight task completes during cross-subject probes", fault: "in_flight_completes_during_foreign_probes", wantErr: "completed before the cross-subject probes finished"},
		{name: "list_sessions missing created_at", fault: "sessions_missing_created_at", wantErr: "omitted created_at"},
		{name: "list_sessions invalid RFC3339 timestamp", fault: "sessions_invalid_created_at", wantErr: "non-RFC3339 created_at"},
		{name: "list_sessions inverted created_at order", fault: "sessions_inverted_created_at", wantErr: "second session created_at preceded first session created_at"},
		{name: "list_sessions out-of-order session IDs", fault: "sessions_out_of_order", wantErr: "ascending ID order"},
		{name: "list_sessions duplicate session across pages", fault: "sessions_duplicate_across_pages", wantErr: "invalid or duplicate session ID"},
		{name: "list_sessions repeated next_page_token", fault: "sessions_repeated_token", wantErr: "invalid or repeated next_page_token"},
		{name: "list_sessions all_states=false omits READY session", fault: "sessions_ready_omits_ready_session", wantErr: "did not match the exact RUNTIME_STATE_READY sessions"},
		{name: "list_sessions owner discloses control session", fault: "sessions_owner_discloses_control", wantErr: "disclosed another caller's session"},
		{name: "list_sessions other omits control session", fault: "sessions_other_omits_control", wantErr: "omitted its control session"},
		{name: "list_sessions leaks owner session to other", fault: "sessions_leak_to_other", wantErr: "disclosed an owner session"},
		{name: "list_tasks full-budget page marked truncated", fault: "mcp_list_tasks_full_budget_truncated", wantErr: "incomplete or truncated full-budget page"},
		{name: "list_tasks omits truncated flag at 4096 bytes", fault: "mcp_list_tasks_no_truncated", wantErr: "did not report truncation"},
		{name: "list_tasks omits clipped flag on 6 KiB turn", fault: "mcp_list_tasks_no_clipped", wantErr: "did not clip the 6 KiB turn"},
		{name: "list_tasks sets clipped without shortening 6 KiB turn", fault: "mcp_list_tasks_clipped_not_shorter", wantErr: "did not clip the 6 KiB turn"},
		{name: "list_tasks clipped response exceeds max_bytes budget slack", fault: "mcp_list_tasks_clipped_exceeds_budget", wantErr: "exceeded its max_bytes budget slack"},
		{name: "list_tasks clipped page changes turn order", fault: "mcp_list_tasks_clipped_wrong_order", wantErr: "changed turn 1 ordering"},
		{name: "list_tasks wrong turn order", fault: "mcp_list_tasks_wrong_order", wantErr: "oldest-first order"},
		{name: "list_tasks wrong total_size", fault: "mcp_list_tasks_wrong_total", wantErr: "before returning total_size tasks"},
		{name: "list_tasks fails to deny other caller", fault: "mcp_list_tasks_other_not_denied", wantErr: "MCP list_tasks did not deny another caller on the multi-turn session"},
		{name: "get_task omits truncated flag at 4096 bytes", fault: "mcp_get_task_no_truncated", wantErr: "without setting truncated"},
		{name: "get_task wrong from_item index", fault: "mcp_get_task_wrong_from_index", wantErr: "non-sequential item indices"},
		{name: "get_task from_item=1 suffix disagrees with full timeline", fault: "mcp_get_task_from_one_mismatch", wantErr: "exact suffix of the full timeline"},
		{name: "get_task full timeline disagrees with A2A on 6 KiB turn", fault: "mcp_get_task_a2a_mismatch_padded", wantErr: "did not preserve the 6 KiB user message and mock artifact"},
		{name: "get_task missing original user message", fault: "mcp_get_task_missing_user", wantErr: "did not preserve the 6 KiB user message"},
		{name: "get_task next_item fails to advance", fault: "mcp_get_task_stalled_next_item", wantErr: "invalid next_item cursor"},
		{name: "get_task fails to deny other caller", fault: "mcp_get_task_other_not_denied", wantErr: "MCP get_task did not deny another caller on the 6 KiB task"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newHistoryStub(t, false, tc.fault)
			cfg := makeHistoryCheck(t, stub, stub.seed)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			err := cfg.verify(ctx)
			if tc.wantTurn2Attempts > 0 {
				stub.mu.Lock()
				attempts := stub.turn2SendAttempts
				stub.mu.Unlock()
				assert.Equal(t, tc.wantTurn2Attempts, attempts)
			}
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestHistoryCompletenessThroughFilter(t *testing.T) {
	const (
		ownerSubject = "system:serviceaccount:kagent:review-owner"
		otherSubject = "system:serviceaccount:kagent:review-other"
	)
	controller := newHistoryStub(t, true, "")
	filter, err := orchestration.New(orchestration.Config{
		Hostname:   "localhost",
		PublicPort: 18443,
		Audience:   orchestration.Audience,
		Subjects:   []string{ownerSubject, otherSubject},
		Agents:     []string{"review", "sample", "triage"},
	}, func(_ context.Context, bearer, aud string) (orchestration.Identity, error) {
		assert.Equal(t, orchestration.Audience, aud)
		var identity orchestration.Identity
		switch bearer {
		case fixtureOwner, fixtureOwnerRenewed:
			identity.User.Username, identity.User.UID = ownerSubject, "a"
		case fixtureOther:
			identity.User.Username, identity.User.UID = otherSubject, "b"
		default:
			return identity, nil
		}
		identity.Authenticated, identity.Audiences = true, []string{aud}
		return identity, nil
	}, "http://"+fixtureControllerHost, &http.Client{Transport: controller})
	require.NoError(t, err)

	edge := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		assert.Equal(t, fixtureRun, req.Header.Get(runHeader))
		rec := httptest.NewRecorder()
		rec.Header().Set(edgeHeader, "agentgateway")
		filter.ServeHTTP(rec, req)
		return rec.Result(), nil
	})

	cfg := makeHistoryCheck(t, edge, controller.seed)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, cfg.verify(ctx))
	t.Run("async MCP recovery and two-caller isolation", func(t *testing.T) {
		controller.mu.Lock()
		beforeSends := controller.sendCalls
		controller.mu.Unlock()
		require.NoError(t, cfg.verifyAsyncMCPRecovery(ctx))
		controller.mu.Lock()
		afterSends := controller.sendCalls
		controller.mu.Unlock()
		assert.Equal(t, beforeSends+2, afterSends, "async MCP recovery must dispatch exactly 1 fresh and 1 continuation SendMessage")
	})

	newThroughFilterCheck := func(t *testing.T, configure func(*historyStub)) (*historyStub, historyCheck) {
		t.Helper()
		ctrl := newHistoryStub(t, true, "")
		if configure != nil {
			configure(ctrl)
		}
		flt, err := orchestration.New(orchestration.Config{
			Hostname:   "localhost",
			PublicPort: 18443,
			Audience:   orchestration.Audience,
			Subjects:   []string{ownerSubject, otherSubject},
			Agents:     []string{"review", "sample", "triage"},
		}, func(_ context.Context, bearer, aud string) (orchestration.Identity, error) {
			assert.Equal(t, orchestration.Audience, aud)
			var identity orchestration.Identity
			switch bearer {
			case fixtureOwner, fixtureOwnerRenewed:
				identity.User.Username, identity.User.UID = ownerSubject, "a"
			case fixtureOther:
				identity.User.Username, identity.User.UID = otherSubject, "b"
			default:
				return identity, nil
			}
			identity.Authenticated, identity.Audiences = true, []string{aud}
			return identity, nil
		}, "http://"+fixtureControllerHost, &http.Client{Transport: ctrl})
		require.NoError(t, err)
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			assert.Equal(t, fixtureRun, req.Header.Get(runHeader))
			rec := httptest.NewRecorder()
			rec.Header().Set(edgeHeader, "agentgateway")
			flt.ServeHTTP(rec, req)
			return rec.Result(), nil
		})
		return ctrl, makeHistoryCheck(t, rt, ctrl.seed)
	}

	t.Run("async MCP continuation refuses automatic resubmit on outcome_unknown when no task exists", func(t *testing.T) {
		ctrl, check := newThroughFilterCheck(t, func(s *historyStub) {
			s.asyncContRejectOnce = true
		})
		retryCtx, retryCancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer retryCancel()
		err := check.verifyAsyncMCPRecovery(retryCtx)
		require.ErrorIs(t, err, errAsyncOutcomeUnknown)
		ctrl.mu.Lock()
		attempts := ctrl.asyncContAttempts
		sends := ctrl.sendCalls
		ctrl.mu.Unlock()
		assert.Equal(t, 1, attempts, "outcome_unknown must never automatically resubmit continuation invoke_agent")
		assert.Equal(t, 2, sends, "must dispatch only 1 fresh send and 1 continuation attempt")
	})

	t.Run("async MCP continuation refuses automatic resubmit on outcome_unknown when accepted task history is obscured", func(t *testing.T) {
		ctrl, check := newThroughFilterCheck(t, func(s *historyStub) {
			s.asyncContCreateAndReject = true
		})
		retryCtx, retryCancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer retryCancel()
		err := check.verifyAsyncMCPRecovery(retryCtx)
		require.ErrorIs(t, err, errAsyncOutcomeUnknown)
		ctrl.mu.Lock()
		attempts := ctrl.asyncContAttempts
		sends := ctrl.sendCalls
		contMsgID := ctrl.asyncContFirstMsgID
		contSessionID := ctrl.asyncContSessionID
		ctrl.mu.Unlock()
		assert.Equal(t, 1, attempts, "must not automatically resubmit when an accepted task has obscured history")
		assert.Equal(t, 2, sends, "must dispatch only 1 fresh send and 1 continuation attempt")
		require.NotEmpty(t, contMsgID)
		require.NotEmpty(t, contSessionID)

		var helperPrep prepareReceipt
		_, err = check.owner.callMCPTool(retryCtx, "prepare_invoke", map[string]any{
			"session_id": contSessionID,
			"message":    asyncContPrompt,
		}, &helperPrep)
		require.NoError(t, err)
		ctrl.mu.Lock()
		assert.Equal(t, 2, ctrl.sendCalls, "read-only prepare_invoke must not dispatch SendMessage")
		ctrl.mu.Unlock()

		require.NoError(t, requireMCPToolErrorCode(retryCtx, check.owner, "find_invocation", map[string]any{
			"message_id":                     contMsgID,
			"agent":                          map[string]string{"namespace": helperPrep.Agent.Namespace, "name": helperPrep.Agent.Name},
			"session_id":                     contSessionID,
			"expected_principal_fingerprint": helperPrep.PrincipalFingerprint,
			"expected_content_sha256":        helperPrep.ContentSHA256,
		}, "outcome_unknown"))
		ctrl.mu.Lock()
		omittedReads := ctrl.omittedReadCount
		finalSends := ctrl.sendCalls
		ctrl.mu.Unlock()
		assert.Positive(t, omittedReads, "find_invocation must exercise the obscured get_task timeline on the accepted continuation task")
		assert.Equal(t, 2, finalSends, "find_invocation must not dispatch SendMessage")
	})
}

func TestOwnerSeedAndLoaderValidation(t *testing.T) {
	t.Run("write and read roundtrip", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "owner.json")
		want := ownerSeed{taskRef: firstTask, MessageID: "msg-123"}
		require.NoError(t, writeOwnerSeed(path, want))
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		got, err := readOwnerSeed(path)
		require.NoError(t, err)
		assert.Equal(t, want, got)
		// O_EXCL must refuse overwriting an existing handoff file.
		require.Error(t, writeOwnerSeed(path, want))
	})

	t.Run("readOwnerSeed rejects symlink and directory", func(t *testing.T) {
		dir := t.TempDir()
		realPath := filepath.Join(dir, "real.json")
		require.NoError(t, writeOwnerSeed(realPath, ownerSeed{taskRef: firstTask, MessageID: "msg-123"}))
		linkPath := filepath.Join(dir, "link.json")
		require.NoError(t, os.Symlink(realPath, linkPath))
		_, err := readOwnerSeed(linkPath)
		require.Error(t, err)
		_, err = readOwnerSeed(dir)
		require.Error(t, err)
	})

	t.Run("write rejects invalid seed", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "invalid.json")
		require.Error(t, writeOwnerSeed(path, ownerSeed{taskRef: firstTask, MessageID: "bad/id"}))
		assert.NoFileExists(t, path)
	})

	for _, tc := range []struct {
		name    string
		content string
		missing bool
	}{
		{name: "missing file", missing: true},
		{name: "malformed JSON", content: "{"},
		{name: "duplicate JSON member", content: `{"id":"task-1","id":"task-1","contextId":"ctx-1","messageId":"msg-1"}`},
		{name: "unknown field", content: `{"id":"task-1","contextId":"ctx-1","messageId":"msg-1","extra":"x"}`},
		{name: "oversized file", content: `{"id":"task-1","contextId":"ctx-1","messageId":"msg-1"}` + strings.Repeat(" ", maxOwnerSeedBytes+1)},
		{name: "invalid task ID", content: `{"id":"bad/task","contextId":"ctx-1","messageId":"msg-1"}`},
		{name: "invalid context ID", content: `{"id":"task-1","contextId":"bad/ctx","messageId":"msg-1"}`},
		{name: "missing messageId", content: `{"id":"task-1","contextId":"ctx-1"}`},
		{name: "invalid messageId", content: `{"id":"task-1","contextId":"ctx-1","messageId":"bad/msg"}`},
	} {
		t.Run("readOwnerSeed/"+tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "owner.json")
			if !tc.missing {
				require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))
			}
			_, err := readOwnerSeed(path)
			require.Error(t, err)
		})
	}

	t.Run("loadHistoryCheck rejects invalid inputs", func(t *testing.T) {
		validSeedPath := filepath.Join(t.TempDir(), "owner.json")
		require.NoError(t, writeOwnerSeed(validSeedPath, ownerSeed{taskRef: firstTask, MessageID: "msg-1"}))
		collidingSeedPath := filepath.Join(t.TempDir(), "collide.json")
		require.NoError(t, writeOwnerSeed(collidingSeedPath, ownerSeed{taskRef: controlTask, MessageID: "msg-2"}))

		base := map[string]string{
			"DRYDOCK_GATEWAY_REVIEW":            mockMode,
			"DRYDOCK_GATEWAY_CI_MOCK":           "true",
			"DRYDOCK_GATEWAY_URL":               fixtureURL,
			"DRYDOCK_GATEWAY_TOKEN":             fixtureOwnerRenewed,
			"DRYDOCK_GATEWAY_OTHER_TOKEN":       fixtureOther,
			"DRYDOCK_GATEWAY_OTHER_TASK_ID":     controlTask.ID,
			"DRYDOCK_GATEWAY_OTHER_CONTEXT_ID":  controlTask.ContextID,
			"DRYDOCK_GATEWAY_CI_OWNER_REF_PATH": validSeedPath,
		}
		for _, tc := range []struct {
			name, key, val, want string
		}{
			{"non-mock mode", "DRYDOCK_GATEWAY_REVIEW", liveMode, "hosted CI mock mode"},
			{"ci mock unset", "DRYDOCK_GATEWAY_CI_MOCK", "", "hosted CI mock mode"},
			{"bad origin", "DRYDOCK_GATEWAY_URL", "http://localhost:18443", "bare HTTPS origin"},
			{"identical tokens", "DRYDOCK_GATEWAY_TOKEN", fixtureOther, "distinct bearer values"},
			{"missing control", "DRYDOCK_GATEWAY_OTHER_TASK_ID", "", "other caller's completed review"},
			{"missing seed path", "DRYDOCK_GATEWAY_CI_OWNER_REF_PATH", "", "OWNER_REF_PATH"},
			{"seed collides with control", "DRYDOCK_GATEWAY_CI_OWNER_REF_PATH", collidingSeedPath, "collided"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				env := make(map[string]string, len(base))
				for k, v := range base {
					env[k] = v
				}
				env[tc.key] = tc.val
				_, err := loadHistoryCheck(func(k string) string { return env[k] }, roundTripFunc(nil), fixtureRun)
				require.ErrorContains(t, err, tc.want)
			})
		}
	})
}

func TestA2AAndMCPNewHelpers(t *testing.T) {
	t.Run("paddedReviewPrompt is valid JSON between 6 KiB and 32 KiB", func(t *testing.T) {
		p := paddedReviewPrompt()
		assert.Greater(t, len(p), 6<<10)
		assert.Less(t, len(p), 32<<10)
		assert.True(t, json.Valid([]byte(p)))
	})

	t.Run("callA2A recognizes KAGENT_SEND_NOT_ACCEPTED strictly", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			method string
			code   int
			data   string
			want   bool
		}{
			{name: "array ErrorInfo match", method: "SendMessage", code: -32004, data: `[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"KAGENT_SEND_NOT_ACCEPTED"}]`, want: true},
			{name: "object ErrorInfo match", method: "SendMessage", code: -32004, data: `{"reason":"KAGENT_SEND_NOT_ACCEPTED"}`, want: true},
			{name: "wrong reason", method: "SendMessage", code: -32004, data: `[{"reason":"OTHER"}]`},
			{name: "wrong code", method: "SendMessage", code: -32001, data: `[{"reason":"KAGENT_SEND_NOT_ACCEPTED"}]`},
			{name: "non-SendMessage method", method: "GetTask", code: -32004, data: `[{"reason":"KAGENT_SEND_NOT_ACCEPTED"}]`},
			{name: "null data", method: "SendMessage", code: -32004, data: `null`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					var call fixtureRequest
					require.NoError(t, json.NewDecoder(r.Body).Decode(&call))
					return wireResponse(call.ID, "error", map[string]any{
						"code": tc.code, "message": "send not accepted", "data": json.RawMessage(tc.data),
					}, false)
				})
				g := gateway{origin: fixtureURL, http: gatewayClient(rt, fixtureURL, fixtureOwner, fixtureRun)}
				var out json.RawMessage
				err := g.callA2A(t.Context(), tc.method, map[string]any{}, &out)
				if tc.want {
					assert.ErrorIs(t, err, errSendNotAccepted)
					return
				}
				require.Error(t, err)
				assert.NotErrorIs(t, err, errSendNotAccepted)
			})
		}
	})

	t.Run("listA2ATasks omits or includes optional params accurately", func(t *testing.T) {
		zero := 0
		for _, tc := range []struct {
			name          string
			contextID     string
			pageSize      int
			pageToken     string
			historyLength *int
			wantJSON      string
		}{
			{
				name:     "omits historyLength when nil",
				pageSize: 2,
				wantJSON: `{"pageSize":2}`,
			},
			{
				name:          "includes contextId pageToken and historyLength when set",
				contextID:     firstTask.ContextID,
				pageSize:      5,
				pageToken:     "tok-1",
				historyLength: &zero,
				wantJSON:      `{"contextId":"` + firstTask.ContextID + `","historyLength":0,"pageSize":5,"pageToken":"tok-1"}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					var call fixtureRequest
					require.NoError(t, json.NewDecoder(r.Body).Decode(&call))
					assert.Equal(t, "ListTasks", call.Method)
					assert.JSONEq(t, tc.wantJSON, string(call.Params))
					empty := ""
					return wireResponse(call.ID, "result", taskPage{
						Tasks: []reviewTask{}, TotalSize: 0, PageSize: tc.pageSize, NextPageToken: &empty,
					}, false)
				})
				g := gateway{origin: fixtureURL, http: gatewayClient(rt, fixtureURL, fixtureOwner, fixtureRun)}
				_, err := g.listA2ATasks(t.Context(), tc.contextID, tc.pageSize, tc.pageToken, tc.historyLength)
				require.NoError(t, err)
			})
		}
	})

	t.Run("sendInContext validates contextId and reply context", func(t *testing.T) {
		g := gateway{origin: fixtureURL, http: gatewayClient(roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var call fixtureRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&call))
			return wireResponse(call.ID, "result", map[string]any{
				"task": taskRef{ID: "new-task", ContextID: "wrong-context"},
			}, false)
		}), fixtureURL, fixtureOwner, fixtureRun)}

		_, err := g.sendInContext(t.Context(), " ", newUserMessage("m1", "hi"))
		require.ErrorContains(t, err, "valid contextId")

		_, err = g.sendInContext(t.Context(), firstTask.ContextID, newUserMessage("m1", "hi"))
		require.ErrorContains(t, err, "expected context")
	})

	t.Run("listAllA2ATasks supports multi-item pages across multiple pages", func(t *testing.T) {
		stub := newHistoryStub(t, false, "")
		reply := mockReply
		for _, id := range []string{"extra-task-2", "extra-task-3"} {
			ref := taskRef{ID: id, ContextID: firstTask.ContextID}
			msg := newUserMessage("msg-"+id, "prompt "+id)
			msg.TaskID = ref.ID
			msg.ContextID = ref.ContextID
			stub.tasks[id] = &stubTask{
				ref: ref, owner: true, state: completed,
				history: []message{msg}, artifacts: []artifact{{Parts: []part{{Text: &reply}}}},
				createdAt: stub.clock,
			}
			stub.taskOrder = append(stub.taskOrder, id)
		}
		pages := 0
		counted := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			pages++
			return stub.RoundTrip(r)
		})
		g := gateway{origin: fixtureURL, http: gatewayClient(counted, fixtureURL, fixtureOwnerRenewed, fixtureRun)}
		tasks, err := listAllA2ATasks(t.Context(), g, "", 2)
		require.NoError(t, err)
		assert.Equal(t, 2, pages, "3 tasks at pageSize=2 must span 2 pages (2 then 1)")
		require.Len(t, tasks, 3)
		assert.Equal(t, []string{firstTask.ID, "extra-task-2", "extra-task-3"}, []string{tasks[0].ID, tasks[1].ID, tasks[2].ID})
	})

	t.Run("listMCPSessions supports arbitrary admitted agent names", func(t *testing.T) {
		f := &fixture{t: t}
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var call fixtureRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&call))
			if call.Method != "tools/call" {
				return f.mcp(call, true)
			}
			var params struct {
				Name      string `json:"name"`
				Arguments struct {
					Agent struct {
						Namespace string `json:"namespace"`
						Name      string `json:"name"`
					} `json:"agent"`
				} `json:"arguments"`
			}
			require.NoError(t, json.Unmarshal(call.Params, &params))
			assert.Equal(t, "list_sessions", params.Name)
			assert.Equal(t, "sample", params.Arguments.Agent.Name)
			return wireResponse(call.ID, "result", map[string]any{
				"structuredContent": sessionListPage{Sessions: []sessionSummary{}},
			}, true)
		})
		g := gateway{origin: fixtureURL, http: gatewayClient(rt, fixtureURL, fixtureOwner, fixtureRun)}
		sessions, err := listAllMCPSessions(t.Context(), g, "sample", 10, true)
		require.NoError(t, err)
		assert.Empty(t, sessions)
	})

	t.Run("validateTaskTimeline rejects malformed bounds and items", func(t *testing.T) {
		msg := newUserMessage("m1", "hello")
		art := artifact{Parts: []part{{Text: new(mockReply)}}}
		for _, tc := range []struct {
			name string
			tl   taskTimeline
			from int
			want string
		}{
			{
				name: "wrong task ID",
				tl:   taskTimeline{TaskID: "other", SessionID: firstTask.ContextID},
				want: "different or invalid task",
			},
			{
				name: "mismatched from_item",
				tl:   taskTimeline{TaskID: firstTask.ID, SessionID: firstTask.ContextID, From: 1, Total: 2},
				from: 0,
				want: "invalid item bounds",
			},
			{
				name: "next_item does not advance",
				tl:   taskTimeline{TaskID: firstTask.ID, SessionID: firstTask.ContextID, From: 1, Next: 1, Total: 2},
				from: 1,
				want: "invalid next_item cursor",
			},
			{
				name: "omitted with message present",
				tl: taskTimeline{
					TaskID: firstTask.ID, SessionID: firstTask.ContextID, Total: 1,
					Items: []struct {
						Index    int       `json:"index"`
						Omitted  int       `json:"omitted_bytes"`
						Message  *message  `json:"message"`
						Artifact *artifact `json:"artifact"`
					}{{Index: 0, Omitted: 100, Message: &msg}},
				},
				want: "invalid item",
			},
			{
				name: "both message and artifact present",
				tl: taskTimeline{
					TaskID: firstTask.ID, SessionID: firstTask.ContextID, Total: 1,
					Items: []struct {
						Index    int       `json:"index"`
						Omitted  int       `json:"omitted_bytes"`
						Message  *message  `json:"message"`
						Artifact *artifact `json:"artifact"`
					}{{Index: 0, Message: &msg, Artifact: &art}},
				},
				want: "invalid item",
			},
			{
				name: "next_item skips ahead of returned items",
				tl: taskTimeline{
					TaskID: firstTask.ID, SessionID: firstTask.ContextID, Total: 3, From: 0, Next: 2, Truncated: true,
					Items: []struct {
						Index    int       `json:"index"`
						Omitted  int       `json:"omitted_bytes"`
						Message  *message  `json:"message"`
						Artifact *artifact `json:"artifact"`
					}{{Index: 0, Message: &msg}},
				},
				want: "invalid next_item cursor",
			},
			{
				name: "next_item equals total_items",
				tl: taskTimeline{
					TaskID: firstTask.ID, SessionID: firstTask.ContextID, Total: 2, From: 0, Next: 2, Truncated: true,
					Items: []struct {
						Index    int       `json:"index"`
						Omitted  int       `json:"omitted_bytes"`
						Message  *message  `json:"message"`
						Artifact *artifact `json:"artifact"`
					}{{Index: 0, Message: &msg}, {Index: 1, Artifact: &art}},
				},
				want: "invalid next_item cursor",
			},
			{
				name: "next_item set without truncated",
				tl: taskTimeline{
					TaskID: firstTask.ID, SessionID: firstTask.ContextID, Total: 2, From: 0, Next: 1, Truncated: false,
					Items: []struct {
						Index    int       `json:"index"`
						Omitted  int       `json:"omitted_bytes"`
						Message  *message  `json:"message"`
						Artifact *artifact `json:"artifact"`
					}{{Index: 0, Message: &msg}},
				},
				want: "invalid next_item cursor",
			},
			{
				name: "next_item zero with trailing items omitted",
				tl: taskTimeline{
					TaskID: firstTask.ID, SessionID: firstTask.ContextID, Total: 2, From: 0, Next: 0, Truncated: false,
					Items: []struct {
						Index    int       `json:"index"`
						Omitted  int       `json:"omitted_bytes"`
						Message  *message  `json:"message"`
						Artifact *artifact `json:"artifact"`
					}{{Index: 0, Message: &msg}},
				},
				want: "omitted trailing items without next_item",
			},
			{
				name: "omitted_bytes set without truncated",
				tl: taskTimeline{
					TaskID: firstTask.ID, SessionID: firstTask.ContextID, Total: 1, From: 0, Next: 0, Truncated: false,
					Items: []struct {
						Index    int       `json:"index"`
						Omitted  int       `json:"omitted_bytes"`
						Message  *message  `json:"message"`
						Artifact *artifact `json:"artifact"`
					}{{Index: 0, Omitted: 128}},
				},
				want: "without setting truncated",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := validateTaskTimeline(tc.tl, firstTask, tc.from)
				require.ErrorContains(t, err, tc.want)
			})
		}
	})
}
