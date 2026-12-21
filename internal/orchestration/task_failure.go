package orchestration

import (
	"regexp"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	taskFailureMeta         = "drydock.dev/task-failure"
	failRateLimited         = "rate_limited"
	failProviderUnavailable = "provider_unavailable"

	taskFailureAdvice = " after the bounded retries and this task has ended. Nothing is running and nothing was sent " +
		"again. Do not start a new run on your own: a new message_id is a new, separately billed run. A person " +
		"decides. After a wait they may approve continuing this session with invoke_agent and its session_id."
)

// taskFailureText is the fixed sentence of each label. No upstream string is copied into it.
var taskFailureText = map[string]string{
	failRateLimited:         failRateLimited + ": the provider refused a model call" + taskFailureAdvice,
	failProviderUnavailable: failProviderUnavailable + ": the provider was unavailable for a model call" + taskFailureAdvice,
}

// refusedModelCall is the whole last message of a task whose model call the provider refused: ADK's wrapper
// around openai-go's status line. The text is untrusted, so it is matched whole or not at all.
var refusedModelCall = regexp.MustCompile(
	`^llm error response \(code [A-Z_]+\): "OpenAI API error: (429 Too Many Requests|503 Service Unavailable)"$`)

// taskFailureOf labels a failed task by its last message, when this get_task page holds it. Any other shape
// has no label.
func taskFailureOf(task mcpTaskTimelineOutput) string {
	if task.State != "TASK_STATE_FAILED" || task.TotalItems == nil || len(task.Items) == 0 {
		return ""
	}
	last := task.Items[len(task.Items)-1]
	if last.Index == nil || *last.Index != *task.TotalItems-1 || last.Message == nil ||
		last.Message.Role != "ROLE_AGENT" || len(last.Message.Parts) != 1 {
		return ""
	}
	part := last.Message.Parts[0]
	if part.Text == nil || len(part.Data) != 0 || len(part.Raw) != 0 || len(part.URL) != 0 {
		return ""
	}
	switch match := refusedModelCall.FindStringSubmatch(*part.Text); {
	case match == nil:
		return ""
	case match[1] == "429 Too Many Requests":
		return failRateLimited
	}
	return failProviderUnavailable
}

// labelTaskFailure adds the label and its sentence to a get_task result. The controller's structured result
// and text stay as they are, and a result that does not read is left alone.
func labelTaskFailure(result *mcp.CallToolResult) {
	var task mcpTaskTimelineOutput
	if !decodeStructuredToolResult(result, &task) {
		return
	}
	if code := taskFailureOf(task); code != "" {
		addTaskFailure(result, code)
	}
}

// addTaskFailure adds the label and its sentence to a result.
func addTaskFailure(result *mcp.CallToolResult, code string) {
	if result.Meta == nil {
		result.Meta = mcp.Meta{}
	}
	result.Meta[taskFailureMeta] = code
	result.Content = append(result.Content, &mcp.TextContent{Text: taskFailureText[code]})
}
