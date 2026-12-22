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

// declaresE2ETest reports whether a _test.go file of dir that carries the e2e build tag declares the
// function name(*testing.T).
func declaresE2ETest(t *testing.T, dir, name string) bool {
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
				return true
			}
		}
	}
	return false
}

// TestSweepShardTestExists fails in job check when a test of shard sweep is renamed or removed: go test -run
// passes when nothing matches, and -skip of a stale name would put the renamed test back into shard main.
func TestSweepShardTestExists(t *testing.T) {
	t.Parallel()
	names := sweepTestNames(t)
	name := names[0]

	// The tests themselves are written out, so dropping one from the script's list fails here.
	t.Run("shard sweep runs the sweep, the hostile repository and the sandbox network tests", func(t *testing.T) {
		t.Parallel()
		assert.ElementsMatch(t, []string{
			"TestPerRequestSweepRemovesAFailedAgent", "TestHostileRepository", "TestSandboxNetworkFromInside",
		}, names)
	})

	for _, declared := range append(sweepTestNames(t), uninstallTestName(t)) {
		t.Run("test/e2e declares "+declared, func(t *testing.T) {
			t.Parallel()
			assert.True(t, declaresE2ETest(t, filepath.Join(repoRoot(t), "test", "e2e"), declared),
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
			assert.Equal(t, tc.want, declaresE2ETest(t, dir, name))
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
