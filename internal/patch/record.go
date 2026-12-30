// Package patch reads the patch that a task's shell tool printed and checks it, without applying it.
//
// Everything it reads is untrusted: code in a sandbox can print anything. An error is one line that names the
// check that failed, and holds nothing from the task but numbers and a commit ID whose form was checked.
package patch

import (
	"encoding/json"
	"errors"
	"strings"
)

// shellTool is the name of Claude Code's shell tool in a task's record. A tool of an MCP server is named
// mcp__server__tool, so none can pass for it.
const shellTool = "Bash"

// maxPages bounds what is read of one task. A page holds at most 1 MiB.
const maxPages = 64

var (
	errUnfinished = errors.New("the task has not finished")
	errOmitted    = errors.New("the task holds an item too large to read")
	errAnswer     = errors.New("get_task gave an answer this command cannot read")
	errTooLong    = errors.New("the task's record is too long to read")
)

// over holds the states in which a task prints no more, each with the word for a run that did not complete.
var over = map[string]string{
	"TASK_STATE_COMPLETED": "",
	"TASK_STATE_FAILED":    "failed",
	"TASK_STATE_CANCELED":  "canceled",
	"TASK_STATE_REJECTED":  "rejected",
}

type page struct {
	SessionID string `json:"session_id"`
	TaskID    string `json:"task_id"`
	State     string `json:"state"`
	Total     int    `json:"total_items"`
	From      int    `json:"from_item"`
	Next      int    `json:"next_item"`
	Truncated bool   `json:"truncated"`
	Items     []struct {
		Index    *int   `json:"index"`
		Omitted  int    `json:"omitted_bytes"`
		Message  *entry `json:"message"`
		Artifact *entry `json:"artifact"`
	} `json:"items"`
}

type entry struct {
	Role  string `json:"role"` // of a message; an artifact has none
	Parts []part `json:"parts"`
}

type part struct {
	Data     json.RawMessage `json:"data"`
	Metadata struct {
		Type string `json:"kagent.dev/a2a/part-type"`
	} `json:"metadata"`
}

// Record collects what a task's shell tool printed, from the pages of get_task in turn.
type Record struct {
	session, task string
	from, pages   int
	results       []string
	ended         string
}

// NewRecord starts the record of one task.
func NewRecord(sessionID, taskID string) *Record { return &Record{session: sessionID, task: taskID} }

// Ended is how a run that did not complete ended: failed, canceled or rejected. It is empty for one that
// completed.
func (r *Record) Ended() string { return r.ended }

// From is the from_item of the next page to ask for.
func (r *Record) From() int { return r.from }

// Add reads the structured content of the next page, and reports whether it was the last. A page holds whole
// items, so a result is never split over two; an item too large for a page is left out, and could be or hold
// anything, so it ends the read.
func (r *Record) Add(content []byte) (bool, error) {
	if r.pages++; r.pages > maxPages {
		return false, errTooLong
	}
	var p page
	if json.Unmarshal(content, &p) != nil || p.SessionID != r.session || p.TaskID != r.task || p.From != r.from {
		return false, errAnswer
	}
	ended, done := over[p.State]
	if !done {
		return false, errUnfinished
	}
	if ended != "" {
		r.ended = ended
	}
	for i, item := range p.Items {
		if item.Index == nil || *item.Index != r.from+i {
			return false, errAnswer
		}
		if item.Omitted != 0 {
			return false, errOmitted
		}
		for _, e := range []*entry{item.Message, item.Artifact} {
			// What a user sends is no tool's output, whatever its parts say they are.
			if e == nil || e.Role == "ROLE_USER" {
				continue
			}
			for _, part := range e.Parts {
				if text, ok := shellResult(part); ok {
					r.results = append(r.results, text)
				}
			}
		}
	}
	end := r.from + len(p.Items)
	if p.Next == 0 {
		if end != p.Total || p.Truncated {
			return false, errAnswer
		}
		return true, nil
	}
	if p.Next != end || len(p.Items) == 0 || end >= p.Total {
		return false, errAnswer
	}
	r.from = end
	return false, nil
}

// shellResult is the text that one call of the shell tool gave back. A call's arguments are the model's own
// words, so only a result counts, and only that of a call not marked as failed.
func shellResult(p part) (string, bool) {
	if p.Metadata.Type != "function_response" {
		return "", false
	}
	var call struct {
		Name     string `json:"name"`
		Response struct {
			Result  json.RawMessage `json:"result"`
			IsError bool            `json:"isError"`
		} `json:"response"`
	}
	if json.Unmarshal(p.Data, &call) != nil || call.Name != shellTool || call.Response.IsError {
		return "", false
	}
	var text string
	if json.Unmarshal(call.Response.Result, &text) == nil {
		return text, true
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(call.Response.Result, &blocks) != nil {
		return "", false
	}
	var b strings.Builder
	for _, block := range blocks {
		if block.Type == "text" {
			b.WriteString(block.Text)
		}
	}
	return b.String(), true
}
