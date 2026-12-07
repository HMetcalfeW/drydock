# Claude subscription mode

An opt-in way to run a drydock agent on your own Claude plan instead of an Anthropic API key. The
default stays API-key mode (`make profile INFERENCE_PROFILE=anthropic`); nothing here runs unless
you ask for it.

## What it is

kagent's Claude harness always puts a placeholder `ANTHROPIC_API_KEY=kagent-credential-injected` in
the sandbox, and Claude Code prefers that variable over `CLAUDE_CODE_OAUTH_TOKEN`. The request then
carries `x-api-key`, no `Authorization` header is sent, and the Substrate egress gateway (which
replaces only headers that are present) has nothing to fill in.

Subscription mode adds a small image, `images/claude-subscription`, on top of the pinned kagent
Claude harness image. It installs a POSIX wrapper at `/usr/local/sbin/claude`. The harness runs
`claude` by name, PATH lists `/usr/local/sbin` before `/usr/local/bin`, so the wrapper runs first. If
`CLAUDE_CODE_OAUTH_TOKEN` is non-empty it unsets `ANTHROPIC_API_KEY` and execs the real binary
(`/usr/local/bin/claude`, untouched) with every argument; otherwise it execs it unchanged. Claude
Code then sends `Authorization: Bearer <placeholder>`, and the egress gateway swaps in the real token.
kagent is not patched.

## Personal use only

- This is for your own use of your own plan, through Claude Code's documented
  `claude setup-token` / `CLAUDE_CODE_OAUTH_TOKEN` flow
  (<https://code.claude.com/docs/en/authentication>). Do not share the token, pool plans, or serve
  other people from it.
- You bring your own token. drydock ships none and never will.
- Check your plan's terms yourself before relying on this; drydock makes no claim that your plan
  allows any particular automated use.
- The agent shares your plan's usage limits with your interactive Claude Code sessions.

## How the token is handled

The token lives only in the Kubernetes Secret `kagent/claude-oauth-token` (key `token`, the raw value,
no `Bearer `). The sandbox never sees it: its environment holds the placeholder
`kagent-credential-injected`, and the EgressPolicy `claude-subscription` tells the egress gateway to
set `Authorization: Bearer <secret>` on requests to `https://api.anthropic.com`.

Limits of that protection, which you accept by turning this mode on:

- The EgressPolicy has no selector: any Agent in namespace `kagent` that lists
  `egressPolicyRefs: [claude-subscription]` can spend your plan. Do not give others write access to
  Agents in that namespace.
- A prompt-injected `subscription-probe` cannot read the token, but it can make arbitrary calls to
  `api.anthropic.com` that the gateway signs with it.
- The ModelConfig uses `actorJwt`, which binds the `x-api-key` header on `api.anthropic.com` to a
  short-lived actor JWT. With the wrapper this is inert, because Claude Code sends `Authorization`
  instead. A tool inside the sandbox that sends `x-api-key` itself would forward that JWT to
  Anthropic (it is rejected there, but it leaves the cluster).

## Set up

1. Generate a token with `claude setup-token` (in a terminal; it is shown once).
2. Build the image, publish it to a local registry on the kind network and enable the mode in the
   drydock chart. The stack must already be up (`make up`):

   ```sh
   make subscription-image
   ```

   `kind load` is not enough. Substrate's atelet pulls the actor image itself, from a registry, not
   from the node's containerd, and kagent requires the image to be pinned by sha256 digest. The target
   therefore starts a throwaway plain-HTTP registry container `drydock-registry` on the `kind` Docker
   network (also on `127.0.0.1:5001`), pushes `drydock/claude-subscription:dev`, and runs
   `helm upgrade drydock charts/drydock` with `subscription.enabled=true` and
   `subscription.image=<registry-ip>:5000/drydock/claude-subscription@sha256:...`. That one upgrade
   applies all four objects of the mode: the Harness, the ModelConfig, the EgressPolicy and the Agent
   `subscription-probe`. The chart's schema rejects an image that is not pinned by digest, and
   `--reset-then-reuse-values` keeps the inference profile you chose. The registry has no
   authentication: it is for the local cluster only. If Docker gives the registry a new address after
   a restart, run `make subscription-image` again.

   Until the Secret exists, `kubectl -n kagent get agent subscription-probe` shows `Ready=True` but
   the condition `EgressPoliciesApplied` is `False` (`resolve Secret "claude-oauth-token"`). That is
   expected.

3. Create the Secret without the token reaching a file, an argument or your shell history. Paste the
   token at the silent prompt:

   ```sh
   cd <repo> && IFS= read -rs T && printf '%s' "$T" | KUBECONFIG=$PWD/.kube/config .bin/kubectl -n kagent create secret generic claude-oauth-token --from-file=token=/dev/stdin; unset T
   ```

4. Use a caller identity admitted by the orchestration gateway and include `subscription-probe`
   in the gateway's agent allowlist. Export the origin and caller credential, then run
   `hack/task.sh --agent subscription-probe "Say hello"`. [Orchestration setup](orchestrator.md#configure-the-gateway-and-caller)

## Rotate or revoke

Run `claude setup-token` again for a new token, delete the old Secret
(`kubectl -n kagent delete secret claude-oauth-token`), and repeat step 3. Revoke the old token from
your Claude account.

To leave subscription mode, turn it off in the chart; Helm then deletes the four objects:

```sh
cd <repo> && KUBECONFIG=$PWD/.kube/config .bin/helm upgrade drydock charts/drydock \
  --namespace drydock-inference --server-side=true --force-conflicts --reset-then-reuse-values \
  --set subscription.enabled=false
```

Then delete the Secret and the local registry (`docker rm -f drydock-registry`; `make down` also
removes it).

The planned M2 CLI replaces these steps with `drydock subscription enable|token|status|disable`
(`docs/plans/m2-design.md`); it is not built.

## What was verified, and what was not

- The wrapper image builds and the Harness that uses it reaches `Ready`: the golden actor starts from
  the digest-pinned reference (atelet logs show the pull and run). This does not show that the wrapper
  is the `claude` a running actor executes: the harness's startup check (`LookPath` plus `--version`)
  passes with either binary.
- With dummy values for both variables, the real Claude Code 2.1.285 binary in the image, started by
  name so PATH picks the wrapper, and pointed at a local sink through `ANTHROPIC_BASE_URL`, sends
  `Authorization: Bearer <oauth value>` and no `x-api-key`. The unwrapped binary sends `x-api-key` and
  no `Authorization`. With only the API key, the wrapper changes nothing.
- `make drift` fails if the image's base digest is not the Claude harness image of the pinned kagent
  release.
- Not verified: that the wrapper is selected inside a running actor (the sandbox's PATH), a real
  request to Anthropic with a real token, the egress gateway's header replacement with a real Secret,
  and how a rotated Secret reaches a running actor. No real credential was used.
