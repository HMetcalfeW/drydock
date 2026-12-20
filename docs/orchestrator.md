# Driving drydock through the orchestration gateway

Claude Code, Codex, Bellhop, the task CLI and the [PR review CLI](pr-review.md) all use one HTTPS origin
that the operator approves. The gateway serves MCP at `/mcp` and A2A at `/agents/kagent/<agent>`. It keeps
the authenticated caller's identity, so a caller can create a task through one protocol and read it
through the other.

## Configure the gateway and caller

`make up` installs a private gateway on the local kind cluster (`make orchestration`,
`hack/local-gateway.sh`). The install builds the filter image. It keeps a TLS Secret whose `localhost`
certificate is signed by a local CA. It turns on the chart's orchestration values for the `drydock-orchestrator`
caller and for these agents: `sample`, `review`, `triage`, `security-review`, `security-verify` and the
e2e suite's two. The gateway's Service stays a ClusterIP.

With no `DRYDOCK_GATEWAY_URL`, `make task` and `make e2e` forward a loopback port to the gateway for the
run. They trust the CA from its Secret. You export nothing. `make orchestrator` serves the gateway to
Claude Code and Codex (see [Register MCP](#register-mcp)). [`security-review.md`](security-review.md)
describes the two security agents.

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
never read `SSL_CERT_FILE` or `CURL_CA_BUNDLE`.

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

If you already have a Claude Code or Codex setup, remove the old `drydock` MCP registration. Then apply
the new registration in the same scope. `make orchestrator-token` and an exported
`DRYDOCK_GATEWAY_TOKEN` no longer exist. `make` removes that variable from every recipe.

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

Rerun the registration when the origin changes. The gateway publishes seven MCP tools: `list_agents`,
`prepare_invoke`, `invoke_agent`, `find_invocation`, `list_sessions`, `list_tasks` and `get_task`. When the cluster has a decision model, it adds an eighth tool,
`suggest_agent`. See
[Ask a decision model which agent fits](#ask-a-decision-model-which-agent-fits-suggest_agent).
In `invoke_agent`, `agent` is an object such as `{"namespace":"kagent","name":"sample"}`, and `message` holds
your request.

### Asynchronous MCP invocation (`prepare_invoke`, `invoke_agent` and `find_invocation`)

To start an agent run asynchronously over MCP, without holding an HTTP request open for the whole
generation, follow these steps.

1. Call the read-only `prepare_invoke` tool. Pass the exact `message` text and either `agent` (for a
   fresh run) or `session_id` (to continue your own existing session). The gateway validates the target
   locally. For a `session_id`, it resolves the session's canonical agent through the read-only
   `get_session` and sends nothing. It returns a preparation receipt. The receipt contains `message_id`,
   `origin`, `principal_fingerprint`, `agent`, `session_mode` (`"fresh"` or `"continue"`), `session_id`
   (for continuations), `content_sha256` and `expires_at`. Save this receipt before you dispatch.
2. Call `invoke_agent` with `return_immediately: true`, the returned `message_id`, the same target
   (`agent` or `session_id`) and the exact raw `message` text. If the gateway accepts the call,
   `invoke_agent` returns one of two things. It returns a task reference (`kind: "task"`, `session_id`,
   `context_id`, `task_id`, `message_id`, `state`). Or it returns a direct agent reply (`kind: "message"`,
   `message_id`, `message`).
3. When `invoke_agent` returns `kind: "task"`, poll `get_task` with `session_id` and `task_id` until
   the task reaches a terminal state.
4. If `invoke_agent` ends ambiguously, call the read-only `find_invocation` tool. An ambiguous end is a
   dropped reply, a transport error, an HTTP 502 or 504 timeout, or `outcome_unknown`. Copy the saved
   receipt fields verbatim into the call: `message_id`, `agent`, `session_id`,
   `expected_principal_fingerprint` and `expected_content_sha256`. `session_id` is optional. Pass it for
   continuations only, and omit it for fresh invocations. Copy `expected_principal_fingerprint` from the
   receipt's `principal_fingerprint`. Copy `expected_content_sha256` from the receipt's `content_sha256`.
   Bounded reconciliation may prove one unique matching user submission. Then `find_invocation` returns
   the task handle (`kind: "task"`, `session_id`, `context_id`, `task_id`, `message_id`, `state`). It
   returns the handle even for tasks in a terminal failure state. You can inspect the task with
   `get_task` without dispatching or spending anything.

Key constraints and recovery rules:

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
  A repeat of a message ID whose first send is still being set up gets the same refusal. The gateway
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

### Ask a decision model which agent fits (`suggest_agent`)

`suggest_agent` is an optional tool. It is advisory and read-only. The filter lists it only when the chart
sets `orchestration.decisionModel`. Any selection that includes `mock` or `openrouter` sets it. That
covers `anthropic,openrouter` and `bedrock,openrouter` too. `anthropic` and `bedrock` alone do not. The
value gives the filter `DRYDOCK_DECISIONS_MODEL` and `DRYDOCK_DECISIONS_URL`. Without it, the tool is not
listed and the filter offers seven tools. Set both variables or neither. The filter refuses to start
otherwise. It also refuses a URL that is not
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
to the decision model's provider. That is OpenRouter for the `openrouter` profile and the mock for the
`mock` profile. The filter sends no `Authorization` header on that call and never forwards your bearer.
The gateway adds the OpenRouter key. The chart admits only the filter to port 8081, and sandboxes cannot
reach decision models.

### Require approval for invocation

An invocation can spend provider credits or Claude subscription quota. `prepare_invoke` and
`find_invocation` are read-only and spend nothing. `invoke_agent` must stay subject to per-call approval.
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
