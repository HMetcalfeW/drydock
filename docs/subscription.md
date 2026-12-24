# Claude subscription mode

An opt-in way to run a drydock agent on your own Claude plan instead of an Anthropic API key. The
default stays API-key mode (`make profile INFERENCE_PROFILE=anthropic`). Nothing here runs unless you
ask for it.

An agent in this mode runs kagent's Claude harness with that harness's own tools, shell included.
drydock's shell-off setting covers only the `kagent-default` harness, so text the agent reads could lead
it to run commands inside its own sandbox (see ["Agent tools" in the architecture](architecture.md#contract)).

## What it is

kagent's Claude harness always puts a placeholder `ANTHROPIC_API_KEY=kagent-credential-injected` in
the sandbox, and Claude Code prefers that variable over `CLAUDE_CODE_OAUTH_TOKEN`. The request then
carries `x-api-key` and no `Authorization` header. The Substrate egress gateway replaces only headers
that are present, so it has nothing to fill in.

Subscription mode adds a small image, `images/claude-subscription`, on top of the pinned kagent
Claude harness image. The image installs a POSIX wrapper at `/usr/local/sbin/claude`. The harness runs
`claude` by name, and PATH lists `/usr/local/sbin` before `/usr/local/bin`, so the wrapper runs first.
If `CLAUDE_CODE_OAUTH_TOKEN` is non-empty, the wrapper unsets `ANTHROPIC_API_KEY` and execs the real
binary (`/usr/local/bin/claude`, untouched) with every argument. Otherwise it execs the binary
unchanged. Claude Code then sends `Authorization: Bearer <placeholder>`, and the egress gateway swaps
in the real token. kagent is not patched.

## Memory it uses

The Claude harness has no size of its own.
[`harness.yaml`](../charts/drydock/templates/subscription/harness.yaml) sets no `resources`, so each of
its runs books the default of 384Mi (`config.runtimeDefaults` in
[`install/values/kagent.yaml`](../install/values/kagent.yaml)). How much memory the Claude harness uses has
not been measured, so size it before you use this mode. No chart value sets the size: add `resources` (`cpu`
and `memory`) under `spec` in `harness.yaml` in your checkout, then run `make subscription-image`. drydock
has not tried this. The harness runs in the same worker pool as the other agents, so it shares the worker's
4Gi memory limit with every other run. See
[Worker and actor sizing](architecture.md#worker-and-actor-sizing) for what happens at that limit.

## Personal use only

- This is for your own use of your own plan, through Claude Code's documented flow of
  `claude setup-token` and `CLAUDE_CODE_OAUTH_TOKEN`
  (<https://code.claude.com/docs/en/authentication>). Do not share the token, pool plans, or serve
  other people from it.
- You bring your own token. drydock ships none and never will.
- Check your plan's terms yourself before you rely on this. drydock makes no claim that your plan
  allows any particular automated use.
- The agent shares your plan's usage limits with your interactive Claude Code sessions.

## How the token is handled

The token lives only in the Kubernetes Secret `kagent/claude-oauth-token` (key `token`, the raw value,
no `Bearer `). The sandbox never sees it. Its environment holds the placeholder
`kagent-credential-injected`. The EgressPolicy `claude-subscription` tells the egress gateway to set
`Authorization: Bearer <secret>` on requests to `https://api.anthropic.com`.

This protection has limits, and you accept them by turning this mode on:

- The EgressPolicy has no selector. Any Agent in namespace `kagent` that lists
  `egressPolicyRefs: [claude-subscription]` can spend your plan. Do not give others write access to
  Agents in that namespace.
- A prompt-injected `subscription-probe` cannot read the token. It can make arbitrary calls to
  `api.anthropic.com`, and the gateway signs those calls with the token.
- The ModelConfig uses `actorJwt`, which binds the `x-api-key` header on `api.anthropic.com` to a
  short-lived actor JWT. With the wrapper, this binding is inert, because Claude Code sends
  `Authorization` instead. A tool inside the sandbox that sends `x-api-key` itself would forward that
  JWT to Anthropic. Anthropic rejects it, but it leaves the cluster.

## Set up

1. Generate a token with `claude setup-token`. Run it in a terminal. It shows the token once.
2. Build the image, publish it to a local registry on the kind network and enable the mode in the
   drydock chart. The stack must already be up (`make up`):

   ```sh
   make subscription-image
   ```

   `kind load` is not enough. Substrate's atelet pulls the actor image itself, from a registry and not
   from the node's containerd. kagent also requires the image to be pinned by sha256 digest. The target
   therefore starts a throwaway plain-HTTP registry container, `drydock-registry`, on the `kind` Docker
   network (also on `127.0.0.1:5001`). It pushes `drydock/claude-subscription:dev`. Then it runs
   `helm upgrade drydock charts/drydock` with `subscription.enabled=true` and
   `subscription.image=<registry-ip>:5000/drydock/claude-subscription@sha256:...`. That one upgrade
   applies all four objects of the mode: the Harness, the ModelConfig, the EgressPolicy and the Agent
   `subscription-probe`. The chart's schema rejects an image that is not pinned by digest.
   `--reset-then-reuse-values` keeps the inference profile you chose, and a later `make profile`
   carries the `subscription` values forward. The registry has no
   authentication. It is for the local cluster only. If Docker gives the registry a new address after
   a restart, run `make subscription-image` again.

   Until the Secret exists, `kubectl -n kagent get agent subscription-probe` shows `Ready=True`, but
   the condition `EgressPoliciesApplied` is `False` (`resolve Secret "claude-oauth-token"`). That is
   expected.

3. Create the Secret without the token reaching a file, an argument or your shell history. Paste the
   token at the silent prompt:

   ```sh
   cd <repo> && IFS= read -rs T && printf '%s' "$T" | KUBECONFIG=$PWD/.kube/config .bin/kubectl -n kagent create secret generic claude-oauth-token --from-file=token=/dev/stdin; unset T
   ```

4. Admit `subscription-probe` at the orchestration gateway, which `make up` does not do. It is not an agent
   under `agents`, so only `orchestration.allowedAgents` admits it. Add it to that list in your
   [deployment file](deployment.md#admit-it). Helm replaces lists, so keep every name you still call that your
   values do not declare (`AGENTS` in `hack/local-gateway.sh` lists what `make up` writes). Then run
   [`make apply`](deployment.md#apply-with-one-command) with this file listed in `apply.env`, or
   `make profile` with your usual `INFERENCE_PROFILE` and all your `DRYDOCK_VALUES` files, this one included.
   If the gateway refuses the agent right after that, wait a minute and try again: its filter may still be
   restarting.
5. Send a task:

   ```sh
   hack/task.sh --agent subscription-probe "Say hello"
   ```

   You export no token. The script mints its own short-lived one for `kagent/drydock-orchestrator`. On
   local kind, leave `DRYDOCK_GATEWAY_URL` unset, and the script forwards a port to the local gateway
   itself. To use a named gateway, set `DRYDOCK_GATEWAY_URL` to its bare HTTPS origin, and
   `DRYDOCK_GATEWAY_CA` to the absolute path of its CA file if your system does not trust its
   certificate. The token still comes from your local kind cluster, so a gateway in another cluster does
   not accept it. See [orchestration setup](orchestrator.md#configure-the-gateway-and-caller).

## Rotate or revoke

Run `claude setup-token` again for a new token. Delete the old Secret
(`kubectl -n kagent delete secret claude-oauth-token`), and repeat step 3. Revoke the old token from
your Claude account.

To leave subscription mode, turn it off in the chart. Helm then deletes the four objects:

```sh
cd <repo> && KUBECONFIG=$PWD/.kube/config .bin/helm upgrade drydock charts/drydock \
  --namespace drydock-inference --server-side=true --force-conflicts --reset-then-reuse-values \
  --set subscription.enabled=false
```

Then delete the Secret and the local registry (`docker rm -f drydock-registry`). `make down` also
removes the registry.

The planned M2 CLI replaces these steps with `drydock subscription enable|token|status|disable`. It is
not built.

## What was verified, and what was not

- The wrapper image builds, and the Harness that uses it reaches `Ready`: the golden actor starts from
  the digest-pinned reference (atelet logs show the pull and run). This does not show that the wrapper
  is the `claude` a running actor executes, because the harness's startup check (`LookPath` plus
  `--version`) passes with either binary.
- A check used dummy values for both variables and the real Claude Code 2.1.285 binary in the image.
  It started the binary by name, so PATH picked the wrapper, and pointed it at a local sink through
  `ANTHROPIC_BASE_URL`. The binary sent `Authorization: Bearer <oauth value>` and no `x-api-key`. The
  unwrapped binary sends `x-api-key` and no `Authorization`. With only the API key, the wrapper
  changes nothing.
- `make drift` fails if the image's base digest is not the Claude harness image of the pinned kagent
  release.
- The checks above used no real credential. After them, on 2026-12-07 and 2026-12-08, runs on a real plan
  completed on a local kind cluster, with the kagent version before 1.1.0. No repeat on 1.1.0 is on record.
- Not verified: which binary a running actor selects (the sandbox's PATH), that a running sandbox holds no
  trace of the token, and how a rotated Secret reaches a running actor.
