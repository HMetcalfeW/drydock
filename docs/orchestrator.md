# Driving drydock through the orchestration gateway

Claude Code, Codex, Bellhop, the task CLI and the [PR review CLI](pr-review.md) use one operator-approved
HTTPS origin. The gateway serves MCP at `/mcp` and A2A at `/agents/kagent/<agent>`. It preserves the
authenticated caller's identity, so a task created through one protocol can be read by the same caller
through the other.

## Configure the gateway and caller

`make up` installs a private gateway on the local kind cluster (`make orchestration`,
`hack/local-gateway.sh`). It builds the filter image, keeps a TLS Secret whose certificate for
`localhost` is signed by a local CA, and turns on the chart's orchestration values for the
`drydock-orchestrator` caller and the agents `sample`, `review`, `triage` and the e2e suite's two. Its Service stays
a ClusterIP. With no `DRYDOCK_GATEWAY_URL`, `make task` and `make e2e` forward a loopback port to it for
the run and trust the CA from its Secret; there is nothing to export. `make orchestrator` serves it to
Claude Code and Codex (see [Register MCP](#register-mcp)).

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
