package hack_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

// lintParts are the parts of `make lint` in the order it starts them, each with a tool that only it runs and the
// start of the log line of its last command.
var lintParts = []struct{ name, tool, last string }{
	{"lint-pins", "check-versions.sh", "tools.sh --check-binaries"},
	{"lint-go", "golangci-lint.sh", "golangci-lint.sh run"},
	{"lint-shell", "shellcheck", "go tool actionlint"},
	{"lint-tofu", "tflint", "tflint "},
	{"lint-cloud", "aws.sh", "aws.sh lint"},
	{"lint-chart", "lint-chart.sh", "lint-chart.sh"},
	{"lint-secrets", "gitleaks", "gitleaks git "},
}

// firstRun is how long a test waits for a stub it has just written: a loaded macOS host takes many seconds to
// scan a new script before its first run.
const firstRun = 3 * time.Minute

// stayFor is how long a stayed stub lasts unless stopped: longer than the waits for every stub of a test to start.
const stayFor = 10 * firstRun

// partStubs is a make fixture whose tools log their command line to ctl/log, print it, run ctl/hook.NAME if a
// test wrote one, and fail while ctl/fail.NAME exists.
type partStubs struct {
	*fixture
	ctl string
}

func newPartStubs(t *testing.T) partStubs {
	t.Helper()
	s := partStubs{fixture: makeFixture(t), ctl: t.TempDir()}
	s.stubVars = "D='" + s.ctl + "'\n"
	for _, dir := range []string{"profiles", "images"} {
		require.NoError(t, os.MkdirAll(filepath.Join(s.root, dir), 0o750))
	}
	for _, name := range []string{"go", "golangci-lint", "shellcheck", "tofu", "tflint", "helm", "gitleaks", "git"} {
		s.tool(t, filepath.Join(".bin", name), "")
	}
	for _, name := range []string{"check-versions.sh", "tools.sh", "golangci-lint.sh", "aws.sh", "lint-chart.sh"} {
		s.tool(t, filepath.Join("hack", name), "")
	}
	return s
}

func (s partStubs) tool(t *testing.T, rel, before string) {
	t.Helper()
	name := filepath.Base(rel)
	s.writeStub(t, filepath.Join(s.root, rel),
		"waitfor() { i=0; while [ ! -e \"$D/$1\" ]; do i=$((i+1)); [ $i -lt 3600 ] || { echo \"no $1\" >&2; exit 9; }; sleep 0.05; done; }\n"+
			// A process and its child that stay until a signal ends them.
			"stay() { sleep "+strconv.Itoa(int(stayFor.Seconds()))+" & echo $! >\"$D/$1.child\"; echo $$ >\"$D/$1.tmp\"; mv \"$D/$1.tmp\" \"$D/$1.pid\"; wait; }\n"+
			before+
			"echo \""+name+"${1+ $*}\" >>\"$D/log\"\necho \"out "+name+"${1+ $*}\"\n"+
			"[ ! -e \"$D/hook."+name+"\" ] || . \"$D/hook."+name+"\"\n"+
			"[ ! -e \"$D/fail."+name+"\" ] || { echo \"err "+name+"\" >&2; exit 1; }\n")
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
		"golangci-lint.sh run",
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
		res := s.makeWithEnv(t, []string{"ANTHROPIC_API_KEY=synthetic", "DRYDOCK_RUN_PARTS_PY=raise SystemExit(0)",
			"DRYDOCK_ECHO_EACH=exit 0"}, "lint", "LINT_JOBS=1")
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
			// As for lint, a caller's environment does not replace the program that runs a part alone.
			res := s.makeWithEnv(t, []string{"DRYDOCK_RUN_PARTS_PY=raise SystemExit(0)", "DRYDOCK_ECHO_EACH=exit 0"}, p.name)
			require.Equal(t, 0, res.code, "%s: %s", p.name, res.stderr)
		}
		assert.Equal(t, s.lintCommands(t), s.log(t))
	})
	t.Run("a part alone fails with its command", func(t *testing.T) {
		t.Parallel()
		for _, p := range lintParts {
			s := newPartStubs(t)
			s.hook(t, p.tool, "exit 7")
			res := s.make(t, p.name)
			assert.NotEqual(t, 0, res.code, p.name)
			assert.Contains(t, res.stderr, "make "+p.name+": failed: "+p.name+" (exit 7)\n", "the status of its command")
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

func TestLintFailsWhenAPartIsKilledByASignal(t *testing.T) {
	t.Parallel()
	s := newPartStubs(t)
	// The parent of a stub is the shell of its part.
	s.hook(t, "go", `[ "$1" != mod ] || kill -KILL $PPID`)
	res := s.make(t, "lint")
	require.NotEqual(t, 0, res.code, res.stdout)
	assert.Contains(t, res.stdout, "== lint-go: FAILED (exit -9)\n")
	assert.Contains(t, res.stderr, "make lint: failed: lint-go\n")
	res = s.make(t, "lint-go")
	require.NotEqual(t, 0, res.code, res.stdout)
	assert.Contains(t, res.stderr, "make lint-go: failed: lint-go (exit -9)\n", "a part run alone")
}

// The output of a part names the command that failed, as make's own echo of a recipe line does.
func TestLintPrintsEachCommandBeforeItRuns(t *testing.T) {
	t.Parallel()
	const format, initialize = "+ tofu fmt -check -recursive infra/kind\n", "+ tofu -chdir=infra/kind init"
	for _, target := range []string{"lint", "lint-tofu"} {
		t.Run(target+": the failed command is the last one printed", func(t *testing.T) {
			t.Parallel()
			s := newPartStubs(t)
			s.fail(t, "tofu")
			res := s.make(t, target)
			require.NotEqual(t, 0, res.code)
			assert.Contains(t, res.stdout, format+"out tofu fmt -check -recursive infra/kind\n")
			assert.NotContains(t, res.stdout, initialize, "a command that did not run is not printed")
		})
	}
	t.Run("a command is printed unexpanded", func(t *testing.T) {
		t.Parallel()
		res := newPartStubs(t).make(t, "lint-shell")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stdout, `+ shellcheck $(find hack profiles images -name "*.sh" | sort)`+"\n")
	})
	t.Run("the tofu and Python tests of make test-unit", func(t *testing.T) {
		t.Parallel()
		res := testStubs(t).makeWithEnv(t, []string{"CI=true"}, "test-unit")
		require.Equal(t, 0, res.code, res.stdout+res.stderr)
		assert.Contains(t, res.stdout, "+ hack/aws.sh test\nout aws.sh test\n")
		assert.Contains(t, res.stdout, "+ /usr/bin/python3 -I -B -m unittest discover -s hack")
	})
}

func TestLintPrintsEachPartWhole(t *testing.T) {
	t.Parallel()
	s := newPartStubs(t)
	// Both parts have printed before either prints again, so streamed output would interleave.
	s.hook(t, "golangci-lint.sh", `: >"$D/go.1"; waitfor aws.1; echo go-second >&2`)
	s.hook(t, "aws.sh", `: >"$D/aws.1"; waitfor go.1; echo aws-second`)
	res := s.make(t, "lint")
	require.Equal(t, 0, res.code, res.stdout+res.stderr)
	assert.Contains(t, res.stdout, "== lint-go: ok\n+ go mod tidy -diff\nout go mod tidy -diff\n"+
		"+ hack/golangci-lint.sh run\nout golangci-lint.sh run\ngo-second\n")
	assert.Contains(t, res.stdout, "== lint-cloud: ok\n+ hack/aws.sh lint\nout aws.sh lint\naws-second\n")
}

// What a part writes is held until it ends, so the start of each is printed: a log then names one that hangs.
func TestHeldPartsAreNamedWhenTheyStart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		target      string
		stay, named []string
	}{
		{"lint", []string{"check-versions.sh", "golangci-lint.sh", "shellcheck", "tflint"}, []string{"lint-pins", "lint-go", "lint-shell", "lint-tofu"}},
		{"test-unit", []string{"aws.sh", "race"}, []string{"non-go-tests"}},
		{"lint-go", []string{"golangci-lint.sh"}, nil},
	} {
		t.Run(tc.target, func(t *testing.T) {
			t.Parallel()
			s := testStubs(t)
			for _, tool := range tc.stay {
				s.hook(t, tool, "stay "+tool)
			}
			path := filepath.Join(s.ctl, "stdout")
			out, err := os.Create(path) //nolint:gosec // test temp path
			require.NoError(t, err)
			m := s.start(t, tc.target, []string{"CI=true"}, out)
			require.NoError(t, out.Close())
			pids := s.stayed(t, tc.stay...)
			running := readFileString(t, path)
			for _, name := range tc.named {
				assert.Contains(t, running, "== "+name+": started\n")
			}
			assert.Equal(t, len(tc.named), strings.Count(running, ": started\n"), running)
			require.NoError(t, syscall.Kill(m.cmd.Process.Pid, syscall.SIGTERM))
			m.failsAndLeavesNothing(t, pids)
		})
	}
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

// startedMake is a make that start began. Its output and err are read once done is closed.
type startedMake struct {
	cmd            *exec.Cmd
	done           chan struct{}
	err            error
	stdout, stderr bytes.Buffer
	tmp            string
}

// start starts make TARGET in a process group of its own with a TMPDIR of its own. A nil stdout is kept in
// memory. The cleanup stops make and kills every process that a stub recorded.
func (s partStubs) start(t *testing.T, target string, env []string, stdout *os.File) *startedMake {
	t.Helper()
	m := &startedMake{done: make(chan struct{}), tmp: t.TempDir()}
	m.cmd = exec.CommandContext(t.Context(), "make", target) //nolint:gosec // fixed tool
	m.cmd.Dir = s.root
	m.cmd.Env = s.env(append(env, "TMPDIR="+m.tmp)...)
	m.cmd.Stdout, m.cmd.Stderr = &m.stdout, &m.stderr
	if stdout != nil {
		m.cmd.Stdout = stdout
	}
	m.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	m.cmd.WaitDelay = 5 * time.Second
	require.NoError(t, m.cmd.Start())
	go func() {
		defer close(m.done)
		m.err = m.cmd.Wait()
	}()
	t.Cleanup(func() {
		// A test that gave up early still has make stop its parts, which have process groups of their own.
		_ = syscall.Kill(-m.cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-m.done:
		case <-time.After(time.Minute):
			_ = syscall.Kill(-m.cmd.Process.Pid, syscall.SIGKILL)
		}
		s.killRecorded()
	})
	return m
}

// killRecorded kills what is left of the processes that stubs recorded in ctl.
func (s partStubs) killRecorded() {
	for _, pattern := range []string{"*.pid", "*.child"} {
		files, _ := filepath.Glob(filepath.Join(s.ctl, pattern))
		for _, file := range files {
			data, err := os.ReadFile(file) //nolint:gosec // test temp path
			if pid, convErr := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && convErr == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	}
}

// stayed waits until every name has stayed and returns its process and that process's child.
func (s partStubs) stayed(t *testing.T, names ...string) []int {
	t.Helper()
	var pids []int
	for _, name := range names {
		require.Eventually(t, exists(filepath.Join(s.ctl, name+".pid")), firstRun, 10*time.Millisecond, "%s starts", name)
		for _, file := range []string{name + ".pid", name + ".child"} {
			data, err := os.ReadFile(filepath.Join(s.ctl, file)) //nolint:gosec // test temp path
			require.NoError(t, err)
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			require.NoError(t, err)
			pids = append(pids, pid)
		}
	}
	return pids
}

// gone checks that none of pids is left.
func gone(t *testing.T, pids []int) {
	t.Helper()
	for _, pid := range pids {
		assert.Eventually(t, func() bool { return syscall.Kill(pid, 0) != nil }, 5*time.Second, 10*time.Millisecond,
			"%d is left", pid)
	}
}

// failsAndLeavesNothing checks that make exits with a failure and leaves no process of pids and no temporary file.
func (m *startedMake) failsAndLeavesNothing(t *testing.T, pids []int) {
	t.Helper()
	select {
	case <-m.done:
		require.Error(t, m.err, "make fails: %s%s", m.stdout.String(), m.stderr.String())
	case <-time.After(time.Minute):
		t.Fatalf("%v did not exit", m.cmd.Args)
	}
	gone(t, pids)
	left, err := os.ReadDir(m.tmp)
	require.NoError(t, err)
	assert.Empty(t, left, "no temporary file is left")
}

// signalled starts make TARGET, waits until every name has stayed, signals make alone or its process group (as
// a terminal does), and checks that make fails and that no stayed process or child of one is left.
func (s partStubs) signalled(t *testing.T, target string, env []string, sig syscall.Signal, group bool, stayed ...string) *startedMake {
	t.Helper()
	m := s.start(t, target, env, nil)
	pids := s.stayed(t, stayed...)
	to := m.cmd.Process.Pid
	if group {
		to = -to
	}
	require.NoError(t, syscall.Kill(to, sig))
	m.failsAndLeavesNothing(t, pids)
	return m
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
	{"QUIT to the group", syscall.SIGQUIT, true},
}

// The parts write to files, so once all have started the first that ends is the first write to the broken stdout.
func TestLintStopsItsPartsWhenStdoutIsBroken(t *testing.T) {
	t.Parallel()
	tools := []string{"golangci-lint.sh", "shellcheck", "tflint"}
	for _, tc := range []struct {
		name   string
		signal bool
	}{
		{"a part ends and cannot be printed", false},
		{"TERM, after which nothing can be printed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newPartStubs(t)
			for _, tool := range tools {
				s.hook(t, tool, "stay "+tool)
			}
			if tc.signal {
				s.hook(t, "check-versions.sh", "stay check-versions.sh")
			} else {
				waits := []string{"waitfor broken"}
				for _, tool := range tools {
					waits = append(waits, "waitfor "+tool+".pid")
				}
				s.hook(t, "check-versions.sh", strings.Join(waits, "; "))
			}
			read, write, err := os.Pipe()
			require.NoError(t, err)
			m := s.start(t, "lint", nil, write)
			require.NoError(t, write.Close())
			pids := s.stayed(t, tools...)
			require.NoError(t, read.Close())
			writeFile(t, filepath.Join(s.ctl, "broken"), "", 0o600)
			if tc.signal {
				pids = append(pids, s.stayed(t, "check-versions.sh")...)
				require.NoError(t, syscall.Kill(m.cmd.Process.Pid, syscall.SIGTERM))
			}
			m.failsAndLeavesNothing(t, pids)
			assert.Contains(t, m.stderr.String(), "BrokenPipeError")
		})
	}
}

// The first line that says a part started is then the first write, and the part is already running.
func TestLintStopsAPartWhenStdoutIsBrokenFromTheStart(t *testing.T) {
	t.Parallel()
	s := newPartStubs(t)
	// The stub has run once, so a part that was left would record itself at once.
	require.Equal(t, 0, s.make(t, "lint-pins").code)
	s.hook(t, "check-versions.sh", "stay check-versions.sh")
	read, write, err := os.Pipe()
	require.NoError(t, err)
	require.NoError(t, read.Close())
	m := s.start(t, "lint", []string{"LINT_JOBS=1"}, write)
	require.NoError(t, write.Close())
	m.failsAndLeavesNothing(t, nil)
	assert.Contains(t, m.stderr.String(), "BrokenPipeError")
	left := func() bool {
		data, err := os.ReadFile(filepath.Join(s.ctl, "check-versions.sh.pid"))
		pid, convErr := strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil && convErr == nil && syscall.Kill(pid, 0) == nil
	}
	assert.Never(t, left, 3*time.Second, 50*time.Millisecond, "the part is left running")
}

func TestLintRefusesAClosedStdout(t *testing.T) {
	t.Parallel()
	s := newPartStubs(t)
	makePath, err := exec.LookPath("make")
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", `exec "$0" lint >&-`, makePath) //nolint:gosec // fixed command
	cmd.Dir = s.root
	cmd.Env = s.env()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	require.Error(t, cmd.Run())
	assert.Contains(t, stderr.String(), "make lint: standard output is closed")
	assert.Empty(t, s.log(t), "no part ran")
}

// A Popen that raises, as one that cannot fork does, ends the program while another part runs.
func TestLintStopsItsPartsWhenOneCannotStart(t *testing.T) {
	t.Parallel()
	s := newPartStubs(t)
	_, program, found := strings.Cut(readRepoFile(t, "Makefile"), "\ndefine RUN_PARTS_PY\n")
	require.True(t, found)
	program, _, found = strings.Cut(program, "\nendef\n")
	require.True(t, found)
	t.Cleanup(s.killRecorded)
	// "ends" leaves room for the part that cannot start, once "stays" has recorded its processes.
	cmd := exec.CommandContext(t.Context(), "/usr/bin/python3", "-I", "-B", "-c", program, "run", "2", "/bin/bash", //nolint:gosec // the repo's own program
		"stays", "sleep "+strconv.Itoa(int(stayFor.Seconds()))+" & echo $! >stays.child; echo $$ >stays.tmp; mv stays.tmp stays.pid; wait",
		"ends", "while [ ! -e stays.pid ]; do sleep 0.05; done",
		"--", "missing", filepath.Join(s.ctl, "missing"))
	cmd.Dir = s.ctl
	cmd.Env = []string{"PATH=/usr/bin:/bin", "DRYDOCK_ECHO_EACH=:"}
	out, err := cmd.CombinedOutput()
	require.Error(t, err, string(out))
	assert.Contains(t, string(out), "FileNotFoundError")
	gone(t, s.stayed(t, "stays"))
}

// A part that ignores TERM is killed once the grace is over. The fixture's copy of the Makefile gets a short grace:
// the Makefile has no variable or environment setting that could shorten a real run's.
func TestLintKillsAPartThatIgnoresTERM(t *testing.T) {
	t.Parallel()
	s := newPartStubs(t)
	makefile := filepath.Join(s.root, "Makefile")
	data, err := os.ReadFile(makefile) //nolint:gosec // test temp path
	require.NoError(t, err)
	const grace = "deadline = time.monotonic() + 30\n"
	require.Contains(t, string(data), grace)
	writeFile(t, makefile, strings.Replace(string(data), grace, "deadline = time.monotonic() + 1\n", 1), 0o600)
	s.hook(t, "golangci-lint.sh", `trap "" TERM; stay golangci-lint.sh`)
	s.signalled(t, "lint", nil, syscall.SIGTERM, false, "golangci-lint.sh")
}

// A stopped run shows what its parts had written and names those it stopped.
func TestStopPrintsWhatThePartsWrote(t *testing.T) {
	t.Parallel()
	t.Run("make lint: the parts it stops", func(t *testing.T) {
		t.Parallel()
		s := newPartStubs(t)
		s.hook(t, "golangci-lint.sh", "stay golangci-lint.sh")
		s.hook(t, "shellcheck", "stay shellcheck")
		m := s.signalled(t, "lint", []string{"LINT_JOBS=7"}, syscall.SIGTERM, false, "golangci-lint.sh", "shellcheck")
		out := m.stdout.String()
		assert.Contains(t, out, "== lint-go: stopped\n+ go mod tidy -diff\nout go mod tidy -diff\n+ hack/golangci-lint.sh run\nout golangci-lint.sh run\n")
		assert.Contains(t, out, "== lint-shell: stopped\n+ shellcheck ")
		_, named, found := strings.Cut(m.stderr.String(), "make lint: stopped while running: ")
		require.True(t, found, m.stderr.String())
		named, _, _ = strings.Cut(named, "\n")
		assert.Subset(t, strings.Fields(named), []string{"lint-go", "lint-shell"})
	})
	t.Run("make test-unit: a finished part whose output was held", func(t *testing.T) {
		t.Parallel()
		s := testStubs(t)
		s.hook(t, "aws.sh", `echo $PPID >"$D/shell.tmp"; mv "$D/shell.tmp" "$D/shell"`)
		// The race run stays once the shell of the other part is gone, which is when the runner has reaped it.
		s.hook(t, "race", `waitfor shell; while kill -0 "$(cat "$D/shell")" 2>/dev/null; do sleep 0.05; done; stay race`)
		m := s.signalled(t, "test-unit", []string{"CI=true"}, syscall.SIGTERM, false, "race")
		assert.Contains(t, m.stdout.String(), "== non-go-tests: ok\n+ hack/aws.sh test\nout aws.sh test\n")
		assert.Contains(t, m.stderr.String(), "make test-unit: stopped while running: go-tests\n")
	})
}

func TestLintStopsItsPartsOnASignal(t *testing.T) {
	t.Parallel()
	for _, tc := range signalCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newPartStubs(t)
			// The four parts that the default runs at once; the other three never start.
			tools := []string{"check-versions.sh", "golangci-lint.sh", "shellcheck", "tflint"}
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

// A part run alone is run by the program that runs make lint, so a signal that reaches make alone still stops what
// the part started. Its output is not held: it is in the file while the part still runs.
func TestLintStopsAPartRunAlone(t *testing.T) {
	t.Parallel()
	stop := func(t *testing.T, target, tool string, sig syscall.Signal, group bool) {
		t.Helper()
		s := newPartStubs(t)
		s.hook(t, tool, "stay "+tool)
		out, err := os.Create(filepath.Join(s.ctl, "stdout"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = out.Close() })
		m := s.start(t, target, nil, out)
		pids := s.stayed(t, tool)
		printed, err := os.ReadFile(out.Name())
		require.NoError(t, err)
		quoted := regexp.QuoteMeta(tool)
		assert.Regexp(t, `(?m)^\+ .*`+quoted+`.*\nout `+quoted, string(printed), "the command, then its output")
		to := m.cmd.Process.Pid
		if group {
			to = -to
		}
		require.NoError(t, syscall.Kill(to, sig))
		m.failsAndLeavesNothing(t, pids)
	}
	for _, p := range lintParts {
		t.Run(p.name+": TERM to make", func(t *testing.T) {
			t.Parallel()
			stop(t, p.name, p.tool, syscall.SIGTERM, false)
		})
	}
	for _, tc := range signalCases {
		if !tc.group {
			continue
		}
		t.Run("lint-cloud: "+tc.name, func(t *testing.T) {
			t.Parallel()
			stop(t, "lint-cloud", "aws.sh", tc.sig, tc.group)
		})
	}
}

// The shell of a part dies on TERM at once. What it started has the grace too, not only the shell.
func TestLintStopsWaitForAChildThatOutlivesItsShell(t *testing.T) {
	t.Parallel()
	s := newPartStubs(t)
	// The child is ready once its trap is set. On TERM it cleans up for a while and then says so.
	s.hook(t, "aws.sh", `(trap 'sleep 2; : >"$D/cleaned"; exit' TERM; waitfor aws.sh.child; : >"$D/ready"; waitfor never) &
echo $! >"$D/child.tmp"; mv "$D/child.tmp" "$D/aws.sh.child"; wait`)
	m := s.start(t, "lint-cloud", nil, nil)
	require.Eventually(t, exists(filepath.Join(s.ctl, "ready")), firstRun, 10*time.Millisecond, "the child is ready")
	data, err := os.ReadFile(filepath.Join(s.ctl, "aws.sh.child"))
	require.NoError(t, err)
	child, err := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	require.NoError(t, syscall.Kill(m.cmd.Process.Pid, syscall.SIGTERM))
	m.failsAndLeavesNothing(t, []int{child})
	assert.FileExists(t, filepath.Join(s.ctl, "cleaned"), "the child finished its clean-up")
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
			failed []string // in either order
		}{
			{"both pass", nil, nil},
			{"the tofu tests fail", []string{"aws.sh"}, []string{"non-go-tests"}},
			{"the Python tests fail", []string{"python"}, []string{"non-go-tests"}},
			{"the race run fails", []string{"race"}, []string{"go-tests (exit 1)"}},
			{"both fail", []string{"aws.sh", "race"}, []string{"non-go-tests go-tests (exit 1)", "go-tests (exit 1) non-go-tests"}},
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
				nonGo := strings.LastIndex(res.stdout, "== non-go-tests: ")
				require.GreaterOrEqual(t, nonGo, 0, res.stdout+res.stderr)
				assert.Greater(t, nonGo, strings.Index(res.stdout, "race-second\n"), "printed after the race run ends")
				assert.Contains(t, res.stdout[nonGo:], "out aws.sh test\naws-second\n")
				if !slices.Contains(tc.fail, "aws.sh") {
					assert.FileExists(t, filepath.Join(s.ctl, "python.ran"))
				}
				if tc.failed == nil {
					assert.Equal(t, 0, res.code, res.stdout+res.stderr)
					assert.Contains(t, res.stdout, "total coverage: 90.0%")
					assert.NotContains(t, res.stderr, "failed: ")
					return
				}
				assert.NotEqual(t, 0, res.code)
				assert.NotContains(t, res.stdout, "total coverage", "the gate does not run")
				_, named, found := strings.Cut(res.stderr, "make "+target+": failed: ")
				require.True(t, found, res.stderr)
				named, _, _ = strings.Cut(named, "\n")
				assert.Contains(t, tc.failed, named)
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
