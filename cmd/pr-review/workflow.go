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
	"regexp"
	"slices"
	"strings"
	"time"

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

	recoveryPages   = 10
	recoverySize    = 20
	recoveryTimeout = 30 * time.Second
)

var opaqueID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

func (t task) valid() bool {
	if !opaqueID.MatchString(t.ID) || !opaqueID.MatchString(t.ContextID) {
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

func promptDigest(prompt string) string {
	digest := sha256.Sum256([]byte(prompt))
	return hex.EncodeToString(digest[:])
}

func (t task) originalMessages(r prreview.Receipt) (matches, users int) {
	for _, message := range t.History {
		if message.Role != "ROLE_USER" {
			continue
		}
		users++
		if message.ID != r.MessageID || len(message.Parts) != 1 || !message.Parts[0].isText() {
			continue
		}
		if (message.TaskID != "" && message.TaskID != t.ID) || (message.ContextID != "" && message.ContextID != t.ContextID) {
			continue
		}
		if promptDigest(*message.Parts[0].Text) == r.PromptSHA256 {
			matches++
		}
	}
	return matches, users
}

type listParams struct {
	PageSize  int    `json:"pageSize"`
	PageToken string `json:"pageToken,omitempty"`
	// An omitted historyLength requests the original user message as well as recent turns.
}

type taskPage struct {
	Tasks         []task `json:"tasks"`
	NextPageToken string `json:"nextPageToken"`
	TotalSize     int    `json:"totalSize"`
}

func (c *a2aClient) reconcile(ctx context.Context, r prreview.Receipt) (task, error) {
	ctx, cancel := context.WithTimeout(ctx, recoveryTimeout)
	defer cancel()

	var match task
	params := listParams{PageSize: recoverySize}
	pages, tasks := make(map[string]bool), make(map[string]bool)
	maxTotal := 0
	for range recoveryPages {
		var page taskPage
		if err := c.call(ctx, "ListTasks", params, &page); err != nil {
			return task{}, err
		}
		for _, t := range page.Tasks {
			if !t.valid() || tasks[t.ID] {
				return task{}, errors.New("task lookup returned invalid or repeated tasks")
			}
			tasks[t.ID] = true
			matches, users := t.originalMessages(r)
			if users == 0 {
				return task{}, errors.New("task lookup returned incomplete user history")
			}
			if matches > 0 {
				if match.ID != "" || matches != 1 || users != 1 {
					return task{}, errors.New("task lookup found ambiguous review history")
				}
				match = t
			}
		}
		maxTotal = max(maxTotal, page.TotalSize)
		if page.NextPageToken == "" {
			if len(tasks) < maxTotal || match.ID == "" {
				break
			}
			return c.boundTask(ctx, r, match.ID, match.ContextID)
		}
		if len(page.NextPageToken) > 1024 || len(page.Tasks) == 0 || pages[page.NextPageToken] {
			break
		}
		pages[page.NextPageToken] = true
		params.PageToken = page.NextPageToken
	}
	return task{}, errors.New("task lookup did not prove a unique match")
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
	if terminal(r.State) || (r.State == working && state == submitted) {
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
