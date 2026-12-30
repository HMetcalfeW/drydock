// Command drydock-patch-fetch writes the patch that a task's shell tool printed to a file on your machine,
// once every check has passed. It reads the task's record with get_task through drydock's gateway. It never
// applies the patch, and it starts no process.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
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
	mostLines     = 10 // the most line numbers the report lists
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
	if err := writeNew(c.file, bytes.NewReader(body)); err != nil {
		// Asked after a failure, so a path that is taken is named as that, whichever step failed.
		if _, at := os.Lstat(c.file); at == nil {
			return "", fmt.Errorf("%s already exists", c.out)
		}
		// The cause alone: the error also names the temporary file.
		var cause syscall.Errno
		if errors.As(err, &cause) {
			return "", fmt.Errorf("could not write %s: %w", c.out, cause)
		}
		return "", fmt.Errorf("could not write %s", c.out)
	}
	return report(c, record.Ended(), body, paths), nil
}

// writeNew creates path, which must not exist, not even as a link, for its owner alone. The content goes to a
// file beside it first, so that a command killed part of the way leaves no cut patch at path.
func writeNew(path string, content io.WriterTo) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".drydock-patch-*") // mode 0600
	if err != nil {
		return err
	}
	if err := fill(f, f.Name(), content); err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	// A link never replaces what is at path, as a rename would.
	return os.Link(f.Name(), path)
}

// fill writes and closes the file just created at path, and removes it if either fails.
func fill(f io.WriteCloser, path string, content io.WriterTo) error {
	_, err := content.WriteTo(f)
	if err = errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(path)
	}
	return err
}

// report says what was written and how to apply it. The paths come from the sandbox, so each goes through
// Show: no control character, escape sequence or bidirectional control reaches the terminal. The patch decides
// how many paths there are, so the warnings and the commands come after them, where a long list cannot push
// them off the screen.
func report(c command, ended string, body []byte, paths []patch.Path) string {
	var b strings.Builder
	file := shellQuote(c.file)
	fmt.Fprintf(&b, "wrote %s (%d bytes); nothing was applied\n", file, len(body))
	for _, group := range []struct {
		title string
		first bool
	}{
		{"changed paths to read first, as they are binary or can run code or steer a tool " +
			"(a help for you, not a safety check):", true},
		{"other changed paths:", false},
	} {
		fmt.Fprintf(&b, "\n%s\n", group.title)
		var listed bool
		for _, p := range paths {
			if (p.Sensitive || p.Binary) != group.first {
				continue
			}
			var mark string
			if p.Binary {
				mark = " (binary)"
			}
			fmt.Fprintf(&b, "  %s%s\n", snapshot.Show(p.Name), mark)
			listed = true
		}
		if !listed {
			b.WriteString("  none\n")
		}
	}
	if ended != "" {
		fmt.Fprintf(&b, "\nthe run ended as %s, so its work may be unfinished\n", ended)
	}
	if slices.ContainsFunc(paths, func(p patch.Path) bool { return p.Binary }) {
		// git stops reading the patch there and still reports success.
		b.WriteString("\ngit can leave out a file whose binary data it cannot read, and every file after it, so check " +
			"that git status --short names every binary path\n")
	}
	// A pager does not stop every one: a bidirectional control can still reorder what it shows.
	if lines := patch.ControlLines(body); len(lines) > 0 {
		fmt.Fprintf(&b, "\nthe patch holds characters that can hide or reorder text on a screen, so check each line of "+
			"the file numbered here: %s\n", numbered(lines))
	}
	// Named by the patch as well as the commit, so a second patch never lands on the tree of the first.
	sum := sha256.Sum256(body)
	tree := fmt.Sprintf("../patch-%s-%x", c.commit[:12], sum[:6])
	b.WriteString("\nto apply it, paste this at the top of your clone of the repository. Its last command shows the whole " +
		"change: read that, not the patch file, before you run anything from it:\n")
	// One chain, so that a step that fails stops the rest: with no new tree, nothing is applied to the clone.
	// --index and --text so that the diff shows new files, and as text whatever the patch's .gitattributes says.
	// less, with its raw modes turned off whatever LESS says, shows an escape character and does not send it.
	fmt.Fprintf(&b, "  git worktree add --detach %[1]s %[2]s &&\n    cd %[1]s &&\n    git apply --check %[3]s &&\n"+
		"    git apply --index %[3]s &&\n    git diff --cached --text --color=never --no-ext-diff --no-textconv | less -+r -+R\n",
		tree, c.commit, file)
	return b.String()
}

// numbered lists the first of lines and counts the rest.
func numbered(lines []int) string {
	var first []string
	for _, n := range lines[:min(len(lines), mostLines)] {
		first = append(first, strconv.Itoa(n))
	}
	list := strings.Join(first, ", ")
	if more := len(lines) - len(first); more > 0 {
		list += fmt.Sprintf(" and %d more", more)
	}
	return list
}

// shellQuote makes s one word of a POSIX shell.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
