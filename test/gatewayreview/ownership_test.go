package gatewayreview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const maxFixtureTaskPages = 8

type taskPage struct {
	Tasks         []reviewTask `json:"tasks"`
	TotalSize     int          `json:"totalSize"`
	PageSize      int          `json:"pageSize"`
	NextPageToken *string      `json:"nextPageToken"`
}

func (a acceptance) verifyFinishedIsolation(ctx context.Context, ref taskRef) error {
	params := map[string]any{"contextId": ref.ContextID, "pageSize": 1}
	var page taskPage
	err := a.owner.callA2A(ctx, "ListTasks", params, &page)
	if err != nil || len(page.Tasks) != 1 || page.Tasks[0].taskRef != ref || page.Tasks[0].Status.State != completed {
		return errors.New("A2A did not list the owner's completed task in its context")
	}
	var ignored json.RawMessage
	if err := a.other.callA2A(ctx, "ListTasks", params, &ignored); !errors.Is(err, errTaskHidden) {
		return errors.New("A2A did not deny listing tasks in another caller's context")
	}
	if err := a.other.callA2A(ctx, "CancelTask", map[string]string{"id": ref.ID}, &ignored); !errors.Is(err, errTaskHidden) {
		return errors.New("A2A did not deny cancellation of another caller's completed task")
	}
	return nil
}

// continuation is a user message that names an existing task or context.
type continuation struct {
	message
	TaskID    string `json:"taskId,omitempty"`
	ContextID string `json:"contextId,omitempty"`
}

// verifyForeignContinuation has the other caller send into the owner's task, then into the owner's
// context. Both must draw the task denial, and the owner's task must read back exactly as before, so a
// refusal that still delivered the message would show as extra history.
func (a acceptance) verifyForeignContinuation(ctx context.Context, ref taskRef) error {
	before, err := a.owner.readA2A(ctx, ref)
	if err != nil {
		return fmt.Errorf("owner A2A retrieval before the continuation checks: %w", err)
	}
	text := "synthetic continuation by another caller"
	for _, tc := range []struct {
		name  string
		ids   continuation
		which string
	}{
		{"task", continuation{TaskID: ref.ID}, "-task"},
		{"context", continuation{ContextID: ref.ContextID}, "-context"},
	} {
		tc.ids.message = message{ID: a.messageID + tc.which, Role: "ROLE_USER", Parts: []part{{Text: &text}}}
		params := struct {
			Message       continuation    `json:"message"`
			Configuration map[string]bool `json:"configuration"`
		}{Message: tc.ids, Configuration: map[string]bool{"returnImmediately": true}}
		var ignored json.RawMessage
		if err := a.other.callA2A(ctx, "SendMessage", params, &ignored); !errors.Is(err, errTaskHidden) {
			return fmt.Errorf("A2A did not deny another caller's message into the owner's %s", tc.name)
		}
	}
	after, err := a.owner.readA2A(ctx, ref)
	if err != nil {
		return fmt.Errorf("owner A2A retrieval after the continuation checks: %w", err)
	}
	if !reflect.DeepEqual(before, after) {
		return errors.New("the owner's task changed after another caller's continuation attempts")
	}
	return nil
}

func (a acceptance) verifyUnscopedTaskListing(ctx context.Context, foreign taskRef) error {
	params := map[string]any{"pageSize": 1, "historyLength": 0}
	seenTasks, seenTokens := map[string]bool{}, map[string]bool{}
	total, foundControl := 0, false
	for number := 1; number <= maxFixtureTaskPages; number++ {
		var page taskPage
		if err := a.other.callA2A(ctx, "ListTasks", params, &page); err != nil {
			return errors.New("could not read the other caller's unscoped A2A task listing")
		}
		if number == 1 {
			total = page.TotalSize
		}
		if total < 1 || total > maxFixtureTaskPages {
			return errors.New("unscoped task listing returned an invalid or excessive total")
		}
		if page.TotalSize != total || page.PageSize != 1 || len(page.Tasks) != 1 || page.NextPageToken == nil {
			return errors.New("unscoped task listing returned an incomplete page")
		}
		task := page.Tasks[0]
		if !task.valid() || seenTasks[task.ID] {
			return errors.New("unscoped task listing returned an invalid or duplicate task")
		}
		if task.ID == foreign.ID || task.ContextID == foreign.ContextID {
			return errors.New("unscoped task listing disclosed another caller's task")
		}
		seenTasks[task.ID] = true
		foundControl = foundControl || (task.taskRef == a.control && task.Status.State == completed)
		next := *page.NextPageToken
		if next == "" {
			if number != total {
				return errors.New("unscoped task listing ended before all tasks were checked")
			}
			if !foundControl {
				return errors.New("unscoped task listing omitted the caller's completed control task")
			}
			return nil
		}
		if number >= total || len(next) > 1024 || seenTokens[next] {
			return errors.New("unscoped task listing returned an invalid continuation token")
		}
		seenTokens[next] = true
		params["pageToken"] = next
	}
	return errors.New("unscoped task listing exceeded its page limit")
}

func TestFinishedTaskIsolation(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"denied", ""},
		{"list omits owned task", "did not list the owner's completed task"},
		{"foreign list returns tasks", "did not deny listing"},
		{"foreign cancel is accepted", "did not deny cancellation"},
		{"foreign cancel returns unrelated error", "did not deny cancellation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				assert.Equal(t, reviewerRoute, r.URL.Path)
				assert.Equal(t, fixtureRun, r.Header.Get(runHeader))
				defer func() { _ = r.Body.Close() }()
				var call fixtureRequest
				if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
					return nil, err
				}
				owner := r.Header.Get("Authorization") == "Bearer "+fixtureOwner
				switch call.Method {
				case "ListTasks":
					var params struct {
						ContextID string `json:"contextId"`
						PageSize  int    `json:"pageSize"`
					}
					if err := json.Unmarshal(call.Params, &params); err != nil {
						return nil, err
					}
					assert.Equal(t, firstTask.ContextID, params.ContextID)
					assert.Equal(t, 1, params.PageSize)
					if owner || tc.name == "foreign list returns tasks" {
						tasks := make([]reviewTask, 0, 1)
						if tc.name != "list omits owned task" {
							task := reviewTask{taskRef: firstTask}
							task.Status.State = completed
							tasks = append(tasks, task)
						}
						return wireResponse(call.ID, "result", map[string]any{"tasks": tasks}, false)
					}
				case "CancelTask":
					assert.False(t, owner)
					var params map[string]string
					if err := json.Unmarshal(call.Params, &params); err != nil {
						return nil, err
					}
					assert.Equal(t, firstTask.ID, params["id"])
					switch tc.name {
					case "foreign cancel is accepted":
						return wireResponse(call.ID, "result", firstTask, false)
					case "foreign cancel returns unrelated error":
						return wireResponse(call.ID, "error", map[string]any{"code": -32602, "message": "Invalid params"}, false)
					}
				default:
					return nil, errors.New("unexpected A2A operation")
				}
				return wireResponse(call.ID, "error", map[string]any{"code": -32001, "message": "task not found", "data": json.RawMessage(a2aTaskNotFoundData)}, false)
			})
			cfg, err := loadAcceptance(mockMode, fixtureEnv, rt, fixtureRun)
			require.NoError(t, err)
			err = cfg.verifyFinishedIsolation(t.Context(), firstTask)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestUnscopedFixtureTaskListing(t *testing.T) {
	additional := taskRef{ID: "another-owned-task", ContextID: "another-owned-context"}
	page := func(ref taskRef, total int, next string) taskPage {
		task := reviewTask{taskRef: ref}
		task.Status.State = completed
		return taskPage{Tasks: []reviewTask{task}, TotalSize: total, PageSize: 1, NextPageToken: &next}
	}
	for _, tc := range []struct {
		name  string
		pages []taskPage
		want  string
	}{
		{"only control", []taskPage{page(controlTask, 1, "")}, ""},
		{"control on final page", []taskPage{page(additional, 2, "next"), page(controlTask, 2, "")}, ""},
		{"foreign task on final page", []taskPage{page(controlTask, 2, "next"), page(firstTask, 2, "")}, "disclosed another caller's task"},
		{"duplicate task across pages", []taskPage{page(controlTask, 2, "next"), page(controlTask, 2, "")}, "duplicate task"},
		{"missing control", []taskPage{page(additional, 1, "")}, "omitted the caller's completed control task"},
		{"stops early", []taskPage{page(controlTask, 2, "")}, "ended before all tasks were checked"},
		{"changing total", []taskPage{page(controlTask, 2, "next"), page(additional, 1, "")}, "incomplete page"},
		{"missing token field", []taskPage{{Tasks: page(controlTask, 1, "").Tasks, TotalSize: 1, PageSize: 1}}, "incomplete page"},
		{"repeated token", []taskPage{page(controlTask, 3, "next"), page(additional, 3, "next")}, "invalid continuation token"},
		{"exceeds page budget", []taskPage{page(controlTask, maxFixtureTaskPages+1, "next")}, "invalid or excessive total"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				assert.Equal(t, reviewerRoute, r.URL.Path)
				assert.Equal(t, "Bearer "+fixtureOther, r.Header.Get("Authorization"))
				defer func() { _ = r.Body.Close() }()
				var call fixtureRequest
				if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
					return nil, err
				}
				assert.Equal(t, "ListTasks", call.Method)
				if requests >= len(tc.pages) {
					return nil, errors.New("unexpected page request")
				}
				wantParams := map[string]any{"pageSize": 1, "historyLength": 0}
				if requests > 0 {
					wantParams["pageToken"] = *tc.pages[requests-1].NextPageToken
				}
				expected, err := json.Marshal(wantParams)
				if err != nil {
					return nil, err
				}
				assert.JSONEq(t, string(expected), string(call.Params))
				reply := tc.pages[requests]
				requests++
				return wireResponse(call.ID, "result", reply, false)
			})
			cfg, err := loadAcceptance(mockMode, fixtureEnv, rt, fixtureRun)
			require.NoError(t, err)
			err = cfg.verifyUnscopedTaskListing(t.Context(), firstTask)
			assert.Equal(t, len(tc.pages), requests)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestForeignContinuation(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"denied", ""},
		{"foreign task continuation accepted", "did not deny another caller's message into the owner's task"},
		{"foreign context continuation accepted", "did not deny another caller's message into the owner's context"},
		{"foreign task continuation returns unrelated error", "did not deny another caller's message into the owner's task"},
		{"foreign continuation leaks a message result", "did not deny another caller's message into the owner's task"},
		{"owner history grows", "the owner's task changed"},
		{"owner read fails before", "before the continuation checks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads, sends := 0, 0
			rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				assert.Equal(t, reviewerRoute, r.URL.Path)
				defer func() { _ = r.Body.Close() }()
				var call fixtureRequest
				if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
					return nil, err
				}
				owner := r.Header.Get("Authorization") == "Bearer "+fixtureOwner
				switch call.Method {
				case "GetTask":
					assert.True(t, owner)
					reads++
					if tc.name == "owner read fails before" {
						return wireResponse(call.ID, "error", map[string]any{"code": -32603, "message": "internal"}, false)
					}
					task := reviewTask{taskRef: firstTask}
					task.Status.State = completed
					task.History = []message{{ID: "input", Role: "ROLE_USER"}}
					if tc.name == "owner history grows" && reads > 1 {
						task.History = append(task.History, message{ID: "injected", Role: "ROLE_USER"})
					}
					return wireResponse(call.ID, "result", task, false)
				case "SendMessage":
					assert.False(t, owner)
					sends++
					var params struct {
						Message struct {
							TaskID    string `json:"taskId"`
							ContextID string `json:"contextId"`
						} `json:"message"`
					}
					if err := json.Unmarshal(call.Params, &params); err != nil {
						return nil, err
					}
					byTask := params.Message.TaskID == firstTask.ID && params.Message.ContextID == ""
					byContext := params.Message.ContextID == firstTask.ContextID && params.Message.TaskID == ""
					assert.NotEqual(t, byTask, byContext, "each attempt names exactly one of the owner's task and context")
					switch {
					case byTask && tc.name == "foreign task continuation accepted", byContext && tc.name == "foreign context continuation accepted":
						return wireResponse(call.ID, "result", map[string]any{"task": firstTask}, false)
					case byTask && tc.name == "foreign task continuation returns unrelated error":
						return wireResponse(call.ID, "error", map[string]any{"code": -32602, "message": "Invalid params"}, false)
					case byTask && tc.name == "foreign continuation leaks a message result":
						return wireResponse(call.ID, "result", map[string]any{"message": map[string]string{"messageId": "leak"}}, false)
					}
					return wireResponse(call.ID, "error", map[string]any{"code": -32001, "message": "Task not found"}, false)
				}
				return nil, errors.New("unexpected A2A operation")
			})
			cfg, err := loadAcceptance(mockMode, fixtureEnv, rt, fixtureRun)
			require.NoError(t, err)
			err = cfg.verifyForeignContinuation(t.Context(), firstTask)
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, 2, reads)
			assert.Equal(t, 2, sends)
		})
	}
}
