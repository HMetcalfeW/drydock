package hack_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// `make lint` runs its parts side by side, and `make test` and `make test-unit` run the tofu and Python tests
// beside the race run. These tests run the real Makefile with stub tools.

// lintParts are the parts of `make lint` in the order it starts them, each with a tool that only it runs, and
// the shell condition and name of its last command.
var lintParts = []struct{ name, tool, last string }{
	{"lint-pins", "check-versions.sh", "tools.sh --check-binaries"},
	{"lint-go", "golangci-lint", "golangci-lint run"},
	{"lint-shell", "shellcheck", "go tool actionlint"},
	{"lint-tofu", "tflint", "tflint "},
	{"lint-cloud", "aws.sh", "aws.sh lint"},
	{"lint-chart", "lint-chart.sh", "lint-chart.sh"},
	{"lint-secrets", "gitleaks", "gitleaks git "},
}

// firstRun is how long a test waits for a stub it has just written: a loaded macOS host takes many seconds to
// scan a new script before its first run.
const firstRun = 3 * time.Minute

// partStubs is a make fixture whose tools log their command line to ctl/log, print it, run ctl/hook.NAME if a
// test wrote one, and fail while ctl/fail.NAME exists.
type partStubs struct {
	*fixture
	ctl string
}

func newPartStubs(t *testing.T) partStubs {
	t.Helper()
	s := partStubs{fixture: makeFixture(t), ctl: t.TempDir()}
	for _, dir := range []string{"profiles", "images"} {
		require.NoError(t, os.MkdirAll(filepath.Join(s.root, dir), 0o750))
	}
	for _, name := range []string{"go", "golangci-lint", "shellcheck", "tofu", "tflint", "helm", "gitleaks", "git"} {
		s.tool(t, filepath.Join(".bin", name), "")
	}
	for _, name := range []string{"check-versions.sh", "tools.sh", "aws.sh", "lint-chart.sh"} {
		s.tool(t, filepath.Join("hack", name), "")
	}
	return s
}

func (s partStubs) tool(t *testing.T, rel, before string) {
	t.Helper()
	name := filepath.Base(rel)
	writeFile(t, filepath.Join(s.root, rel), "#!/bin/sh\nD='"+s.ctl+"'\n"+
		"waitfor() { i=0; while [ ! -e \"$D/$1\" ]; do i=$((i+1)); [ $i -lt 3600 ] || { echo \"no $1\" >&2; exit 9; }; sleep 0.05; done; }\n"+
		// A process and its child that stay until a signal ends them.
		"stay() { sleep 60 & echo $! >\"$D/$1.child\"; echo $$ >\"$D/$1.tmp\"; mv \"$D/$1.tmp\" \"$D/$1.pid\"; wait; }\n"+
		before+
		"echo \""+name+"${1+ $*}\" >>\"$D/log\"\necho \"out "+name+"${1+ $*}\"\n"+
		"[ ! -e \"$D/hook."+name+"\" ] || . \"$D/hook."+name+"\"\n"+
		"[ ! -e \"$D/fail."+name+"\" ] || { echo \"err "+name+"\" >&2; exit 1; }\n", 0o700)
}

func (s partStubs) hook(t *testing.T, name, body string) {
	t.Helper()
	writeFile(t, filepath.Join(s.ctl, "hook."+name), body+"\n", 0o600)
}

func (s partStubs) fail(t *testing.T, name string) {
	t.Helper()
	writeFile(t, filepath.Join(s.ctl, "fail."+name), "", 0o600)
}

func (s partStubs) log(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.ctl, "log"))
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}

func (s partStubs) ran(t *testing.T, prefix string) bool {
	t.Helper()
	return slices.ContainsFunc(s.log(t), func(l string) bool { return strings.HasPrefix(l, prefix) })
}

// lintCommands is every command make lint runs in the fixture, in the order one job at a time runs them.
func (s partStubs) lintCommands(t *testing.T) []string {
	t.Helper()
	scripts, err := filepath.Glob(filepath.Join(s.root, "hack", "*.sh"))
	require.NoError(t, err)
	for i := range scripts {
		scripts[i] = strings.TrimPrefix(scripts[i], s.root+"/")
	}
	slices.Sort(scripts)
	return []string{
		"check-versions.sh",
		"tools.sh --check-binaries",
		"go mod tidy -diff",
		"golangci-lint run",
		"shellcheck " + strings.Join(scripts, " "),
		"go tool shfmt -d -i 2 -ci hack profiles images",
		"go tool actionlint",
		"tofu fmt -check -recursive infra/kind",
		"tofu -chdir=infra/kind init -input=false -backend=false -lockfile=readonly",
		"tofu -chdir=infra/kind validate",
		"tflint --config=" + s.root + "/.tflint.hcl --chdir=infra/kind",
		"aws.sh lint",
		"lint-chart.sh",
		"gitleaks dir --config .gitleaks-dir.toml --redact --no-banner .",
		"git rev-parse --verify --quiet HEAD",
		"gitleaks git --config .gitleaks.toml --redact --verbose --no-banner .",
	}
}

func TestLintRunsTheSameCommands(t *testing.T) {
	t.Parallel()
	t.Run("one job runs them one after another", func(t *testing.T) {
		t.Parallel()
		s := newPartStubs(t)
		s.hook(t, "check-versions.sh", `echo "key=${ANTHROPIC_API_KEY-unset}"`)
		// A caller's environment neither keeps a secret in a part nor replaces the program that runs them.
		res := s.makeWithEnv(t, []string{"ANTHROPIC_API_KEY=synthetic", "DRYDOCK_RUN_PARTS_PY=raise SystemExit(0)"},
			"lint", "LINT_JOBS=1")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, s.lintCommands(t), s.log(t))
		assert.Contains(t, res.stdout, "key=unset")
		for _, p := range lintParts {
			assert.Contains(t, res.stdout, "== "+p.name+": ok\n")
		}
	})
	t.Run("each part runs alone, and together they are lint", func(t *testing.T) {
		t.Parallel()
		s := newPartStubs(t)
		for _, p := range lintParts {
			res := s.make(t, p.name)
			require.Equal(t, 0, res.code, "%s: %s", p.name, res.stderr)
		}
		assert.Equal(t, s.lintCommands(t), s.log(t))
	})
	t.Run("a part alone fails with its command", func(t *testing.T) {
		t.Parallel()
		for _, p := range lintParts {
			s := newPartStubs(t)
			s.fail(t, p.tool)
			assert.NotEqual(t, 0, s.make(t, p.name).code, p.name)
		}
	})
}

func TestLintNamesEveryFailingPartAndFinishesTheOthers(t *testing.T) {
	t.Parallel()
	cases := map[string][]string{"two at once": {"lint-go", "lint-chart"}}
	for _, p := range lintParts {
		cases[p.name] = []string{p.name}
	}
	for name, failing := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newPartStubs(t)
			for _, p := range lintParts {
				if slices.Contains(failing, p.name) {
					s.fail(t, p.tool)
				}
			}
			res := s.make(t, "lint")
			require.NotEqual(t, 0, res.code)
			_, named, found := strings.Cut(res.stderr, "make lint: failed: ")
			require.True(t, found, res.stderr)
			named, _, _ = strings.Cut(named, "\n")
			assert.ElementsMatch(t, failing, strings.Fields(named))
			for _, p := range lintParts {
				if slices.Contains(failing, p.name) {
					assert.Contains(t, res.stdout, "== "+p.name+": FAILED (exit 1)\n")
					assert.Contains(t, res.stdout, "err "+p.tool+"\n")
				} else {
					assert.Contains(t, res.stdout, "== "+p.name+": ok\n")
					assert.True(t, s.ran(t, p.last), "%s finished", p.name)
				}
			}
		})
	}
}

func TestLintPrintsEachPartWhole(t *testing.T) {
	t.Parallel()
	s := newPartStubs(t)
	// Both parts have printed before either prints again, so streamed output would interleave.
	s.hook(t, "golangci-lint", `: >"$D/go.1"; waitfor aws.1; echo go-second >&2`)
	s.hook(t, "aws.sh", `: >"$D/aws.1"; waitfor go.1; echo aws-second`)
	res := s.make(t, "lint")
	require.Equal(t, 0, res.code, res.stdout+res.stderr)
	assert.Contains(t, res.stdout, "== lint-go: ok\nout go mod tidy -diff\nout golangci-lint run\ngo-second\n")
	assert.Contains(t, res.stdout, "== lint-cloud: ok\nout aws.sh lint\naws-second\n")
}

func TestLintJobsBoundsThePartsThatRunAtOnce(t *testing.T) {
	t.Parallel()
	// The first command of each part, in the order of lintParts.
	first := []struct{ tool, when string }{
		{"check-versions.sh", "true"},
		{"go", `[ "$1" = mod ]`},
		{"shellcheck", "true"},
		{"tofu", `[ "$1" = fmt ]`},
		{"aws.sh", "true"},
		{"lint-chart.sh", "true"},
		{"gitleaks", `[ "$1" = dir ]`},
	}
	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{"the default is 4", nil, 4},
		{"1", []string{"LINT_JOBS=1"}, 1},
		{"2", []string{"LINT_JOBS=2"}, 2},
		{"more than there are parts", []string{"LINT_JOBS=20"}, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newPartStubs(t)
			require.NoError(t, os.MkdirAll(filepath.Join(s.ctl, "running"), 0o750))
			for i, f := range first {
				n := strconv.Itoa(i)
				body := `: >"$D/running/` + n + `"; : >"$D/started.` + n + `"` + "\n"
				// The first parts wait for each other, which only tc.want of them running at once allows.
				if i < tc.want {
					for j := range tc.want {
						body = body + "waitfor started." + strconv.Itoa(j) + "\n"
					}
				}
				body += `ls "$D/running" | grep -c . >>"$D/peaks"; sleep 0.2; rm -f "$D/running/` + n + `"`
				s.hook(t, f.tool, "if "+f.when+"; then\n"+body+"\nfi")
			}
			res := s.make(t, append([]string{"lint"}, tc.args...)...)
			require.Equal(t, 0, res.code, res.stdout+res.stderr)
			data, err := os.ReadFile(filepath.Join(s.ctl, "peaks"))
			require.NoError(t, err)
			peaks := strings.Fields(string(data))
			require.Len(t, peaks, len(first))
			for _, p := range peaks {
				n, err := strconv.Atoi(p)
				require.NoError(t, err)
				assert.LessOrEqual(t, n, tc.want)
			}
		})
	}
}

func TestLintRefusesAnInvalidLintJobs(t *testing.T) {
	t.Parallel()
	for name, value := range map[string]string{
		"zero": "0", "negative": "-1", "a word": "four", "empty": "", "a fraction": "1.5",
		"two numbers": "4 5", "a command": "4; echo no",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newPartStubs(t)
			for _, res := range []result{s.make(t, "lint", "LINT_JOBS="+value), s.makeWithEnv(t, []string{"LINT_JOBS=" + value}, "lint")} {
				assert.NotEqual(t, 0, res.code)
				assert.Contains(t, res.stderr, "LINT_JOBS must be a positive integer")
			}
			assert.Empty(t, s.log(t), "no part ran")
		})
	}
}

func TestLintChecksItsToolsBeforeAnyPart(t *testing.T) {
	t.Parallel()
	s := newPartStubs(t)
	require.NoError(t, os.Remove(filepath.Join(s.root, ".bin", "helm")))
	for _, target := range []string{"lint", "lint-pins"} {
		res := s.make(t, target)
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "missing tool: helm")
	}
	assert.Empty(t, s.log(t))
}

// signalled starts make TARGET, waits until every name has stayed, signals make alone or its process group (as
// a terminal does), and checks that make fails and that no stayed process or child of one is left.
func (s partStubs) signalled(t *testing.T, target string, env []string, sig syscall.Signal, group bool, stayed ...string) {
	t.Helper()
	tmp := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "make", target) //nolint:gosec // fixed tool
	cmd.Dir = s.root
	cmd.Env = s.env(append(env, "TMPDIR="+tmp)...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 5 * time.Second
	require.NoError(t, cmd.Start())
	done := make(chan struct{})
	var waitErr error
	go func() {
		defer close(done)
		waitErr = cmd.Wait()
	}()
	var pids []int
	t.Cleanup(func() {
		// A test that gave up early still has make stop its parts, which have process groups of their own.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(time.Minute):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	for _, name := range stayed {
		require.Eventually(t, exists(filepath.Join(s.ctl, name+".pid")), firstRun, 10*time.Millisecond, "%s starts", name)
		for _, file := range []string{name + ".pid", name + ".child"} {
			data, err := os.ReadFile(filepath.Join(s.ctl, file)) //nolint:gosec // test temp path
			require.NoError(t, err)
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			require.NoError(t, err)
			pids = append(pids, pid)
		}
	}
	to := cmd.Process.Pid
	if group {
		to = -to
	}
	require.NoError(t, syscall.Kill(to, sig))
	select {
	case <-done:
		require.Error(t, waitErr, "make fails: %s", out.String())
	case <-time.After(time.Minute):
		t.Fatalf("make %s did not exit after %s", target, sig)
	}
	for _, pid := range pids {
		assert.Eventually(t, func() bool { return syscall.Kill(pid, 0) != nil }, 5*time.Second, 10*time.Millisecond,
			"%d is left after %s: %s", pid, sig, out.String())
	}
	left, err := os.ReadDir(tmp)
	require.NoError(t, err)
	assert.Empty(t, left, "no temporary file is left")
}

var signalCases = []struct {
	name  string
	sig   syscall.Signal
	group bool
}{
	{"TERM to make", syscall.SIGTERM, false},
	{"TERM to the group", syscall.SIGTERM, true},
	{"INT to the group", syscall.SIGINT, true},
	{"HUP to the group", syscall.SIGHUP, true},
}

func TestLintStopsItsPartsOnASignal(t *testing.T) {
	t.Parallel()
	for _, tc := range signalCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newPartStubs(t)
			// The four parts that the default runs at once; the other three never start.
			tools := []string{"check-versions.sh", "golangci-lint", "shellcheck", "tflint"}
			for _, tool := range tools {
				s.hook(t, tool, "stay "+tool)
			}
			s.signalled(t, "lint", nil, tc.sig, tc.group, tools...)
			for _, prefix := range []string{"aws.sh", "lint-chart.sh", "gitleaks", "tools.sh", "go tool"} {
				assert.False(t, s.ran(t, prefix), "%s did not start", prefix)
			}
		})
	}
}

// testStubs is newPartStubs for make test and test-unit: hack/aws.sh is a stub, the Python test is a small one
// that fails while ctl/fail.python exists, and go lists two packages and reports ninety percent coverage.
func testStubs(t *testing.T) partStubs {
	t.Helper()
	s := newPartStubs(t)
	s.tool(t, filepath.Join(".bin", "go"), `case "$1" in
list) printf '%s\n' example.test/a example.test/hack; exit 0 ;;
tool) echo "total: (statements) 90.0%"; exit 0 ;;
esac
case "$*" in *-race*) n=race ;; *) n=hack ;; esac
echo "go $n" >>"$D/log"
echo "out $n"
[ ! -e "$D/hook.$n" ] || . "$D/hook.$n"
[ ! -e "$D/fail.$n" ] || exit 1
exit 0
`)
	copyFile(t, filepath.Join(repoRoot(t), "hack", "test-slots.py"), filepath.Join(s.root, "hack", "test-slots.py"), 0o600)
	writeFile(t, filepath.Join(s.root, "hack", "local_review_stub_test.py"), `import os, unittest

class StubTest(unittest.TestCase):
    def test_stub(self):
        open(os.path.join("`+s.ctl+`", "python.ran"), "w").close()
        self.assertFalse(os.path.exists(os.path.join("`+s.ctl+`", "fail.python")))
`, 0o600)
	return s
}

func TestMakeTestRunsTheNonGoTestsBesideTheRaceRun(t *testing.T) {
	t.Parallel()
	env := []string{"CI=true"}
	for _, target := range []string{"test", "test-unit"} {
		for _, tc := range []struct {
			name   string
			fail   []string
			failed []string
		}{
			{"both pass", nil, nil},
			{"the tofu tests fail", []string{"aws.sh"}, []string{"non-go-tests"}},
			{"the Python tests fail", []string{"python"}, []string{"non-go-tests"}},
			{"the race run fails", []string{"race"}, []string{"go-tests"}},
			{"both fail", []string{"aws.sh", "race"}, []string{"non-go-tests", "go-tests"}},
		} {
			t.Run(target+": "+tc.name, func(t *testing.T) {
				t.Parallel()
				s := testStubs(t)
				// Each waits for the other to start, then prints again.
				s.hook(t, "aws.sh", `: >"$D/aws.1"; waitfor race.1; echo aws-second`)
				s.hook(t, "race", `: >"$D/race.1"; waitfor aws.1; echo race-second`)
				for _, name := range tc.fail {
					s.fail(t, name)
				}
				res := s.makeWithEnv(t, env, target)
				assert.True(t, s.ran(t, "aws.sh test"))
				assert.True(t, s.ran(t, "go race"))
				nonGo := strings.Index(res.stdout, "== non-go-tests: ")
				require.GreaterOrEqual(t, nonGo, 0, res.stdout+res.stderr)
				assert.Greater(t, nonGo, strings.Index(res.stdout, "race-second\n"), "printed after the race run ends")
				assert.Contains(t, res.stdout[nonGo:], "out aws.sh test\naws-second\n")
				if !slices.Contains(tc.fail, "aws.sh") {
					assert.FileExists(t, filepath.Join(s.ctl, "python.ran"))
				}
				if tc.failed == nil {
					assert.Equal(t, 0, res.code, res.stdout+res.stderr)
					assert.Contains(t, res.stdout, "total coverage: 90.0%")
					return
				}
				assert.NotEqual(t, 0, res.code)
				assert.NotContains(t, res.stdout, "total coverage", "the gate does not run")
				_, named, found := strings.Cut(res.stderr, "make "+target+": failed: ")
				require.True(t, found, res.stderr)
				named, _, _ = strings.Cut(named, "\n")
				assert.ElementsMatch(t, tc.failed, strings.Fields(named))
			})
		}
	}
}

func TestMakeTestStopsBothSidesOnASignal(t *testing.T) {
	t.Parallel()
	for target, stayed := range map[string][]string{"test": {"aws", "race", "hack"}, "test-unit": {"aws", "race"}} {
		for _, tc := range signalCases {
			t.Run(target+": "+tc.name, func(t *testing.T) {
				t.Parallel()
				s := testStubs(t)
				s.hook(t, "aws.sh", "stay aws")
				s.hook(t, "race", "stay race")
				s.hook(t, "hack", "stay hack")
				s.signalled(t, target, []string{"CI=true"}, tc.sig, tc.group, stayed...)
				assert.NoFileExists(t, filepath.Join(s.ctl, "python.ran"), "nothing after the stopped command runs")
			})
		}
	}
}

// A file or directory that has a target's name, as the repository's test/ has, never stands in for the target.
func TestMakeTargetsRunWhereAFileHasTheirName(t *testing.T) {
	t.Parallel()
	f := makeFixture(t)
	targets := []string{"lint", "fmt", "test", "test-unit", "test-hack"}
	for _, p := range lintParts {
		targets = append(targets, p.name)
	}
	for _, target := range targets {
		writeFile(t, filepath.Join(f.root, target), "", 0o600)
	}
	for _, target := range targets {
		res := f.make(t, "-n", target)
		require.Equal(t, 0, res.code, res.stderr)
		assert.NotContains(t, res.stdout, "is up to date", target)
	}
}
