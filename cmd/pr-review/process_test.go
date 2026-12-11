package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/prreview"
)

const (
	reviewChildFixture = "DRYDOCK_TEST_REVIEW_CONTROLLER"
	processTaskID      = "process-task"
	processContextID   = "process-context"
)

type diskReviewController struct {
	Calls []string `json:"calls"`
	Input message  `json:"input"`
}

func TestLostAcknowledgementAcrossProcesses(t *testing.T) {
	if fixture := os.Getenv(reviewChildFixture); fixture != "" {
		i := slices.Index(os.Args, "--")
		require.GreaterOrEqual(t, i, 0)
		reviewChild(t, fixture, os.Args[i+1:])
		return
	}

	o, argv := gitFixture(t)
	fixture := filepath.Join(t.TempDir(), "controller.json")
	require.NoError(t, os.WriteFile(fixture, []byte("{}"), 0o600))
	executable, err := os.Executable()
	require.NoError(t, err)
	runProcess := func(args []string) string {
		t.Helper()
		args = append([]string{"-test.run=^TestLostAcknowledgementAcrossProcesses$", "--"}, args...)
		//nolint:gosec // Execute only this test binary with synthetic fixture paths.
		cmd := exec.CommandContext(t.Context(), executable, args...)
		cmd.Env = append(cmd.Environ(), reviewChildFixture+"="+fixture)
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		report, _, passed := strings.Cut(string(output), "PASS\n")
		require.True(t, passed, "missing successful child exit: %s", output)
		return report
	}

	assert.Empty(t, runProcess(argv))
	before, err := prreview.LoadReceipt(o.receipt)
	require.NoError(t, err)
	assert.Equal(t, unresolved, before.State)
	assert.Empty(t, before.TaskID)
	assert.Empty(t, before.ContextID)

	report := runProcess([]string{"get", "--receipt", o.receipt})
	want := prreview.Result{Base: o.base, Head: o.head, Findings: []prreview.Finding{
		{Severity: "low", Path: fixturePath, Line: 1, Reasoning: "The package was renamed."},
	}}
	expected, err := json.Marshal(want)
	require.NoError(t, err)
	assert.JSONEq(t, string(expected), report)

	after, err := prreview.LoadReceipt(o.receipt)
	require.NoError(t, err)
	controller := loadDiskController(t, fixture)
	assert.Equal(t, []string{"SendMessage", "ListTasks", "GetTask"}, controller.Calls)
	assert.Equal(t, before.MessageID, controller.Input.ID)
	assert.Equal(t, before.MessageID, after.MessageID)
	assert.Equal(t, before.PromptSHA256, after.PromptSHA256)
	assert.Equal(t, processTaskID, after.TaskID)
	assert.Equal(t, processContextID, after.ContextID)
	assert.Equal(t, completed, after.State)
	assert.Equal(t, &want, after.Result)
}

func reviewChild(t *testing.T, fixture string, args []string) {
	t.Helper()
	opts, err := parseOptions(args)
	require.NoError(t, err)
	connect := testClient(t, func(r rpcRequest, params json.RawMessage) (any, error) {
		controller := loadDiskController(t, fixture)
		controller.Calls = append(controller.Calls, r.Method)
		if r.Method == "SendMessage" {
			require.Empty(t, controller.Input.ID, "controller received a second dispatch")
			controller.Input = receivedInput(t, opts.receipt, params)
		}
		raw, err := json.Marshal(controller)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(fixture, raw, 0o600)) //nolint:gosec // The parent test created this synthetic controller fixture.

		switch r.Method {
		case "SendMessage":
			return nil, errors.New("fixture dropped the response after accepting the task")
		case "ListTasks":
			return taskPage{
				Tasks:     []task{makeTask(processTaskID, processContextID, completed, controller.Input)},
				TotalSize: 1,
			}, nil
		case "GetTask":
			assert.JSONEq(t, `{"id":"`+processTaskID+`"}`, string(params))
			result := reportFromOriginalInput(t, controller.Input)
			return makeTask(processTaskID, processContextID, completed, controller.Input, result), nil
		default:
			t.Fatalf("unexpected method %s", r.Method)
			return nil, nil
		}
	})
	err = run(t.Context(), args, os.Stdout, connect)
	if opts.command == "submit" {
		require.ErrorContains(t, err, "submission unresolved")
		return
	}
	require.NoError(t, err)
}

func reportFromOriginalInput(t *testing.T, received message) string {
	t.Helper()
	require.Len(t, received.Parts, 1)
	require.True(t, received.Parts[0].isText())
	var input struct {
		Base string `json:"base"`
		Head string `json:"head"`
	}
	require.NoError(t, json.Unmarshal([]byte(*received.Parts[0].Text), &input))
	return `{"base":"` + input.Base + `","head":"` + input.Head +
		`","findings":[{"severity":"low","path":"src.go","line":1,"reasoning":"The package was renamed."}]}`
}

func loadDiskController(t *testing.T, path string) diskReviewController {
	t.Helper()
	raw, err := os.ReadFile(path) //nolint:gosec // This is the synthetic controller fixture path.
	require.NoError(t, err)
	var fixture diskReviewController
	require.NoError(t, json.Unmarshal(raw, &fixture))
	return fixture
}
