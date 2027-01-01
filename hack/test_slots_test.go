package hack_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slotRun is one hack/test-slots.py process under test. The script execs the command, so the process is the command.
type slotRun struct {
	cmd    *exec.Cmd
	stdout bytes.Buffer
	stderr syncBuffer
	done   chan struct{}
	code   int
}

// syncBuffer is a bytes.Buffer the test reads while the process still writes to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// slotEnv is the environment of a run: its own cache directory (so no run sees another's slots, or the developer's
// real ones) and a fast poll. A negative slots leaves DRYDOCK_TEST_SLOTS unset.
func slotEnv(cache string, slots int, extra ...string) []string {
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + cache, "XDG_CACHE_HOME=" + cache, "DRYDOCK_TEST_SLOTS_POLL=0.05"}
	if slots >= 0 {
		env = append(env, "DRYDOCK_TEST_SLOTS="+strconv.Itoa(slots))
	}
	return append(env, extra...)
}

func startSlots(t *testing.T, env []string, command ...string) *slotRun {
	t.Helper()
	r := &slotRun{done: make(chan struct{})}
	r.cmd = exec.CommandContext(t.Context(), "/usr/bin/python3", append([]string{"-I", "-B", filepath.Join(repoRoot(t), "hack", "test-slots.py")}, command...)...) //nolint:gosec // the repository's own script
	r.cmd.Env = env
	r.cmd.Stdout, r.cmd.Stderr = &r.stdout, &r.stderr
	require.NoError(t, r.cmd.Start())
	go func() {
		defer close(r.done)
		var ee *exec.ExitError
		if errors.As(r.cmd.Wait(), &ee) {
			r.code = ee.ExitCode()
		}
	}()
	t.Cleanup(func() {
		_ = r.cmd.Process.Kill()
		<-r.done
	})
	return r
}

func (r *slotRun) wait(t *testing.T) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(30 * time.Second):
		t.Fatalf("test-slots.py did not finish; stderr: %s", r.stderr.String())
	}
}

func (r *slotRun) waits() bool { return strings.Contains(r.stderr.String(), "waiting") }

// holder is a command that creates DIR/NAME and stays until DIR/stop exists.
func holder(dir, name string) []string {
	return []string{"/bin/sh", "-c", `: > "$1/$2"; while [ ! -f "$1/stop" ]; do sleep 0.02; done`, "sh", dir, name}
}

func ran(dir, name string) []string {
	return []string{"/bin/sh", "-c", `: > "$1/$2"`, "sh", dir, name}
}

// slotFree reports whether nothing holds slot N of cache.
func slotFree(t *testing.T, cache string, n int) bool {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(cache, "drydock", "test-slots", "slot."+strconv.Itoa(n)), os.O_RDWR, 0) //nolint:gosec // test temp path
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return true
	}
	require.ErrorIs(t, err, syscall.EWOULDBLOCK)
	return false
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	require.Eventually(t, cond, 20*time.Second, 10*time.Millisecond, what)
}

func exists(path string) func() bool {
	return func() bool { _, err := os.Stat(path); return err == nil }
}

func TestTestSlotsHoldsASlotWhileTheCommandRuns(t *testing.T) {
	t.Parallel()
	cache, dir := t.TempDir(), t.TempDir()
	r := startSlots(t, slotEnv(cache, 1), holder(dir, "started")...)
	eventually(t, "the command starts", exists(filepath.Join(dir, "started")))
	assert.False(t, slotFree(t, cache, 1), "the slot is held while the command runs")

	writeFile(t, filepath.Join(dir, "stop"), "x", 0o600)
	r.wait(t)
	assert.Equal(t, 0, r.code, r.stderr.String())
	assert.True(t, slotFree(t, cache, 1), "the slot is free once it exits")
	assert.False(t, r.waits())
}

func TestTestSlotsPassesTheExitCodeOn(t *testing.T) {
	t.Parallel()
	for _, code := range []int{0, 7} {
		r := startSlots(t, slotEnv(t.TempDir(), 1), "/bin/sh", "-c", "exit "+strconv.Itoa(code))
		r.wait(t)
		assert.Equal(t, code, r.code, r.stderr.String())
	}
}

func TestTestSlotsWaitsWhileAllSlotsAreTaken(t *testing.T) {
	t.Parallel()
	cache, dir := t.TempDir(), t.TempDir()
	env := slotEnv(cache, 2)
	first := startSlots(t, env, holder(dir, "first")...)
	second := startSlots(t, env, holder(dir, "second")...)
	eventually(t, "both start", func() bool { return exists(filepath.Join(dir, "first"))() && exists(filepath.Join(dir, "second"))() })

	third := startSlots(t, env, ran(dir, "third")...)
	eventually(t, "the third run says it waits", third.waits)
	time.Sleep(300 * time.Millisecond) // several polls
	assert.NoFileExists(t, filepath.Join(dir, "third"), "the command does not run while the slots are taken")
	assert.Equal(t, 1, strings.Count(third.stderr.String(), "waiting"), "it says so once, not on every poll")

	writeFile(t, filepath.Join(dir, "stop"), "x", 0o600)
	first.wait(t)
	second.wait(t)
	third.wait(t)
	assert.Equal(t, 0, third.code, third.stderr.String())
	assert.FileExists(t, filepath.Join(dir, "third"), "it runs once a slot is free")
}

// The kernel frees the lock when its holder dies, whatever the signal, so a killed run leaks no slot.
func TestTestSlotsIsFreedWhenTheHolderIsKilled(t *testing.T) {
	t.Parallel()
	cache, dir := t.TempDir(), t.TempDir()
	env := slotEnv(cache, 1)
	first := startSlots(t, env, "/bin/sh", "-c", `: > "$1/started"; exec sleep 60`, "sh", dir)
	eventually(t, "the command starts", exists(filepath.Join(dir, "started")))
	second := startSlots(t, env, ran(dir, "second")...)
	eventually(t, "the second run waits", second.waits)

	require.NoError(t, first.cmd.Process.Signal(syscall.SIGKILL))
	second.wait(t)
	assert.Equal(t, 0, second.code, second.stderr.String())
	assert.FileExists(t, filepath.Join(dir, "second"))
}

// Children inherit the lock: the slot stays taken until the last of them exits, not only the command.
func TestTestSlotsIsHeldByTheCommandsChildren(t *testing.T) {
	t.Parallel()
	cache, dir := t.TempDir(), t.TempDir()
	env := slotEnv(cache, 1)
	first := startSlots(t, env, "/bin/sh", "-c", `sleep 60 >/dev/null 2>&1 & echo $! > "$1/child"`, "sh", dir)
	first.wait(t)
	assert.Equal(t, 0, first.code, first.stderr.String())
	data, err := os.ReadFile(filepath.Join(dir, "child")) //nolint:gosec // test temp path
	require.NoError(t, err)
	child, err := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })

	second := startSlots(t, env, ran(dir, "second")...)
	eventually(t, "the second run waits for the child", second.waits)
	assert.NoFileExists(t, filepath.Join(dir, "second"))

	require.NoError(t, syscall.Kill(child, syscall.SIGKILL))
	second.wait(t)
	assert.Equal(t, 0, second.code, second.stderr.String())
}

func TestTestSlotsSkipsInCI(t *testing.T) {
	t.Parallel()
	t.Run("CI=true runs the command at once and takes no slot", func(t *testing.T) {
		t.Parallel()
		cache := t.TempDir()
		r := startSlots(t, slotEnv(cache, 1, "CI=true"), "/bin/sh", "-c", "exit 3")
		r.wait(t)
		assert.Equal(t, 3, r.code, "the command's exit code is the script's")
		assert.NoDirExists(t, filepath.Join(cache, "drydock"), "no slot directory in CI")
		assert.False(t, r.waits())
	})
	for _, ci := range []string{"CI=false", "CI=1", "CI="} {
		t.Run(ci+" takes a slot", func(t *testing.T) {
			t.Parallel()
			cache := t.TempDir()
			r := startSlots(t, slotEnv(cache, 1, ci), "/bin/sh", "-c", "exit 0")
			r.wait(t)
			assert.Equal(t, 0, r.code, r.stderr.String())
			assert.DirExists(t, filepath.Join(cache, "drydock", "test-slots"))
		})
	}
}

func TestTestSlotsRefusesBadInput(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		env  func(cache string) []string
		args []string
		want string
	}{
		{"no command", func(c string) []string { return slotEnv(c, 4) }, nil, "usage"},
		{"zero slots", func(c string) []string { return slotEnv(c, 0) }, []string{"/bin/true"}, "DRYDOCK_TEST_SLOTS must be a positive integer"},
		{"a slot count that is not a number", func(c string) []string { return slotEnv(c, 4, "DRYDOCK_TEST_SLOTS=four") }, []string{"/bin/true"}, "DRYDOCK_TEST_SLOTS must be a positive integer"},
		{"a negative slot count", func(c string) []string { return slotEnv(c, 4, "DRYDOCK_TEST_SLOTS=-1") }, []string{"/bin/true"}, "DRYDOCK_TEST_SLOTS must be a positive integer"},
		{"a poll that is not a number", func(c string) []string { return slotEnv(c, 4, "DRYDOCK_TEST_SLOTS_POLL=soon") }, []string{"/bin/true"}, "DRYDOCK_TEST_SLOTS_POLL must be a number"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := startSlots(t, tc.env(t.TempDir()), tc.args...)
			r.wait(t)
			assert.Equal(t, 1, r.code, r.stderr.String())
			assert.Contains(t, r.stderr.String(), tc.want)
		})
	}
}

func TestTestSlotsDefaultsToFourSlotsUnderTheHomeCache(t *testing.T) {
	t.Parallel()
	home, dir := t.TempDir(), t.TempDir()
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + home, "DRYDOCK_TEST_SLOTS_POLL=0.05"}
	for i := range 4 {
		startSlots(t, env, holder(dir, "holder"+strconv.Itoa(i))...)
	}
	for i := range 4 {
		eventually(t, "holder starts", exists(filepath.Join(dir, "holder"+strconv.Itoa(i))))
	}
	assert.DirExists(t, filepath.Join(home, ".cache", "drydock", "test-slots"))
	fifth := startSlots(t, env, ran(dir, "fifth")...)
	eventually(t, "the fifth run waits", fifth.waits)
	assert.Contains(t, fifth.stderr.String(), "all 4 slots")
	assert.NoFileExists(t, filepath.Join(dir, "fifth"))
	writeFile(t, filepath.Join(dir, "stop"), "x", 0o600)
	fifth.wait(t)
	assert.Equal(t, 0, fifth.code, fifth.stderr.String())
}

// recipeLine is the line of `make -n ARGS` that runs the Go tests, for a target and any variables in args.
func recipeLine(t *testing.T, args ...string) string {
	t.Helper()
	res := makeFixture(t).make(t, append([]string{"-n"}, args...)...)
	require.Equal(t, 0, res.code, res.stderr)
	for _, l := range strings.Split(res.stdout, "\n") {
		if strings.Contains(l, "hack/test-slots.py") {
			return l
		}
	}
	t.Fatalf("no go test line in the recipe: %s", res.stdout)
	return ""
}

// recipeScript is the shell script that the line of recipeLine runs in its slot.
func recipeScript(t *testing.T, target string) string {
	t.Helper()
	line := recipeLine(t, target)
	_, rest, ok := strings.Cut(line, " -c '")
	require.True(t, ok, line)
	return strings.TrimSuffix(rest, "'")
}

// TestMakeTestRacesEveryPackageButHack: make test takes a slot for its Go test runs, keeps the race detector and
// the coverage profile CI reads (coverage.out) for the other packages, and runs ./hack, whose tests mostly exec
// scripts, without the race detector.
func TestMakeTestRacesEveryPackageButHack(t *testing.T) {
	t.Parallel()
	line := recipeLine(t, "test")
	assert.Contains(t, line, "/usr/bin/python3 -I -B hack/test-slots.py", "the Go runs hold a slot")
	list, race, hack := strings.Index(line, "pkgs=$(go list ./...) || exit 1"), strings.Index(line, "go test -race"), strings.Index(line, "go test -timeout 40m ./hack")
	require.True(t, list >= 0 && list < race && race < hack, "list, then the race run, then ./hack: %s", line)
	assert.Contains(t, line[race:hack], "-timeout 40m -coverprofile=coverage.out")
	assert.Contains(t, line[race:hack], `grep -v "/hack$"`, "./hack is left out of the race run")
	assert.NotContains(t, line[hack:], "-race")
	workflow := readRepoFile(t, ".github", "workflows", "ci.yml")
	for _, target := range []string{"test-unit", "test-hack"} {
		assert.Contains(t, workflow, "run: make "+target+" TEST_TIMEOUT=10m\n", "CI calls the two halves of make test")
		assert.Contains(t, recipeLine(t, target), " -timeout 40m ", "the default of make %s", target)
		inCI := recipeLine(t, target, "TEST_TIMEOUT=10m")
		assert.Contains(t, inCI, " -timeout 10m ", "make %s takes CI's shorter limit", target)
		assert.NotContains(t, inCI, "40m", "make %s", target)
	}

	// The pipeline drops the hack package and nothing else: hack/crdschemas keeps its race run.
	cmd := exec.CommandContext(t.Context(), "go", "list", "./...")
	cmd.Dir = repoRoot(t)
	out, err := cmd.Output()
	require.NoError(t, err)
	var kept, dropped []string
	for _, pkg := range strings.Fields(string(out)) {
		if strings.HasSuffix(pkg, "/hack") {
			dropped = append(dropped, pkg)
		} else {
			kept = append(kept, pkg)
		}
	}
	assert.Len(t, dropped, 1)
	assert.Contains(t, kept, "github.com/HMetcalfeW/drydock/hack/crdschemas")
}

// TestMakeTestSplitRunsWhatTestRuns: CI runs make test-unit and make test-hack on two runners, so together they
// must run what make test runs: the same tofu and Python tests, coverage gate, packages, flags and timeouts.
func TestMakeTestSplitRunsWhatTestRuns(t *testing.T) {
	t.Parallel()
	f := makeFixture(t) // one fixture: the recipes hold its path
	recipe := func(target string) (slot string, rest []string) {
		res := f.make(t, "-n", target)
		require.Equal(t, 0, res.code, res.stderr)
		for _, line := range strings.Split(strings.TrimSpace(strings.ReplaceAll(res.stdout, "\\\n", "")), "\n") {
			if !strings.Contains(line, "hack/test-slots.py") {
				rest = append(rest, line)
				continue
			}
			require.Empty(t, slot, "%s takes one slot", target)
			slot = line
		}
		require.NotEmpty(t, slot, "%s holds a slot for its Go tests", target)
		return slot, rest
	}
	all, allRest := recipe("test")
	unit, unitRest := recipe("test-unit")
	hack, hackRest := recipe("test-hack")
	require.Len(t, unitRest, 1, "the coverage gate: %q", unitRest)
	assert.Equal(t, allRest, unitRest)
	assert.Empty(t, hackRest)

	// The tofu and Python tests stand before the Go run on its line, the same for both (lint_target_test.go
	// runs them). Only the script of the Go run itself is run below.
	beside := func(line string) (nonGo, script string) {
		nonGo, script, ok := strings.Cut(line, " -c '")
		require.True(t, ok, line)
		_, nonGo, _ = strings.Cut(nonGo, "non-go-tests ")
		return nonGo, strings.TrimSuffix(script, "'")
	}
	allNonGo, all := beside(all)
	unitNonGo, unit := beside(unit)
	_, hack = beside(hack)
	assert.Contains(t, unitNonGo, "hack/aws.sh test && /usr/bin/python3 -I -B -m unittest discover -s hack")
	assert.Equal(t, allNonGo, unitNonGo)

	// run runs one recipe script against a stub go and returns its exit code and go calls other than list.
	run := func(t *testing.T, line, listBody string, extra ...string) (int, []string) {
		t.Helper()
		bin, log := t.TempDir(), filepath.Join(t.TempDir(), "go.log")
		writeFile(t, filepath.Join(bin, "go"), "#!/bin/sh\nif [ \"$1\" = list ]; then\n"+listBody+"\nfi\n"+
			"if [ \"$1\" = tool ]; then echo \"total: (statements) $COVERED%\"; exit 0; fi\necho \"$*\" >> '"+log+"'\n"+
			"case \"$*\" in *-race*) exit \"${RACE_RC:-0}\" ;; *) exit \"${HACK_RC:-0}\" ;; esac\n", 0o700)
		cmd := exec.CommandContext(t.Context(), "/bin/bash", "-p", "-c", line) //nolint:gosec // the Makefile's own recipe
		cmd.Dir = repoRoot(t)
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "TMPDIR=" + t.TempDir(), "CI=true"}, extra...)
		code := 0
		var ee *exec.ExitError
		if err := cmd.Run(); errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			require.NoError(t, err)
		}
		calls, err := os.ReadFile(log) //nolint:gosec // test temp path
		if errors.Is(err, os.ErrNotExist) {
			return code, nil
		}
		require.NoError(t, err)
		return code, strings.Split(strings.TrimSpace(string(calls)), "\n")
	}
	const list = "printf '%s\\n' example.test/a example.test/hack example.test/hack/crdschemas; exit 0"

	code, allCalls := run(t, all, list)
	require.Equal(t, 0, code)
	code, unitCalls := run(t, unit, list)
	require.Equal(t, 0, code)
	code, hackCalls := run(t, hack, list)
	require.Equal(t, 0, code)
	assert.Equal(t, []string{"test -race -timeout 40m -coverprofile=coverage.out example.test/a example.test/hack/crdschemas"}, unitCalls)
	assert.Equal(t, []string{"test -timeout 40m ./hack"}, hackCalls)
	assert.ElementsMatch(t, allCalls, append(unitCalls, hackCalls...))

	code, _ = run(t, unit, list, "RACE_RC=1")
	assert.NotEqual(t, 0, code, "a failing race run fails make test-unit")
	code, calls := run(t, unit, "exit 1")
	assert.NotEqual(t, 0, code, "a failing go list fails make test-unit")
	assert.Empty(t, calls, "no go test ran")
	code, _ = run(t, hack, list, "HACK_RC=1")
	assert.NotEqual(t, 0, code, "a failing ./hack run fails make test-hack")

	gate := strings.TrimPrefix(unitRest[0], "@")
	code, _ = run(t, gate, list, "COVERED=85.0")
	assert.Equal(t, 0, code, "85.0%% passes the gate")
	code, _ = run(t, gate, list, "COVERED=84.9")
	assert.NotEqual(t, 0, code, "below 85.0%% fails the gate")
}

// TestMakeTestRecipeRunsGoTest runs the recipe's shell against a stub go: it races the listed packages but not
// ./hack, runs ./hack even when the race run fails, and fails when either run or go list does.
func TestMakeTestRecipeRunsGoTest(t *testing.T) {
	t.Parallel()
	script := recipeScript(t, "test")
	run := func(t *testing.T, listBody string, extra ...string) (int, []string, string) {
		t.Helper()
		bin, tmp, log := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "go.log")
		writeFile(t, filepath.Join(bin, "go"), "#!/bin/sh\nif [ \"$1\" = list ]; then\n"+listBody+"\nfi\necho \"$*\" >> '"+log+"'\n"+
			"case \"$*\" in *-race*) echo 'race-output-sentinel'; exit \"${RACE_RC:-0}\" ;; *) echo 'hack-output-sentinel'; exit \"${HACK_RC:-0}\" ;; esac\n", 0o700)
		cmd := exec.CommandContext(t.Context(), "/bin/bash", "-p", "-c", script) //nolint:gosec // the Makefile's own recipe
		cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "TMPDIR=" + tmp}, extra...)
		var out bytes.Buffer
		cmd.Stdout = &out
		code := 0
		var ee *exec.ExitError
		if err := cmd.Run(); errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			require.NoError(t, err)
		}
		left, readErr := os.ReadDir(tmp)
		require.NoError(t, readErr)
		assert.Empty(t, left, "no temp file left in TMPDIR on exit")
		calls, err := os.ReadFile(log) //nolint:gosec // test temp path
		if errors.Is(err, os.ErrNotExist) {
			return code, nil, out.String()
		}
		require.NoError(t, err)
		return code, strings.Split(strings.TrimSpace(string(calls)), "\n"), out.String()
	}
	const list = "printf '%s\\n' example.test/a example.test/hack example.test/hack/crdschemas; exit 0"
	wantRace := "test -race -timeout 40m -coverprofile=coverage.out example.test/a example.test/hack/crdschemas"
	wantHack := "test -timeout 40m ./hack"

	code, calls, out := run(t, list)
	assert.Equal(t, 0, code)
	assert.ElementsMatch(t, []string{wantRace, wantHack}, calls, "every package but hack races while ./hack runs concurrently")
	assert.Contains(t, out, "hack-output-sentinel", "buffered ./hack output is printed")

	code, calls, out = run(t, list, "RACE_RC=1")
	assert.NotEqual(t, 0, code, "a failing race run fails the recipe")
	assert.ElementsMatch(t, []string{wantRace, wantHack}, calls, "./hack still runs")
	assert.Contains(t, out, "hack-output-sentinel", "buffered ./hack output is printed when race fails")

	code, calls, out = run(t, list, "HACK_RC=1")
	assert.NotEqual(t, 0, code, "a failing ./hack run fails the recipe")
	assert.ElementsMatch(t, []string{wantRace, wantHack}, calls)
	assert.Contains(t, out, "hack-output-sentinel", "buffered ./hack output is printed when ./hack fails")

	code, calls, _ = run(t, "echo 'go list failed' >&2; exit 1")
	assert.NotEqual(t, 0, code, "a failing go list fails the recipe")
	assert.Empty(t, calls, "no go test ran")
}

// TestMakeTestStopsItsGoRunsOnASignal: a signal to the recipe of make test, or of either half that CI runs, ends
// each go test it started with everything that run started, and leaves no temp file.
func TestMakeTestStopsItsGoRunsOnASignal(t *testing.T) {
	t.Parallel()
	const list = "printf '%s\\n' example.test/a example.test/hack example.test/hack/crdschemas; exit 0"
	for _, target := range []struct {
		name string
		tags []string // the go test runs it starts, as the stub names them
	}{
		{"test", []string{"race", "hack"}},
		{"test-unit", []string{"race"}},
		{"test-hack", []string{"hack"}},
	} {
		script := recipeScript(t, target.name)
		var markerNames []string
		for _, tag := range target.tags {
			markerNames = append(markerNames, tag+".pid", tag+".desc.pid")
		}
		for _, sigCase := range []struct {
			name     string
			sig      syscall.Signal
			wantCode int
		}{
			{"SIGINT", syscall.SIGINT, 130},
			{"SIGTERM", syscall.SIGTERM, 143},
		} {
			t.Run("make "+target.name+" on "+sigCase.name, func(t *testing.T) {
				t.Parallel()
				bin, tmp, markerDir := t.TempDir(), t.TempDir(), t.TempDir()
				writeFile(t, filepath.Join(bin, "go"), "#!/bin/sh\n"+
					"if [ \"$1\" = list ]; then "+list+"; fi\n"+
					"case \"$*\" in *-race*) tag=race ;; *) tag=hack ;; esac\n"+
					"echo $$ > '"+markerDir+"/'\"$tag\"'.pid'\n"+
					"sleep 60 &\n"+
					"echo $! > '"+markerDir+"/'\"$tag\"'.desc.pid'\n"+
					"wait\n", 0o700)
				cmd := exec.CommandContext(t.Context(), "/bin/bash", "-p", "-c", script) //nolint:gosec // the Makefile's own recipe
				cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "TMPDIR=" + tmp}
				require.NoError(t, cmd.Start())
				done := make(chan struct{})
				var waitErr error
				go func() {
					defer close(done)
					waitErr = cmd.Wait()
				}()
				t.Cleanup(func() {
					_ = cmd.Process.Kill()
					<-done
				})

				eventually(t, "every go test run and its descendant start", func() bool {
					for _, m := range markerNames {
						if !exists(filepath.Join(markerDir, m))() {
							return false
						}
					}
					return true
				})
				readPID := func(name string) int {
					t.Helper()
					var pid int
					require.Eventually(t, func() bool {
						data, err := os.ReadFile(filepath.Join(markerDir, name)) //nolint:gosec // test temp path
						if err != nil {
							return false
						}
						n, err := strconv.Atoi(strings.TrimSpace(string(data)))
						if err != nil {
							return false
						}
						pid = n
						return true
					}, 5*time.Second, 10*time.Millisecond)
					return pid
				}
				pids := make(map[string]int, len(markerNames))
				for _, m := range markerNames {
					pid := readPID(m)
					pids[m] = pid
					t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
				}

				require.NoError(t, cmd.Process.Signal(sigCase.sig))
				select {
				case <-done:
					var ee *exec.ExitError
					require.ErrorAs(t, waitErr, &ee)
					assert.Equal(t, sigCase.wantCode, ee.ExitCode())
				case <-time.After(15 * time.Second):
					t.Fatalf("recipe did not exit after %s", sigCase.name)
				}
				for _, m := range markerNames {
					require.Eventually(t, func() bool {
						return errors.Is(syscall.Kill(pids[m], 0), syscall.ESRCH)
					}, 5*time.Second, 10*time.Millisecond, "%s (%d) must be gone after %s", m, pids[m], sigCase.name)
				}
				left, readErr := os.ReadDir(tmp)
				require.NoError(t, readErr)
				assert.Empty(t, left, "no temp file left in TMPDIR after %s", sigCase.name)
			})
		}
	}
}
