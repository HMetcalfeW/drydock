# Driving drydock through the orchestration gateway

Claude Code, Codex, Bellhop, the task CLI and the [PR review CLI](pr-review.md) use one operator-approved
HTTPS origin. The gateway serves MCP at `/mcp` and A2A at `/agents/kagent/<agent>`. It preserves the
authenticated caller's identity, so a task created through one protocol can be read by the same caller
through the other.

## Configure the gateway and caller

`make up` installs a private gateway on the local kind cluster (`make orchestration`,
`hack/local-gateway.sh`). It builds the filter image, keeps a TLS Secret whose certificate for
`localhost` is signed by a local CA, and turns on the chart's orchestration values for the
`drydock-orchestrator` caller and the agents `sample`, `review`, `triage`, `security-review`,
`security-verify` and the e2e suite's two. Its Service stays a ClusterIP. With no
`DRYDOCK_GATEWAY_URL`, `make task` and `make e2e` forward a loopback port to it for the run and trust
the CA from its Secret; there is nothing to export. `make orchestrator` serves it to Claude Code and
Codex (see [Register MCP](#register-mcp)). The two security agents are described in
[`security-review.md`](security-review.md).

The clients mint their tokens against the local kind cluster only. A remote gateway checks tokens with
its own cluster's TokenReview, so it needs a minting path of its own, which is not built yet.

To use a deployed orchestration gateway instead, it needs a certificate valid for its hostname. The Helm chart's
opt-in private gateway and its required settings are described in
[Architecture](architecture.md#private-orchestration-for-kind). The gateway's filter checks each
bearer with a Kubernetes TokenReview for the audience `kagent-invocation`. The local clients present
the identity `system:serviceaccount:kagent:drydock-orchestrator`, so it must be in the gateway's
`orchestration.allowedSubjects`. Add the gateway hostname to `NO_PROXY` and `no_proxy` in the shell
that starts your harness. The gateway should serve both paths directly.

Set `DRYDOCK_GATEWAY_URL` to the bare HTTPS origin, with an optional port. When the gateway's
certificate is not trusted by the system, set `DRYDOCK_GATEWAY_CA` to the absolute path of the PEM file
that signs it. The clients pass it as an explicit trust anchor (`curl --cacert`, or the Go client's
root pool). They never read `SSL_CERT_FILE` or `CURL_CA_BUNDLE`.

```sh
export DRYDOCK_GATEWAY_URL='https://gateway.example.org'
export DRYDOCK_GATEWAY_CA="$PWD/gateway-ca.pem"   # only for a private CA
```

You do not export a token. Every client mints its own short-lived token per call. It runs
`kubectl create token drydock-orchestrator --audience kagent-invocation` through the verified
`.bin/kubectl` and a kubeconfig rebuilt from `kind get kubeconfig` (the secret-path rules in
[AGENTS.md](../AGENTS.md)). The clients:

- `hack/orchestrator.sh header` mints a 10 minute token.
- `hack/task.sh` mints one token for the task's deadline.
- `hack/pr-review.sh` mints a 10 minute token per command.

The token goes to curl in a config on stdin, to the review client on stdin, or to the harness on
stdout. It never appears in an environment variable, an argument list, a file or a log line.

For an existing Claude Code or Codex setup, remove the old `drydock` MCP registration and apply the new
registration in the same scope. `make orchestrator-token` and an exported `DRYDOCK_GATEWAY_TOKEN` are
gone. `make` removes that variable from every recipe.

## Register MCP

For the local gateway:

```sh
make orchestrator
```

It writes the gateway's CA to `.kube/orchestration-ca.pem`, prints the registration for
`https://localhost:18443/mcp` and forwards that port to the gateway until you press Ctrl-C. Keep it running
while a harness is connected. Start Claude Code with `NODE_EXTRA_CA_CERTS` and the Codex CLI with
`CODEX_CA_CERTIFICATE` set to that file, as the printed lines show. The Codex app reads neither variable.
A harness trusts that CA for every connection it makes, so the CA can sign certificates for `localhost`
and `127.0.0.1` only (a critical name constraint) and no other CA. The clients refuse any other CA in the
Secret, and `make orchestrator` then removes the file; `make orchestration` reissues the certificate.

For a deployed gateway, with `DRYDOCK_GATEWAY_URL` set:

```sh
make orchestrator-config
```

It prints the registration only. Run the line for your harness in the directory where you use it. Both
registrations point at the gateway's `/mcp` endpoint and run `hack/orchestrator.sh header` from this
checkout on every connection, so no credential is stored.

- **Claude Code** runs the header helper after you trust the project directory. Use `/mcp` to
  reconnect, which mints a fresh token. When Claude Code runs the helper it also passes the server's URL.
  The helper refuses to mint when that URL is not an HTTPS gateway's `/mcp` endpoint. It also refuses
  when the URL differs from `DRYDOCK_GATEWAY_URL`, if that variable is set. Keep the checkout at the path
  used in the registration.
  [Claude Code MCP documentation](https://code.claude.com/docs/en/mcp#use-dynamic-headers-for-custom-authentication)
- **Codex** reads the printed `[mcp_servers.drydock]` block in `~/.codex/config.toml`. Its
  `http_headers_helper` runs the same helper. If the checkout path holds a character Codex may split a
  command on, the block is replaced by a comment; move the checkout.
  [Codex MCP documentation](https://learn.chatgpt.com/docs/extend/mcp?surface=cli)
- **Bellhop** uses the same origin's `/mcp` endpoint. The operator configures the deployed registration
  and the identity Bellhop presents. Acting on an operator's existing tasks requires a credential mapped
  to that operator's identity.

Rerun the registration when the origin changes. The gateway publishes seven MCP tools: `list_agents`,
`prepare_invoke`, `invoke_agent`, `find_invocation`, `list_sessions`, `list_tasks` and `get_task`, plus an eighth, `suggest_agent`, when the cluster has a decision model (see
[Ask a decision model which agent fits](#ask-a-decision-model-which-agent-fits-suggest_agent)). For
`invoke_agent`, the agent is an object such as `{"namespace":"kagent","name":"sample"}` and `message`
contains your request.

### Asynchronous MCP invocation (`prepare_invoke`, `invoke_agent` and `find_invocation`)

To start an agent run asynchronously over MCP without holding an HTTP request open for the whole
generation:

1. Call the read-only `prepare_invoke` tool with either `agent` (for a fresh run) or `session_id`
   (to continue your own existing session) and the exact `message` text. The gateway validates the
   target locally (or resolves the session's canonical agent via read-only `get_session` without
   sending anything) and returns a preparation receipt containing `message_id`, `origin`,
   `principal_fingerprint`, `agent`, `session_mode` (`"fresh"` or `"continue"`), `session_id` (for
   continuations), `content_sha256` and `expires_at`. Save this receipt before dispatching.
2. Call `invoke_agent` with `return_immediately: true`, the returned `message_id`, the same target
   (`agent` or `session_id`) and the exact raw `message` text. When accepted, `invoke_agent` returns
   either a task reference (`kind: "task"`, `session_id`, `context_id`, `task_id`, `message_id`,
   `state`) or a direct agent reply (`kind: "message"`, `message_id`, `message`).
3. When `invoke_agent` returns `kind: "task"`, poll `get_task` with `session_id` and `task_id` until
   the task reaches a terminal state.
4. If `invoke_agent` ends ambiguously (a dropped reply, transport error, HTTP 502/504 timeout or
   `outcome_unknown`), call the read-only `find_invocation` tool with the saved receipt fields copied
   verbatim: `message_id`, `agent`, optional `session_id` (for continuations only; omit for fresh
   invocations), `expected_principal_fingerprint` (copied from the receipt's `principal_fingerprint`)
   and `expected_content_sha256` (copied from the receipt's `content_sha256`). When bounded
   reconciliation proves one unique matching user submission, `find_invocation` returns the task
   handle (`kind: "task"`, `session_id`, `context_id`, `task_id`, `message_id`, `state`)—including
   for tasks in terminal failure states—so you can inspect it with `get_task` without dispatching or
   spending anything.

Key constraints and recovery rules:

- **Reserved `ddm-` message IDs:** `prepare_invoke` mints server-validated IDs with the `ddm-`
  prefix. The filter rejects any `ddm-` `message_id` on public A2A `SendMessage` and on synchronous
  MCP `invoke_agent` (when `return_immediately` is omitted or `false`), and requires a valid
  server-prepared `ddm-` ID when `return_immediately` is `true`.
- **Validity window, unkeyed binding and empty sessions:** a prepared ID is accepted only within 24
  hours of issuance (and at most 5 minutes of future clock skew) for the same gateway origin, caller
  identity (username and UID), canonical agent, session scope (`fresh` vs `session:<id>`) and exact
  raw `message` bytes (`content_sha256`). Its `<bind16>` suffix is an unkeyed SHA-256 integrity,
  scope and principal binding that catches accidental prompt drift, mismatched target/session and
  recreated ServiceAccount UIDs—it is not an authentication control or MAC. Kubernetes `TokenReview`
  authenticates every call, and replay within the 24-hour window relies on kagent's per-caller
  deduplication. Any whitespace change invalidates the binding; prepare a new ID with
  `prepare_invoke` only when no prior send could have been dispatched. For continuations,
  `prepare_invoke` resolves the canonical agent via `get_session` even on an empty (taskless)
  session, whereas `invoke_agent` requires a proven existing task in that session and returns
  `not_found` on empty sessions without sending.
- **Size and timeout bounds:** the orchestration filter caps the entire HTTP request body at 256 KiB
  (limiting usable prompt text after JSON-RPC/MCP framing and JSON escaping) and bounds every
  request with a 90-second `RequestTimeout`. kagent holds an in-flight setup reservation for up to
  two minutes; setup-window rejections return `kagent.dev/error-code: "outcome_unknown"`.
- **Bounded read-only reconciliation (`find_invocation`) and strict no-auto-resubmit default:**
  `find_invocation` verifies receipt freshness, the live caller's `principal_fingerprint` and the
  full `<bind16>` binding locally before scanning read-only over one upstream MCP session. For
  continuations it validates `session_id` via `get_session` and scans only that session; for fresh
  invocations it paginates `list_sessions` with `all_states: true` (skipping sessions created more
  than 5 minutes before the receipt timestamp, capped at 10 pages of 100 sessions and 50 candidate
  sessions), then paginates `list_tasks` (up to 10 pages of 50 tasks) and full `get_task` timelines
  (1 MiB per page, up to 20 pages per task) across every candidate to prove uniqueness and verify the
  stored `ROLE_USER` text part's SHA-256 digest and binding. Any zero-match, multi-match, scan-cap
  truncation, `omitted_bytes > 0`, expiry/skew, scope/origin/principal/digest mismatch or foreign
  caller returns `kagent.dev/error-code: "outcome_unknown"` (whereas direct `get_task` and
  `list_tasks` reads on foreign sessions continue to return `not_found`). On an ambiguous dispatch,
  always reconcile read-only with `find_invocation` first; if `find_invocation` returns
  `outcome_unknown`, stop and surface the saved receipt—never automatically resend `invoke_agent` or
  call `prepare_invoke` for a fresh ID without explicit human acceptance of duplicate billing risk.

### Ask a decision model which agent fits (`suggest_agent`)

`suggest_agent` is an optional, advisory, read-only tool. The filter lists it only when the chart sets
`orchestration.decisionModel` (a selection that includes `mock` or `openrouter` sets it, `anthropic,openrouter` and `bedrock,openrouter` included; `anthropic` and `bedrock` alone do not),
which gives the filter `DRYDOCK_DECISIONS_MODEL` and `DRYDOCK_DECISIONS_URL`. Without that value the tool is
not listed and the filter offers seven tools. The two variables are set together or not
at all; the filter refuses to start otherwise, and refuses a URL that is not
`http://<service>.<namespace>.svc.cluster.local:8081/v1/decisions`.

Call it with `task`, the text of what you want done (1 to 16384 bytes). It takes the agents this filter
admits (the same set `list_agents` returns) and asks the decision model to pick one. The result is
structured content and text:

```json
{"advisory":true,"source":"decision-model","model":"jev-1-14","suggested":"review","confidence":0.8,
 "agents":[{"name":"review","probability":0.7},{"name":"sample","probability":0.2}]}
```

- `agents` lists the admitted agents the model gave a probability for, highest first; it is absent when the
  model gave none. A probability for a name that is not an admitted agent is dropped.
- With exactly one admitted agent the result is that agent with probability 1 and
  `"source":"only-allowed-agent"`, and no model is called.
- The tool returns an error when no agent is admitted, when the model declines to choose, when it chooses
  an agent that is not admitted, or when the model call fails (HTTP status other than 200, a reply that is
  not valid JSON or is over 64 KiB, or no answer within 20 seconds). A failed call is not retried.
- Each agent is offered to the model with its description when it has one, otherwise under its name. The
  descriptions come from the chart's `agents.<n>.description` for the admitted agents the chart declares,
  which the chart passes to the filter as `DRYDOCK_AGENT_DESCRIPTIONS`, a JSON object of agent name to
  description. The filter refuses to start if that variable is not valid JSON, names an agent that is not
  admitted, has more than 31 entries, or holds a description that is not 1 to 256 characters of UTF-8 without
  control characters. A description for an agent that is not admitted is never sent. The variable is
  optional and independent of the decision model.

It never prepares or invokes anything. The suggestion is advice; to act on it the client still calls
`prepare_invoke` and `invoke_agent`, and `invoke_agent` stays subject to per-call approval (see below).

The task text leaves the filter. It goes to the in-cluster inference gateway on port 8081 and from there to
the decision model's provider: OpenRouter for the `openrouter` profile, the mock for the `mock` profile. The
filter sends no `Authorization` header on that call and never forwards your bearer; the gateway adds the
OpenRouter key. The filter is the only workload the chart admits to port 8081, and sandboxes cannot reach
decision models.

### Require approval for invocation

An invocation can spend provider credits or Claude subscription quota. `prepare_invoke` and
`find_invocation` are read-only and non-spending, while `invoke_agent` must stay subject to per-call
approval, including when the cluster switches from the mock profile to a live provider. Remove any
existing auto-approval rule for `mcp__drydock__invoke_agent` or the entire `drydock` server.

`make orchestrator-config` and `make orchestrator` (`hack/orchestrator.sh print-config`) print both
the Claude Code `ask` rule comment and the Codex `approval_mode = "prompt"` block alongside MCP
registration.

In Claude Code, add an `ask` rule to `.claude/settings.json` and use an interactive permission mode.

```json
{
  "permissions": {
    "ask": ["mcp__drydock__invoke_agent"]
  }
}
```

In Codex, `make orchestrator-config` and `hack/orchestrator.sh print-config` already include this
table in the generated block. Add it manually only when updating an older `~/.codex/config.toml`
entry that lacks it—pasting it twice produces an invalid duplicate TOML table.

```toml
[mcp_servers.drydock.tools.invoke_agent]
approval_mode = "prompt"
```

## Send an A2A task

Send a task to the default `sample` agent or name another agent admitted by the gateway. With no
`DRYDOCK_GATEWAY_URL` the task goes to the local gateway through a port-forward of its own; with it set,
to that origin.

```sh
make task TASK="Say hello"
hack/task.sh --agent sample "Say hello"
```

The task command sends one request, then reads the task until it finishes. Set `KAGENT_TASK_TIMEOUT`
to change the overall wait in seconds from the default of 600. If a run ends without a result while
it may still be active, the runner prints a resume hint as its last line. Run `hack/task.sh` again
with `--message-id` and the ID from that hint, with the same agent and task text, to pick the run
up; reusing `--message-id` can start and bill a second run if the earlier send stalled past kagent's
2-minute setup window (see [`resilience.md`](resilience.md)). Or use the reported task ID to look it
up through MCP `get_task`. The MCP helper presents the same `drydock-orchestrator` identity.
