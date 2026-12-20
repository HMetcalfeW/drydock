package hack_test

import (
	"bytes"
	"errors"
	"io/fs"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests in this package run in parallel and write executable fixtures that they then execute. On
// Linux, a parallel test that forks while a fixture's write descriptor is still open leaves that
// descriptor in the child until it execs, and the exec of the fixture fails with ETXTBSY ("text file
// busy", golang/go#22315). The window is a few milliseconds and macOS has no such error, so it shows
// only on the hosted runner. The Go project's own tests retry the start on ETXTBSY and nothing else,
// which is what runRetrying does: ETXTBSY comes from the exec call itself, before the child runs, so a
// failed start has run nothing, read no standard input and written no output.

const (
	// textBusyAttempts bounds the starts of one command. With the backoff below, the worst case is
	// about 1.7 seconds, far past a fork-to-exec window.
	textBusyAttempts = 20
	// textBusyFirstDelay doubles after each failed start, up to textBusyMaxDelay.
	textBusyFirstDelay = 5 * time.Millisecond
	textBusyMaxDelay   = 100 * time.Millisecond
)

// retryTextBusy calls try (with the number of earlier attempts) until it does not fail with ETXTBSY or
// attempts is used up, sleeping between attempts. Any other result, nil included, is returned at once,
// and ETXTBSY on the last attempt is returned as it is.
func retryTextBusy(attempts int, sleep func(time.Duration), try func(attempt int) error) error {
	delay := textBusyFirstDelay
	var err error
	for attempt := range attempts {
		if err = try(attempt); !errors.Is(err, syscall.ETXTBSY) {
			return err
		}
		if attempt == attempts-1 {
			break
		}
		sleep(delay)
		delay = min(delay*2, textBusyMaxDelay)
	}
	return err
}

// cloneCmd returns a fresh Cmd with every setting of c, for a retry: a Cmd cannot start twice, even
// after a failed start. Standard streams are shared with c, which is safe because a failed start never
// touched them (its copying goroutines start only after the process does). The copy is bound to
// t.Context() and keeps the default Cancel, so a caller must build its Cmd the same way: a Cmd with
// another context or a custom Cancel would lose it on a retry.
func cloneCmd(t *testing.T, c *exec.Cmd) *exec.Cmd {
	t.Helper()
	n := exec.CommandContext(t.Context(), c.Path, c.Args[1:]...) //nolint:gosec // a copy of a command the test built
	n.Path = c.Path
	n.Args = c.Args
	n.Env = c.Env
	n.Dir = c.Dir
	n.Stdin, n.Stdout, n.Stderr = c.Stdin, c.Stdout, c.Stderr
	n.ExtraFiles = c.ExtraFiles
	n.SysProcAttr = c.SysProcAttr
	n.WaitDelay = c.WaitDelay
	return n
}

// startRetrying starts cmd, and again from a copy of it while the start fails with ETXTBSY. It returns
// the Cmd that is running, which the caller must use from then on (to wait for it or to signal it).
func startRetrying(t *testing.T, cmd *exec.Cmd) (*exec.Cmd, error) {
	t.Helper()
	return startWith(t, cmd, (*exec.Cmd).Start)
}

func startWith(t *testing.T, cmd *exec.Cmd, start func(*exec.Cmd) error) (*exec.Cmd, error) {
	t.Helper()
	cur := cmd
	err := retryTextBusy(textBusyAttempts, time.Sleep, func(attempt int) error {
		if attempt > 0 {
			cur = cloneCmd(t, cmd)
		}
		return start(cur)
	})
	return cur, err
}

// runRetrying runs cmd to the end, retrying from a copy while the start fails with ETXTBSY.
func runRetrying(t *testing.T, cmd *exec.Cmd) error {
	t.Helper()
	return runWith(t, cmd, (*exec.Cmd).Run)
}

func runWith(t *testing.T, cmd *exec.Cmd, run func(*exec.Cmd) error) error {
	t.Helper()
	_, err := startWith(t, cmd, run)
	return err
}

// combinedOutputRetrying is cmd.CombinedOutput with the retry.
func combinedOutputRetrying(t *testing.T, cmd *exec.Cmd) ([]byte, error) {
	t.Helper()
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	err := runRetrying(t, cmd)
	return b.Bytes(), err
}

func textBusy() error {
	return &fs.PathError{Op: "fork/exec", Path: "/tmp/fixture.sh", Err: syscall.ETXTBSY}
}

func TestRetryTextBusy(t *testing.T) {
	t.Parallel()
	other := errors.New("exec format error")
	tests := []struct {
		name         string
		failures     int   // leading attempts that fail with failWith
		failWith     error // what they fail with
		wantTries    int
		wantRan      int // attempts that got past the start
		wantSleeps   int
		wantTextBusy bool
		wantErr      error
	}{
		{name: "starts at once", failures: 0, wantTries: 1, wantRan: 1},
		{name: "one ETXTBSY then success", failures: 1, failWith: textBusy(), wantTries: 2, wantRan: 1, wantSleeps: 1},
		{name: "many ETXTBSY then success", failures: textBusyAttempts - 1, failWith: textBusy(), wantTries: textBusyAttempts, wantRan: 1, wantSleeps: textBusyAttempts - 1},
		{name: "another start error is not retried", failures: 1, failWith: other, wantTries: 1, wantErr: other},
		{name: "ETXTBSY on every attempt is returned after the bound", failures: textBusyAttempts + 5, failWith: textBusy(), wantTries: textBusyAttempts, wantSleeps: textBusyAttempts - 1, wantTextBusy: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var tries, ran int
			var sleeps []time.Duration
			err := retryTextBusy(textBusyAttempts, func(d time.Duration) { sleeps = append(sleeps, d) }, func(attempt int) error {
				assert.Equal(t, tries, attempt, "the attempt number counts from zero")
				tries++
				if tries <= tc.failures {
					return tc.failWith
				}
				ran++
				return nil
			})
			assert.Equal(t, tc.wantTries, tries)
			assert.Equal(t, tc.wantRan, ran, "the command ran at most once")
			assert.Len(t, sleeps, tc.wantSleeps)
			switch {
			case tc.wantTextBusy:
				require.ErrorIs(t, err, syscall.ETXTBSY)
			case tc.wantErr != nil:
				assert.Equal(t, tc.wantErr, err)
			default:
				assert.NoError(t, err)
			}
		})
	}

	t.Run("a different error after ETXTBSY is returned without more tries", func(t *testing.T) {
		t.Parallel()
		var tries int
		err := retryTextBusy(textBusyAttempts, func(time.Duration) {}, func(int) error {
			tries++
			if tries == 1 {
				return textBusy()
			}
			return other
		})
		assert.Equal(t, other, err)
		assert.Equal(t, 2, tries)
	})

	t.Run("the bound is the number of attempts given", func(t *testing.T) {
		t.Parallel()
		var tries int
		err := retryTextBusy(3, func(time.Duration) {}, func(int) error { tries++; return textBusy() })
		require.ErrorIs(t, err, syscall.ETXTBSY)
		assert.Equal(t, 3, tries)
	})

	t.Run("the delay doubles and stops at the cap", func(t *testing.T) {
		t.Parallel()
		var sleeps []time.Duration
		_ = retryTextBusy(textBusyAttempts, func(d time.Duration) { sleeps = append(sleeps, d) }, func(int) error { return textBusy() })
		require.NotEmpty(t, sleeps)
		assert.Equal(t, textBusyFirstDelay, sleeps[0])
		assert.Equal(t, 2*textBusyFirstDelay, sleeps[1])
		var total time.Duration
		for _, d := range sleeps {
			assert.LessOrEqual(t, d, textBusyMaxDelay)
			total += d
		}
		assert.Equal(t, textBusyMaxDelay, sleeps[len(sleeps)-1])
		assert.Less(t, total, 3*time.Second, "the whole bound stays short")
	})

	t.Run("an ExitError is not a start failure", func(t *testing.T) {
		t.Parallel()
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "exit 3")
		var starts int
		err := runWith(t, cmd, func(c *exec.Cmd) error { starts++; return c.Run() })
		var ee *exec.ExitError
		require.ErrorAs(t, err, &ee)
		assert.Equal(t, 3, ee.ExitCode())
		assert.Equal(t, 1, starts, "a command that ran and failed is never run again")
	})
}

// TestRunRetryingRerunsACopy drives real commands through the retry with a start that fails with
// ETXTBSY before it reaches the real one, as the kernel does before it runs anything.
func TestRunRetryingRerunsACopy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	tests := []struct {
		name     string
		failures int
	}{
		{"no ETXTBSY", 0},
		{"one ETXTBSY", 1},
		{"three ETXTBSY", 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", `cat; echo "$FIXTURE_VAR $1 $PWD" >&2`, "sh", "arg")
			cmd.Env = []string{"FIXTURE_VAR=env"}
			cmd.Dir = dir
			cmd.Stdin = strings.NewReader("whole stdin\n")
			var out, errb bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &errb

			var calls, ran int
			err := runWith(t, cmd, func(c *exec.Cmd) error {
				calls++
				if calls <= tc.failures {
					return textBusy()
				}
				ran++
				return c.Run()
			})
			require.NoError(t, err)
			assert.Equal(t, tc.failures+1, calls)
			assert.Equal(t, 1, ran)
			assert.Equal(t, "whole stdin\n", out.String(), "stdin reached the command whole, once")
			assert.Contains(t, errb.String(), "env arg ")
			assert.Contains(t, errb.String(), filepath.Base(dir), "the working directory carried over")
		})
	}

	t.Run("startRetrying returns the Cmd that is running", func(t *testing.T) {
		t.Parallel()
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "exit 0")
		var calls int
		got, err := startWith(t, cmd, func(c *exec.Cmd) error {
			calls++
			if calls == 1 {
				return textBusy()
			}
			return c.Start()
		})
		require.NoError(t, err)
		assert.NotSame(t, cmd, got, "the first Cmd could not start, so the copy is the one running")
		require.NotNil(t, got.Process)
		assert.NoError(t, got.Wait())
	})

	t.Run("the real start of a missing file is an error that is not retried", func(t *testing.T) {
		t.Parallel()
		cmd := exec.CommandContext(t.Context(), dir+"/no-such-script") //nolint:gosec // a path that does not exist
		err := runRetrying(t, cmd)
		require.Error(t, err)
		assert.NotErrorIs(t, err, syscall.ETXTBSY, "a start error other than ETXTBSY comes back as it is")
	})
}

func TestCloneCmdKeepsEverySetting(t *testing.T) {
	t.Parallel()
	orig := exec.CommandContext(t.Context(), "/bin/sh", "-c", "true")
	orig.Env = []string{"A=1"}
	orig.Dir = t.TempDir()
	orig.Stdin = strings.NewReader("in")
	orig.Stdout, orig.Stderr = &bytes.Buffer{}, &bytes.Buffer{}
	orig.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	orig.WaitDelay = time.Second

	c := cloneCmd(t, orig)
	assert.NotSame(t, orig, c)
	assert.Equal(t, orig.Path, c.Path)
	assert.Equal(t, orig.Args, c.Args)
	assert.Equal(t, orig.Env, c.Env)
	assert.Equal(t, orig.Dir, c.Dir)
	assert.Same(t, orig.Stdin, c.Stdin)
	assert.Same(t, orig.Stdout, c.Stdout)
	assert.Same(t, orig.Stderr, c.Stderr)
	assert.Same(t, orig.SysProcAttr, c.SysProcAttr)
	assert.Equal(t, orig.WaitDelay, c.WaitDelay)
	require.NoError(t, c.Run(), "the copy starts although the original was never started")
}
