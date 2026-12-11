// Command pr-review dispatches and retrieves A2A pull request reviews through AgentGateway.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"github.com/HMetcalfeW/drydock/internal/prreview"
)

const usage = `usage:
  hack/pr-review.sh submit --repo DIR --base FULL_SHA --head FULL_SHA --criteria FILE --receipt FILE -- PATH...
  hack/pr-review.sh get --receipt FILE
  hack/pr-review.sh verify-mcp --receipt FILE
  hack/pr-review.sh cancel --receipt FILE`

var errUsage = errors.New("invalid review command or arguments")

type options struct {
	command  string
	repo     string
	base     string
	head     string
	criteria string
	receipt  string
	paths    []string
}

func parseOptions(args []string) (options, error) {
	if len(args) == 0 {
		return options{}, errUsage
	}
	o := options{command: args[0]}
	flags := flag.NewFlagSet(o.command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&o.receipt, "receipt", "", "")
	args = args[1:]
	switch o.command {
	case "submit":
		flags.StringVar(&o.repo, "repo", "", "")
		flags.StringVar(&o.base, "base", "", "")
		flags.StringVar(&o.head, "head", "", "")
		flags.StringVar(&o.criteria, "criteria", "", "")
		index := slices.Index(args, "--")
		if index < 0 || index == len(args)-1 {
			return options{}, errUsage
		}
		o.paths, args = args[index+1:], args[:index]
	case "get", "cancel", "verify-mcp":
	default:
		return options{}, errUsage
	}
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || o.receipt == "" {
		return options{}, errUsage
	}
	if o.command == "submit" && (o.repo == "" || o.base == "" || o.head == "" || o.criteria == "") {
		return options{}, errUsage
	}
	return o, nil
}

func run(ctx context.Context, args []string, out io.Writer, connect connector) error {
	o, err := parseOptions(args)
	if err != nil {
		return err
	}
	unlock, err := prreview.LockReceipt(o.receipt)
	if err != nil {
		return err
	}
	defer unlock()

	switch o.command {
	case "submit":
		return submitReview(ctx, o, out, connect)
	case "verify-mcp":
		return verifyMCP(ctx, o.receipt, out, connect)
	default:
		return reviewTask(ctx, o, out, connect)
	}
}

func programMain(args []string, out, errOut io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	err := run(ctx, args, out, gatewayClient)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errUsage):
		_, _ = fmt.Fprintln(errOut, usage)
		return 2
	default:
		_, _ = fmt.Fprintln(errOut, "pr-review:", err)
		return 1
	}
}

func main() {
	os.Exit(programMain(os.Args[1:], os.Stdout, os.Stderr))
}
