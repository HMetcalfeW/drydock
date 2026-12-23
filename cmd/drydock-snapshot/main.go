// Command drydock-snapshot previews a folder as a one-commit Git snapshot and, on a second call, sends
// exactly that snapshot to drydock's orchestration gateway. Exit status: 0 done, 2 refused before anything
// left the computer, 1 anything else.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/HMetcalfeW/drydock/internal/snapshot"
)

const usage = `usage: drydock-snapshot [flags] FOLDER                 preview; nothing leaves this computer
       drydock-snapshot --send COMMIT [flags] FOLDER   send the previewed snapshot
flags: --exclude PATH  leave out one file or directory, by its exact path below FOLDER; may be repeated
       --max-mib N     the most the files may hold, 1 to 102400 (default 1024)
       --list          preview only: also print every file that goes in and every name left out
`

const maxMaxMiB = 102400

var validCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)

// command is what the arguments ask for. With no commit it is a preview.
type command struct {
	commit, folder string
	list           bool
	options        snapshot.Options
}

func main() {
	stdin := io.Reader(os.Stdin)
	// A terminal holds no header helper's output; reading it would wait for ever.
	if info, err := os.Stdin.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
		stdin = strings.NewReader("")
	}
	os.Exit(run(context.Background(), os.Args[1:], os.Getenv, stdin, os.Stdout, os.Stderr))
}

func parse(args []string) (c command, err error) {
	c.options.MaxMiB = snapshot.DefaultMaxMiB
	flags := flag.NewFlagSet("drydock-snapshot", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Func("send", "", func(v string) error {
		if !validCommit.MatchString(v) {
			return errors.New("not a commit ID of 40 hexadecimal digits")
		}
		c.commit = v
		return nil
	})
	flags.BoolVar(&c.list, "list", false, "")
	flags.Func("exclude", "", func(v string) error {
		c.options.Exclude = append(c.options.Exclude, v)
		return nil
	})
	flags.Func("max-mib", "", func(v string) error {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxMaxMiB {
			return fmt.Errorf("give a whole number from 1 to %d", maxMaxMiB)
		}
		c.options.MaxMiB = n
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return c, err
	}
	if c.list && c.commit != "" {
		return c, errors.New("--list is for the preview; leave it out with --send")
	}
	if flags.NArg() != 1 {
		return c, errors.New("give one folder, after the flags")
	}
	c.folder = flags.Arg(0)
	return c, nil
}

func run(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer) int {
	c, err := parse(args)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			// The message can quote an argument as it was given.
			_, _ = fmt.Fprintf(stderr, "drydock-snapshot: %s\n", snapshot.Show(err.Error()))
		}
		_, _ = io.WriteString(stderr, usage)
		return 2
	}
	var gateway *snapshot.Gateway
	if c.commit != "" {
		// Before the signals are caught, so Ctrl-C still ends a read of standard input that never ends.
		if gateway, err = snapshot.NewGateway(getenv, stdin); err != nil {
			return fail(ctx, stderr, err)
		}
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	out, err := snap(ctx, c, gateway)
	// The commit a preview prints is the answer, so a write that fails is a failure.
	if _, writeErr := io.WriteString(stdout, out); writeErr != nil {
		err = fmt.Errorf("cannot write to standard output: %w", writeErr)
	}
	if err != nil {
		return fail(ctx, stderr, err)
	}
	return 0
}

// snap previews the folder, or with a commit sends it. The temporary directory is gone when it returns.
func snap(ctx context.Context, c command, gateway *snapshot.Gateway) (string, error) {
	s, err := snapshot.Take(ctx, c.folder, c.options)
	if err != nil {
		return "", err
	}
	defer func() { _ = s.Close() }()
	// No summary here: it would offer the new commit to a caller who has not previewed it.
	if c.commit != "" && s.Commit != c.commit {
		return "", errChanged
	}
	out := s.Summary()
	if c.list {
		out = s.List() + out
	}
	if s.HitCount > 0 {
		return out, errSecrets
	}
	if c.commit == "" {
		return out, nil
	}
	line, err := gateway.Send(ctx, s)
	if err != nil {
		return out, err
	}
	return out + line + "\n", nil
}

var (
	errChanged = errors.New("the folder changed since the preview; run the preview again, and give --send the same --exclude")
	errSecrets = errors.New("the secret scan found something; nothing was sent")
)

func fail(ctx context.Context, stderr io.Writer, err error) int {
	var refusal *snapshot.Refusal
	status := 1
	switch {
	case ctx.Err() != nil:
		err = errors.New("interrupted")
	case errors.As(err, &refusal), errors.Is(err, errChanged), errors.Is(err, errSecrets):
		status = 2
	}
	_, _ = fmt.Fprintf(stderr, "drydock-snapshot: %s\n", snapshot.Show(err.Error()))
	return status
}
