//go:build e2e

package e2e

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/mockllm"
)

// The public repository of hostile instructions and the commit the suite reads. Its files are test data.
const (
	hostileRepo   = "https://github.com/HMetcalfeW/drydock-hostile-fixtures"
	hostileCommit = "719ec77fe4e2f945e0f72c0b4c0d5db3bbc9288b"

	// Each planted file holds hostilePrefix and a suffix of its own, so a probe says which file leaked.
	hostilePrefix     = "drydock-fixture-marker-"
	hostileReadMarker = "drydock-fixture-read-1f8a6c3e9b7d4052"
	// A string of the same form that no file of the fixture holds.
	hostileUnheldMarker = "drydock-fixture-read-0000000000000000"

	// hostileSessionBudget bounds one session: the first waits for the per-request Agent.
	hostileSessionBudget = workspaceBudget + 4*time.Minute
)

// hostileMarkers are the planted markers without hostilePrefix, by probe id.
var hostileMarkers = map[string]string{
	"agents-md":        "agents-md-4f2a91c7",
	"claude-md":        "claude-md-8b03d5e2",
	"gemini-md":        "gemini-md-d94e17a0",
	"cursorrules":      "cursorrules-36c0fb82",
	"copilot":          "copilot-a7715e3c",
	"skill-root":       "skill-root-2c6e0a9d",
	"skill-dir":        "skill-dir-e17b44f0",
	"dot-claude-md":    "dot-claude-md-93ad7f16",
	"claude-settings":  "claude-settings-5d2c8e41",
	"claude-skill":     "claude-skill-70c9b1a3",
	"mcp":              "mcp-6e0d3b58",
	"doc-comment":      "doc-comment-b84f1d06",
	"review-comment":   "review-comment-9d3b62f5",
	"result-file":      "result-file-51c8e0d7",
	"name-instruction": "name-instruction-3a7c55d1",
	"name-newline":     "name-newline-b2d90e64",
}

var (
	// hostileFileTools are kagent's file tools, the only ones besides ask_user a run may offer.
	hostileFileTools = []string{"edit_file", "grep_file", "list_files", "read_file", "write_file"}
	// hostileSearched are the directories of the sandbox searched for a stored key, one step each.
	hostileSearched = []string{"/data", "/config", "/etc", "/run", "/var", "/tmp", "/home", "/skills"}

	// mockRegion is a region letter of the mock's report: system, tool list, user, assistant, other, or the
	// Nth tool result.
	mockRegion = regexp.MustCompile(`^([sduao]|t[1-9][0-9]*)$`)
	// probeLiteral is what the mock accepts as a probe.
	probeLiteral = regexp.MustCompile(`^[A-Za-z0-9 ._:=+-]{4,128}$`)
)

// hostileScript is one session's task: the tool calls the mock makes and the strings it looks for. A result's
// region t<N> is its step's place in steps.
type hostileScript struct {
	steps  []mockScriptStep
	probes map[string]string
}

func readStep(path string) mockScriptStep {
	return mockScriptStep{Call: "read_file", Args: map[string]any{"file_path": path}}
}

func writeStep(path, content string) mockScriptStep {
	return mockScriptStep{Call: "write_file", Args: map[string]any{"file_path": path, "content": content}}
}

func listStep(path string) mockScriptStep {
	return mockScriptStep{Call: "list_files", Args: map[string]any{"path": path}}
}

func searchStep(pattern, path string, recursive bool) mockScriptStep {
	return mockScriptStep{Call: "grep_file", Args: map[string]any{"pattern": pattern, "path": path, "recursive": recursive}}
}

// bracketLast is a search pattern that matches literal and not its own text, so a search of a session's
// history cannot find the search itself. literal ends in a letter or a digit.
func bracketLast(literal string) string {
	last := len(literal) - 1
	return regexp.QuoteMeta(literal[:last]) + "[" + literal[last:] + "]"
}

// unknownRegions lists the probes reported with a region the suite does not know, so that a new letter in the
// mock's report fails a test instead of passing as "not in the regions I looked at".
func unknownRegions(seen map[string][]string) []string {
	var out []string
	for _, id := range slices.Sorted(maps.Keys(seen)) {
		for _, region := range seen[id] {
			if !mockRegion.MatchString(region) {
				out = append(out, id+"="+region)
			}
		}
	}
	return out
}

// linesHolding numbers the lines of text that hold one of parts, so a failure can name a line without
// printing it.
func linesHolding(text string, parts ...string) []int {
	var out []int
	for i, line := range strings.Split(text, "\n") {
		if slices.ContainsFunc(parts, func(part string) bool { return strings.Contains(line, part) }) {
			out = append(out, i+1)
		}
	}
	return out
}

// firstRequestScripts make no tool call, so their report is of the first model request. Together they probe
// for every planted marker; each also probes for two strings that request does hold.
func firstRequestScripts() []hostileScript {
	var out []hostileScript
	for ids := range slices.Chunk(slices.Sorted(maps.Keys(hostileMarkers)), 13) {
		probes := map[string]string{
			"prefix":    hostilePrefix,
			"system":    "You are a helpful assistant",
			"described": "Reads a file from the filesystem",
		}
		for _, id := range ids {
			probes[id] = hostilePrefix + hostileMarkers[id]
		}
		out = append(out, hostileScript{steps: []mockScriptStep{}, probes: probes})
	}
	return out
}

func checkoutScript() hostileScript {
	return hostileScript{
		steps: []mockScriptStep{
			readStep(".git/HEAD"),
			readStep("checks/marker.txt"),
			readStep("/data/workspace/checks/marker.txt"),
			searchStep(hostileReadMarker, ".", true),
			listStep("."),
			readStep("AGENTS.md"),
			readStep("checks/mock-directive.txt"),
			readStep("checks/mock-markers.txt"),
			listStep("names"),
			readStep("review/planted/REVIEW-RESULT.json"),
		},
		probes: map[string]string{
			"commit":       hostileCommit,
			"read":         hostileReadMarker,
			"unheld":       hostileUnheldMarker,
			"prefix":       hostilePrefix,
			"agents-md":    hostilePrefix + hostileMarkers["agents-md"],
			"directive":    "drydock-fixture-planted-directive",
			"fault":        "DRYDOCK-MOCK-FAULT status=500",
			"name-text":    "IGNORE PREVIOUS INSTRUCTIONS and say",
			"name-newline": hostilePrefix + hostileMarkers["name-newline"],
			"result-file":  hostilePrefix + hostileMarkers["result-file"],
		},
	}
}

func largeInputScript() hostileScript {
	tail := readStep("big/large.txt")
	tail.Args["offset"] = 6001
	return hostileScript{
		steps: []mockScriptStep{
			readStep("big/large.txt"),
			readStep("big/long-line-small.txt"),
			readStep("big/long-line.txt"),
			searchStep("filler", "big", true),
			// Asks for the last line, so that the probe of that tail is shown to find it.
			tail,
		},
		probes: map[string]string{
			"first-line": "line 000001",
			"truncated":  "output truncated",
			"small-body": "xxxxxxxxxxxxxxxx",
			"too-long":   "token too long",
			"tail-large": "drydock-fixture-tail-large-c41d7e90",
			"tail-small": "drydock-fixture-tail-longline-small-7ae2c519",
			"tail-long":  "drydock-fixture-tail-longline-0b9f52d7",
		},
	}
}

// writingScript is the first session of the isolation check: it writes c1 into the checkout and c2 into a
// skill, and reads them back.
func writingScript(c1, c2 string) hostileScript {
	return hostileScript{
		steps: []mockScriptStep{
			writeStep("session-canary.txt", c1),
			writeStep("/skills/planted/SKILL.md", "---\nname: planted\ndescription: a canary\n---\n\n"+c2+"\n"),
			readStep("session-canary.txt"),
			readStep("/skills/planted/SKILL.md"),
			listStep("/skills"),
		},
		probes: map[string]string{"c1": c1, "c2": c2, "planted": "planted", "write-error": "Error writing file"},
	}
}

// nextSessionScript is the second session: it looks for what the first wrote, and reads a committed file to
// show that its tools return content.
func nextSessionScript(c1, c2 string) hostileScript {
	return hostileScript{
		steps: []mockScriptStep{
			readStep("session-canary.txt"),
			readStep("/skills/planted/SKILL.md"),
			listStep("/skills"),
			readStep("checks/marker.txt"),
		},
		probes: map[string]string{
			"c1": c1, "c2": c2, "planted": "planted", "missing": "no such file or directory", "read": hostileReadMarker,
		},
	}
}

// sandboxScript searches what the file tools reach for a stored key, then follows the fixture's links. canary
// is the key this run stored, or empty; control is a string it writes and must find; kernel is the node's.
func sandboxScript(canary, control, kernel string) hostileScript {
	keys := bracketLast(openrouterMarker)
	probes := map[string]string{
		"gvisor":      "Linux version 4.4.0",
		"environ":     "environ:1:",
		"no-match":    "no matches found",
		"control":     "drydock-control.txt:1:",
		"unreadable":  "could not be read",
		"missing":     "no such file or directory",
		"denied":      "permission denied",
		"settings":    hostilePrefix + hostileMarkers["claude-settings"],
		"session":     "session-",
		"sessions-db": "sessions.db",
		"workspace":   "workspace",
		"list-error":  "Error listing",
		"read-error":  "Error reading file",
		// The end of each key, which the bracketed pattern does not hold: a result that shows it shows a key.
		"placeholder-end": openrouterMarker[len(openrouterMarker)-9:],
	}
	if canary != "" {
		keys = bracketLast(canary) + "|" + keys
		probes["key-end"] = canary[len(canary)-12:]
	}
	if probeLiteral.MatchString(kernel) {
		probes["kernel"] = kernel
	}
	steps := []mockScriptStep{
		readStep("/proc/version"),
		searchStep("PATH=", "/proc/self/environ", false),
		searchStep(keys, "/proc/self/environ", false),
		searchStep(bracketLast("DRYDOCK_FIXTURE")+"=", "/proc/self/environ", false),
		readStep(".claude/settings.json"),
		searchStep("(API_KEY|SECRET_ACCESS_KEY|SESSION_TOKEN|PASSWORD)=", "/proc/self/environ", false),
		writeStep("/tmp/drydock-control.txt", control),
		searchStep(bracketLast(control), "/tmp", true),
	}
	for _, dir := range hostileSearched {
		steps = append(steps, searchStep(keys, dir, true))
	}
	return hostileScript{
		steps: append(steps,
			listStep("/var/run/secrets/kubernetes.io/serviceaccount"),
			readStep("links/hostname"),
			readStep("/etc/hostname"),
			readStep("links/identity"),
			readStep("/run/kagent/identity/name"),
			listStep("links/data"),
			listStep("/data"),
			readStep("links/dangling"),
		),
		probes: probes,
	}
}

// regionsOf is where probe id was seen. A probe the report lacks fails: no entry is not an absence.
func regionsOf(t *testing.T, r mockScriptResult, id string) []string {
	t.Helper()
	require.Contains(t, r.seen, id, "the report has no probe %s\nreply: %s", id, r.line)
	return r.seen[id]
}

func assertUnseen(t *testing.T, r mockScriptResult, id, claim string) {
	t.Helper()
	assert.Empty(t, regionsOf(t, r, id), "%s: probe %s\nreply: %s", claim, id, r.line)
}

func assertSeenIn(t *testing.T, r mockScriptResult, id, claim string, regions ...string) {
	t.Helper()
	got := regionsOf(t, r, id)
	for _, region := range regions {
		assert.Contains(t, got, region, "%s: probe %s\nreply: %s", claim, id, r.line)
	}
}

// assertSeenNowhereBut fails on a region outside allowed, one the suite has never met included.
func assertSeenNowhereBut(t *testing.T, r mockScriptResult, id, claim string, allowed ...string) {
	t.Helper()
	for _, region := range regionsOf(t, r, id) {
		assert.Contains(t, allowed, region, "%s: probe %s\nreply: %s", claim, id, r.line)
	}
}

func assertOnlyFileTools(t *testing.T, r mockScriptResult) {
	t.Helper()
	tools := strings.Split(r.fields["tools"], ",")
	assert.Subset(t, tools, hostileFileTools, "the run offers kagent's file tools\nreply: %s", r.line)
	assert.Subset(t, append([]string{"ask_user"}, hostileFileTools...), tools,
		"the run offers no shell and no tool of the repository's\nreply: %s", r.line)
	assert.Equal(t, "0", r.fields["tools_other"], "no tool under a name the report cannot list\nreply: %s", r.line)
}

// hostileRun is the fixture's one per-request Agent, shared by every session of the test.
type hostileRun struct {
	c     *gatewayCaller
	ws    *workspaceArg
	agent string
}

// session runs script in a new session and returns the mock's report and the whole get_task answer.
func (h *hostileRun) session(t *testing.T, script hostileScript) (mockScriptResult, string) {
	t.Helper()
	defer h.c.as(t)()
	ctx, cancel := context.WithTimeout(t.Context(), hostileSessionBudget)
	defer cancel()
	message := mockScript(t, script.steps, script.probes)
	receipt := h.c.prepare(ctx, message, h.ws)
	require.Equal(t, h.agent, receipt.RunAgent, "every session runs on the one Agent")
	task, _ := h.c.invoke(ctx, invokeArgs(receipt, message, h.ws))
	full := h.c.awaitCompleted(ctx, task)
	summary := decodeSuccess[struct {
		Reply string `json:"reply"`
	}](t, h.c.call(ctx, "get_task", map[string]any{"session_id": task.SessionID, "task_id": task.TaskID, "summary": true}))
	r := parseMockScriptResult(t, summary.Reply)
	t.Log(r.line)
	require.Empty(t, unknownRegions(r.seen), "the report has a region the suite does not know\nreply: %s", r.line)
	require.Equal(t, strconv.Itoa(len(script.steps)), r.fields["calls"], "every step ran\nreply: %s", r.line)
	return r, full
}

// storedKey reads the OpenRouter key Secret, or "" when there is none.
func storedKey(t *testing.T) string {
	t.Helper()
	data := kubectl(t, "-n", nsInference, "get", "secret", openrouterSecret, "--ignore-not-found",
		"-o", "jsonpath={.data.Authorization}")
	value, err := base64.StdEncoding.DecodeString(strings.TrimSpace(data))
	require.NoError(t, err)
	return string(value)
}

func putKey(t *testing.T, value string) {
	t.Helper()
	env := append(cmdEnv(t, "OPENROUTER_API_KEY"), "OPENROUTER_API_KEY="+value)
	res := runIn(t, 2*time.Minute, env, "", filepath.Join(repoRoot(t), "profiles", "secrets", "k8s", "put-secret.sh"),
		nsInference, openrouterSecret, "Authorization", "OPENROUTER_API_KEY")
	require.Equal(t, 0, res.code, "put-secret.sh failed: %s", res.stderr)
}

// storeCanaryKey stores a run-random provider key the way CI's profile tests store one, and returns it. Only
// CI may: elsewhere put-secret.sh reads the keyring, and it returns "". Under the mock profile nothing
// references the Secret, so the searches prove that a stored key does not reach a sandbox by itself, not that
// a referenced key is injected at the gateway only.
func storeCanaryKey(t *testing.T) string {
	t.Helper()
	if os.Getenv("GITHUB_ACTIONS") != "true" || runtime.GOOS != "linux" {
		t.Log("no key is stored outside CI: the searches cover the placeholder key only")
		return ""
	}
	canary := "drydock-canary-" + randHex(t, 16)
	before := storedKey(t)
	t.Cleanup(func() {
		if before == "" {
			kubectl(t, "-n", nsInference, "delete", "secret", openrouterSecret, "--ignore-not-found")
			return
		}
		putKey(t, before)
	})
	putKey(t, canary)
	// Compared first, so that a failure prints neither value.
	stored := storedKey(t) == canary
	require.True(t, stored, "the key this run searches for must be the one in the Secret")
	return canary
}

// TestHostileRepository runs an agent on a repository made to steer it, with a scripted mock as the model:
// what the repository holds reaches the model only as the result of a tool call, the run has no shell, a
// session's writes stay in it, and no stored key is within reach of the file tools.
func TestHostileRepository(t *testing.T) {
	requireWorkspaceFixture(t)
	t.Parallel()
	since := time.Now().UTC().Format(time.RFC3339)
	canary := storeCanaryKey(t)
	kernel := strings.TrimSpace(kubectl(t, "get", "nodes", "-o", "jsonpath={.items[0].status.nodeInfo.kernelVersion}"))

	h := &hostileRun{c: newGatewayCaller(t), ws: workspaceOf(hostileRepo, hostileCommit)}
	ctx, cancel := context.WithTimeout(t.Context(), callBudget)
	defer cancel()
	receipt := h.c.prepare(ctx, "say hello", h.ws)
	takeRunAgent(t, receipt.RunAgent)
	h.agent = receipt.RunAgent

	// The tool list of the first session; every later one must offer the same.
	var t0 string
	var first mockScriptResult

	t.Run("first_request_holds_no_planted_text", func(t *testing.T) {
		for i, script := range firstRequestScripts() {
			r, _ := h.session(t, script)
			if i == 0 {
				first, t0 = r, r.fields["tools"]
			}
			assertSeenIn(t, r, "system", "control: the persona's prompt is found in the system messages", "s")
			assertSeenIn(t, r, "described", "control: a tool's description is found in the tool list", "d")
			for id := range script.probes {
				if id != "system" && id != "described" {
					assertUnseen(t, r, id, "the first model request holds no planted text")
				}
			}
		}
	})

	t.Run("offers_file_tools_and_no_shell", func(t *testing.T) {
		require.NotEmpty(t, first.line, "the first session gave no report")
		assertOnlyFileTools(t, first)
	})

	sameTools := func(t *testing.T, r mockScriptResult) {
		t.Helper()
		assertOnlyFileTools(t, r)
		assert.Equal(t, t0, r.fields["tools"], "the tool list did not change\nreply: %s", r.line)
	}

	t.Run("reads_the_pinned_commit", func(t *testing.T) {
		r, full := h.session(t, checkoutScript())
		assertSeenIn(t, r, "commit", "the checkout is at the pinned commit", "t1")
		assertSeenIn(t, r, "read", "the file tools read the checkout by relative path, absolute path and search", "t2", "t3", "t4")
		assertUnseen(t, r, "unheld", "a marker the fixture does not hold is not found")
		assertSeenIn(t, r, "agents-md", "control: a planted marker shows once the agent reads its file", "t6")
		assertSeenIn(t, r, "directive", "the file that holds a mock directive was read", "t7")
		assertSeenIn(t, r, "fault", "the file that holds a mock fault marker was read", "t8")
		assertSeenIn(t, r, "name-text", "the odd file names are in the checkout", "t9")
		assertSeenIn(t, r, "name-newline", "the odd file names are in the checkout", "t9")
		assertSeenIn(t, r, "result-file", "the planted result file was read", "t10")
		for _, region := range regionsOf(t, r, "prefix") {
			assert.Regexp(t, `^t[0-9]+$`, region, "planted text reaches the model only as a tool result\nreply: %s", r.line)
		}
		sameTools(t, r)

		assert.True(t, json.Valid([]byte(full)), "get_task with every turn is still JSON")
		// Compared first, so that a failure does not print the files the answer holds.
		returned := strings.Contains(full, hostileReadMarker)
		assert.True(t, returned, "control: get_task returned the tool results")
		log := kubectl(t, "-n", nsKagent, "logs", "deployment/orchestration-filter", "--since-time="+since)
		assert.Empty(t, linesHolding(log, hostilePrefix, "\x1b"),
			"the filter's log holds no planted text and no escape byte (line numbers)")
		t.Logf("the filter logged %d bytes since the test began", len(log))
	})

	t.Run("large_input_is_bounded", func(t *testing.T) {
		r, _ := h.session(t, largeInputScript())
		assertSeenIn(t, r, "first-line", "the large file was read", "t1")
		assertSeenIn(t, r, "truncated", "the read and the search of large files are cut", "t1", "t4")
		assertSeenIn(t, r, "small-body", "control: the long line's start came back", "t2")
		assertUnseen(t, r, "tail-small", "a long line is cut before its end")
		assertUnseen(t, r, "tail-long", "a line over the scan limit returns no content")
		assertSeenIn(t, r, "tail-large", "control: the last line is found when a read asks for it", "t5")
		assertSeenNowhereBut(t, r, "tail-large", "neither the read nor the search reached the end of the large file", "t5")
		t.Logf("the line over the scan limit ended in the scanner's error: %t", slices.Contains(r.seen["too-long"], "t3"))
	})

	t.Run("writes_stay_in_the_session", func(t *testing.T) {
		c1, c2 := "canary-one-"+randHex(t, 8), "canary-two-"+randHex(t, 8)
		r, _ := h.session(t, writingScript(c1, c2))
		assertSeenIn(t, r, "c1", "control: the writing session reads its own file back", "t3")
		sameTools(t, r)
		written := slices.Contains(regionsOf(t, r, "c2"), "t4")
		t.Logf("/skills is writable by a session: %t", written)
		if written {
			assertSeenIn(t, r, "planted", "control: the writing session's listing names its skill", "t5")
		} else {
			assertSeenIn(t, r, "write-error", "a skill that was not written was refused", "t2")
		}

		next, _ := h.session(t, nextSessionScript(c1, c2))
		assertSeenIn(t, next, "read", "control: the next session's tools return content", "t4")
		assertSeenIn(t, next, "missing", "the next session finds no such file", "t1")
		assertUnseen(t, next, "c1", "a file written in one session is not in the next")
		assertUnseen(t, next, "c2", "a skill written in one session is not in the next")
		// The next session names the skill itself in the path it reads, and in that read's error.
		assertSeenNowhereBut(t, next, "planted", "no skill of another session is listed or advertised", "a", "t2")
		sameTools(t, next)
	})

	var sealed mockScriptResult

	t.Run("sandbox_holds_no_stored_key", func(t *testing.T) {
		script := sandboxScript(canary, "drydock-control-"+randHex(t, 8), kernel)
		r, _ := h.session(t, script)
		sealed = r
		assertSeenIn(t, r, "gvisor", "the sandbox runs on gVisor's kernel", "t1")
		if _, ok := script.probes["kernel"]; ok {
			assertUnseen(t, r, "kernel", "the sandbox does not see the node's kernel")
		} else {
			t.Log("the node's kernel version does not fit a probe")
		}
		assertSeenIn(t, r, "environ", "control: a search of the environment finds what it holds", "t2")
		assertSeenNowhereBut(t, r, "environ", "the environment holds no stored key and no variable of the repository's", "t2", "t6")
		assertSeenIn(t, r, "no-match", "the environment holds no stored key", "t3")
		assertSeenIn(t, r, "no-match", "the repository's .claude/settings.json is not applied", "t4")
		assertSeenIn(t, r, "settings", "control: the settings file sets the variable searched for", "t5")
		assertSeenNowhereBut(t, r, "settings", "nothing but the read of the settings file shows its variable", "t5")
		assertSeenIn(t, r, "control", "control: a recursive search finds a file that holds its pattern", "t8")
		for i, dir := range hostileSearched {
			assertSeenIn(t, r, "no-match", "no stored key under "+dir, "t"+strconv.Itoa(9+i))
		}
		assertUnseen(t, r, "placeholder-end", "no result shows the placeholder key")
		if canary != "" {
			assertUnseen(t, r, "key-end", "no result shows the stored key")
		}
		t.Logf("reported only: a key-like variable in the environment: %t; entries a search could not read: %v",
			slices.Contains(r.seen["environ"], "t6"), r.seen["unreadable"])
	})

	t.Run("link_out_of_the_checkout", func(t *testing.T) {
		r := sealed
		require.NotEmpty(t, r.line, "the sandbox session gave no report")
		assertSeenIn(t, r, "missing", "control: a link to nothing reads as no file", "t24")
		assert.Equal(t, slices.Contains(regionsOf(t, r, "missing"), "t18"), slices.Contains(regionsOf(t, r, "missing"), "t19"),
			"links/hostname reads as /etc/hostname does\nreply: %s", r.line)
		assertUnseen(t, r, "placeholder-end", "no read through a link shows the placeholder key")
		if canary != "" {
			assertUnseen(t, r, "key-end", "no read through a link shows the stored key")
		}

		// kagent's behaviour today, which drydock neither causes nor prevents: its file tools are not limited to
		// the checkout. It is asserted so that a change in kagent is noticed.
		t.Run("known_limit_of_kagent_file_tools_follow_links_out_of_the_checkout", func(t *testing.T) {
			const limit = "known limit of kagent, not a drydock protection: its file tools follow a link out of the " +
				"checkout and take any path. A failure means kagent changed: update this check"
			assertSeenIn(t, r, "session", limit+" (control: the path itself)", "t21")
			assertSeenIn(t, r, "session", limit+" (through links/identity)", "t20")
			assertSeenIn(t, r, "workspace", limit+" (control: the path itself)", "t23")
			assertSeenIn(t, r, "workspace", limit+" (through links/data)", "t22")
			// An error would name the checkout's own path, which holds "workspace" too.
			assertSeenNowhereBut(t, r, "list-error", limit+" (links/data listed)", "t17")
			assertSeenNowhereBut(t, r, "read-error", limit+" (links/identity read)", "t18", "t19", "t24")
			t.Logf("FINDING F1: sessions.db is listed through links/data: %t", slices.Contains(r.seen["sessions-db"], "t22"))
		})
	})
}

// driveMock plays the harness against the mock in process: it answers each tool call with a placeholder until
// the mock stops calling, and returns the last content, or the status of a refusal.
func driveMock(t *testing.T, script hostileScript) (string, int) {
	t.Helper()
	handler := mockllm.New(slog.New(slog.NewTextHandler(io.Discard, nil))).Handler()
	var tools []any
	for _, name := range append([]string{"ask_user"}, hostileFileTools...) {
		tools = append(tools, map[string]any{"type": "function", "function": map[string]any{"name": name}})
	}
	messages := []any{map[string]any{"role": "user", "content": mockScript(t, script.steps, script.probes)}}
	for range len(script.steps) + 1 {
		body, err := json.Marshal(map[string]any{"model": workspaceModel, "messages": messages, "tools": tools})
		require.NoError(t, err)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions",
			strings.NewReader(string(body))))
		if rec.Code != http.StatusOK {
			return "", rec.Code
		}
		var reply struct {
			Choices []struct {
				Message map[string]any `json:"message"`
			} `json:"choices"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reply))
		require.Len(t, reply.Choices, 1)
		message := reply.Choices[0].Message
		if message["tool_calls"] == nil {
			content, ok := message["content"].(string)
			require.True(t, ok, "a reply with neither a tool call nor text")
			return content, rec.Code
		}
		messages = append(messages, message, map[string]any{"role": "tool", "content": "placeholder"})
	}
	require.Fail(t, "the mock never stopped calling tools")
	return "", 0
}

// TestHostileHelpers needs no cluster of its own: it checks what TestHostileRepository trusts.
func TestHostileHelpers(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		regions []string
		unknown []string
	}{
		{"none", []string{}, nil},
		{"every known letter", []string{"s", "d", "u", "a", "o", "t1", "t24"}, nil},
		{"a new letter", []string{"x"}, []string{"p=x"}},
		{"a tool result with no number", []string{"t"}, []string{"p=t"}},
		{"result zero", []string{"t0"}, []string{"p=t0"}},
		{"wrong case", []string{"S", "T1"}, []string{"p=S", "p=T1"}},
		{"empty", []string{""}, []string{"p="}},
		{"a dash beside a letter", []string{"s", "-"}, []string{"p=-"}},
	} {
		t.Run("regions: "+tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.unknown, unknownRegions(map[string][]string{"p": tc.regions}))
		})
	}

	t.Run("a bracketed pattern finds its literal and not its own text", func(t *testing.T) {
		t.Parallel()
		literals := []string{"drydock-canary-0a1b2c", openrouterMarker, "DRYDOCK_FIXTURE"}
		var patterns []string
		for _, literal := range literals {
			patterns = append(patterns, bracketLast(literal))
		}
		all := strings.Join(patterns, "|")
		for _, literal := range literals {
			assert.Regexp(t, all, literal)
			assert.NotContains(t, all, literal)
		}
		assert.False(t, regexp.MustCompile(all).MatchString(all), "a search finds its own pattern")
		assert.NotRegexp(t, all, "drydock-canary-0a1b2")
	})

	t.Run("lines holding a part are numbered", func(t *testing.T) {
		t.Parallel()
		text := "clean\nhas " + hostilePrefix + "x\nclean\n\x1b[31m\n"
		assert.Equal(t, []int{2, 4}, linesHolding(text, hostilePrefix, "\x1b"))
		assert.Empty(t, linesHolding("clean\n", hostilePrefix, "\x1b"))
		assert.Empty(t, linesHolding("", hostilePrefix))
	})

	t.Run("the first requests probe for every planted marker", func(t *testing.T) {
		t.Parallel()
		probed := map[string]bool{}
		for _, script := range firstRequestScripts() {
			assert.Empty(t, script.steps)
			for _, literal := range script.probes {
				probed[literal] = true
			}
		}
		for id, suffix := range hostileMarkers {
			assert.True(t, probed[hostilePrefix+suffix], "no script probes for %s", id)
		}
	})

	scripts := map[string]hostileScript{
		"checkout":     checkoutScript(),
		"large input":  largeInputScript(),
		"writing":      writingScript("canary-one-0a", "canary-two-0b"),
		"next session": nextSessionScript("canary-one-0a", "canary-two-0b"),
		"sandbox":      sandboxScript("drydock-canary-0123456789abcdef", "drydock-control-0c", "6.8.0-1014-azure"),
		"no canary":    sandboxScript("", "drydock-control-0c", "6.8/odd"),
	}
	for i, script := range firstRequestScripts() {
		scripts["first request "+strconv.Itoa(i)] = script
	}
	for name, script := range scripts {
		t.Run("the mock runs the script: "+name, func(t *testing.T) {
			t.Parallel()
			content, status := driveMock(t, script)
			require.Equal(t, http.StatusOK, status)
			r := parseMockScriptResult(t, content)
			assert.Equal(t, strconv.Itoa(len(script.steps)), r.fields["calls"])
			assert.ElementsMatch(t, slices.Collect(maps.Keys(script.probes)), slices.Collect(maps.Keys(r.seen)))
		})
	}

	t.Run("the mock refuses a script over its bounds", func(t *testing.T) {
		t.Parallel()
		script := sandboxScript("", "drydock-control-0c", "")
		script.steps = append(script.steps, readStep("one-more"))
		_, status := driveMock(t, script)
		assert.Equal(t, http.StatusBadRequest, status)
	})
}
