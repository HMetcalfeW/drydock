package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/HMetcalfeW/drydock/internal/prreview"
)

const (
	unresolved = "unresolved"
	submitted  = "TASK_STATE_SUBMITTED"
	working    = "TASK_STATE_WORKING"
	completed  = "TASK_STATE_COMPLETED"
	failed     = "TASK_STATE_FAILED"
	canceled   = "TASK_STATE_CANCELED"
	rejected   = "TASK_STATE_REJECTED"
	input      = "TASK_STATE_INPUT_REQUIRED"
	auth       = "TASK_STATE_AUTH_REQUIRED"
)

func validTaskIdentity(id, contextID string) bool {
	return a2aResourceID.MatchString(id) && a2aResourceID.MatchString(contextID)
}

func (t task) valid() bool {
	if !validTaskIdentity(t.ID, t.ContextID) {
		return false
	}
	switch t.Status.State {
	case submitted, working, completed, failed, canceled, rejected, input, auth:
		return true
	default:
		return false
	}
}

func terminal(state string) bool {
	switch state {
	case completed, failed, canceled, rejected:
		return true
	default:
		return false
	}
}

func validTransition(from, to string) bool {
	return from == to || (!terminal(from) && (from != working || to != submitted))
}

func promptDigest(prompt string) string {
	digest := sha256.Sum256([]byte(prompt))
	return hex.EncodeToString(digest[:])
}

func (m message) belongsTo(t task) bool {
	return (m.TaskID == "" || m.TaskID == t.ID) && (m.ContextID == "" || m.ContextID == t.ContextID)
}

func (m message) matchesPrompt(r prreview.Receipt) bool {
	return m.ID == r.MessageID && a2aResourceID.MatchString(m.ID) && len(m.Parts) == 1 &&
		m.Parts[0].isText() && promptDigest(*m.Parts[0].Text) == r.PromptSHA256
}

func (t task) originalMessages(r prreview.Receipt) (matches, users int) {
	for _, message := range t.History {
		if message.Role == "ROLE_AGENT" {
			continue
		}
		if message.Role != "ROLE_USER" {
			return 0, 0
		}
		users++
		if message.belongsTo(t) && message.matchesPrompt(r) {
			matches++
		}
	}
	return matches, users
}

func (c *a2aClient) boundTask(ctx context.Context, r prreview.Receipt, id, contextID string) (task, error) {
	t, err := c.readTask(ctx, "GetTask", id, contextID)
	if err != nil {
		return task{}, err
	}
	if matches, users := t.originalMessages(r); matches != 1 || users != 1 {
		return task{}, errors.New("GetTask did not confirm the original review input")
	}
	return t, nil
}

type connector func() (*a2aClient, error)

func submitReview(ctx context.Context, args options, out io.Writer, connect connector) error {
	if _, err := os.Lstat(args.receipt); !errors.Is(err, os.ErrNotExist) {
		return errors.New("receipt already exists or cannot be checked")
	}
	snapshot, err := prreview.Prepare(args.repo, args.base, args.head, args.criteria, args.paths)
	if err != nil {
		return err
	}
	prompt, err := snapshot.Prompt()
	if err != nil {
		return err
	}
	r := prreview.Receipt{
		Version: prreview.ReceiptVersion, Reviewer: reviewer, MessageID: strings.ToLower(rand.Text()),
		PromptSHA256: promptDigest(prompt), State: unresolved, Snapshot: snapshot,
	}
	request, err := encodeSend(r.MessageID, prompt)
	if err != nil {
		return err
	}
	client, err := connect()
	if err != nil {
		return err
	}
	r.GatewayOrigin = client.origin
	if err := client.verifyReviewer(ctx); err != nil {
		return err
	}
	if err := prreview.CreateReceipt(args.receipt, r); err != nil {
		return err
	}
	return submitOnce(ctx, client, args.receipt, r, request, out)
}

func submitOnce(ctx context.Context, client *a2aClient, path string, r prreview.Receipt, request encodedRPC, out io.Writer) error {
	t, err := client.send(ctx, request)
	if err != nil {
		return fmt.Errorf("submission unresolved (%w). Run get with the same receipt", err)
	}
	if len(t.History) > 0 {
		if matches, users := t.originalMessages(r); matches != 1 || users != 1 {
			return errors.New("submission unresolved because the acknowledgement history differed. Run get with the same receipt")
		}
	}
	if err := recordTask(path, &r, t); err != nil {
		return err
	}
	if t.Status.State == completed {
		t, err = client.boundTask(ctx, r, r.TaskID, r.ContextID)
		if err != nil {
			return err
		}
	}
	return reportTask(path, r, t, false, out)
}

func reviewTask(ctx context.Context, args options, out io.Writer, connect connector) error {
	r, err := prreview.LoadReceipt(args.receipt)
	if err != nil {
		return err
	}
	if r.Reviewer != reviewer {
		return errors.New("receipt belongs to a different agent")
	}
	client, err := connect()
	if err != nil {
		return err
	}
	if r.GatewayOrigin != client.origin {
		return errors.New("receipt belongs to a different AgentGateway origin")
	}

	var t task
	if r.TaskID == "" {
		t, err = client.reconcile(ctx, r)
		if err != nil {
			return fmt.Errorf("submission unresolved (%w). Run get with the same receipt", err)
		}
	} else {
		t, err = client.boundTask(ctx, r, r.TaskID, r.ContextID)
		if err != nil {
			return err
		}
	}
	if err := recordTask(args.receipt, &r, t); err != nil {
		return err
	}
	if args.command == "cancel" && !terminal(t.Status.State) {
		t, err = client.readTask(ctx, "CancelTask", r.TaskID, r.ContextID)
		if err != nil {
			return err
		}
		if t.Status.State == completed {
			if err := recordTask(args.receipt, &r, t); err != nil {
				return err
			}
			t, err = client.boundTask(ctx, r, r.TaskID, r.ContextID)
			if err != nil {
				return err
			}
		}
	}
	return reportTask(args.receipt, r, t, args.command == "cancel", out)
}

func recordTask(path string, r *prreview.Receipt, t task) error {
	state := t.Status.State
	if r.TaskID != "" && (r.TaskID != t.ID || r.ContextID != t.ContextID) {
		return errors.New("review task identity changed")
	}
	if r.State == state {
		return nil
	}
	if !validTransition(r.State, state) {
		return errors.New("controller returned a contradictory task state")
	}
	r.TaskID, r.ContextID, r.State = t.ID, t.ContextID, state
	return prreview.SaveReceipt(path, *r)
}

func reportTask(path string, r prreview.Receipt, t task, cancel bool, out io.Writer) error {
	if err := recordTask(path, &r, t); err != nil {
		return err
	}
	switch r.State {
	case completed:
		result, err := validatedResult(r.Snapshot, t)
		if err != nil {
			return err
		}
		if r.Result != nil {
			if !slices.Equal(r.Result.Findings, result.Findings) {
				return errors.New("invalid-output: the controller changed an already validated review")
			}
			return json.NewEncoder(out).Encode(result)
		}
		r.Result = &result
		if err := prreview.SaveReceipt(path, r); err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(result)
	case submitted, working:
		if cancel {
			return fmt.Errorf("cancellation unconfirmed (%s)", r.State)
		}
	case canceled:
		if !cancel {
			return fmt.Errorf("review task ended in %s", r.State)
		}
	default:
		return fmt.Errorf("review task ended or paused in %s", r.State)
	}
	return json.NewEncoder(out).Encode(map[string]string{"state": r.State})
}

func validatedResult(snapshot prreview.Snapshot, t task) (prreview.Result, error) {
	if len(t.Artifacts) != 1 || len(t.Artifacts[0].Parts) == 0 {
		return prreview.Result{}, errors.New("invalid-output: expected one review artifact")
	}
	var text strings.Builder
	for _, p := range t.Artifacts[0].Parts {
		if !p.isText() {
			return prreview.Result{}, errors.New("invalid-output: expected a text artifact")
		}
		text.WriteString(*p.Text)
	}
	result, err := snapshot.Validate([]byte(text.String()))
	if err != nil {
		return prreview.Result{}, errors.New("invalid-output: the review did not match the expected schema and snapshot")
	}
	return result, nil
}
