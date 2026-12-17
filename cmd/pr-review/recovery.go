package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/HMetcalfeW/drydock/internal/prreview"
)

const (
	recoverySize    = 20
	recoveryTimeout = 30 * time.Second
	// Every nonfinal page must add at least one task, so this also bounds stored cursors.
	maxRecoveryTasks = 10_000
)

type listParams struct {
	PageSize  int    `json:"pageSize"`
	PageToken string `json:"pageToken,omitempty"`
	// An omitted historyLength requests the original user message as well as recent turns.
}

type taskPage struct {
	Tasks         []task `json:"tasks"`
	NextPageToken string `json:"nextPageToken"`
	TotalSize     int    `json:"totalSize"`
	PageSize      *int   `json:"pageSize,omitempty"`
}

func (p taskPage) validate(size, seen, total int, cursors map[string]bool) error {
	rows := len(p.Tasks)
	if p.TotalSize > maxRecoveryTasks {
		return fmt.Errorf("task lookup exceeds the recovery limit of %d tasks", maxRecoveryTasks)
	}
	if p.TotalSize < rows || rows > size || (p.PageSize != nil && (*p.PageSize < rows || *p.PageSize > size)) {
		return errors.New("task lookup returned invalid page statistics")
	}
	if seen > 0 && p.TotalSize != total {
		return errors.New("task lookup total changed while paging. Retry after review activity settles")
	}
	count := seen + rows
	if count > p.TotalSize {
		return errors.New("task lookup returned more rows than the reported total")
	}
	if p.NextPageToken == "" {
		if count != p.TotalSize {
			return errors.New("task lookup ended before the reported total was scanned")
		}
		return nil
	}
	if count == p.TotalSize || len(p.Tasks) == 0 || len(p.NextPageToken) > 1024 || cursors[p.NextPageToken] {
		return errors.New("task lookup returned an invalid or repeated continuation token")
	}
	return nil
}

func (c *a2aClient) reconcile(ctx context.Context, r prreview.Receipt) (task, error) {
	ctx, cancel := context.WithTimeout(ctx, recoveryTimeout)
	defer cancel()

	match, err := c.findOriginalTask(ctx, r)
	var confirmed task
	if err == nil && ctx.Err() == nil {
		// Even a GetTask used to fill in history could be stale by the end of the listing.
		confirmed, err = c.boundTask(ctx, r, match.ID, match.ContextID)
		if err == nil && !validTransition(match.Status.State, confirmed.Status.State) {
			return task{}, errors.New("task lookup returned a contradictory task state")
		}
	}
	if stopped := ctx.Err(); stopped != nil {
		return task{}, fmt.Errorf("task lookup stopped before confirming a unique match: %w", stopped)
	}
	return confirmed, err
}

func (c *a2aClient) findOriginalTask(ctx context.Context, r prreview.Receipt) (task, error) {
	var match task
	var total int
	params := listParams{PageSize: recoverySize}
	cursors, tasks := make(map[string]bool), make(map[string]bool)
	for ctx.Err() == nil {
		var page taskPage
		if err := c.call(ctx, "ListTasks", params, &page); err != nil {
			// The filter can report an oversized controller response as a generic 502.
			// Shrink without consuming the cursor. Keeping the smaller size bounds retries across the scan.
			if params.PageSize > 1 && (errors.Is(err, errOversizedReply) || errors.Is(err, errEdgeBadGateway)) {
				params.PageSize /= 2
				continue
			}
			return task{}, err
		}
		if err := page.validate(params.PageSize, len(tasks), total, cursors); err != nil {
			return task{}, err
		}
		total = page.TotalSize
		for _, t := range page.Tasks {
			if err := ctx.Err(); err != nil {
				return task{}, err
			}
			if !t.valid() || tasks[t.ID] {
				return task{}, errors.New("task lookup returned invalid or repeated tasks")
			}
			tasks[t.ID] = true
			candidate, err := c.recoveryCandidate(ctx, r, t)
			if err != nil {
				return task{}, err
			}
			if candidate.ID != "" {
				if match.ID != "" {
					return task{}, errors.New("task lookup found ambiguous review history")
				}
				match = candidate
			}
		}
		if page.NextPageToken == "" {
			if match.ID == "" {
				return task{}, errors.New("task lookup found no matching review")
			}
			return match, nil
		}
		cursors[page.NextPageToken] = true
		params.PageToken = page.NextPageToken
	}
	return task{}, ctx.Err()
}

func (c *a2aClient) recoveryCandidate(ctx context.Context, r prreview.Receipt, t task) (task, error) {
	users, complete, err := t.recoveryHistory(r)
	if err != nil {
		return task{}, err
	}
	if !complete {
		full, err := c.readTask(ctx, "GetTask", t.ID, t.ContextID)
		if err != nil {
			return task{}, err
		}
		if !validTransition(t.Status.State, full.Status.State) {
			return task{}, errors.New("task lookup returned a contradictory task state")
		}
		fetched, complete, err := full.recoveryHistory(r)
		if err != nil {
			return task{}, err
		}
		if !complete {
			return task{}, errors.New("task lookup returned incomplete user history")
		}
		for id := range users {
			if !fetched[id] {
				return task{}, errors.New("task lookup returned contradictory user history")
			}
		}
		users, t = fetched, full
	}
	if !users[r.MessageID] {
		return task{}, nil
	}
	return task{ID: t.ID, ContextID: t.ContextID, Status: t.Status}, nil
}

func (t task) recoveryHistory(r prreview.Receipt) (users map[string]bool, complete bool, err error) {
	users = make(map[string]bool)
	complete = true
	for _, m := range t.History {
		if m.Role == "ROLE_AGENT" {
			continue
		}
		if m.Role != "ROLE_USER" || !a2aResourceID.MatchString(m.ID) || !m.belongsTo(t) || users[m.ID] {
			return nil, false, errors.New("task lookup returned invalid user history")
		}
		users[m.ID] = true
		missing := len(m.Parts) == 0
		for _, p := range m.Parts {
			if len(p.Data) != 0 || len(p.Raw) != 0 || len(p.URL) != 0 {
				return nil, false, errors.New("task lookup returned invalid user history")
			}
			if p.Text == nil || strings.TrimSpace(*p.Text) == "" {
				missing = true
			}
		}
		if m.ID == r.MessageID && (len(m.Parts) > 1 || (!missing && !m.matchesPrompt(r))) {
			return nil, false, errors.New("task lookup returned conflicting review input")
		}
		complete = complete && !missing
	}
	if users[r.MessageID] && len(users) != 1 {
		return nil, false, errors.New("task lookup found ambiguous review history")
	}
	return users, complete && len(users) > 0, nil
}
