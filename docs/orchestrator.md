# Driving drydock from a local Claude Code or Codex session

kagent's controller serves its own MCP endpoint at `/mcp` on port 8083. It is a stateless Streamable
HTTP server with 27 tools: `list_agents`, `invoke_agent`, `get_task`, `list_sessions`, tools to create,
fork, rename, checkpoint and delete sessions, and tools to run and inspect sandboxes. A local Claude
Code or Codex session can use them to hand work to the agents in the cluster.

`hack/orchestrator.sh` is the bridge. It opens a `kubectl port-forward` that listens on `127.0.0.1`
only, and it mints the short-lived token the controller requires. The token is a ServiceAccount token
for `kagent/drydock-orchestrator` with audience `kagent-invocation`. It is printed on stdout by two
commands and never put in a file, an argument list or a log line, and nothing in the repo writes to
`~/.claude` or `~/.codex`.

## Commands

| Command | What it does |
|---|---|
| `make orchestrator` | prints the setup lines, then runs the port-forward in the foreground (`ORCHESTRATOR_PORT=18083` by default) |
| `make orchestrator-config` | prints the `claude mcp add-json` line, the Codex `config.toml` snippet and the `codex mcp add` fallback for this checkout and runs none of them |
| `make orchestrator-token` | prints a bare token for the Codex fallback (`ORCHESTRATOR_TOKEN_TTL=1h` by default, at most 2h, at least 10m) |
| `drydock header` | prints `{"Authorization":"Bearer <token>"}` for a 10 minute token; this is what Claude Code and Codex run as their header helper. `drydock` is the launcher outside the checkout, installed once by `hack/install-launcher.sh <gpg fingerprint>` (AGENTS.md, "The launcher"): it checks the checkout against your pinned signing key before it runs `hack/orchestrator.sh header` |
| `drydock forward` | the same forward as `make orchestrator`, started through the launcher |

`forward` refuses to listen on any address other than `127.0.0.1`, checks that the cluster and the
`kagent-controller` service answer before it starts, and stops its port-forward on Ctrl-C. None of the
targets runs in CI.

## Claude Code

Start the forward in one terminal and leave it running:

```sh
make orchestrator
```

In the directory where you use Claude Code, run the `claude mcp add-json` line that `make
orchestrator-config` prints. Copy the printed line rather than typing it: it carries the absolute path
of the launcher, in escaped double quotes inside the JSON, and has this shape:

```sh
claude mcp add-json --scope local drydock '{"type":"http","url":"http://127.0.0.1:18083/mcp","headersHelper":"\"/home/you/.config/drydock/bin/drydock\" header"}'
```

Claude Code runs the helper each time it connects, so the token is never stored in the configuration.
It does not run a helper in a directory whose trust dialog you have not accepted. Start `claude` there
once and accept the dialog, then `claude mcp list` shows `drydock` as connected while the forward runs.
If calls begin to fail with 401 in a long session, reconnect the server with `/mcp`.

Keep the forward running for as long as the harness is connected, and stop the harness before the
forward. While the forward is down, another local process can listen on `127.0.0.1:18083`, and a
harness that connects then sends it the helper's token.

### Permissions

Allow the four read and invoke tools and deny the sandbox and delete tools in `.claude/settings.json`
or `~/.claude/settings.json`. A rule is `mcp__<server>__<tool>`, and the server name here is `drydock`:

```json
{
  "permissions": {
    "allow": [
      "mcp__drydock__list_agents",
      "mcp__drydock__invoke_agent",
      "mcp__drydock__get_task",
      "mcp__drydock__list_sessions"
    ],
    "deny": [
      "mcp__drydock__create_sandbox",
      "mcp__drydock__delete_sandbox",
      "mcp__drydock__get_sandbox",
      "mcp__drydock__get_sandbox_process",
      "mcp__drydock__kill_sandbox_process",
      "mcp__drydock__list_sandbox_templates",
      "mcp__drydock__list_sandboxes",
      "mcp__drydock__read_sandbox_file",
      "mcp__drydock__read_sandbox_outputs",
      "mcp__drydock__resume_sandbox",
      "mcp__drydock__start_sandbox_process",
      "mcp__drydock__suspend_sandbox",
      "mcp__drydock__write_sandbox_file",
      "mcp__drydock__delete_session",
      "mcp__drydock__delete_session_checkpoint"
    ]
  }
}
```

A tool in neither list asks for approval each time. Do not allowlist `invoke_agent` under any profile
other than `mock`: with `anthropic`, `bedrock` or the opt-in subscription mode
([`docs/subscription.md`](subscription.md)) a call spends money or subscription quota without a prompt.
Leave it to ask, or deny it, until the profile is `mock`. (The block above allows it for the default
mock profile; remove that line before you switch.)

## Codex

Codex 0.174 runs a header helper itself, with `http_headers_helper` on an HTTP MCP server. That is the
recommended setup: Codex asks the helper for a 10 minute token on each connection, so no token is in any
environment and nothing expires under you. It matters for the Codex desktop app too: the app never sees
the environment variables of your terminal, so a `bearer_token_env_var` route cannot work there.
`codex mcp add` has no flag for it, so add the snippet that `make orchestrator-config` prints (with
the absolute path of the launcher in your home directory) to `~/.codex/config.toml`:

```toml
[mcp_servers.drydock]
url = "http://127.0.0.1:18083/mcp"
http_headers_helper = "/home/you/.config/drydock/bin/drydock header"
```

`make orchestrator` must be running (the forward), and the cluster up, because the helper mints the
token with kubectl. If the launcher path (in your home directory) has a space or a shell character the
snippet is not printed, since Codex may split the command there: use the fallback.

### Fallback: a token in the environment

Without the helper, Codex reads a token from an environment variable. Run the `codex mcp add` line
that `make orchestrator-config` prints:

```sh
codex mcp add drydock --url http://127.0.0.1:18083/mcp --bearer-token-env-var DRYDOCK_MCP_TOKEN
```

Start Codex from a terminal with a token in that variable, while the forward runs:

```sh
t=$(make -s orchestrator-token) && DRYDOCK_MCP_TOKEN=$t codex
```

The token lasts one hour unless `ORCHESTRATOR_TOKEN_TTL` says otherwise (`make -s orchestrator-token ORCHESTRATOR_TOKEN_TTL=90m`).
When it expires the controller answers 401, so exit Codex and start it again with a new token.

### Permissions

Codex reads `enabled_tools` (an allowlist) and `disabled_tools` per server in `~/.codex/config.toml`.
Both keys are in the 0.174 binary and `codex mcp list` accepts a config that sets them. It does not
print them, and the tool filtering was not exercised against a live Codex session, so check that a
denied tool is not offered before relying on it:

```toml
[mcp_servers.drydock]
url = "http://127.0.0.1:18083/mcp"
http_headers_helper = "/home/you/.config/drydock/bin/drydock header"
enabled_tools = ["list_agents", "invoke_agent", "get_task", "list_sessions"]
```

An allowlist leaves the sandbox and delete tools out without naming them. As for Claude Code, keep
`invoke_agent` out of `enabled_tools` (or leave it to ask) under any profile other than `mock`.

## Limits

- While the forward runs, it exposes the controller's whole 8083 listener on `127.0.0.1`, not only
  `/mcp`. Run it in the foreground and stop it when you are done.
- A token authenticates a caller. The boundary is who may port-forward into the cluster; see
  "Controller authentication" in [`AGENTS.md`](../AGENTS.md).
- `subscription-probe` is an agent that exists only after the opt-in subscription mode is enabled
  ([`docs/subscription.md`](subscription.md)). Calling `invoke_agent` on it spends your Claude
  subscription quota. Under the default mock profile no agent spends anything; under `anthropic` and
  `bedrock` the sample agent's calls are billed, so do not auto-allow `invoke_agent` there either.
- The catalog of persona agents is not built. Today `list_agents` shows the `sample` agent and any
  agent you have applied yourself.
- `invoke_agent` takes `agent` as an object, `{"namespace": "kagent", "name": "sample"}`, and a
  `message`. It starts a new session on each call.
