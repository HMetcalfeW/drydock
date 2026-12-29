// Command drydock-patch-fetch writes the patch that a task's shell tool printed to a file on your machine,
// once every check has passed. It reads the task's record with get_task through drydock's gateway. It never
// applies the patch, and it starts no process.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/HMetcalfeW/drydock/internal/patch"
	"github.com/HMetcalfeW/drydock/internal/snapshot"
)

const usage = `usage: drydock-patch-fetch --session ID --task ID --commit COMMIT --out FILE [--max-kib N]
Writes the patch that the task's shell tool printed to FILE, which must not exist, after checking it. It
never applies it. Set DRYDOCK_GATEWAY_URL and DRYDOCK_GATEWAY_CA, and pipe the header helper into it.
  --session ID    the session of the task
  --task ID       the task whose record holds the patch
  --commit SHA    the commit the patch must be against, 40 hexadecimal digits: the one you gave the run
  --out FILE      where to write the patch
  --max-kib N     the largest patch to accept, 1 to 512 (default 24)
`

const (
	defaultMaxKiB = 24
	mostMaxKiB    = 512
)

var (
	validID     = regexp.MustCompile(`^[a-zA-Z0-9._~-]{1,128}$`) // what the gateway accepts
	validCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// command is what the arguments ask for. out is as given, for messages; file is its absolute path, which
// still names the patch after the reader has changed directory.
type command struct {
	session, task, commit, out, file string
	maxKiB                           int
}

func main() {
	stdin := io.Reader(os.Stdin)
	// A terminal holds no header helper's output; reading it would wait for ever.
	if info, err := os.Stdin.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
		stdin = strings.NewReader("")
	}
	os.Exit(run(context.Background(), os.Args[1:], os.Getenv, stdin, os.Stdout, os.Stderr))
}

func parse(args []string) (command, error) {
	c := command{maxKiB: defaultMaxKiB}
	flags := flag.NewFlagSet("drydock-patch-fetch", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	matching := func(into *string, form *regexp.Regexp, says string) func(string) error {
		return func(v string) error {
			if !form.MatchString(v) {
				return errors.New(says)
			}
			*into = v
			return nil
		}
	}
	const ids = "give a session and a task ID of 1 to 128 letters, digits and ._~-"
	flags.Func("session", "", matching(&c.session, validID, ids))
	flags.Func("task", "", matching(&c.task, validID, ids))
	flags.Func("commit", "", matching(&c.commit, validCommit, "give a commit ID of 40 lowercase hexadecimal digits"))
	flags.Func("out", "", func(v string) error {
		file, err := filepath.Abs(v)
		// The path is printed inside commands to run, so it may hold nothing that shows as something else.
		if v == "" || err != nil || snapshot.Show(file) != file {
			return errors.New("give a file name with nothing unprintable in its full path")
		}
		c.out, c.file = v, file
		return nil
	})
	flags.Func("max-kib", "", func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > mostMaxKiB {
			return fmt.Errorf("give a whole number from 1 to %d", mostMaxKiB)
		}
		c.maxKiB = n
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return c, err
	}
	if flags.NArg() != 0 {
		return c, errors.New("it takes flags only")
	}
	if c.session == "" || c.task == "" || c.commit == "" || c.out == "" {
		return c, errors.New("--session, --task, --commit and --out are all needed")
	}
	return c, nil
}

// run returns 0 once the patch is written, 1 when it is refused or cannot be read, and 2 for wrong use.
func run(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer) int {
	say := func(err error) {
		// The message can quote an argument as it was given.
		_, _ = fmt.Fprintf(stderr, "drydock-patch-fetch: %s\n", snapshot.Show(err.Error()))
	}
	c, err := parse(args)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			say(err)
		}
		_, _ = io.WriteString(stderr, usage)
		return 2
	}
	// Before the signals are caught, so Ctrl-C still ends a read of standard input that never ends.
	gw, err := newGateway(getenv, stdin)
	if err != nil {
		say(err)
		return 2
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	out, err := fetch(ctx, c, gw)
	if err != nil {
		if ctx.Err() != nil {
			err = errors.New("interrupted")
		}
		say(err)
		return 1
	}
	_, _ = io.WriteString(stdout, out)
	return 0
}

// fetch reads the task, checks its patch and writes it, and returns what to print. The file appears only when
// every check has passed.
func fetch(ctx context.Context, c command, gw *gateway) (string, error) {
	record := patch.NewRecord(c.session, c.task)
	if err := gw.read(ctx, c.session, c.task, record); err != nil {
		return "", err
	}
	body, err := record.Patch(c.commit, c.maxKiB<<10)
	if err != nil {
		return "", err
	}
	paths, err := patch.Parse(body)
	if err != nil {
		return "", err
	}
	if err := writeNew(c.file, body); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("%s already exists", c.out)
		}
		return "", fmt.Errorf("could not write %s", c.out)
	}
	return report(c.file, c.commit, len(body), paths), nil
}

// writeNew creates path, which must not exist, not even as a link, for its owner alone.
func writeNew(path string, content []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // the caller names the file
	if err != nil {
		return err
	}
	return fill(f, path, content)
}

// fill writes and closes the file just created at path, and removes it if either fails.
func fill(f io.WriteCloser, path string, content []byte) error {
	_, err := f.Write(content)
	if err = errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(path)
	}
	return err
}

// report says what was written and how to apply it. The paths come from the sandbox, so each goes through
// Show: no control character, escape sequence or bidirectional control reaches the terminal.
func report(file, commit string, size int, paths []patch.Path) string {
	var b strings.Builder
	tree, quoted := "../patch-"+commit[:12], shellQuote(file)
	fmt.Fprintf(&b, "wrote %s (%d bytes); nothing was applied\n", quoted, size)
	b.WriteString("\nto apply it, run these at the top of your clone of the repository, and read the whole diff before you " +
		"run anything from it:\n")
	fmt.Fprintf(&b, "  git worktree add --detach %s %s\n  cd %s\n  git apply --check %s\n  git apply %s\n",
		tree, commit, tree, quoted, quoted)
	for _, group := range []struct {
		title     string
		sensitive bool
	}{
		{"changed paths that can run code or steer a tool, to read first (a help for you, not a safety check):", true},
		{"other changed paths:", false},
	} {
		fmt.Fprintf(&b, "\n%s\n", group.title)
		var listed bool
		for _, p := range paths {
			if p.Sensitive == group.sensitive {
				fmt.Fprintf(&b, "  %s\n", snapshot.Show(p.Name))
				listed = true
			}
		}
		if !listed {
			b.WriteString("  none\n")
		}
	}
	return b.String()
}

// shellQuote makes s one word of a POSIX shell.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
