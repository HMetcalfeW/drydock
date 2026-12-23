package hack_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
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

// sweepTestNames returns the tests shard sweep runs together, which shard main skips (SWEEP_TESTS).
func sweepTestNames(t *testing.T) []string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^readonly SWEEP_TESTS=\((Test[A-Za-z0-9_]+(?: Test[A-Za-z0-9_]+)*)\)$`).
		FindAllStringSubmatch(readRepoFile(t, "hack", kindFixtureScript), -1)
	require.Len(t, m, 1, "%s must set SWEEP_TESTS once, to a list of test names", kindFixtureScript)
	return strings.Fields(m[0][1])
}

// sweepPattern is the -run and -skip pattern that matches names exactly.
func sweepPattern(names []string) string {
	return "^(" + strings.Join(names, "|") + ")$"
}

// uninstallTestName returns the test shard sweep runs after it (UNINSTALL_TEST).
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

// TestSweepShardRunsClusterChangingTestsAlone: TestSandboxNetworkFromInside turns the sandbox shell on, and
// TestCrashedRunEndsFailed kills the worker that runs every sandbox, so go test must finish each before the
// shard's other tests run. They must not call t.Parallel, and the others must.
func TestSweepShardRunsClusterChangingTestsAlone(t *testing.T) {
	t.Parallel()
	alone := map[string]bool{"TestSandboxNetworkFromInside": true, "TestCrashedRunEndsFailed": true}
	for _, name := range sweepTestNames(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fn := e2eTest(t, filepath.Join(repoRoot(t), "test", "e2e"), name)
			require.NotNil(t, fn, "test/e2e has no test %s", name)
			assert.Equal(t, !alone[name], callsParallel(fn), "%s calls t.Parallel", name)
		})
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

// TestSweepShardTestExists fails in job check when a test of shard sweep is renamed or removed: go test -run
// passes when nothing matches, and -skip of a stale name would put the renamed test back into shard main.
func TestSweepShardTestExists(t *testing.T) {
	t.Parallel()
	names := sweepTestNames(t)
	name := names[0]

	// The tests themselves are written out, so dropping one from the script's list fails here.
	t.Run("shard sweep runs the sweep, the hostile repository, the sandbox network and the crash tests", func(t *testing.T) {
		t.Parallel()
		assert.ElementsMatch(t, []string{
			"TestPerRequestSweepRemovesAFailedAgent", "TestHostileRepository", "TestSandboxNetworkFromInside",
			"TestCrashedRunEndsFailed",
		}, names)
	})

	for _, declared := range append(sweepTestNames(t), uninstallTestName(t)) {
		t.Run("test/e2e declares "+declared, func(t *testing.T) {
			t.Parallel()
			assert.NotNil(t, e2eTest(t, filepath.Join(repoRoot(t), "test", "e2e"), declared),
				"test/e2e has no test %s: rename it in hack/%s too", declared, kindFixtureScript)
		})
	}

	t.Run("the uninstall test is not one of the parallel ones", func(t *testing.T) {
		t.Parallel()
		assert.NotContains(t, names, uninstallTestName(t))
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
