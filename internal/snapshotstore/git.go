package snapshotstore

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	// allocLimit is the most git may allocate at once. It bounds what a small pack can expand to in memory: a
	// huge tree, commit or delta result ends git. A large blob stored whole is streamed and is not affected.
	allocLimit = "64m"
	maxStderr  = 8 << 10
	// Linux, where every clone goes, opens no path over 4,095 bytes, and each clone pays for a path's length.
	maxPathBytes = 4095
	// maxRecord bounds one line of git's output: the longest path and the fixed part of an ls-tree record.
	maxRecord = maxPathBytes + len("160000 commit ") + 40 + len(" 9223372036854775807\t\x00")
)

// git runs one git binary with an environment built from nothing.
type git struct {
	path, home string
}

func (g git) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, g.path, args...) //nolint:gosec // the path is found once at start; no argument is a caller's text
	cmd.Dir = g.home
	cmd.Env = []string{
		"PATH=" + filepath.Dir(g.path) + ":/usr/bin:/bin",
		"LANG=C",
		"HOME=" + g.home,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOC_LIMIT=" + allocLimit,
	}
	// git starts children of its own: the deadline ends the whole group.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = time.Second
	return cmd
}

// gitError is a failed git command. Its stderr can name content of a snapshot, so it is only searched and
// never written anywhere.
type gitError struct {
	err    error
	stderr string
}

func (e *gitError) Error() string { return "git failed: " + e.err.Error() }
func (e *gitError) Unwrap() error { return e.err }

func overAllocLimit(err error) bool {
	var failed *gitError
	return errors.As(err, &failed) && strings.Contains(failed.stderr, "over limit")
}

// diskFull says that a volume has no room left, as this process or a git reports it.
func diskFull(err error) bool {
	var failed *gitError
	return errors.Is(err, syscall.ENOSPC) ||
		errors.As(err, &failed) && strings.Contains(failed.stderr, "No space left on device")
}

// outOfMemory says that git had no memory left, which it reports before it exits by itself.
func outOfMemory(err error) bool {
	var failed *gitError
	return errors.As(err, &failed) && strings.Contains(failed.stderr, "Out of memory")
}

// tail keeps the end of what is written to it, where git puts its reason for stopping.
type tail []byte

func (t *tail) Write(p []byte) (int, error) {
	*t = append(*t, p...)
	if over := len(*t) - maxStderr; over > 0 {
		*t = (*t)[over:]
	}
	return len(p), nil
}

// each runs git and hands every record of its output, ended by sep, to visit. When visit says false git is
// killed and each returns nil. What follows the last sep is not a record: a git that was cut off left it.
func (g git) each(ctx context.Context, sep byte, visit func(string) bool, args ...string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := g.command(ctx, args...)
	var stderr tail
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	scanner := bufio.NewScanner(out)
	scanner.Buffer(nil, maxRecord)
	scanner.Split(func(data []byte, _ bool) (int, []byte, error) {
		if i := bytes.IndexByte(data, sep); i >= 0 {
			return i + 1, data[:i], nil
		}
		return 0, nil, nil
	})
	for scanner.Scan() {
		if !visit(scanner.Text()) {
			cancel()
			_ = cmd.Wait()
			return nil
		}
	}
	if err := scanner.Err(); err != nil {
		cancel()
		_ = cmd.Wait()
		return &gitError{err: err, stderr: string(stderr)}
	}
	if err := cmd.Wait(); err != nil {
		return &gitError{err: err, stderr: string(stderr)}
	}
	return nil
}

// run runs git with the streams given; either may be nil. env is added to the built environment.
func (g git) run(ctx context.Context, stdin io.Reader, stdout io.Writer, env []string, args ...string) error {
	cmd := g.command(ctx, args...)
	cmd.Env = append(cmd.Env, env...)
	var stderr tail
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, &stderr
	if err := cmd.Run(); err != nil {
		return &gitError{err: err, stderr: string(stderr)}
	}
	return nil
}
