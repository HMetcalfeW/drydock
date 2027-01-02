# Driving drydock through the orchestration gateway

Claude Code, Codex, Bellhop, the task CLI and the [PR review CLI](pr-review.md) all use one HTTPS origin
that the operator approves. The gateway serves MCP at `/mcp` and A2A at `/agents/kagent/<agent>`. It keeps
the authenticated caller's identity, so a caller can create a task through one protocol and read it
through the other.

## Configure the gateway and caller

`make up` installs a private gateway on the local kind cluster (`make orchestration`,
`hack/local-gateway.sh`). The install builds the filter image. It keeps a TLS Secret whose `localhost`
certificate is signed by a local CA. It turns on the chart's orchestration values for the `drydock-orchestrator`
caller and for these agents: `sample`, `review`, `triage`, `security-review`, `security-verify`, `security-audit`,
`security-audit-flash`, `security-audit-max`, `general-fast`, `general-deep`, `test-gaps`, `docs-check`,
`finding-check`, `threat-model` and the e2e suite's two. The gateway's Service stays a ClusterIP.

With no `DRYDOCK_GATEWAY_URL`, `make task` and `make e2e` forward a loopback port to the gateway for the
run. They trust the CA from its Secret. You export nothing. `make orchestrator` serves the gateway to
Claude Code and Codex (see [Register MCP](#register-mcp)). [`security-review.md`](security-review.md)
describes the two diff-review agents, [`security-audit.md`](security-audit.md) the whole-repository one, and
[`check-agents.md`](check-agents.md) the three that check a change, its documentation or a design.

The clients mint their tokens against the local kind cluster only. A remote gateway checks tokens with
TokenReview in its own cluster, so it needs its own way to mint tokens. That is not built yet.

To use a deployed orchestration gateway instead, give the gateway a certificate that is valid for its
hostname. [Architecture](architecture.md#private-orchestration-for-kind) describes the Helm chart's
opt-in private gateway and its required settings. The gateway's filter checks each bearer with a
Kubernetes TokenReview for the audience `kagent-invocation`. The local clients present the identity
`system:serviceaccount:kagent:drydock-orchestrator`. That identity must be in the gateway's
`orchestration.allowedSubjects`. Add the gateway hostname to `NO_PROXY` and `no_proxy` in the shell that
starts your harness. The gateway should serve both the MCP and A2A paths directly.

Set `DRYDOCK_GATEWAY_URL` to the bare HTTPS origin, with an optional port. If the system does not trust the
gateway's certificate, set `DRYDOCK_GATEWAY_CA` to the absolute path of the PEM file that signs it. The
clients pass that file as an explicit trust anchor (`curl --cacert`, or the Go client's root pool). They
never read `SSL_CERT_FILE` or `CURL_CA_BUNDLE`. [`drydock-snapshot --send`](local-folders.md#3-send) needs both
variables, also for a certificate that the system trusts.

```sh
export DRYDOCK_GATEWAY_URL='https://gateway.example.org'
export DRYDOCK_GATEWAY_CA="$PWD/gateway-ca.pem"   # only for a private CA
```

You do not export a token. Every client mints its own short-lived token on each call. To mint it, the
client runs `kubectl create token drydock-orchestrator --audience kagent-invocation`. It uses the verified
`.bin/kubectl` and a kubeconfig rebuilt from `kind get kubeconfig`. The secret-path rules in
[AGENTS.md](../AGENTS.md) cover this. The clients mint like this:

- `hack/orchestrator.sh header` mints a 10 minute token.
- `hack/task.sh` mints one token for the task's deadline.
- `hack/pr-review.sh` mints a 10 minute token per command.

The token goes to curl in a config on stdin, to the review client on stdin, or to the harness on
stdout. It never appears in an environment variable, an argument list, a file or a log line.

The gateway refuses a token with a 401 from 10 seconds before it expires, and nothing has been sent when it
does. A client that mints again on a 401, as Claude Code does through its `headersHelper`, recovers by itself.

If you already have a Claude Code or Codex setup, remove the old `drydock` MCP registration. Then apply
the new registration in the same scope. `make orchestrator-token` and an exported
`DRYDOCK_GATEWAY_TOKEN` no longer exist. `make` removes that variable from every recipe.

### Too many calls at once

The gateway answers HTTP 429, with a plain text body that names the limit, when it already serves as many calls
as [`orchestration.maxCalls`](deployment.md#calls-at-once-memory-and-replicas) allows (48 by default). MCP and
A2A calls share that limit, and reads count too. The refused call started nothing: nothing was created, sent to
an agent or billed. If it was the first send, send the same call again, with the same `message_id` if it has one.
If an earlier copy of it got no answer, that copy may have started a run. Then follow
[the recovery rules](#key-constraints-and-recovery-rules) before you send anything: they differ for each way of sending.

## Register MCP

For the local gateway:

```sh
make orchestrator
```

The command writes the gateway's CA to `.kube/orchestration-ca.pem`. It prints the registration for
`https://localhost:18443/mcp`. It forwards that port to the gateway until you press Ctrl-C. Keep it
running while a harness is connected. Start Claude Code with `NODE_EXTRA_CA_CERTS` set to that file. Start
the Codex CLI with `CODEX_CA_CERTIFICATE` set to that file. The printed lines show both. The Codex app
reads neither variable.

A port-forward binds one gateway pod, so a Helm upgrade that replaces the pod (`make profile`,
`make orchestration`) ends it. `make orchestrator` starts it again on the same port, waiting 1, 2, 4 and then
8 seconds between tries and logging one line for each, so a harness reconnects without a restart. It
stops with a message after five quick failures in a row (a cluster that is down, a Service that is gone: run
`make up` or `make orchestration`), and when another process has taken port 18443.

A harness trusts that CA for every connection it makes. The CA may sign certificates only for `localhost`
and `127.0.0.1` (a critical name constraint), and it cannot sign another CA (pathlen 0). The clients
refuse any other CA in the Secret. When they refuse, `make orchestrator` removes the file.
`make orchestration` reissues the certificate.

For a deployed gateway, with `DRYDOCK_GATEWAY_URL` set:

```sh
make orchestrator-config
```

The command only prints the registration. Run the line for your harness in the directory where you use
it. Both registrations point at the gateway's `/mcp` endpoint. On every connection they run
`hack/orchestrator.sh header` from this checkout, so nothing stores a credential.

- **Claude Code** runs the header helper after you trust the project directory. Use `/mcp` to
  reconnect. A reconnect mints a fresh token. Claude Code also passes the server's URL to the helper.
  The helper refuses to mint when that URL is not an HTTPS gateway's `/mcp` endpoint. It also refuses
  when `DRYDOCK_GATEWAY_URL` is set and the URL differs from it. Keep the checkout at the path used in
  the registration.
  [Claude Code MCP documentation](https://code.claude.com/docs/en/mcp#use-dynamic-headers-for-custom-authentication)
- **Codex** reads the printed `[mcp_servers.drydock]` block in `~/.codex/config.toml`. Its
  `http_headers_helper` runs the same helper. If the checkout path holds a character that Codex may
  split a command on, the printed block is a comment instead. In that case, move the checkout.
  [Codex MCP documentation](https://learn.chatgpt.com/docs/extend/mcp?surface=cli)
- **Bellhop** uses the same origin's `/mcp` endpoint. The operator configures the deployed registration
  and the identity Bellhop presents. To act on an operator's existing tasks, Bellhop needs a credential
  mapped to that operator's identity.

Rerun the registration when the origin changes. The gateway publishes nine MCP tools: `list_agents`,
`prepare_invoke`, `invoke_agent`, `find_invocation`, `list_sessions`, `list_tasks`, `get_task`,
[`cancel_task`](#stop-a-run) and [`list_runs`](#list-your-runs). When the cluster has a decision model, it adds a
tenth tool, `suggest_agent`. See
[Ask a decision model which agent fits](#ask-a-decision-model-which-agent-fits-suggest_agent).
In `invoke_agent`, `agent` is an object such as `{"namespace":"kagent","name":"sample"}`, and `message` holds
your request.

### Asynchronous MCP invocation (`prepare_invoke`, `invoke_agent` and `find_invocation`)

To start an agent run asynchronously over MCP, without holding an HTTP request open for the whole
generation, follow these steps. To run the agent on one repository at one commit, add `workspace`
to the same three tools. See [Run an agent on one repository](#run-an-agent-on-one-repository-workspace).

1. Call the read-only `prepare_invoke` tool. Pass the exact `message` text and either `agent` (for a
   fresh run) or `session_id` (to continue your own existing session). When the gateway has a decision
   model, you may pass neither, and it chooses the agent: see
   [Let the gateway choose the agent](#let-the-gateway-choose-the-agent-routing-in-prepare_invoke). The gateway validates the target
   locally. For a `session_id`, it resolves the session's canonical agent through the read-only
   `get_session` and sends nothing. It returns a preparation receipt. The receipt contains `message_id`,
   `origin`, `principal_fingerprint`, `agent`, `session_mode` (`"fresh"` or `"continue"`), `session_id`
   (for continuations), `content_sha256` and `expires_at`. Save this receipt before you dispatch.
2. Call `invoke_agent` with `return_immediately: true`, the returned `message_id`, the same target
   (`agent` or `session_id`) and the exact raw `message` text. If the gateway accepts the call,
   `invoke_agent` returns one of two things. It returns a task reference (`kind: "task"`, `session_id`,
   `context_id`, `task_id`, `message_id`, `state`). Or it returns a direct agent reply (`kind: "message"`,
   `message_id`, `message`).
3. When `invoke_agent` returns `kind: "task"`, poll `get_task` with `session_id`, `task_id` and
   `summary: true` until the task reaches a terminal state. See
   [Read a task: summary first](#read-a-task-summary-first).
4. If `invoke_agent` ends ambiguously, call the read-only `find_invocation` tool. An ambiguous end is a
   dropped reply, a transport error, an HTTP 502 or 504 timeout, `outcome_unknown`, or the plain answer
   `orchestration backend unavailable`, which has no error code and does not say whether the message was
   sent. Copy the saved
   receipt fields verbatim into the call: `message_id`, `agent`, `session_id`,
   `expected_principal_fingerprint` and `expected_content_sha256`. `session_id` is optional. Pass it for
   continuations only, and omit it for fresh invocations. Copy `expected_principal_fingerprint` from the
   receipt's `principal_fingerprint`. Copy `expected_content_sha256` from the receipt's `content_sha256`.
   Bounded reconciliation may prove one unique matching user submission. Then `find_invocation` returns
   the task handle (`kind: "task"`, `session_id`, `context_id`, `task_id`, `message_id`, `state`). It
   returns the handle even for tasks in a terminal failure state. You can inspect the task with
   `get_task` without dispatching or spending anything.

#### Start several runs at once

Follow the steps above for each task. Give `prepare_invoke` an `agent` and no `session_id`, so each task
starts a new session with its own `message_id`, and save each receipt. Then call `invoke_agent` with
`return_immediately: true`. It does not wait for the task to end, so you can start the next one. Read each
task with `get_task`, as in step 3.

Each task is a run of its own and is billed on its own. Three answers need care, and none is a reason to
prepare the task again:

- `workspace_preparing`, on a repository run: nothing was sent yet. After about 15 seconds, repeat the identical
  call with the same `message_id`. A person approves each repeat (see
  [Run an agent on one repository](#run-an-agent-on-one-repository-workspace)).
- `resource_exhausted`, on a repository run: the Agent quota is full and nothing was sent. Try again later with
  the same `message_id` (see [Limits of workspace runs](#limits-of-workspace-runs)).
- An unclear end, such as `outcome_unknown` after about 60 seconds on a full pool: do not send again. Call
  `find_invocation` with the receipt of that task, as in step 4.

All callers share one worker pool. CI tests three runs at once: `TestParallelRunsOverlap` in
[`test/e2e/parallel_runs_test.go`](../test/e2e/parallel_runs_test.go) starts them with `hack/task.sh`, not
over MCP. About 10 at once on kind is computed from the sizes and not tested (see
[Worker and actor sizing](architecture.md#worker-and-actor-sizing)). The rules below apply to each run on
its own.

#### Key constraints and recovery rules

- **Reserved `ddm-` message IDs:** `prepare_invoke` mints server-validated IDs with the `ddm-`
  prefix. The filter rejects any `ddm-` `message_id` in two places: on public A2A `SendMessage`, and on
  synchronous MCP `invoke_agent` (when `return_immediately` is omitted or `false`). When
  `return_immediately` is `true`, the filter requires a valid server-prepared `ddm-` ID.
- **Validity window, unkeyed binding and empty sessions:** The gateway accepts a prepared ID only within
  24 hours of issuance, and it allows at most 5 minutes of future clock skew. The ID is valid only for the
  same gateway origin, caller identity (username and UID), canonical agent, session scope (`fresh` or
  `session:<id>`) and exact raw `message` bytes (`content_sha256`).

  The ID's `<bind16>` suffix is an unkeyed SHA-256 integrity, scope and principal binding. It catches
  accidental prompt drift, a mismatched target or session, and recreated ServiceAccount UIDs. It is not
  an authentication control or a MAC. Kubernetes `TokenReview` authenticates every call. Replay within the
  24-hour window relies on kagent's per-caller deduplication.

  Any whitespace change invalidates the binding. Prepare a new ID with `prepare_invoke` only when no prior
  send could have been dispatched.

  For continuations, `prepare_invoke` resolves the canonical agent through `get_session`, even on an empty
  (taskless) session. `invoke_agent` is different. It requires a proven existing task in the session. On
  an empty session it returns `not_found` without sending.
- **Size and timeout bounds:** The orchestration filter caps the entire HTTP request body at 256 KiB.
  After JSON-RPC and MCP framing and JSON escaping, the usable prompt text is smaller. The filter also
  bounds every request with a 90-second `RequestTimeout`. kagent holds an in-flight setup reservation for
  up to two minutes. A `return_immediately` request rejected inside that
  setup window returns `kagent.dev/error-code: "outcome_unknown"`. A synchronous request refused there gets
  `not_accepted`; see the next item.
- **A full worker pool:** the pool runs about 10 agents at once on kind (see
  [Worker and actor sizing](architecture.md#worker-and-actor-sizing)). When it is full, Substrate's router
  holds a new request for about 60 seconds, then refuses it, and the refused input never reaches the model.
  A repeat of a message ID whose first send is still being set up gets the same refusal. So a refusal after
  about 60 seconds suggests a full pool, but the text of the refusal alone does not prove it. The gateway
  never resends on its own. What a caller sees depends on the path:
  - **Synchronous MCP `invoke_agent`:** `isError: true` with `kagent.dev/error-code: "not_accepted"` and a
    message that says this call's input was not accepted. It is distinct from the catch-all
    `orchestration backend unavailable`, so a client can tell a refusal from an outage. The gateway
    recognises the controller's fixed text `input was not accepted; retry after the session becomes
    available` exactly, in a lone text block with no error code and no structured result of its own (a
    failed task keeps its task references); anything else keeps its earlier mapping. The refusal covers
    only this call. The message depends on whether the call carried a `message_id`:
    - **With a `message_id`:** an earlier send under the same ID may still be running, and a synchronous
      call cannot be reconciled with `find_invocation` (it takes only `ddm-` IDs, which synchronous
      `invoke_agent` rejects), so check `list_sessions`, `list_tasks` and `get_task` by hand. Retry only with
      the same `message_id` and the same message bytes, and only after a person approves, as in the next
      item. Never mint a new `message_id` for it: kagent deduplicates on the ID, so
      the same-ID retry runs at most once, except in the setup-window case in
      [resilience](resilience.md#pick-a-run-up-with---message-id), while a new ID is a new, separately
      billed run.
    - **Without a `message_id`:** there is no ID to repeat, so any retry is a new, separately billed run
      that a person decides on.
  - **`invoke_agent` with `return_immediately: true`:** `outcome_unknown`, because the controller's JSON-RPC
    error (`-32004`, `KAGENT_SEND_NOT_ACCEPTED`) cannot show whether an earlier send of the same ID is
    running. Reconcile with `find_invocation` and the saved `prepare_invoke` receipt. A task handle means the
    input was accepted, so do not resend. `outcome_unknown` from `find_invocation` means stop and surface the
    saved receipt, as in the next item.
  - **A2A:** the JSON-RPC error reads `input was not accepted; retry after the session becomes available`.
    `hack/task.sh` does not resend a refused first send: a JSON-RPC error on the first send of a run
    without `--message-id` is final, and it stops with exit 1 and sends nothing more. It resends the same
    ID only when you resume with `--message-id` or when an answer was lost; see
    [resilience](resilience.md#redelivery).
  - **Other coded controller errors:** the controller's `kagent.dev/error-code` values keep their code, with
    no resend and never the controller's own text. `not_found` reads `session or task not found` and
    `permission_denied` reads `operation forbidden`. `invalid_argument`, `unauthenticated`,
    `already_exists`, `failed_precondition`, `resource_exhausted`, `aborted`, `unavailable` and `internal`
    read `controller rejected the request`. A code outside that list falls to the catch-all
    `orchestration backend unavailable`. None of these codes claims that the pool is full.

  A synchronous `invoke_agent` cannot be reconciled with `find_invocation`, with or without a message ID.
  Any resend of either kind follows the rule in the next item. The gateway does not report an agent that is still preparing
  as a separate case. No distinct upstream signal for it is pinned or tested, so it surfaces as one of the
  errors above or as the catch-all.
- **Bounded read-only reconciliation (`find_invocation`) and strict no-auto-resubmit default:**
  `find_invocation` first checks three things locally: receipt freshness, the live caller's
  `principal_fingerprint` and the full `<bind16>` binding. Then it scans read-only over one upstream MCP
  session.

  For a continuation, it validates `session_id` through `get_session` and scans only that session.

  For a fresh invocation, it paginates `list_sessions` with `all_states: true`. It skips sessions created
  more than 5 minutes before the receipt timestamp. The scan is capped at 10 pages of 100 sessions and at
  50 candidate sessions. Then, across every candidate, it paginates `list_tasks` (up to 10 pages of 50
  tasks) and full `get_task` timelines (1 MiB per page, up to 20 pages per task). The scan's purpose
  is to prove uniqueness and to verify the SHA-256 digest and binding of the stored `ROLE_USER` text
  part.

  Each of these cases returns `kagent.dev/error-code: "outcome_unknown"`: zero matches, multiple matches,
  truncation at a scan cap, `omitted_bytes > 0`, expiry or skew, a scope, origin, principal or digest
  mismatch, and a foreign caller. Direct `get_task` and `list_tasks` reads on foreign sessions are
  different. They continue to return `not_found`.

  After an ambiguous dispatch, always reconcile read-only with `find_invocation` first. If
  `find_invocation` returns `outcome_unknown`, stop and surface the saved receipt. Never resend
  `invoke_agent` or call `prepare_invoke` for a fresh ID automatically. Do either only after a person
  explicitly accepts the risk of duplicate billing.

### Read a task: summary first

Poll a task with `get_task` and `summary: true`:

```json
{"session_id":"<session ID>","task_id":"<task ID>","summary":true}
```

The answer is one small JSON object, without the transcript:

```json
{"session_id":"<session ID>","task_id":"<task ID>","state":"TASK_STATE_COMPLETED",
 "timestamp":"2026-12-21T18:41:07Z","tool_calls":347,"artifacts":349,"reply":"<the answer>"}
```

- `timestamp` is when the task's state last changed. It stays put while a task works, so it does not show
  progress. Watch `tool_calls`, the number of tool calls so far, for that. `artifacts` counts all the
  artifacts, tool activity included.
- `reply` is the task's text as the controller reads it: the status message, then the text of each artifact,
  joined with newlines. It can start with the agent's narration, so a program that parses `reply` as JSON must
  allow for text before the JSON.

| Task | Answer |
|---|---|
| submitted or working | `state`, `timestamp`, `tool_calls`, `artifacts`. No `reply` |
| completed | the same, with `reply` |
| failed | `state` `TASK_STATE_FAILED` and `reply`, normally the failure text, with `isError` `false`. A refused model call is also [labelled](#a-task-that-the-model-provider-refused) |
| input or authorization required, canceled, rejected | as completed. `reply`, when there is one, holds the question or the reason |
| larger than `max_bytes` | `clipped: true`, and `reply` cut to fit, ending `…[N bytes clipped]`. The other fields stay, `tool_calls` included. Repeat with a larger `max_bytes` or read the transcript |
| not the session's latest task | `invalid_argument`. Read it with `list_tasks`, or with `get_task` without `summary` |
| another caller's session, or an expired one | `not_found` |

A completed task with no `reply`, or with no answer in it, may have used up its model's output limit. `make diag`
then shows `finish=max_tokens` or `finish=length` on the gateway's log line for that call, while the call is among
the last 200 lines of the log. Raise the model's [`maxOutputTokens`](deployment.md#set-the-output-limit-of-a-model)
or lower its reasoning effort.

A failed task whose `reply` names `MALFORMED_FUNCTION_CALL` had a model call whose tool arguments were not a JSON
object. kagent ran none of the tool calls of that answer. If the text also names finish reason `length`, the model
reached its output limit in the middle of the call, and the same two remedies apply. Rarely it filled its context
window instead, which they do not fix. Without that reason, the model wrote bad arguments or the answer was cut
short, for example [on Bedrock's Converse route](bedrock.md#errors). A client never resubmits on its own. The person
decides between continuing the session and starting over, which is a new, separately billed run, and may choose
another model.

`summary` does not go with `from_item`. `max_bytes` is 4 KiB to 1 MiB, with or without
`summary`. Without it the limit is 128 KiB by default
([`orchestration.resultPageKiB`](deployment.md#limits-of-workspace-runs-and-results)). On a summary it bounds
the JSON object, and only `reply` is cut to fit it: a long request does not count against it.

The controller also cuts a turn (the request, the reply and the tool calls together) that is over 2 MiB. The
summary then says `clipped: true` too, and `tool_calls` can be missing; it is missing in no other case.

The transcript is `get_task` without `summary`: the task's messages and artifacts, tool results included,
which can be very large. It comes in pages. Each page gives `total_items`, and `next_item` when there is
more: pass that as `from_item`.

### A task that the model provider refused

A model call can be refused with HTTP 429 or 503. When the retries are used up, the task ends
`TASK_STATE_FAILED`. `get_task` then labels it, on a `summary` answer and on the transcript page that holds the
task's last item:

- `_meta` holds `drydock.dev/task-failure`, with `rate_limited` (429) or `provider_unavailable` (503, which the
  gateway also answers when it cannot connect to the provider).
- A second text block holds one fixed sentence that says the same and what not to do.

The label changes neither the structured content nor the first text block (on a transcript page they are the
controller's), and `isError` stays `false`, because the read succeeded. The label comes from the exact wording of the task's last message. A
failure with other wording, such as an error inside a streamed answer or a failure of the subscription
harness, has no label. No other tool adds it, and it gives no time to wait.

What a client does with a labelled task:

1. The task has ended and nothing more will run. Reconciling finds the same failed task.
2. Never resubmit on its own. A new `prepare_invoke` is a new, separately billed run that repeats the work.
3. Show the person the label and the session. The person decides between waiting and continuing the same
   session (`invoke_agent` with `session_id`, a new message under per-call approval), and starting over.
4. A per-request agent's session can be continued while its Agent exists, is as the gateway made it and the
   gateway still offers the agent that it runs. A
   [switch to or from a build agent](build-agent.md#earlier-runs-after-a-switch) can end that too. After the sweep
   removed the Agent, the continuation answers `workspace_gone`.

A `from_item` greater than the task's `total_items` is `invalid_argument`, and the error states how many items
the task has. A `from_item` equal to `total_items` succeeds with no items. Read `total_items` from an earlier
page.

### Stop a run

`cancel_task` stops a task that has not ended. Give it the `session_id` and `task_id` that `invoke_agent`,
`find_invocation` or [`list_runs`](#list-your-runs) gave you:

```json
{"session_id":"<session ID>","task_id":"<task ID>"}
```

The answer is the state after the call:

```json
{"session_id":"<session ID>","task_id":"<task ID>","state":"TASK_STATE_CANCELED"}
```

- **A wrong stop loses the work so far.** It starts nothing: `cancel_task` sends no message to an agent. A
  stopped task does not start again. To do the work again, you start a new run, which is billed on its own.
- A confirmed stop prevents further model calls for that task; what was already used stays billed, and the call
  that it interrupted may be billed too, which nobody has checked with a provider.
- A task that had already ended does not change. The answer holds the state it ended in, such as
  `TASK_STATE_COMPLETED`, and it is not an error.
- You can stop only your own tasks. Another caller's task, or a task ID with another of your sessions, answers
  `not_found` and stops nothing. Clients that share one identity, as they all do by default, can stop each
  other's runs.
- It works for ordinary runs and for runs on a repository or an [uploaded folder](local-folders.md). A run
  whose workspace is still preparing has no task yet and nothing was sent for it, so there is nothing to stop.
- `orchestration backend unavailable; nothing was sent` means that the gateway could not read the session or
  the task. No stop was sent, so the run may still be going: call `cancel_task` again.
- If the error says that the stop is not confirmed, read the task with `get_task`. If it has not ended, call
  `cancel_task` again: repeating a stop starts nothing. See [Stopping a run](resilience.md#stopping-a-run).

Stopping these has not been tried on a cluster: a run that waits for input, a run whose Agent was removed, a
run whose runtime crashed, and a run on a private repository or an uploaded folder. The stop goes to the
Agent's own address, so for a removed Agent it may answer `not_found` while the run goes on: check with
`get_task`. For a repository that was taken off the list, see [Rotate or
revoke](private-repos.md#rotate-or-revoke).

### When a call to the backend fails

A caller gets fixed text, such as `orchestration backend unavailable`. The filter's log says why. It holds one
line, `orchestration backend call failed`, for each failed call to the kagent controller or the Kubernetes API,
for each [ref lookup](#what-ref-means) or [commit check](#what-commit_check-means) that gets no usable answer
from `github.com`, and for a [size check](#the-size-limit) that refuses or does not check. A call that is
[refused at the limit of calls at once](#too-many-calls-at-once) writes one too, and so does a new run
or a follow-up whose per-request Agent differs from what the gateway makes for the caller (`class` `conflict`):

```sh
kubectl -n kagent logs deploy/orchestration-filter
```

| Field | Value |
|---|---|
| `func` | the function that saw the failure |
| `op` | the tool or operation, such as `get_task`, `SendMessage`, `agent_ensure`, `token_review`, `ref_lookup` or `commit_check` |
| `class` | `dns` (GitHub's host name was not resolved), `connect` (no TCP connection or TLS handshake with GitHub), `transport`, `timeout`, `status`, `decode` (a reply that does not read), `rejected` (a reply that fails a check or a limit, or an input that is not sent), `too_large`, `tool_error`, `rpc_error`, `credential`, `conflict` (the per-request Agent differs from what the gateway makes for the caller. For a new run, `op` `agent_ensure`, a changed entry in the list of private repositories is one cause, and the Agent may be one that the gateway made before. For a follow-up `op` is `agent_present`), `calls_at_limit` (with `func` `ServeHTTP`, `op` `admit` and `status` 429), `admission_not_enforcing` (the policy that bounds per-request Agents did not deny the filter's probe, so nothing is created), or one of the size check's `size_over_limit`, `size_not_checked` and `list_cut_short` |
| `status` | the HTTP status, when there is one |

A `commit_check` line does not stop the run: that check fails open, so the run goes on with the commit
`unverified`.

A line holds nothing else: no token, header, message, URL or server text. A caller that goes away is not a
backend failure. It is logged at debug level, which the filter does not print. Refusals that the caller caused
are not logged: a tool error with `not_found`, `permission_denied`, `invalid_argument` or `already_exists`
(except in the reconciliation scan of `find_invocation`), and a JSON-RPC error of the ownership check that says
not found, not yours or not a usable ID. A JSON-RPC error that the gateway relays to an A2A caller is not logged
either, because the caller receives it. An A2A caller gets the controller's error object as it is, because the
gateway passes that protocol's reply through. A model reads an MCP tool result, so when a call is refused or
fails, that result takes nothing from the controller's reply but an error code that the gateway knows. There are
two exceptions: the refusal of a `from_item` past the last item names the task's item count, and an
`invoke_agent` call whose task failed, was rejected or needs authentication gives the session, context and task
IDs with that state. A successful read returns the controller's content. The sweep's own lines carry the same
`class` and `status`.

### Run an agent on one repository (`workspace`)

An agent's own workspace starts empty. A caller can instead pin one GitHub repository, public or
[listed as private](private-repos.md) by the operator, at one commit to a request, naming the commit or a branch or
tag that `prepare_invoke` resolves to one. The gateway then
runs the request on a per-request Agent, built for that repository and commit. No new tool is needed.
`prepare_invoke`, `invoke_agent` and `find_invocation` take an optional `workspace` field. It works over MCP only, and only with `return_immediately: true`.
For some agents a repository run can also [choose a reasoning effort](#choose-the-reasoning-effort).

A workspace can also be a folder on your computer: `drydock-snapshot` uploads it and prints the `workspace` to
pass ([Local folders](local-folders.md)). A [build agent](build-agent.md) takes no folder.

#### What can take a workspace

- **The agent.** Only an agent that sets `workspace: true` under `agents`. Every declared agent is callable
  ([Admit it](deployment.md#admit-it)). Of the shipped agents, `sample`, `security-audit`,
  `security-audit-flash`, `security-audit-max`, `general-fast`, `general-deep`, `docs-check`, `finding-check`,
  [`build`](build-agent.md) and [`security-test`](security-audit.md#test-a-finding-by-running-it) set it. The
  last two are off until you turn them on. `security-review`, `security-verify`, `review`,
  `triage`, `test-gaps` and `threat-model` read only the message and take no repository. **Your own agent takes
  one only when you set `workspace: true` on it.** The chart gives the filter these names in
  `DRYDOCK_WORKSPACE_AGENTS`. A new run for any other
  agent is refused (`permission_denied`) before anything is sent. A plain `prepare_invoke` receipt carries `model` and
  `provider` for every allowed agent that the release declares, with or without the key.
- **The harness.** The per-request Agent runs on `kagent-default`: no shell, no memory. The one exception is a
  [build agent](build-agent.md), declared with `harness: build` while `build.enabled` is on: its runs have a
  shell, run the repository's code and can connect to more places. It builds nothing without a `workspace`: a
  call without one is `permission_denied`.
- **The repository.** On `github.com`, a public one or a private one that the operator listed
  ([Private repositories](private-repos.md)); or a snapshot of a folder that you uploaded to the gateway
  ([Local folders](local-folders.md)). There is no setting for another host. A build agent takes a public
  repository only.
- **Its size.** The files of the commit must be within `orchestration.maxRepositoryMiB`, 250 MiB by default
  (see [The size limit](#the-size-limit)). A listed private repository is not checked.
- **The caller.** Any subject in `orchestration.allowedSubjects`, as for every other tool.

#### Upgrading from a release without the `workspace` key

Before this key, every allowed agent that the release declared took a workspace. After the upgrade, add
`workspace: true` to each agent of your own that needs one.

A run that an agent started before and may no longer start can still be read: `list_sessions` lists it
while its Agent exists, [`list_runs`](#list-your-runs) lists it, `list_tasks` and `get_task` work with its
session ID, and `find_invocation` with its receipt finds it unless the agent's model or provider has changed. A
follow-up with its `session_id` also works while its Agent exists. There are three exceptions:

- **A [listed private repository](private-repos.md) whose entry has since been removed or changed.**
  `list_sessions` does not list the run and a follow-up is refused, while the reads by ID still work. `list_runs`
  still lists the run, under its `dd-run-` name and without `workspace`.
- **An agent that has since become a build agent, or stopped being one.** `list_sessions` may not list its runs on
  a repository or an uploaded folder, a follow-up may be refused, and `find_invocation` may answer
  `outcome_unknown` although the run exists. `list_runs` and the reads by ID still work
  ([Earlier runs after a switch](build-agent.md#earlier-runs-after-a-switch)).
- **An agent that the gateway no longer offers at all**, one that `list_agents` does not show. A follow-up with the
  `session_id` of its repository or folder run is refused (`permission_denied`) and nothing is sent.
  `list_sessions` with the agent's name is refused, and so is `find_invocation` with the receipt of the run's first
  request, which names the agent itself. That refusal does not mean that nothing was sent. While the run's Agent
  exists, `list_runs` still lists the run under the agent's own name with `workspace`, so use it to find the session
  ID. After that, and at once for a run of a [build agent](build-agent.md#turn-it-off), it lists the run under its
  `dd-run-` name and without `workspace`, until the session expires. `list_tasks`, `get_task` and `cancel_task` work
  with that ID, and `find_invocation` works with a follow-up's receipt. The agent's other runs can no longer be
  listed or read through the gateway.

Upgrade in this order: first `make profile`, with this version's persona files in `DRYDOCK_VALUES`, then
`make orchestration`. `make orchestration` reuses the persona values that the release stored, and those of
an earlier version lack the key. If you run it first, no shipped persona takes a repository (only `sample`
does) until you run `make profile`. If those stored values also hold `allowedEfforts`, as the earlier
`security-audit` and `general-deep` files do, `make orchestration` fails the values schema instead, and so
does every other upgrade that reuses the stored values: `make subscription-image`, and a `helm upgrade` by hand
with `--reset-then-reuse-values`. Run `make profile` with the new persona files first, and add the key to each
agent of your own that lists levels.

Between the two commands the new chart runs the older filter image, which `make profile` keeps. The filter
starts. Plain calls, reading results and new runs of agents with the key work as before. For an agent
without the key, `prepare_invoke` still gives a receipt, and the cluster refuses to create a per-request
Agent, so `invoke_agent` answers `permission_denied`. A new run on a per-request Agent that already exists
is not refused, because nothing is created; the sweep removes such Agents within 24 hours by default
(`orchestration.runMaxAgeHours`). `make orchestration` then builds the new image, and the filter refuses these
agents itself. An older chart with the new image takes no workspace for any agent.

#### The URL, the commit and the ref

In `prepare_invoke`, `workspace` has the key `url` and exactly one of `commit` or `ref`. Giving both, or
neither, is `invalid_argument`. In `invoke_agent` and `find_invocation`, `workspace` has exactly `url` and
`commit`: the receipt's, copied back. The tools' closed input schemas refuse a `ref` there, as they refuse any
other key, so a credential key is never ignored. The caller gets a tool error result with no error code
(`validating "arguments": … unexpected additional properties`): the schema validation raises it before the
handler runs, and that call sends nothing. From `find_invocation` it says nothing about whether the earlier
`invoke_agent` sent your message: treat that as unknown (an [older filter](#choose-the-reasoning-effort)
answers `effort` this way). The gateway changes nothing: the bytes you validate are the bytes in the Agent.

| Field | Rule | Example (made up) |
|---|---|---|
| `url` | `https://github.com/<owner>/<repo>`, with no trailing slash, no `.git`, no port, no user, no query and no fragment. The owner is 1 to 39 characters and the repository 1 to 100, from letters, digits, `_`, `.` and `-`, starting with a letter or digit | `https://github.com/octocat/Hello-World` |
| `commit` | the full 40-character lowercase hex SHA. No short SHA, no branch name, no tag, no upper case | `0123456789abcdef0123456789abcdef01234567` |
| `ref` (`prepare_invoke` only) | `HEAD`, or the short name of a branch or tag: at most 200 bytes, from letters, digits, `.`, `_`, `-` and `/`, starting with a letter or digit. No empty component, no component that starts or ends with `.` or ends with `.lock`, no `..`. Never a 40- or 64-character hex string (that is a `commit`) and never a path that starts with `refs/` | `main`, `v1.2.0`, `feat/x`, `HEAD` |

The chart's admission policy is wider than this (it also admits a 64-character commit and a `.git` suffix).
A snapshot of a folder has one other form of `url`, the one that
[`drydock-snapshot --send`](local-folders.md#3-send) prints: `https://drydock-snapshots.kagent.svc/`, 16 hex
digits for the identity that uploaded it, `/` and 40 hex. Its `commit` is that last segment, and it takes no
`ref`. The gateway takes it only from that identity.

The gateway refuses what GitHub cannot serve. Case is not folded: `Octocat/Hello-World` and
`octocat/Hello-World` are two repositories to the gateway and get two Agents.

#### The flow

<p align="center"><img src="images/repository-run.svg" alt="The steps of a run on one repository, with your approval in the middle, if your client is set to ask. Nothing runs before invoke_agent, and nothing is billed, except calls that ask a decision model to pick the agent." width="880"></p>

The approval is a setting of your client: the gateway cannot tell whether a person approved. See
[Require approval for invocation](#require-approval-for-invocation).

1. Optional: `suggest_agent`, or name an agent yourself.
2. `prepare_invoke` with `agent`, `message` and `workspace`. It is read-only and creates nothing. It
   checks the rules above, then either asks GitHub whether the commit is served (see
   [`commit_check`](#what-commit_check-means)) or, for a `ref`, resolves it once to a commit (see
   [What `ref` means](#what-ref-means)), checks [the size](#the-size-limit) of the commit and returns the
   receipt. For a [listed private repository](private-repos.md) it asks GitHub nothing and takes only a
   `commit`. For a [snapshot of a folder](local-folders.md) it asks the store inside the cluster whether it
   still holds it, and nothing outside. Never pass `session_id` with `workspace`.
3. A person approves `invoke_agent` with `return_immediately: true`, the `message_id`, the same `agent`,
   the receipt's `workspace` (its `url` and `commit`, never a `ref`) and the exact `message`. The approval
   prompt shows the agent, the URL and the commit. The message ID is bound to all of them, so a changed URL
   or commit is `invalid_argument`.
4. The gateway creates the per-request Agent (or reuses the one for these inputs), waits for it to be
   Ready, sends your message and returns the task handle.
5. Poll `get_task` with `summary: true`, as [above](#read-a-task-summary-first).
6. A lost reply is reconciled with `find_invocation`, which now also takes the receipt's `workspace`.

A worked example in Claude Code. The values are made up, and the commit is a placeholder, not a real SHA.
First `prepare_invoke`:

```json
{"agent":{"namespace":"kagent","name":"sample"},
 "message":"Summarise the README.",
 "workspace":{"url":"https://github.com/octocat/Hello-World","commit":"0123456789abcdef0123456789abcdef01234567"}}
```

The receipt, in addition to the fields in the list above. The values here are those of the `openrouter`
profile with the example deployment file, where `sample` uses `deepseek-v4-1-flash`. With another
selection or file, `model` and `provider` differ:

```json
{"message_id":"ddm-1766200000-<32 hex>-<16 hex>","agent":{"namespace":"kagent","name":"sample"},
 "session_mode":"fresh","principal_fingerprint":"<16 hex>","content_sha256":"<64 hex>",
 "model":"deepseek-v4-1-flash","provider":"openrouter",
 "workspace":{"url":"https://github.com/octocat/Hello-World","commit":"0123456789abcdef0123456789abcdef01234567"},
 "run_agent":"dd-run-<20 hex>","commit_check":"verified","size_check":"within_limit"}
```

With a branch instead of a commit, the `workspace` is `{"url":"https://github.com/octocat/Hello-World","ref":"main"}`.
The receipt carries the commit it resolved to in `workspace`, plus
`"resolved_ref":{"name":"main","type":"branch"}` and `"commit_check":"verified"`, and `invoke_agent` takes that
`workspace` back as it is.

Claude Code then asks for approval of `invoke_agent` with the same `agent`, `message` and `workspace`, the
`message_id`, and `"return_immediately": true`. Once you approve, a first run for a new repository or
commit is built before it can run, so the call may answer `workspace_preparing` instead of a task. The
Agent is then in place and nothing has been sent. Repeat the identical call with the same `message_id`
after about 15 seconds. A person approves each repeat. When the Agent is Ready the call returns the task
handle (`kind: "task"`, `session_id`, `task_id`, `state`). Poll `get_task` with `session_id`, `task_id` and
`summary: true` until it ends. If a call ends with a dropped reply, a 502 or 504, `outcome_unknown` or
`orchestration backend unavailable`, call
`find_invocation` with the saved receipt's fields and its `workspace` before anything else. If the receipt
is lost too, see [Find a run again](#find-a-run-again).

In CI on kind a new per-request Agent was Ready within the first `invoke_agent` call's wait (about 25
seconds), so no repeat was needed; a larger repository or a busy pool can take longer, which is what
`workspace_preparing` is for. The same caller, agent, repository and commit reuse the Agent, so a second run on that commit needs no wait. A pool of two or
three review runs on one commit builds one Agent.

#### What the receipt adds

| Field | When | Meaning |
|---|---|---|
| `workspace` | a workspace was given | `url` and `commit`, as validated. With a `ref`, the commit it resolved to. Copy this object into `invoke_agent` and `find_invocation` |
| `resolved_ref` | a `ref` was given | `{"name": "<name>", "type": "branch"}` or `"tag"`, for the person approving. For `HEAD`, the name is the default branch it points to. Information only: it is never an input and the message ID does not bind it |
| `run_agent` | a workspace was given | the per-request Agent's name, `dd-run-` and 20 hex. For reading and for operators. Never pass it back as an input |
| `commit_check` | a workspace was given | `verified` or `unverified`. Always `verified` for a `ref`, which GitHub has just advertised, and for a snapshot, which the store holds; `unverified` for a listed private repository, which the gateway does not ask about |
| `size_check` | a workspace was given | `within_limit`, or `not_checked`: `api.github.com`'s request limit was reached, or the repository is a listed private one, so the size was not compared with the limit (see [The size limit](#the-size-limit)) |
| `private` | the URL is a [listed private repository](private-repos.md) | `true`: the operator's credential will be used, and private code goes to `provider`. The field is absent for every other repository |
| `local`, `files`, `bytes` | the URL is a [snapshot of a folder](local-folders.md) | `true`, and how many files and bytes the snapshot holds. What the agent reads of them goes to `provider` |
| `effort` | `prepare_invoke` was given an `effort` | that level, as given. Copy it into `invoke_agent` and `find_invocation` |
| `model`, `provider` | `agent` is declared under `agents` | the drydock model name and the provider type (`mock`, `anthropic`, `bedrock`, `openrouter` or [`selfhosted`](selfhosted.md)) the request goes to, at prepare time. Nothing more: no region, model ID, URL or Secret name |

With a workspace, the message ID's binding covers the URL, the commit, the model and the provider as well
as the agent and the message. If an operator changes the agent's model between `prepare_invoke` and
`invoke_agent`, the call is `invalid_argument`. Prepare again and look at the new destination. A model change
between a dispatch and its reconciliation makes `find_invocation` answer `outcome_unknown`. Stop and show
the saved receipt. A message ID made without a workspace keeps its old binding and is unaffected.

When an agent becomes a build agent, or stops being one, `invoke_agent` refuses the receipts for new runs that were
made before ([Earlier runs after a switch](build-agent.md#earlier-runs-after-a-switch)).

The name is derived from the verified caller, the agent, the repository, the commit and a chosen
[effort](#choose-the-reasoning-effort), so a caller never names a per-request Agent. Any `dd-run-` name in an `agent` argument is `permission_denied`. The one
exception is a continuation: `find_invocation` with a `session_id` accepts the `dd-run-` agent that the
caller's own session resolved to. Another caller, with another identity, gets another name for the same
inputs. Public A2A never reaches a per-request Agent. The route lists only the allowed agents' exact paths,
and the filter refuses the name there too.

#### Choose the reasoning effort

An operator can let callers choose how hard an agent's model thinks, from a list in that agent's values:
`agents.<name>.models[].allowedEfforts` ([An agent's level](openrouter.md#an-agents-level)), which needs
`workspace: true` on that agent. The shipped `security-audit`, `security-audit-flash` and
`general-deep` list `high` and `max`. `list_agents` shows each such agent's list, and its
default level when it has one:

```json
{"namespace":"kagent","name":"security-audit","effort":"xhigh","allowed_efforts":["high","max"]}
```

`prepare_invoke`, `invoke_agent` and `find_invocation` take an optional `effort`. Pass one of
`allowed_efforts` to `prepare_invoke`; the receipt repeats it, and you copy it into the other two calls.

- It works for a repository run of an agent you name: with `agent` and `workspace`, never with `session_id`,
  and not when the gateway chooses the agent. Public A2A has no such field.
- The agent's default `effort` is the same as no `effort`: the same template, per-request Agent and message ID
  binding. The receipt still repeats what you passed.
- Another level runs the AgentTemplate `<agent>.<level>`, which differs from the agent's only in its model
  configuration. It gets its own per-request Agent, so each level counts toward the
  [quota](#limits-of-workspace-runs).
- The message ID is bound to a chosen level. A level that is changed, dropped or added between
  `prepare_invoke` and `invoke_agent` is `invalid_argument`.
- In `prepare_invoke` and `invoke_agent`, any other level is `invalid_argument`, and the text names the agent's
  levels. An agent with no list takes no `effort`.
- `find_invocation` reads neither the list nor the `workspace` key, so a run is still found after the operator
  changes the levels or the default, or takes the key away. It tries the agent's own template and `<agent>.<effort>`, and uses the one the message ID is bound
  to; if the ID is bound to neither, or the call has an `effort` and no `workspace`, it answers
  `outcome_unknown`.
- `list_sessions` with the agent's name lists your runs at every level, one that the operator has since removed
  from the list included. A row for a chosen level has `effort`.
- `effort` needs a filter as new as the chart. `make profile` keeps the filter image that the release holds, so
  after an upgrade the levels render but `effort` works only after `make orchestration` has rebuilt the filter.
  An older filter refuses the argument on all three tools with an `unexpected additional properties` error.
  From `find_invocation` that error says nothing about whether your earlier request was sent.

A level continues with its session: a continuation by `session_id` runs on the same per-request Agent.

#### Find a run again

A run's session belongs to its per-request Agent, not to the agent you named. So for an agent that the
release declares, the first page of `list_sessions` (a call with no `page_token`) also lists your runs, under
`runs`. A run on a [listed private repository](private-repos.md) whose entry has since been removed or names
another Secret is not listed. A run whose agent has since become a build agent, or stopped being one, may not be
listed either ([Earlier runs after a switch](build-agent.md#earlier-runs-after-a-switch)).
Call it with the agent you named, for example `{"agent":{"namespace":"kagent","name":"sample"}}`. The values
here are made up:

```json
{"sessions":[],
 "runs":[{"id":"<session ID>","agent":"kagent/dd-run-<20 hex>","state":"RUNTIME_STATE_SUSPENDED",
          "created_at":"2026-12-21T17:02:11Z","updated_at":"2026-12-21T17:02:14Z",
          "workspace":{"url":"https://github.com/octocat/Hello-World","commit":"<40 hex>"}}]}
```

Use `id` as the `session_id` of `list_tasks`, then of `get_task` with `summary: true`. `state` is the
session's state, not the task's. The `agent` of a row is for reading only: never pass it back.

- `runs` covers sessions in every state, whatever `all_states` says. `all_states` governs `sessions` only, so
  a finished run can be in `runs` and not in `sessions`.
- Only your own runs are listed. The gateway takes a per-request Agent as yours only when its name is the one
  derived from your identity, the agent, and the Agent's own repository and commit, and it reads the
  sessions with your own credential. Another caller's run changes nothing in your answer. Clients that share
  one identity, as they all do by default, see each other's runs here (see
  [Limits](#limits-of-workspace-runs)).
- The reply's second text block holds the same `runs` JSON. With no run to list there is no `runs` key.
- `runs_truncated: true` means that something may be left out. The gateway reads at most 20 of your
  per-request Agents for one agent, the newest first, and at most 100 sessions of each, and it lists at most
  200 runs in all, those of the newest Agents first.
- `runs_unavailable: true` means that the gateway could not read your runs: the Agents, or the sessions of
  one of yours. `sessions` and `next_page_token` are unaffected, but the reply says nothing about your runs:
  there is no `runs` key, not even a partial one. Call again. Listing only reads, so it starts nothing and
  sends no message. The gateway gives this read 20 seconds, so a slow one ends this way and you keep your
  sessions. A call that is cancelled, or that reaches the gateway's 90-second limit for the whole request,
  still fails as a whole.
- **A run is listed only while its Agent exists.** Once the sweep has removed the Agent (see
  [Cleanup](#cleanup)), the run is gone from `runs`, although `list_tasks` and `get_task` with its session ID
  still work until the session expires. Until then [`list_runs`](#list-your-runs) also finds it, without its
  repository, if it is among the newest runs that it shows. `find_invocation` with the receipt finds it too,
  until the receipt expires, 24 hours after `prepare_invoke`.

#### List your runs

`list_runs` lists your newest runs: ordinary ones, and runs on a repository or on an
[uploaded folder](local-folders.md). Use it when you no longer have a session ID, or to see which runs wait
for input. It takes no arguments, and you need not name an agent. It only reads: it starts nothing, sends
nothing and calls no model. To stop one of the runs, see [Stop a run](#stop-a-run).

Use it to find a run again, not to poll. To follow a run you know, call
[`get_task`](#read-a-task-summary-first) (or `list_tasks`): one `list_runs` call can make dozens of reads of
the controller.

An answer, with made-up values:

```json
{"runs":[
   {"agent":{"namespace":"kagent","name":"sample"},"session_id":"<session ID>","task_id":"<task ID>",
    "state":"TASK_STATE_INPUT_REQUIRED","tool_calls":2,
    "created_at":"2026-12-21T16:40:05Z","updated_at":"2026-12-21T16:40:08Z"},
   {"agent":{"namespace":"kagent","name":"sample"},"session_id":"<session ID>","task_id":"<task ID>",
    "state":"TASK_STATE_COMPLETED",
    "created_at":"2026-12-21T17:02:11Z","updated_at":"2026-12-21T17:02:14Z",
    "workspace":{"url":"https://github.com/octocat/Hello-World","commit":"<40 hex>"}}],
 "preparing":[
   {"agent":{"namespace":"kagent","name":"sample"},"run_agent":"dd-run-<20 hex>",
    "created_at":"2026-12-21T18:42:00Z",
    "workspace":{"url":"https://github.com/octocat/Hello-World","commit":"<another 40 hex>"}}],
 "truncated":false}
```

- `runs` holds at most 20 runs by default
  ([`orchestration.listRuns`](deployment.md#limits-of-workspace-runs-and-results), 1 to 50). The gateway takes
  the newest ones by the session's `updated_at`, then puts those waiting for input first. kagent does not move
  `updated_at` when a message continues a run or a turn ends, so for most runs it is about when the run started.
  A run that started earlier can be left out, even if you continued it a minute ago and it now waits for input.
- Pass `session_id` and `task_id` to `get_task`. `task_id` and `state` are those of the session's newest task.
- `tool_calls` is missing when the controller does not count them, as for a long task. `get_task` with
  `summary: true` reads more of the task.
- A run on a repository or on an uploaded folder also shows `workspace`, and `effort` for a level other than
  the agent's default. Once its per-request Agent is removed, or its [private repository](private-repos.md) is
  no longer listed as it was, the row shows the `dd-run-` name as `agent`, without `workspace` or `effort`. The
  same can happen once its agent has
  [become a build agent or stopped being one](build-agent.md#earlier-runs-after-a-switch). Do not pass that name
  back as `agent`.
- `preparing` lists runs on a repository or a folder whose Agent exists, is not Ready and has no session yet.
  Nothing has been sent for them. Repeat the identical `invoke_agent` call, as after `workspace_preparing`.
  Once the Agent is Ready, the run leaves `preparing`, and it appears in `runs` only after a repeat has sent
  the request. A row shows `effort` as a row of `runs` does, so that the repeat can name the same level. If your
  operator has since removed `workspace: true` from the agent, the repeat is refused and nothing is sent.
  `preparing` is empty when the gateway left session pages unread, because a run's session could be on one of
  them. If a repeat for a folder never gets past preparing, its snapshot may have expired:
  [send the folder again](local-folders.md#the-run).
- `truncated: true` means that runs are left out of `runs`. It can be true with fewer rows than the limit, for
  example when a run's newest task is too large for the controller's reply: that run is left out. With more
  than 1,000 sessions, the newest run may be among those left out, because the controller does not order
  sessions by time.
- An error means that nothing could be listed. There is never a partial list. Call again. The call reads its rows
  one after another and has 20 seconds for all of its reads. If it keeps failing, ask your operator to lower
  [`listRuns`](deployment.md#limits-of-workspace-runs-and-results).

`list_runs` cannot show:

- an invocation whose outcome is unknown. A row has no message ID, so use `find_invocation` with the receipt;
- a run that is still preparing before its Agent exists, one whose Agent is Ready but whose request has not
  been repeated yet, or a second request that waits for the same Agent;
- a session that has no task yet, which is in neither `runs` nor `preparing`;
- a run whose session has expired, about a day after its last activity;
- the runs of another principal. Clients that share one identity, as they all do by default, see one list.

#### What `commit_check` means

When you give a workspace with a `commit`, `prepare_invoke` asks `github.com`, anonymously, whether it serves
the commit under that URL. It does not ask about a [listed private repository](private-repos.md): the receipt
says `unverified`. The same question runs again inside `invoke_agent`, only when the gateway is about
to create the Agent. It is the Git protocol's own fetch request, so it gets the answer a clone would. It sends no
credential and waits 5 seconds.

| Answer | `commit_check` | What happens |
|---|---|---|
| GitHub serves the commit | `verified` | the flow goes on |
| GitHub says the repository is missing or not public, or does not have the commit | none | `workspace_not_found`; nothing is created and no message ID is minted |
| a timeout, a redirect or any other answer | `unverified` | the flow goes on |

The check fails open. It is an early refusal, not a control. Admission bounds what can be created, and the
start deadline below bounds a build that cannot finish. So `unverified` means "could not tell". The run
may still fail later, as `workspace_failed`. A `verified` commit may exist only in a fork. GitHub serves
such a commit under the parent repository's URL, so `verified` means "GitHub serves it under this URL", not
"the repository's own branches contain it". Take the commit from your own checkout.

#### What `ref` means

`ref` lets a caller say "review branch `feat/x`" without looking up a SHA. `prepare_invoke` turns it into a
commit once, and the receipt pins that commit. Nothing after the receipt resolves anything, so the person
approves an exact commit, a repeat after `workspace_preparing` cannot drift to a newer one, and a branch that
moves after the receipt changes nothing. Preparing again after it moved gives another commit and so another
message ID, which a person must approve, as a new SHA does. `invoke_agent` and `find_invocation` take the
receipt's `workspace` and refuse a `ref` (see above). The message ID binding and the per-request Agent's name are
unchanged: they cover the URL and the resolved commit.

- **The call.** One anonymous request to `github.com`, the Git protocol's `ls-refs` command, on the same
  origin and client as the commit check: no proxy, no redirect, no credential, 5 seconds. The reply is read
  to at most 64 KiB. The name you pass is sent to `github.com`, as part of that request.
- **Exact match only.** The request asks for names that start with yours, so the reply may hold longer
  ones (`main-old` for `main`). Only an exact `refs/heads/<ref>` or `refs/tags/<ref>` counts. For an annotated
  tag the commit is the one the tag points to, not the tag object. `HEAD` is the repository's default branch;
  there is no default when `commit` and `ref` are both absent.
- **It fails closed.** Unlike the commit check, there is no "unverified": without an answer there is no
  commit to bind. A timeout, a redirect, `429`, a `5xx`, a malformed, truncated or oversized reply, or an id
  that is not 40 hex is `workspace_unresolved`. A name that prefixes many others (`v1` in a repository with
  hundreds of `v1.x` tags) can make the reply too large; pass the commit instead. Asking again is safe,
  because nothing was created or sent. The filter's log says why there was no answer, in a line with `op`
  `ref_lookup` (see [When a call to the backend fails](#when-a-call-to-the-backend-fails)). The line names no
  repository or ref.
- **A tag that points at a tree or a blob.** The reply does not say what kind of object an id is, and a type
  check would need a second request. A tag whose peeled value (or a lightweight tag's own id) is a tree or a
  blob gives a receipt whose commit is not a commit, and the run ends as `workspace_failed` after up to 5
  minutes by default (`orchestration.runStartMinutes`).
- **Ambiguity is an error.** When a branch and a tag have the same name, git would pick the tag. The gateway
  does not choose: `workspace_ref_ambiguous`, pass the commit you mean.
- **Public repositories only.** For a [listed private repository](private-repos.md) a `ref` is
  `invalid_argument`. For any other repository that GitHub does not serve anonymously the answer is
  `workspace_not_found`. For a listed one, get the commit with your own credential
  (`git ls-remote <url> <branch>`) and pass it as `commit`.

#### The size limit

kagent checks a repository out on the node's disk, which every agent on the node shares, with no size limit.
So before it creates anything the gateway asks `api.github.com`, anonymously, for the list of the commit's
files (`GET /repos/<owner>/<repo>/git/trees/<commit>?recursive=1`), and adds up their sizes, each rounded up
to 4 KiB. A sum above `orchestration.maxRepositoryMiB` is refused. The setting is described in
[`deployment.md`](deployment.md#the-largest-repository-of-a-workspace-run); there is no way to turn the check
off. A [listed private repository](private-repos.md) is the exception: the gateway asks nothing about it, the
limit is not enforced and `size_check` is `not_checked`. For example, the default refuses `kubernetes/kubernetes`
at `v1.30.0`, whose files add up to about
320 MiB. To run on it, set `orchestration.maxRepositoryMiB: 400`.

The same limit applies to a [snapshot of a folder](local-folders.md). The store in the cluster checks it when
the folder is uploaded, and GitHub is not asked.

`prepare_invoke` asks, so a caller learns of a refusal before approving: it is a new run, so it is
refused even when an earlier run's Agent exists, and that run is not touched. `invoke_agent` asks only when it
is about to create the Agent; when the Agent already exists it asks and refuses nothing.

**What a checkout can add.** The owner of a repository controls its `.gitattributes` files, and two settings
there make git write more than the list says:

| Setting | A file can grow | A repository that uses it is refused above |
|---|---|---|
| `ident` (`$Id$`, 4 bytes, becomes 47) | about 12 times | a twelfth of the limit |
| `working-tree-encoding=...` (`UTF-32`) | 4 times | a quarter of the limit |
| both | 48 times | a 48th of the limit |

The gateway multiplies the whole sum by the factor of each setting that any of these files names, whatever
files the line applies to, so it refuses more than a checkout would need.
`working-tree-encoding=UTF-8` counts, although it changes nothing. A line whose first character after any
spaces, tabs and CRs is `#` is a comment, as it is to git, and counts for nothing. The gateway reads the files
only when the list has one and 48 times the sum is over the limit: one path for each distinct file
(`GET https://raw.githubusercontent.com/<owner>/<repo>/<commit>/<path>`), at most 16 requests, within the same
10 seconds as the list. A reply is taken only when it is the listed file, as long and with the listed Git blob
ID. It reads none, and takes both settings as named, when there are more than 16 distinct files or one is over
64 KiB, so such a repository is refused above a 48th of the limit even if it uses neither. A `.gitattributes`
path over 4096 bytes refuses the run (`workspace_size_unknown`), and so does a file that has to be read and
cannot be, whatever the reply, `429` included. Line ending settings (`eol=crlf`) can at most double a file;
they are not counted.

**What a check costs.** One request to `api.github.com`, whatever the repository holds, and up to 16 to
`raw.githubusercontent.com`, which take none of the API's requests. `raw.githubusercontent.com` has a limit of
its own, which GitHub does not publish. While it is reached, a repository that is over a 48th of the size
limit and has a `.gitattributes` is refused.

| Answer to the request for the list | `size_check` | What happens |
|---|---|---|
| a complete list within the limit, also as it could be checked out | `within_limit` | the flow goes on |
| a sum above the limit, as listed or as it could be checked out | none | `workspace_too_large` |
| `403` or `429` with `x-ratelimit-remaining: 0` | `not_checked` | the flow goes on |
| the same, for a commit whose list was cut short before, or of which a `.gitattributes` file could not be read | none | `workspace_size_unknown` |
| `404` or `422` (`422` is a commit that does not exist) | none | `workspace_not_found` |
| anything else: a list GitHub marks as cut short, a reply that is malformed or over 32 MiB, a redirect, another status, no complete reply within 10 seconds | none | `workspace_size_unknown` |

Everything but the request limit on the list refuses, because the owner of a repository can bring it about,
for example with a very large number of files. How soon the request limit is reached depends on how many
commits callers ask about, one request each. A renamed repository answers with a redirect: use its current
name.

The gateway remembers a complete answer (within or over the limit) for up to 256 commits, in
[each replica on its own](deployment.md#calls-at-once-memory-and-replicas). A prepare and its
invoke then cost the requests of one check. Among those 256 it also remembers a commit whose list GitHub marked
as cut short, or of which a `.gitattributes` file could not be read. That never answers by itself: the next
check asks again. But if its request for the list meets the request limit, the run is refused. A later
complete answer replaces it. No other failure of the list (a timeout, a bad status, a malformed reply) is
remembered. GitHub allows 60 anonymous requests an hour to `api.github.com` from one address, counted across
everything that shares the address. Until the hour ends, `size_check` is `not_checked` and a repository of any
size is checked out, unless its commit is remembered in this way. A caller can still use up the 60 by
preparing runs on many commits.

The filter logs one line, in the form of [its other failures](#when-a-call-to-the-backend-fails), for each
check that refuses on size or does not check, with `func` `checkSize`:

| `op` | `class` | Meaning |
|---|---|---|
| `repository_size` | `size_over_limit` | refused as `workspace_too_large` |
| `repository_size` | `size_not_checked` | the request limit: the run goes on unchecked |
| `repository_size` | `list_cut_short` | GitHub marked the list as truncated, and the commit is remembered as such |
| `repository_size` or `gitattributes` | `dns`, `connect`, `transport` or `timeout` | the host name was not resolved (`dns`), there was no connection or TLS handshake (`connect`), or the host did not answer, or not to the end: `api.github.com` for `repository_size`, `raw.githubusercontent.com` for `gitattributes` |
| `repository_size` or `gitattributes` | `status` | another status, in `status`. A `403` or `429` on `repository_size` is also the request limit on a commit whose list was cut short or a file not read before |
| `repository_size` or `gitattributes` | `decode`, `rejected` or `too_large` | a reply that does not read, a file that is not the listed one (its length or its ID), or a list over 32 MiB |

The line names no owner, repository or commit.

What the limit is not: an exact disk quota. Line endings can double a file, Git's own objects and the
snapshot after a turn use more disk than the sum, what an agent writes later is not counted, many runs add up,
and at the request limit the size is not checked.

The check is in the filter image. After an upgrade, `make profile` keeps the older image, which checks no
size; `make orchestration` builds the new one.

#### Waiting, and the start deadline

`invoke_agent` creates the Agent when it is absent. It first proves that the cluster's admission policy
for per-request Agents is enforcing, by a server-side dry run of the same Agent with one forbidden label.
It sends the real request only when that dry run is denied by the policy. Then it polls the Agent once a
second until it is Ready. The wait is about 25 seconds at most, because the gateway keeps 65 seconds of
its 90-second request for the send, which Substrate can hold for up to 60 seconds. If the Agent is not
Ready by then, the call returns `workspace_preparing`.

The deadline is 5 minutes from the Agent's own creation time by default
([`orchestration.runStartMinutes`](deployment.md#limits-of-workspace-runs-and-results)), and is checked when a
caller returns. It applies only to an Agent that has never been Ready, which is an Agent whose
`status.latestSuccessfulRevision` is empty (kagent sets that field when the Agent first becomes Ready, and
keeps it). Such an Agent is removed when a caller returns after the deadline, and the call returns
`workspace_failed`. An Agent that was Ready and then lost that state, for example while kagent rebuilds it, is
not removed on this path: the caller gets `workspace_preparing` again. The sweep below removes it only by age
or under pressure. An Agent whose caller never returns is removed by the sweep.

#### Cleanup

Two things remove what a workspace run leaves behind. Neither can send a message, so neither can start a
run.

- **The gateway's sweep removes per-request Agents.** One loop inside the orchestration filter lists the
  `dd-run-` Agents in `kagent` at start-up and then once a minute, and deletes by three rules. It never
  deletes a release Agent, an Agent younger than 6 minutes or an Agent that is already being deleted. Each
  delete names the Agent's UID as a precondition. The sweep holds only the Kubernetes client for Agents, so
  it can list and delete and nothing else.

  | Rule | Removes | Why |
  |---|---|---|
  | Never Ready | an Agent at least 6 minutes old that has never been Ready (no `latestSuccessfulRevision`) | the build of a missing commit retries without end and books a worker slot. 6 minutes is one more than the start deadline above, so a caller who returns gets `workspace_failed` first |
  | Old | an Agent at least 24 hours old, Ready or not | nothing else would remove an Agent whose caller never came back |
  | Pressure | the oldest Agents, while more than 15 remain, among those at least 6 minutes old | keeps room under the quota (see [Limits](#limits-of-workspace-runs)) |

  The numbers in the table are the defaults. 6 minutes is `orchestration.runStartMinutes` and one more, 24 hours
  is `orchestration.runMaxAgeHours` and 15 is three quarters of `orchestration.maxRuns`, rounded down
  ([the keys](deployment.md#limits-of-workspace-runs-and-results)). The rest of this document uses the defaults.

  The sweep decides from the Agent's creation time and the count, not from use. It cannot tell whether a
  task is running. It does not need to: deleting an Agent does not stop a turn in flight, and the task
  finishes and can be read. What an Agent's removal takes away is the ability to continue that session.
- **kagent removes sessions.** Every session expires 25 hours after its last task event, and a session with a
  task that has not finished never expires. This is `config.sessions.idleTtl` in `install/values/kagent.yaml`,
  one hour longer than the 24 hours a receipt's message ID is valid. kagent keeps its record that a message
  ID already ran in the session, so a session that expired before the ID would let the same ID run a second
  time. The setting is cluster-wide: it applies to the sessions of every agent, the release's own agents
  and `hack/task.sh` runs included, which expired after 7 days before it.

  **Check before you apply this release to an existing cluster.** kagent checks for expired sessions once a
  minute. The first `make install` that carries this setting therefore permanently deletes, within about a
  minute, every session that has been idle for more than 25 hours, the release agents' sessions included.
  Their tasks and results go with them, and nothing restores them. Read and save anything you still need
  first.

After the 25 hours, `get_task` and `list_tasks` answer `not_found`. Results are not kept anywhere else, so
read and save what you need within that time.

What a caller sees:

| The caller does | After the Agent was removed | After the session expired |
|---|---|---|
| `get_task`, `list_tasks` | works | `not_found` |
| `list_sessions` for the agent it named | the run is no longer under `runs` ([Find a run again](#find-a-run-again)) | the run is not listed |
| `list_runs` | the run is listed under its `dd-run-` name, without `workspace` ([List your runs](#list-your-runs)) | the run is not listed |
| continues with `session_id` | `workspace_gone`, nothing sent | `not_found`, nothing sent |
| `find_invocation` with the receipt | returns the task | `outcome_unknown`: the receipt expired an hour before the session, and an expired receipt is never reconciled |
| `cancel_task` | may answer `not_found` while the run goes on ([Stop a run](#stop-a-run)) | `not_found`, nothing sent |
| repeats the same `message_id` without reconciling | the Agent is rebuilt and kagent returns the task it already has, with no new model call (a CI test checks this at the pinned kagent). Reconcile first anyway | cannot happen: the message ID expired an hour before the session |
| calls `prepare_invoke` again | a new run, by a person's choice | a new run, by a person's choice |

A pass can delete an Agent between the moment a call found it Ready and the moment the message reaches the
controller. The send then fails with nothing sent. Reconcile with `find_invocation`, find nothing, and a
person repeats the same call, which rebuilds the Agent.

An operator sees the sweep in the filter's log: one line for each Agent removed, with the Agent's name, the
rule and its age, and one line for each failed list or delete. A quiet pass logs nothing.

```sh
kubectl -n kagent logs deploy/orchestration-filter
```

Turning `orchestration.enabled` off removes the filter, so nothing sweeps after that. Remove the Agents
first, because nothing else removes them. Sessions still expire.

```sh
kubectl -n kagent get agents.api.kagent.dev -o name | grep '/dd-run-' | xargs kubectl -n kagent delete
```

#### Errors

Each result is `isError: true` with `kagent.dev/error-code` set, and fixed text. None of them returns the
cluster's own message.

| Code | When | Was anything sent or created? | What to do |
|---|---|---|---|
| `workspace_preparing` | the Agent was not Ready within the wait. The result's structured content is `{"kind":"preparing","run_agent":...,"message_id":...,"retry_after_seconds":15}` | The Agent exists. Nothing was sent | repeat the identical call with the same `message_id` after `retry_after_seconds`. Do not prepare a new message ID. It repeats for as long as an Agent that was Ready stays not Ready, for example after [the Secret of a listed repository](private-repos.md#rotate-or-revoke) was deleted |
| `workspace_failed` | an Agent that has never been Ready is 5 minutes old by default (`orchestration.runStartMinutes`) when you repeat the call | The Agent was removed. Nothing was sent | a person decides. The commit may not be pushed, the repository may not be public, or the worker pool was full. For a [listed private repository](private-repos.md), the operator's repository credential may also be missing or have expired ([how to see which](private-repos.md#when-a-run-does-not-start)). A repeat creates a new Agent. For a [snapshot of a folder](local-folders.md#the-run), it may have expired, or the cluster's DNS line for the store may be missing (`make cluster-check` says) |
| `workspace_not_found` | GitHub does not serve a repository that is not [listed as private](private-repos.md), or the commit, to an anonymous client, or the repository has no branch or tag with that `ref`. For a [snapshot of a folder](local-folders.md), the gateway holds no snapshot of yours at that URL | Nothing | fix the URL or the ref, or push the commit. For a folder, send it again |
| `workspace_too_large` | the files of the commit add up to more than [the size limit](#the-size-limit), or could once checked out because of the repository's `.gitattributes`. The text names the limit | Nothing was created or sent | run on a smaller repository, or ask the operator about `orchestration.maxRepositoryMiB` |
| `workspace_size_unknown` | `api.github.com` gave no complete list of the commit's files, or `raw.githubusercontent.com` did not give a `.gitattributes` file that had to be read, so [the size](#the-size-limit) could not be checked | Nothing was created or sent | a person decides whether to try again. A very large repository always ends this way or as `workspace_too_large` |
| `workspace_ref_ambiguous` | the `ref` is both a branch and a tag | Nothing was created or sent, and no `message_id` was minted | pass the commit you mean as `commit` |
| `workspace_unresolved` | GitHub gave no answer the gateway can trust when asked which commit the `ref` is (a timeout, a redirect, a rate limit or error status, a reply that is malformed, cut short or over 64 KiB). For a [snapshot of a folder](local-folders.md), the store did not answer whether it holds it | Nothing was created or sent, and no `message_id` was minted | asking again is safe. A person decides whether to try again, or to pass the commit as `commit` |
| `workspace_gone` | you continue a session whose per-request Agent no longer exists | Nothing was sent | read the results with `list_tasks` and `get_task`, which work until the session expires 25 hours after its last activity. Start a new run with `prepare_invoke` and a workspace |
| `invalid_argument` | a workspace with a key other than `url`, `commit` and (in `prepare_invoke` only) `ref`, both a `commit` and a `ref` or neither, a `ref` for a [listed private repository](private-repos.md), a URL, commit or ref that fails the rules, a workspace with `session_id`, a workspace on a call without `return_immediately`, (in `prepare_invoke` and `invoke_agent`) an `effort` without a named agent and a workspace, or with `session_id`, or one the agent does not list, a workspace, agent or `effort` that differs from the receipt on `invoke_agent`, or a model or provider that changed since prepare, or an agent that became a [build agent](build-agent.md#earlier-runs-after-a-switch) or stopped being one since then. For `prepare_invoke` with no agent: no decision model, or a request over 16384 bytes. For a [snapshot of a folder](local-folders.md), also a `ref`, or a `commit` that is not the last segment of its URL | Nothing | fix the call |
| `routing_undecided` | `prepare_invoke` named no agent and the decision model did not choose one with confidence of 0.7 or more by default, `orchestration.routingConfidence` (see [routing](#let-the-gateway-choose-the-agent-routing-in-prepare_invoke)). With or without a workspace | No agent got the message, nothing was created and no `message_id` was minted. The decision model was asked, so its provider may have the message | name the agent from the candidates in the error text, or rephrase the request |
| `permission_denied` | the agent takes no workspace, a `dd-run-` name as `agent`, or the cluster refused the create. For a [build agent](build-agent.md#errors): no `workspace`, an uploaded folder or a listed private repository | Nothing by this call | if an earlier call with the same `message_id` ended without a clear answer, run `find_invocation` first; otherwise use an eligible agent, or ask the operator |
| `permission_denied` | you continue a session of a run on a private repository that the operator no longer lists, or whose [entry](private-repos.md#rotate-or-revoke) changed | Nothing was sent | read the results with `list_tasks` and `get_task`, which work until the session expires, about a day after its last activity. Ask the operator |
| `permission_denied` | you continue a session of a repository or folder run whose agent the gateway no longer offers, or whose agent has since [become a build agent or stopped being one](build-agent.md#earlier-runs-after-a-switch) | Nothing was sent | read the results with `list_tasks` and `get_task`, which work until the session expires, about a day after its last activity. Ask the operator |
| `internal` | you continue a session of a repository or folder run whose per-request Agent is no longer as the gateway made it for you | Nothing was sent | read the results with `list_tasks` and `get_task`, which work until the session expires, about a day after its last activity. Tell the operator |
| `resource_exhausted` | the Agent quota is full | Nothing was created or sent | see [Limits](#limits-of-workspace-runs) |
| `failed_precondition` | the admission policy was not enforcing | Nothing was created | tell the operator |
| `internal` | an Agent exists under that name with a different spec, for example after the operator changed [the Secret of a listed repository](private-repos.md#rotate-or-revoke), or listed a repository that was public | Nothing was sent | tell the operator. The gateway does not reuse it |
| `outcome_unknown` | as for every asynchronous call | unknown | `find_invocation`, then stop |

Repeating a call after `workspace_preparing` or `workspace_failed` is not a resubmit. The gateway reached no
send in that call, and the repeat uses the same message ID and the same bytes. It is a new `invoke_agent`
call, so it is subject to per-call approval, and a person approves each one. The gateway never resends,
never retries a create in the background and never mints a message ID outside `prepare_invoke`. See
[`resilience.md`](resilience.md#workspace-runs).

Continuing a per-request session (`session_id` in `prepare_invoke` or `invoke_agent`) first checks that the
Agent still exists, and answers `workspace_gone` if it does not. An Agent that is being deleted counts as
gone for a continuation. A filter with no Kubernetes client treats every such session as gone. An Agent that is
not exactly what the gateway wrote for you answers `internal`: its spec was changed, or its name no longer follows
from your identity, the gateway's public hostname, the agent it runs, the repository and the commit. For a run on a
private repository, the operator must also still list it with the same Secret name, or the answer is
`permission_denied`. The gateway must also still offer the run's agent, or the answer is `permission_denied`. It can
be the answer too when the agent has since
[become a build agent or stopped being one](build-agent.md#earlier-runs-after-a-switch). Reads (`list_tasks`,
`get_task`) keep working after each of these refusals, until the session expires.

#### What leaves the cluster

- The filter's pod makes three kinds of call, to `github.com`, `api.github.com` and
  `raw.githubusercontent.com`, its only calls out of the cluster. The commit check sends the owner, the
  repository name and the commit SHA to `github.com`. It runs when `prepare_invoke` is given a `commit`, and in
  `invoke_agent` before the gateway creates the Agent. When `prepare_invoke` is given a `ref`, it makes another
  call in place of the commit check: it sends the owner, the repository name and the ref (a branch or tag name,
  or `HEAD`), once, to learn which commit the ref names. [The size check](#the-size-limit) sends the owner, the
  repository name and the commit SHA to `api.github.com`, and to `raw.githubusercontent.com` the same three
  with the path of each `.gitattributes` file it reads. No call sends a credential or uses a proxy. For a
  [listed private repository](private-repos.md) the filter makes none of these calls.
- For a [snapshot of a folder](local-folders.md) the filter makes none of these calls: it asks the store
  inside the cluster, and kagent clones from that store. What the agent reads still goes to its model provider.
- kagent clones the repository from `github.com` when it prepares the Agent. For a listed private repository
  the Substrate egress gateway puts the operator's token on those requests. Its log records the owner and name
  of each cloned repository.
- The task text that `suggest_agent` sends to the decision model's provider is unchanged. Neither the URL nor
  the commit goes to the decision model, and a `prepare_invoke` that routes sends the decision model only its
  `message` (see [routing](#let-the-gateway-choose-the-agent-routing-in-prepare_invoke)).

#### Limits of workspace runs

- **`github.com` or your own upload.** Another host and an `ssh` URL are refused; the one exception is a
  [snapshot of a folder](local-folders.md). A private repository that is not [listed](private-repos.md) ends
  in `workspace_not_found`.
- **The size limit is not a disk quota.** See [The size limit](#the-size-limit).
- **The Agent quota is one shared count.** The quota is the number of Agents the release declares, plus 4
  (one for the subscription probe, three for Agents applied by hand), plus twenty for per-request Agents by
  default (`orchestration.maxRuns`).
  No part of it is reserved, so per-request Agents can fill the 4 other slots too, until the sweep trims them
  to fifteen by default. A create beyond the quota answers
  `resource_exhausted`: nothing was created or sent. It happens when the Agents that fill the quota
  are all younger than 6 minutes (by default), which the sweep never removes, or between two passes of the
  sweep. Try again later with the same `message_id`.
- **Under pressure an older run can lose its conversation.** When more than fifteen Agents remain (the
  default, from `orchestration.maxRuns`), the sweep
  removes the oldest ones that are at least 6 minutes old, so a continuation of such a run answers
  `workspace_gone`. Its results stay readable. Start a new run for more.
- **Sessions are cleaned cluster-wide.** The 25-hour expiry applies to every agent's sessions, not only to
  per-request ones. A conversation you meant to pick up after a day away is gone.
- **Agents left when orchestration is turned off.** See [Cleanup](#cleanup).
- **All clients share one identity.** Every client uses `kagent/drydock-orchestrator`, so they share
  per-request Agents and can read each other's sessions. "Only the creating caller" means "only that
  identity" until each client has its own. The quota and the sweep's count are shared the same way: there
  is no cap for one caller. Someone who scripts creates can refill the quota as fast as the sweep drains
  it, and others wait while that lasts. A cap for each caller waits for per-caller identity.
- **Any allowed subject can evict another caller's run.** This holds for every subject in
  `orchestration.allowedSubjects`, not only the shared identity. A subject can deliberately create enough
  per-request Agents to push the count over the sweep's limit (15 by default), and the sweep then removes the
  oldest Agents that are at least 6 minutes old, which can be another caller's. That run's task still finishes
  and its results stay readable, but continuing it answers `workspace_gone`. A cap for each caller waits for
  per-caller identity.
- **A forked commit** is served under the parent's URL (see above).
- **URL case is not folded** (see above).
- **No approval-free readiness probe.** Each repeat after `workspace_preparing` asks a person again.
- **A model or provider switch** invalidates receipts made before it, and their reconciliation answers
  `outcome_unknown`. A switch of the agent to or from [building](build-agent.md#earlier-runs-after-a-switch)
  invalidates them too, and their reconciliation may answer `outcome_unknown`.
- **A synchronous `invoke_agent`, a call with `session_id` and A2A take no workspace.** To continue a run's
  session, pass its `session_id` alone. `make task` and `hack/task.sh` run without a workspace.

### Ask a decision model which agent fits (`suggest_agent`)

`suggest_agent` is an optional tool. It is advisory and read-only. The filter lists it only when the chart
sets `orchestration.decisionModel`. The `mock` profile sets it. No other profile does: under `openrouter`,
`anthropic`, `bedrock`, `anthropic,openrouter` or `bedrock,openrouter`, it is set only when your deployment
file declares a decision model and names it there, as `examples/openrouter-deployment.yaml` does (see
[`deployment.md`](deployment.md)). The value gives the filter `DRYDOCK_DECISIONS_MODEL` and
`DRYDOCK_DECISIONS_URL`. Without it, the tool is not listed and the filter offers nine tools. Set both
variables or neither. The filter refuses to start otherwise. It also refuses a URL that is not
`http://<service>.<namespace>.svc.cluster.local:8081/v1/decisions`.

Call it with `task`, the text of what you want done (1 to 16384 bytes). The filter takes the agents it
admits, which are the same ones `list_agents` returns, and asks the decision model to pick one. The result
is structured content and text:

```json
{"advisory":true,"source":"decision-model","model":"jev-1-14","suggested":"review","confidence":0.8,
 "agents":[{"name":"review","probability":0.7},{"name":"sample","probability":0.2}]}
```

- `agents` lists the admitted agents that the model gave a probability for, highest first. It is absent
  when the model gave none. The filter drops a probability for a name that is not an admitted agent.
- With exactly one admitted agent, the result is that agent with probability 1 and
  `"source":"only-allowed-agent"`. No model is called.
- The tool returns an error in these cases: no agent is admitted, the model declines to choose, the model
  chooses an agent that is not admitted, or the model call fails. A call fails on an HTTP status other
  than 200, a reply that is not valid JSON or is over 64 KiB, or no answer within 20 seconds. The filter
  does not retry a failed call.
- The filter offers each agent to the model with its description when it has one, and otherwise under its
  name. The descriptions come from the chart's `agents.<n>.description` for the admitted agents that the
  chart declares. The chart passes them to the filter as `DRYDOCK_AGENT_DESCRIPTIONS`, a JSON object of
  agent name to description. The filter refuses to start if that variable is not valid JSON, names an
  agent that is not admitted, has more than 31 entries, or holds a description that is not 1 to 256
  characters of UTF-8 without control characters. The filter never sends a description for an agent that
  is not admitted. The variable is optional and does not depend on the decision model.

The tool never prepares or invokes anything. The suggestion is advice. To act on it, the client still
calls `prepare_invoke` and `invoke_agent`, and `invoke_agent` stays subject to per-call approval (see
below).

The task text leaves the filter. It goes to the in-cluster inference gateway on port 8081, and from there
to the decision model's provider. That is OpenRouter when your deployment file declares the decision model on
the `openrouter` provider, as the example does, and the mock for the `mock` profile. The filter sends no `Authorization` header on that call and never forwards your bearer.
The gateway adds the OpenRouter key. The chart admits only the filter to port 8081, and sandboxes cannot
reach decision models.

### Let the gateway choose the agent (routing in `prepare_invoke`)

A caller who does not know the agent names can leave `agent` out of `prepare_invoke` (with no `session_id`,
and with or without a `workspace`). The gateway then picks the agent, and the receipt says which and why.
Nothing else changes: `prepare_invoke` stays read-only for the cluster (it creates and sends nothing, but a
routed call does make one decision-model request, which spends credits at the provider), there is no new tool, and a call that names an agent
behaves exactly as before and never asks a model. This works only while the filter lists `suggest_agent`, that
is, while the chart sets `orchestration.decisionModel`. Without a decision model, a call with no agent is
`invalid_argument`.

Example, in Claude Code: "perform a security review of repo xyz" can be sent as

```json
{"message":"perform a security review of repo xyz"}
```

and the receipt carries the chosen `agent` and a `routing` object, beside the usual fields. The values here
are made up:

```json
{"message_id":"ddm-1766200000-<32 hex>-<16 hex>","agent":{"namespace":"kagent","name":"security-review"},
 "session_mode":"fresh",
 "routing":{"source":"decision-model","model":"jev-1-14","confidence":0.8,
            "candidates":[{"name":"security-review","probability":0.8},{"name":"review","probability":0.15},{"name":"sample"}]}}
```

- **Candidates.** The agents the caller may invoke: the admitted agents, the same ones `list_agents` returns.
  With a `workspace`, only those that take one (see [What can take a workspace](#what-can-take-a-workspace)).
  A [build agent](build-agent.md) is a candidate only for a public `github.com` repository: not without a
  `workspace`, and not for an uploaded folder or a listed private repository.
  `candidates` in the receipt lists all of them. A `probability` is present when the model gave one, and
  those come first, highest first.
- **One candidate** is chosen without a model call: `"source":"only-candidate"`, `"confidence":1`, no
  `model` and no `probability`.
- **The threshold.** The gateway picks only when the model's confidence is 0.7 or more by default
  ([`orchestration.routingConfidence`](deployment.md#limits-of-workspace-runs-and-results), 0.1 to 1). A reply
  with no confidence does not pick.
- **What is asked.** The decision model sees the `message` and each candidate's name or description, the same
  as for `suggest_agent`, and nothing else: never the `workspace`, the repository or the commit. A
  `message` over 16384 bytes is `invalid_argument`, and the gateway asks for an explicit `agent`. The
  message leaves the cluster for the decision model's provider, as it does for `suggest_agent`. A bad
  `workspace` is refused before any model call.
- **Otherwise `routing_undecided`.** The confidence is below the threshold, the model declines or answers with
  something the gateway cannot read, the call fails or takes over 20 seconds, or the model names an agent
  that is not a candidate. The result is an error with the code `routing_undecided`, a fixed text that names
  the candidates, nothing the model or the network said, and no `message_id`. No agent got the message, and the
  gateway does not retry. Name one of the candidates in `agent` and call `prepare_invoke` again.
- **What the approval covers.** `invoke_agent` takes the `agent` the receipt names, copied as with any
  receipt. The message ID binds that agent and the message (and the workspace, model and provider, when there
  is a workspace), so a different `agent` is `invalid_argument` and sends nothing. `routing` is for the person
  who approves, to see what was chosen and why. It is not an input of `invoke_agent` or `find_invocation`,
  and nothing can swap it between the two calls. A person still approves every `invoke_agent`, as in the next
  section.
- **The threshold is not calibrated yet.** The default 0.7 is a starting value. The mock answers 0.8 for the
  agent a request names. How a live decision model's confidence behaves is a manual check, not yet recorded
  here.

### General-purpose agents (fast and deep)

drydock ships two opt-in general-purpose agents as persona overlays, like `security-review`. Each is an
ordinary agent on one OpenRouter model, which your deployment file must declare (the maintainers' example,
`examples/openrouter-deployment.yaml`, declares both):

| Agent | Overlay | Model and level | Description the decision model sees |
|---|---|---|---|
| `general-fast` | `charts/drydock/personas/general-fast.yaml` | `deepseek-v4-1-flash` at `xhigh` | the smaller model, for quick everyday tasks |
| `general-deep` | `charts/drydock/personas/general-deep.yaml` | `deepseek-v4-pro` at `xhigh` | the larger, stronger model, for hard problems that need careful multi-step reasoning |

Install them the way [`security-review.md`](security-review.md#install-the-agents) installs `security-review`:
apply the `openrouter` profile (or `anthropic,openrouter`) with your deployment file and the overlays.
`make profile` applies exactly the files of its run, so list them in `DRYDOCK_VALUES` every time, before your
deployment file, which can then rebind them, for example
`DRYDOCK_VALUES=$PWD/charts/drydock/personas/general-fast.yaml:$PWD/charts/drydock/personas/general-deep.yaml:$HOME/.config/drydock/deployment.yaml`.
A run that does not list them removes them, so switching to `anthropic` or `mock` needs no extra step; a run that
lists them without a file that declares their models is refused before anything changes.

There is no list to edit. With the gateway on, a run that installs them makes both callable
([Admit it](deployment.md#admit-it)), and the decision model is told of their descriptions.

The prompts say the agent has no shell and cannot run commands or browse. With a repository `workspace`, it may
read the files there with its file tools (see [What can take a workspace](#what-can-take-a-workspace));
otherwise its workspace is empty and it works from the message alone. Both prompts treat the files in the
workspace and any content in the message beyond the task as untrusted evidence, as the other personas do.

A caller then does one of these:

- **Names the agent.** Pass `general-fast` or `general-deep` as `agent`, as for any agent.
- **Names none.** Call `prepare_invoke` with no `agent`: the gateway routes among the agents that take the request by their
  descriptions and picks only at confidence 0.7 or more by default, `orchestration.routingConfidence` (see
  [routing](#let-the-gateway-choose-the-agent-routing-in-prepare_invoke)). Or call `suggest_agent` (see
  [above](#ask-a-decision-model-which-agent-fits-suggest_agent)) with the task and name the agent it suggests
  in `prepare_invoke`. Either needs a decision model: the `mock` profile declares one, and so can your
  deployment file.

A caller cannot choose a model. No request field carries one: it is part of the agent the operator declared.
The level is too, except that for a repository run a caller may choose one the operator listed for that agent
([Choose the reasoning effort](#choose-the-reasoning-effort)): `general-deep` lists `high` and `max`, and
`general-fast` lists none. A caller can reach only the agents the operator declared, and any that
`orchestration.allowedAgents` names, so an undeclared model is not reachable by any name.

**Declare your own variants.** An operator adds more of these with values alone: one overlay-shaped agent per
variant. Each names a model and, if it wants one, a level
([An agent's level](openrouter.md#an-agents-level)), so two levels of one model need no second model key.

```yaml
models:
  glm-5-3-flash: {provider: openrouter}
agents:
  quick: {description: ..., harness: kagent, models: [{use: glm-5-3-flash, reasoningEffort: low}], prompt: {text: ...}}
  careful: {description: ..., harness: kagent, models: [{use: glm-5-3-flash, reasoningEffort: high}], prompt: {text: ...}}
```

On `bedrock`, one case needs care: a level on Opus 5.6 that you declare under a model key other than
`claude-opus-5-6`. The chart then recognizes the model by its ID, which must contain `claude-opus-5-6`. For an ID
that hides the name (an application inference profile ARN) the gateway would send a token budget, which the model
refuses. Under the key `claude-opus-5-6`, which the shipped personas use, any ID works. Write a description that
says what the variant is for, in 1 to 256 characters, because the decision model routes on it. The schema refuses `dd-run-` names and
the chart refuses `subscription-probe`; do not reuse the name of a shipped persona. Declaring an agent makes it
callable, so each declaration is an operator decision.

**Not verified live.** CI renders these agents and checks their objects. It sends no request to a live model.
How the two models answer, how a live decision model chooses between the two descriptions, and whether the
reasoning level changes a model's output (the [2026-12-20 check](openrouter.md#live-check-2026-12-20) found no
measurable effect for the DeepSeek models) are manual checks, so the two agents differ by model, not by a
proven effect of a level.

### Require approval for invocation

An invocation can spend provider credits or Claude subscription quota. `find_invocation` and `list_runs` are
read-only and spend nothing, and so is `prepare_invoke` when the call names an agent or a `session_id`. A
`prepare_invoke` with no agent (see [routing](#let-the-gateway-choose-the-agent-routing-in-prepare_invoke)) is read-only for the
cluster, but it makes one decision-model request, which sends the `message` to the decision model's provider
(OpenRouter under the `openrouter` profile) and spends credits there, as `suggest_agent` does. A client that
auto-approves `prepare_invoke` therefore lets that request happen without a person. If that matters, keep
`prepare_invoke` under approval too, or name the agent yourself. `invoke_agent` must stay subject to per-call approval.
That includes the case where the cluster switches from the mock profile to a live provider. Remove any
existing auto-approval rule for `mcp__drydock__invoke_agent` or for the entire `drydock` server.

`make orchestrator-config` and `make orchestrator` (`hack/orchestrator.sh print-config`) print the MCP
registration. They also print the Claude Code `ask` rule comment and the Codex `approval_mode = "prompt"`
block.

In Claude Code, add an `ask` rule to `.claude/settings.json` and use an interactive permission mode.

```json
{
  "permissions": {
    "ask": ["mcp__drydock__invoke_agent"]
  }
}
```

In Codex, the block that `make orchestrator-config` and `hack/orchestrator.sh print-config` generate
already includes this table. Add the table by hand only when you update an older `~/.codex/config.toml`
entry that lacks it. Pasting it twice produces an invalid duplicate TOML table.

```toml
[mcp_servers.drydock.tools.invoke_agent]
approval_mode = "prompt"
```

[`cancel_task`](#stop-a-run) spends nothing and starts nothing, but the gateway marks it destructive: a wrong
stop loses the work so far. drydock sets no approval rule for stopping a run. Your client's own settings decide,
and the printed registration covers `invoke_agent` only. To be asked before each stop, add the tool by hand.

In Claude Code, add it to the same `ask` rule:

```json
{
  "permissions": {
    "ask": ["mcp__drydock__invoke_agent", "mcp__drydock__cancel_task"]
  }
}
```

In Codex, add this table once. A second copy makes the TOML invalid.

```toml
[mcp_servers.drydock.tools.cancel_task]
approval_mode = "prompt"
```

## Send an A2A task

Send a task to the default `sample` agent, or name another agent that the gateway admits. With no
`DRYDOCK_GATEWAY_URL`, the task goes to the local gateway through a port-forward of its own. With
`DRYDOCK_GATEWAY_URL` set, it goes to that origin.

```sh
make task TASK="Say hello"
hack/task.sh --agent sample "Say hello"
```

The task command sends one request, then reads the task until it finishes. `KAGENT_TASK_TIMEOUT` sets
the overall wait in seconds. The default is 600. A run can end without a result while it may still be
active. Then the runner prints a resume hint as its last line. To pick the run up, run `hack/task.sh`
again with `--message-id` and the ID from that hint, and with the same agent and task text. Reusing
`--message-id` can start and bill a second run if the earlier send stalled past kagent's 2-minute setup
window (see [`resilience.md`](resilience.md)). Or use the reported task ID to look the task up through
MCP `get_task`. The MCP helper presents the same `drydock-orchestrator` identity.
