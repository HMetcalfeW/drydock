package hack_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// shardTestName returns the e2e test that orchestration-kind.sh names in variable.
func shardTestName(t *testing.T, variable string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^readonly `+variable+`=(Test[A-Za-z0-9_]+)$`).
		FindAllStringSubmatch(readRepoFile(t, "hack", kindFixtureScript), -1)
	require.Len(t, m, 1, "%s must set %s once, to a test name", kindFixtureScript, variable)
	return m[0][1]
}

// listShards are the shards that list their tests, in the order main's -skip pattern names them. Shard main
// runs every test that no list names.
var listShards = []string{"sweep", "cluster", "profiles", "failures", "runs", "tasks", "build", "limits", "pool"}

// pinnedShardTests is written out, so a test that the script drops or moves fails here.
var pinnedShardTests = map[string][]string{
	"sweep":   {"TestPerRequestSweepRemovesAFailedAgent", "TestHostileRepository"},
	"cluster": {"TestCrashedRunEndsFailed", "TestSandboxNetworkFromInside"},
	"profiles": {
		"TestOpenRouterProfileThroughMock", "TestBedrockProfileThroughMock", "TestCombinedProfileThroughMock",
		"TestSelfHostedModelThroughMock", "TestReasoningEffortReachesTheModel",
		"TestProfileDeploymentFileDeclaresAnAgent", "TestProfileKeepsSubscription",
		"TestProfileAppliesOnlyWhatIsDeclared", "TestProfileRefusesBeforeChanging",
	},
	"failures": {
		"TestRefusedModelCalls", "TestDeadBackendFailsTask", "TestProfileSwapRestores",
		"TestOrchestratorFailedInvocationKeepsReference", "TestOrchestratorLabelsRefusedModelCall",
		"TestInferenceResilience",
	},
	"runs": {
		"TestPerRequestResendAfterRecreate", "TestPerRequestEffortThroughGateway",
		"TestPerRequestTaskOutlivesItsAgent", "TestPerRequestRunThroughGateway",
		"TestRunSessionsListedOnlyToTheirCaller", "TestPerRequestBranchRefThroughGateway",
		"TestPerRequestAgentCannotBeNamed", "TestPerRequestAgentsAreMCPOnly",
		"TestPerRequestSessionAfterAgentDeleted", "TestPerRequestAgentFinalizerRemoval",
		"TestPerRequestRefusals", "TestPerRequestEffortAdmission",
	},
	"tasks": {
		"TestCancelTaskThroughGateway", "TestOrchestratorGateway", "TestListRunsThroughGateway",
		"TestParallelRunsOverlap", "TestOutputSchemaThroughGateway", "TestTaskRedeliveryRunsTheModelOnce",
		"TestReviewLostAckRecoveryDispatchesOnce", "TestPersonasThroughGateway",
	},
	"build": {
		"TestBuildHarnessProof", "TestBuildSandboxHoldsNoCredential", "TestBuildAgentEgress",
		"TestReviewAgentsHaveNoShellBesideBuild", "TestOnlyBuildAgentsUseTheBuildHarness",
		"TestBuildAgentRunsThroughGateway", "TestBuildAgentAdmission", "TestCrashedBuildRunEndsFailed",
	},
	"limits": {"TestBuildShellLimits"},
	"pool":   {"TestBuildFilesAndMemory", "TestBuildFullWorkerPool"},
}

// shardTests returns the tests orchestration-kind.sh lists for shard (SHARD_TESTS).
func shardTests(t *testing.T, shard string) []string {
	t.Helper()
	variable := strings.ToUpper(shard) + "_TESTS"
	m := regexp.MustCompile(`(?m)^readonly `+variable+`=\((Test[A-Za-z0-9_]+(?: Test[A-Za-z0-9_]+)*)\)$`).
		FindAllStringSubmatch(readRepoFile(t, "hack", kindFixtureScript), -1)
	require.Len(t, m, 1, "%s must set %s once, to a list of test names", kindFixtureScript, variable)
	return strings.Fields(m[0][1])
}

// listedTests returns every test of every list, which shard main skips.
func listedTests(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, shard := range listShards {
		out = append(out, shardTests(t, shard)...)
	}
	return out
}

// scriptShards returns the shard names that orchestration-kind.sh accepts, for up and test alike. Only a list
// of every shard names main beside another, so a second such case arm, whatever it runs, fails here.
func scriptShards(t *testing.T) []string {
	t.Helper()
	var lists [][]string
	for _, m := range regexp.MustCompile(`(?m)^\s*([a-z]+(?: \| [a-z]+)+)\)`).
		FindAllStringSubmatch(readRepoFile(t, "hack", kindFixtureScript), -1) {
		if names := strings.Split(m[1], " | "); slices.Contains(names, "main") {
			lists = append(lists, names)
		}
	}
	require.Len(t, lists, 1, "%s must allow-list its shards once", kindFixtureScript)
	return lists[0]
}

// shardPattern is the -run and -skip pattern that matches names exactly.
func shardPattern(names []string) string {
	return "^(" + strings.Join(names, "|") + ")$"
}

// uninstallTestName returns the test shard cluster runs after its own (UNINSTALL_TEST).
func uninstallTestName(t *testing.T) string {
	t.Helper()
	return shardTestName(t, "UNINSTALL_TEST")
}

// e2eTest returns the declaration of the function name(*testing.T) in a _test.go file of dir that carries the
// e2e build tag, or nil.
func e2eTest(t *testing.T, dir, name string) *ast.FuncDecl {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
	require.NoError(t, err)
	for _, path := range files {
		src, err := os.ReadFile(path) //nolint:gosec // repository or temp test file
		require.NoError(t, err)
		if !strings.HasPrefix(string(src), "//go:build e2e\n") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, src, parser.SkipObjectResolution)
		require.NoError(t, err)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && fn.Recv == nil && fn.Name.Name == name && len(fn.Type.Params.List) == 1 {
				return fn
			}
		}
	}
	return nil
}

// callsParallel reports whether fn's own body calls Parallel on its parameter. A subtest's call, inside a
// function literal, does not count.
func callsParallel(fn *ast.FuncDecl) bool {
	param, found := fn.Type.Params.List[0].Names[0].Name, false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if _, literal := n.(*ast.FuncLit); literal {
			return false
		}
		if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "Parallel" {
			x, ok := sel.X.(*ast.Ident)
			found = found || ok && x.Name == param
		}
		return true
	})
	return found
}

// TestShardTestsParallel: each test of shard cluster changes the whole cluster, so go test must finish one
// before the other starts: neither calls t.Parallel. Those of shards build, limits and pool run sandboxes on
// their cluster's workers, and build's end by killing one, so none does either. The two of shard sweep do, and
// run side by side.
func TestShardTestsParallel(t *testing.T) {
	t.Parallel()
	parallelByShard := map[string]bool{"sweep": true, "cluster": false, "build": false, "limits": false, "pool": false}
	for shard, parallel := range parallelByShard {
		for _, name := range shardTests(t, shard) {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				fn := e2eTest(t, filepath.Join(repoRoot(t), "test", "e2e"), name)
				require.NotNil(t, fn, "test/e2e has no test %s", name)
				assert.Equal(t, parallel, callsParallel(fn), "%s calls t.Parallel", name)
			})
		}
	}

	for name, tc := range map[string]struct {
		body string
		want bool
	}{
		"a call":               {"t.Parallel()", true},
		"only in a subtest":    {`t.Run("a", func(t *testing.T) { t.Parallel() })`, false},
		"only in a comment":    {"// t.Parallel()", false},
		"of another receiver":  {"c.Parallel()", false},
		"no call of that name": {"t.Helper()", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "x_test.go"), "//go:build e2e\n\npackage e2e\n\nimport \"testing\"\n\n"+
				"func TestX(t *testing.T) {\n\t"+tc.body+"\n}\n", 0o600)
			fn := e2eTest(t, dir, "TestX")
			require.NotNil(t, fn)
			assert.Equal(t, tc.want, callsParallel(fn))
		})
	}
}

// TestShardNames: the workflow's matrix, the script's allow-list and its test lists name the same shards.
func TestShardNames(t *testing.T) {
	t.Parallel()
	want := append([]string{"main"}, listShards...)
	names := scriptShards(t)
	assert.ElementsMatch(t, want, names, "the shards the script accepts")
	assert.ElementsMatch(t, names, ciShards(t, loadCIWorkflow(t)), "the matrix of job e2e")

	script := readRepoFile(t, "hack", kindFixtureScript)
	var lists []string
	for _, m := range regexp.MustCompile(`(?m)^readonly ([A-Z]+)_TESTS=`).FindAllStringSubmatch(script, -1) {
		lists = append(lists, strings.ToLower(m[1]))
	}
	assert.ElementsMatch(t, listShards, lists, "every shard but main has a list, and every list a shard")
	assert.Contains(t, script, "test "+strings.Join(names, "|")+`"`, "the usage message names the shards")
	assert.Equal(t, 1, strings.Count(script, "usage: orchestration-kind.sh"), "the script holds one usage message")
}

// TestShardTests fails in job check when a listed test is renamed or removed: go test -run passes when nothing
// matches, and -skip of a stale name would put the renamed test back into shard main.
func TestShardTests(t *testing.T) {
	t.Parallel()
	require.Len(t, pinnedShardTests, len(listShards))
	for _, shard := range listShards {
		t.Run("shard "+shard+" lists its tests", func(t *testing.T) {
			t.Parallel()
			assert.ElementsMatch(t, pinnedShardTests[shard], shardTests(t, shard))
		})
	}

	listed, uninstall := listedTests(t), uninstallTestName(t)
	name := listed[0]
	t.Run("no test is in two shards", func(t *testing.T) {
		t.Parallel()
		seen := map[string]bool{uninstall: true}
		for _, n := range listed {
			assert.False(t, seen[n], "%s is listed twice, or is the uninstall test", n)
			seen[n] = true
		}
	})

	for _, declared := range append(listedTests(t), uninstall) {
		t.Run("test/e2e declares "+declared, func(t *testing.T) {
			t.Parallel()
			assert.NotNil(t, e2eTest(t, filepath.Join(repoRoot(t), "test", "e2e"), declared),
				"test/e2e has no test %s: rename it in hack/%s too", declared, kindFixtureScript)
		})
	}

	// up installs metrics-server in shard main alone, which runs every test that no list names.
	t.Run("TestMetricsServer stays in shard main", func(t *testing.T) {
		t.Parallel()
		const metrics = "TestMetricsServer"
		require.NotNil(t, e2eTest(t, filepath.Join(repoRoot(t), "test", "e2e"), metrics), "test/e2e has no test %s", metrics)
		assert.NotContains(t, append(listedTests(t), uninstall), metrics)
	})

	const header = "//go:build e2e\n\npackage e2e\n\nimport \"testing\"\n\n"
	for _, tc := range []struct {
		name string
		src  string
		want bool
	}{
		{"declared", header + "func " + name + "(t *testing.T) {}\n", true},
		{"renamed", header + "func " + name + "Soon(t *testing.T) {}\n", false},
		{"only mentioned", header + "// " + name + " was here.\n", false},
		{"a method", header + "type s struct{}\n\nfunc (s) " + name + "(t *testing.T) {}\n", false},
		{"without the e2e tag", "package e2e\n\nimport \"testing\"\n\nfunc " + name + "(t *testing.T) {}\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "x_test.go"), tc.src, 0o600)
			assert.Equal(t, tc.want, e2eTest(t, dir, name) != nil)
		})
	}
}

// shardFunctions returns orchestration-kind.sh's test lists and the functions that read them, as the script
// declares them, so a case can ask them about a log without a fixture run.
func shardFunctions(t *testing.T) string {
	t.Helper()
	script := readRepoFile(t, "hack", kindFixtureScript)
	out := regexp.MustCompile(`(?m)^readonly [A-Z]+_TESTS=\(.*\)$`).FindAllString(script, -1)
	require.Len(t, out, len(listShards))
	for _, name := range []string{"passed", "shard_tests", "shard_unpassed"} {
		fn := regexp.MustCompile(`(?ms)^` + name + `\(\) \{\n.*?^\}$`).FindString(script)
		require.NotEmpty(t, fn, "%s must declare %s", kindFixtureScript, name)
		out = append(out, fn)
	}
	return strings.Join(out, "\n")
}

// shardUnpassed runs the script's shard_unpassed with /bin/bash, on macOS the 3.2 the scripts must run under,
// on a log that holds log.
func shardUnpassed(t *testing.T, functions, shard, log string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "e2e.log")
	writeFile(t, path, log, 0o600)
	out, err := exec.CommandContext(t.Context(), "/bin/bash", "-c", "set -euo pipefail\n"+functions+"\nshard_unpassed \"$1\" \"$2\"", //nolint:gosec // repository script
		"bash", shard, path).CombinedOutput()
	require.NoError(t, err, string(out))
	return strings.TrimSpace(string(out))
}

// TestShardRequiresEveryPassLine: a shard is done only with the PASS line of each of its tests.
func TestShardRequiresEveryPassLine(t *testing.T) {
	t.Parallel()
	functions := shardFunctions(t)
	passLines := func(names []string, but string) string {
		var log strings.Builder
		for _, n := range names {
			if n != but {
				log.WriteString("--- PASS: " + n + " (364.00s)\n")
			}
		}
		return log.String()
	}

	for _, shard := range listShards {
		t.Run(shard, func(t *testing.T) {
			t.Parallel()
			names := shardTests(t, shard)
			assert.Empty(t, shardUnpassed(t, functions, shard, passLines(names, "")), "every test passed")
			for _, name := range names {
				assert.Equal(t, name, shardUnpassed(t, functions, shard, passLines(names, name)))
			}
		})
	}

	// output is what go test prints for the first test of shard sweep, that test's name written NAME; the
	// others passed.
	names := shardTests(t, "sweep")
	for _, tc := range []struct {
		name   string
		output string
		ok     bool
	}{
		{"passed among other output", "=== RUN   NAME\n--- PASS: NAME (364.00s)\nPASS\n", true},
		{"nothing matched -run", "testing: warning: no tests to run\nPASS\n", false},
		{"skipped", "--- SKIP: NAME (0.00s)\nPASS\n", false},
		{"failed", "--- FAIL: NAME (364.00s)\nPASS\n", false},
		{"another test whose name starts the same", "--- PASS: NAMETwice (1.00s)\nPASS\n", false},
		{"only a subtest line", "    --- PASS: NAME (1.00s)\nPASS\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			want := names[0]
			if tc.ok {
				want = ""
			}
			log := passLines(names, names[0]) + strings.ReplaceAll(tc.output, "NAME", names[0])
			assert.Equal(t, want, shardUnpassed(t, functions, "sweep", log))
		})
	}
}

// TestMakeE2ESelection: make e2e runs every test unless DRYDOCK_E2E_RUN or DRYDOCK_E2E_SKIP is set, and hands
// each value to go test as one argument, never as Make or shell text.
func TestMakeE2ESelection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		env       []string
		run, skip string
	}{
		{"unset runs every test", nil, "", ""},
		{"empty runs every test", []string{"DRYDOCK_E2E_RUN=", "DRYDOCK_E2E_SKIP="}, "", ""},
		{"run", []string{"DRYDOCK_E2E_RUN=^TestA$"}, "^TestA$", ""},
		{"skip", []string{"DRYDOCK_E2E_SKIP=^TestA$"}, "", "^TestA$"},
		{"metacharacters stay one argument", []string{"DRYDOCK_E2E_RUN=a b; exit 1 $(HOME) `id` \"q\""}, "a b; exit 1 $(HOME) `id` \"q\"", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := makeFixture(t)
			f.stub(t, "go", "")
			f.pre = append(f.pre, tc.env...)
			res := f.make(t, "e2e")
			require.Zero(t, res.code, res.stderr)
			assert.Equal(t, []string{strings.Join([]string{
				"go", "test", "-tags", "e2e", "-count=1", "-timeout", "50m", "-v", "-run", tc.run, "-skip", tc.skip, "./test/e2e/...",
			}, "\t")}, f.callsTo(t, "go"))
		})
	}
}
