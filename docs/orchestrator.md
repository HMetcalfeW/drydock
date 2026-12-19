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

Local `kind` clients mint their tokens against the local `kind` cluster through verified `.bin/kubectl`.
Enrolled remote gateways (and disposable test clusters under `DRYDOCK_PLATFORM=disposable`) authenticate
through an operator-enrolled `DRYDOCK_TOKEN_HELPER` pinned in `~/.config/drydock/remote-trust.json`
(or `DRYDOCK_DISPOSABLE_TRUST_FILE` + `DRYDOCK_DISPOSABLE_TRUST_SHA256`, supplied by the test harness
for disposable test clusters), never invoking local `kubectl`. Unenrolled non-loopback HTTPS origins fail
closed (`exit 2`) before running `kubectl` or any token helper.

To use an enrolled remote orchestration gateway, enroll its canonical HTTPS origin in
`~/.config/drydock/remote-trust.json` (mode `0600`, non-symlink, outside any git repository) with its
edge root CA (`ca_path`, `ca_sha256`), pinned token helper (`token_helper_path`, `token_helper_sha256`),
and positive integer `generation` (clients verify exact `generation` equality against the active trust
file on every call, rejecting any mismatch or rotation). [Architecture](architecture.md#private-orchestration-for-kind)
describes the Helm chart's opt-in private gateway and its required settings. The gateway's filter checks
each bearer with a Kubernetes `TokenReview` for the audience `kagent-invocation`, so the minted caller
ServiceAccount must be listed in `orchestration.allowedSubjects`. Add the gateway hostname to `NO_PROXY`
and `no_proxy` in the shell that starts your harness.

Set `DRYDOCK_GATEWAY_URL` to the bare HTTPS origin, with an optional port. On enrolled remote origins,
clients copy and verify the enrolled CA automatically (ignoring system roots); if `DRYDOCK_GATEWAY_CA`
is also set, it must be a `0600` non-symlink file whose SHA-256 matches `ca_sha256`. They never read
`SSL_CERT_FILE` or `CURL_CA_BUNDLE`.

```sh
export DRYDOCK_GATEWAY_URL='https://gateway.example.org'
```

You do not export a token. Every client mints its own short-lived token per call (the secret-path rules
in [AGENTS.md](../AGENTS.md) cover this):

- Local `kind`: `hack/orchestrator.sh header` mints a 10 minute token, `hack/task.sh` mints one token
  for the task's deadline (up to 7200 s), and `hack/pr-review.sh` mints a 10 minute token per command
  via verified `.bin/kubectl` and a kubeconfig rebuilt from `kind get kubeconfig`.
- Remote / disposable: `hack/orchestrator.sh bridge --origin <url>` runs a fixed-origin `stdio` MCP
  bridge that mints via the enrolled token helper (default 3600 s TTL) only on `tools/call` (zero startup
  mints) and re-checks live trust (`!disabled`, exact `generation` equality against the active trust file,
  CA digest, helper mode/uid/SHA-256) before every mint, call, and refresh. On a gated HTTP 401
  (`X-Drydock-Edge: agentgateway` + `WWW-Authenticate: Bearer`), automatic refresh-once retry applies
  strictly to read-only tools (`list_agents`, `prepare_invoke`, `find_invocation`, `list_sessions`,
  `list_tasks`, `get_task`) and never automatically resubmits `invoke_agent` (which clears the cached
  token and returns an error so the caller decides whether to retry). `hack/task.sh` (max timeout 3540 s,
  token TTL 600..3600 s) binds message IDs to `<origin>#gen=<N>` and re-checks trust before minting and
  before every `SendMessage` attempt. `hack/pr-review.sh` binds receipts to `<receipt>.gen` (`0600`,
  atomically staged and linked under parent-directory `flock`; orphan sidecars after a `SIGKILL` before
  receipt creation can be retired manually with `hack/pr-review.sh retire-orphan-gen -receipt FILE`).

The token goes to curl in a config on stdin, to the review client on stdin, to the local harness on
stdout, or stays strictly in memory inside `hack/orchestrator-bridge.py`. It never appears in an
environment variable, an argument list, a file or a log line.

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

A harness trusts that CA for every connection it makes. The CA may sign certificates only for `localhost`
and `127.0.0.1` (a critical name constraint), and it cannot sign another CA (pathlen 0). The clients
refuse any other CA in the Secret. When they refuse, `make orchestrator` removes the file.
`make orchestration` reissues the certificate.

For an enrolled remote (or disposable) gateway, with `DRYDOCK_GATEWAY_URL` set:

```sh
make orchestrator-config
```

It prints a pure `stdio` registration for both Claude Code and Codex pointing at
`hack/orchestrator.sh bridge --origin <gateway_url>`—with no `url`, no `headersHelper` /
`http_headers_helper`, and no process-wide `NODE_EXTRA_CA_CERTS` or `CODEX_CA_CERTIFICATE` trust store
overrides. `hack/orchestrator.sh header` refuses remote and disposable origins (`exit 2`).

- **Claude Code** runs `hack/orchestrator.sh bridge --origin <gateway_url>` on enrolled remote origins
  (or `hack/orchestrator.sh header` on local `kind` loopback origins). On local `kind`, when Claude Code
  runs `header` it passes `CLAUDE_CODE_MCP_SERVER_URL`, which must be a local loopback HTTPS `/mcp`
  endpoint matching `DRYDOCK_GATEWAY_URL` if set. Keep the checkout at the path used in the registration.
  [Claude Code MCP documentation](https://code.claude.com/docs/en/mcp#use-dynamic-headers-for-custom-authentication)
- **Codex** reads the printed `[mcp_servers.drydock]` block in `~/.codex/config.toml` (`command` + `args`
  for enrolled remote `stdio` mode, or `url` + `http_headers_helper` on local `kind`). On local `kind`,
  if the checkout path holds a character Codex may split a command on, the block is replaced by a comment;
  move the checkout.
  [Codex MCP documentation](https://learn.chatgpt.com/docs/extend/mcp?surface=cli)
- **Bellhop** uses the same origin's `/mcp` endpoint. The operator configures the deployed registration
  and the identity Bellhop presents. To act on an operator's existing tasks, Bellhop needs a credential
  mapped to that operator's identity.

Rerun the registration when the origin changes. The gateway publishes seven MCP tools: `list_agents`,
`prepare_invoke`, `invoke_agent`, `find_invocation`, `list_sessions`, `list_tasks` and `get_task`. In
`invoke_agent`, `agent` is an object such as `{"namespace":"kagent","name":"sample"}`, and `message` holds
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
  up to two minutes. A request rejected inside that setup window returns
  `kagent.dev/error-code: "outcome_unknown"`.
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

### Require approval for invocation

An invocation can spend provider credits or Claude subscription quota. `prepare_invoke` and
`find_invocation` are read-only and spend nothing. `invoke_agent` must stay subject to per-call approval.
That includes the case where the cluster switches from the mock profile to a live provider. Remove any
existing auto-approval rule for `mcp__drydock__invoke_agent` or for the entire `drydock` server.

`make orchestrator-config` and `make orchestrator` (`hack/orchestrator.sh print-config`) print the MCP
registration. They also print the Claude Code `ask` rule comment and the Codex `approval_mode = "prompt"`
block.

In Claude Code, add `ask` rules to `.claude/settings.json` and use an interactive permission mode. On
local `kind`, `mcp__drydock__invoke_agent` must stay prompted; on enrolled remote gateways, all seven
tools (`list_agents`, `prepare_invoke`, `invoke_agent`, `find_invocation`, `list_sessions`, `list_tasks`,
`get_task`) are explicitly prompted to guard against untrusted remote MCP results:

```json
{
  "permissions": {
    "ask": [
      "mcp__drydock__list_agents",
      "mcp__drydock__prepare_invoke",
      "mcp__drydock__invoke_agent",
      "mcp__drydock__find_invocation",
      "mcp__drydock__list_sessions",
      "mcp__drydock__list_tasks",
      "mcp__drydock__get_task"
    ]
  }
}
```

In Codex, `make orchestrator-config` and `hack/orchestrator.sh print-config` already include the required
`approval_mode = "prompt"` table(s) (`invoke_agent` on local `kind`; all seven tools on enrolled remote
gateways). Add them manually only when updating an older `~/.codex/config.toml` entry that lacks them—
pasting a table twice produces an invalid duplicate TOML table.

```toml
[mcp_servers.drydock.tools.list_agents]
approval_mode = "prompt"
[mcp_servers.drydock.tools.prepare_invoke]
approval_mode = "prompt"
[mcp_servers.drydock.tools.invoke_agent]
approval_mode = "prompt"
[mcp_servers.drydock.tools.find_invocation]
approval_mode = "prompt"
[mcp_servers.drydock.tools.list_sessions]
approval_mode = "prompt"
[mcp_servers.drydock.tools.list_tasks]
approval_mode = "prompt"
[mcp_servers.drydock.tools.get_task]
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
