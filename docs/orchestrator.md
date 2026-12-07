# Driving drydock through the orchestration gateway

Claude Code, Codex, Bellhop, the task CLI and the [PR review CLI](pr-review.md) use one operator-approved
HTTPS origin. The gateway serves MCP at `/mcp` and A2A at `/agents/kagent/<agent>`. It preserves the
authenticated caller's identity, so a task created through one protocol can be read by the same caller
through the other.

## Configure the gateway and caller

Use a deployed orchestration gateway with a certificate valid for its hostname and trusted by your
clients. The Helm chart's opt-in private gateway and its required settings are described in
[Architecture](architecture.md#private-orchestration-for-kind). Ask the gateway operator for the
approved origin and a short-lived bearer issued for your own admitted identity. Add the gateway
hostname to `NO_PROXY` and `no_proxy` in the shell that starts your harness. The gateway should serve
both paths directly.

Set `DRYDOCK_GATEWAY_URL` to the bare HTTPS origin, with an optional port. Replace the example
hostname with the one the operator supplied. Export the caller credential from your credential
provider or read it without terminal echo.

```sh
export DRYDOCK_GATEWAY_URL='https://gateway.example.org'
IFS= read -rs DRYDOCK_GATEWAY_TOKEN
printf '\n'
export DRYDOCK_GATEWAY_TOKEN
```

For an existing Claude Code or Codex setup, remove the old `drydock` MCP registration and apply the new
registration in the same scope. `make orchestrator-token` now reports how to obtain a caller credential.

## Register MCP

```sh
make orchestrator-config
```

`make orchestrator` prints the same two commands. Run the line for your harness in the directory
where you use it. The printed Claude Code and Codex commands both register the configured origin's
`/mcp` endpoint. The configuration stores the credential reference.

- **Claude Code** runs the checkout's header helper after you trust the project directory.
  Start `claude` with both variables exported. Use `/mcp` to reconnect. After you refresh the
  credential in your shell, restart Claude Code so the helper inherits it. Keep the checkout at the
  path used in the registration. [Claude Code MCP documentation](https://code.claude.com/docs/en/mcp#use-dynamic-headers-for-custom-authentication)
- **Codex** reads `DRYDOCK_GATEWAY_TOKEN` from its process environment. Start `codex` from the same
  shell. Restart it with a fresh credential when the current one expires.
  [Codex MCP documentation](https://learn.chatgpt.com/docs/extend/mcp?surface=cli)
- **Bellhop** uses the same origin's `/mcp` endpoint. The operator configures the deployed registration
  and provides a credential for Bellhop's admitted identity. Acting on an operator's existing tasks
  requires an authorized credential mapped to that operator's identity.

Rerun the registration when the origin changes. The gateway publishes `list_agents`, `list_sessions`,
`list_tasks`, `get_task` and `invoke_agent`. For `invoke_agent`, the agent is an object such as
`{"namespace":"kagent","name":"sample"}` and the `message` contains your request.

### Require approval for invocation

An invocation can spend provider credits or Claude subscription quota. Keep `invoke_agent` subject to
per-call approval, including when the cluster switches from the mock profile to a live provider.
Remove any existing auto-approval rule for `mcp__drydock__invoke_agent` or the entire `drydock` server.

In Claude Code, add an `ask` rule to `.claude/settings.json` and use an interactive permission mode.

```json
{
  "permissions": {
    "ask": ["mcp__drydock__invoke_agent"]
  }
}
```

In Codex, add this to the `drydock` server's configuration to prompt before invocation.

```toml
[mcp_servers.drydock.tools.invoke_agent]
approval_mode = "prompt"
```

## Send an A2A task

With the same origin and credential exported, send a task to the default `sample` agent or name
another agent admitted by the gateway.

```sh
make task TASK="Say hello"
hack/task.sh --agent sample "Say hello"
```

The task command sends one request, then reads the task until it finishes. Set `KAGENT_TASK_TIMEOUT`
to change the overall wait in seconds from the default of 600. If polling ends before the task
finishes, use the reported task ID to look it up through MCP `get_task` with the same caller credential.
