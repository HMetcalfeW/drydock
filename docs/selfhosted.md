# Use your own model server

Point drydock at a model server that you run: vLLM, Ollama or another server with an OpenAI-compatible chat API.
drydock does not install or run the server. You declare its address in your
[deployment file](deployment.md), and the agents you move to it send their model calls there.

**drydock has not been tested with a real model server yet.** CI runs this path against drydock's mock. See
[What is tested](#what-is-tested).

**Your client still sends what it reads to its own model company.** Read
[What leaves your network](#what-leaves-your-network) before you rely on this for private code.

## Before you start

- The stack is up (`make up`).
- If you set your cluster up before drydock had the `selfhosted` type, run `make orchestration` first.
  `make profile` keeps the older filter image, which does not start with the new type.
- Your server is reachable from inside the cluster, by an address whose host name holds a dot. Its API path ends
  in `/v1`.

## 1. Set up your server

drydock sends one kind of request: `POST <baseURL>/chat/completions`. Your agents need the server to answer it
with tool calls.

The commands below come from the documentation of vLLM v0.35.0 and Ollama v0.40.25. drydock has not run them.

### vLLM

```sh
VLLM_NO_USAGE_STATS=1 vllm serve Qwen/Qwen3-Coder-30B-A3B-Instruct \
  --enable-auto-tool-choice --tool-call-parser qwen3_xml
```

- **Tool calls** need both `--enable-auto-tool-choice` and `--tool-call-parser`. The parser depends on the model:
  `qwen3_xml` is the one for Qwen3-Coder. Find yours in vLLM's tool calling guide.
- **A reasoning model** also needs `--reasoning-parser`, for example `qwen3` for the Qwen3 series. Qwen3-Coder
  above does not need it.
- **A key** is set with `VLLM_API_KEY` in the server's environment, or `--api-key`, which puts the key in the
  server's process list. The key does not protect every path: `/invocations` runs the model without one. Put a
  firewall in front of the server.
- **Usage data** is collected by default. `VLLM_NO_USAGE_STATS=1` turns it off.

The server's name for the model is the one after `vllm serve`, or `--served-model-name` when you set it.

### Ollama

```sh
OLLAMA_HOST=0.0.0.0:11434 OLLAMA_CONTEXT_LENGTH=64000 OLLAMA_NO_CLOUD=1 ollama serve
```

- **`OLLAMA_HOST`** makes Ollama listen beyond `127.0.0.1`. With `0.0.0.0` it listens on every network the
  machine is on.
- **Ollama checks no key.** Leave `secretRef` out, and let only the cluster's nodes reach the port with a
  firewall.
- **Set the context length.** The default can be as small as 4,096 tokens. When a chat does not fit, Ollama
  drops the oldest messages and reports no error (read in its code at v0.40.25). Ollama's documentation asks for
  at least 64000 for agents.
- **`OLLAMA_NO_CLOUD=1`** turns off Ollama's cloud models, which send your prompt to Ollama. drydock refuses a
  model name that ends in `:cloud` or `-cloud`, but an alias on the server hides that.
- Ollama supports `tools` but not `tool_choice`.

Ollama's address for drydock is `http://<host>:11434/v1`.

## 2. Store the key

Skip this if your server takes no key.

Run this in the root of your drydock checkout, in bash or zsh, with your own Secret name on the second line. Paste
the whole block, wait for the prompt, then paste the key. A key pasted before the prompt shows on the screen.

```sh
/bin/bash -p -c '
  S=local-model-key
  unset T
  pinned_kubectl() { .bin/kubectl --kubeconfig .kube/config --context kind-drydock -n drydock-inference "$@"; }
  [ -x .bin/kubectl ] || { echo "Run this in the root of the drydock checkout. Nothing was stored." >&2; exit 1; }
  found=$(pinned_kubectl get secret "$S" --ignore-not-found -o name) || { echo "The cluster does not answer. Nothing was stored." >&2; exit 1; }
  verb=create; [ -z "$found" ] || verb=replace
  printf "API key (hidden): " >&2
  IFS= read -rs T; echo >&2
  [[ -n $T && $T != *[[:space:]]* ]] || { echo "Paste the key alone, with no Bearer prefix. Nothing was stored." >&2; exit 1; }
  set -o pipefail
  printf "%s" "$T" |
    pinned_kubectl create secret generic "$S" --from-file=Authorization=/dev/stdin --dry-run=client -o yaml |
    pinned_kubectl "$verb" -f - >/dev/null || { echo "Storing it failed." >&2; exit 1; }
  echo "Stored $S ($verb)."
'
```

The key is in no argument, exported variable, shell history or file. The Secret is in namespace
`drydock-inference`, with the key `Authorization` and your raw key as its value. The gateway adds `Bearer`. On a
cluster that is not drydock's kind cluster, use your own kubeconfig and context in `pinned_kubectl`.

`make down` deletes the cluster and this Secret with it. While `DRYDOCK_VALUES` names a file that uses the Secret,
the next `make up` stops at its profile step with exit 2. Run `make up` without that file, store the key, then run
`make profile` with the file ([Apply it](#4-apply-it)).

## 3. Write the file

Save this outside the repository, for example as `~/.config/drydock/selfhosted.yaml`, and change the address and
the names. The [file rules](openrouter.md#use-your-own-deployment-file) are the same as for any deployment file.

A deployment file decides to which address the key of a Secret in `drydock-inference` is sent, so read a file
from anyone else before you list it: a `selfhosted` provider cannot name drydock's own provider Secrets, but a
`bedrock` provider's `baseURL` can still take the Bedrock session token to any `https` address.

```yaml
providers:
  local:                                               # your name for the server
    type: selfhosted
    baseURL: http://models.example.internal:8000/v1    # ends in /v1
    allowPlainHTTP: true                               # needed because the URL is http
    secretRef:                                         # leave these two lines out if the server takes no key
      name: local-model-key
    modelIds:                                          # drydock name: the server's name for the model
      local-coder: Qwen/Qwen3-Coder-30B-A3B-Instruct
models:
  local-coder:                                         # the drydock name, which agents use
    provider: local
agents:
  sample:                                              # move each agent that should use your server
    models:
      - use: local-coder
```

| Key | Rule |
|---|---|
| `type` | `selfhosted` |
| `baseURL` | required. `http` or `https`, at most 512 characters, ends in `/v1`, lowercase host with a dot, port up to 65535. No user name, query, fragment or IPv6 address. For a Service in your cluster, use `<service>.<namespace>.svc.cluster.local` |
| `allowPlainHTTP` | `true` for an `http` URL. No other provider type takes it |
| `secretRef.name` | optional. The Secret of step 2. Without it the gateway sends no key. Not `anthropic-api-key`, `openrouter-api-key` or `bedrock-credentials`, and not a Secret that a provider of another type names. `selfhosted` providers may share one |
| `modelIds` | required. An entry for each model of this provider: the drydock name, then the server's name, such as `gpt-oss:20b` on Ollama |
| `models.<name>.reasoningEffort` | optional. `none` to `xhigh`; `max` is refused. Servers and models treat levels differently, so try yours. Leave it out if your server refuses the field |
| `models.<name>.maxOutputTokens` | optional. The most output tokens of one call, 1024 to 128000 ([Set the output limit of a model](deployment.md#set-the-output-limit-of-a-model)). Without it, agents state no limit to your server. It must fit in the context length you set there |

**Never put a password, token or key in `baseURL`,** not even in its path. When Helm refuses a `baseURL`, its
message can quote the whole value, so a password in it is printed to your terminal or log. An accepted URL is stored
as plain text in the release and in the `AgentgatewayModel`. A key goes in the Secret of step 2.

One file may declare several `selfhosted` providers. A self-hosted model cannot be a
[decision model](openrouter.md#decision-model).

### Keep every model call on your server

The file above moves `sample` and nothing else. Under `INFERENCE_PROFILE=mock`, an agent that you did not move
answers with the mock's canned text, so bind every agent that you admit, [shipped
personas](deployment.md#use-a-shipped-persona) included. To turn off the decision model too, add these lines to
the file (merge them into its `models` map):

```yaml
models:
  jev-1-14: null
orchestration:
  decisionModel: null                                  # suggest_agent and routing with no agent are then off
```

## 4. Apply it

```sh
DRYDOCK_VALUES=$HOME/.config/drydock/selfhosted.yaml make profile INFERENCE_PROFILE=mock
make task TASK="Say hello"
```

A reply that starts with `DRYDOCK-MOCK-OK` came from the mock, not from your server.

- Pass the file on every later `make profile`. Without it the self-hosted models are removed.
- Every [selection](deployment.md#choose-a-profile) accepts a self-hosted model, so it can also sit beside
  `anthropic` or `openrouter` when only some agents should use your server. Under `mock` the script refuses a file
  that serves any model through Anthropic, Bedrock or OpenRouter.
- `DRYDOCK_PLATFORM=disposable` stays mock-only and refuses a self-hosted model.

## Plain http

With an `http` URL, prompts, code, answers and the key travel unencrypted. Anyone who can watch that network can
read them. `allowPlainHTTP: true` is how you say that you accept this. It is needed for a Service in your cluster
too, because drydock does not know whether your cluster encrypts its own traffic.

With `https`, the gateway checks the server's certificate against its system's trusted authorities. A private
certificate authority is not supported.

## What leaves your network

**Your client comes first.** Claude Code, Codex and other clients send what they read, the agent's result
included, to their own model company. That result can quote your code. For a client with no model of its own, use
`make task`.

`selfhosted` is your statement that the server is yours. drydock cannot tell your server from another company's
public address, and it does not claim that nothing leaves your network:

| Path | What to do |
|---|---|
| The decision model. `suggest_agent`, and `prepare_invoke` with no agent, send the message text to its provider | [Turn it off](#keep-every-model-call-on-your-server), or use `mock`, whose decision model stays in the cluster |
| Agents still bound to a hosted model | Use `mock`, where the script refuses them |
| Every agent's sandbox, a [build agent's](build-agent.md) and the subscription agent's excepted, may connect to `https://api.openai.com`, which kagent 1.1.1 adds. drydock sends nothing there, but a program in a sandbox could | Block it at your firewall. See [where a sandbox can connect](threat-model.md#where-a-sandbox-can-connect) |
| A [build agent](build-agent.md). It takes no model of yours, and its sandbox reaches the hosts in `build.egressOrigins` | Leave build agents off, which is the default |
| GitHub: a run on a repository clones it and looks it up | Needed for repository runs |
| The model server: cloud models, usage data, a proxy that forwards | Turn them off (step 1), and put a firewall on the server |
| [Subscription mode](subscription.md) | Leave it off. It sends to Anthropic |
| DNS lookups and image downloads | Your network's own controls |

The chart ships no egress rule for the gateway, so the proof is yours to make:

1. Set a firewall that denies all traffic out of the cluster's nodes by default. Allow your model server, DNS,
   image registries while you install, and GitHub if you run agents on repositories.
2. Capture at that firewall during a run, and check where the traffic went.

## What drydock checks

When you apply, drydock checks:

- the shape of `baseURL`, and `allowPlainHTTP` for `http`;
- that `baseURL` is not OpenRouter, a loopback or link-local address, or a Service in `kagent`, `ate-system`,
  `agentgateway-system`, `kube-system` or the inference gateway's namespace, or a pod there. These checks catch
  mistakes. They do not stop an operator who means to get around them;
- that `secretRef.name` is not one of drydock's own provider Secrets, or one that a provider of another type names;
- that the Secret of each `secretRef.name` exists in `drydock-inference`, for a provider that serves a model. It
  looks up the name only and prints nothing of the Secret. A missing one stops the run before anything is changed;
- that each model has a server name, and that no name ends in `:cloud` or `-cloud`;
- after the upgrade, that the gateway accepts each model and finds the key in its Secret.

It never calls your server when you apply. A wrong address, key or model name passes, and shows up on the first
request.

On each request the gateway accepts only `POST /v1/chat/completions` for the model, replaces the model name with
yours and adds your key. With no `secretRef` it removes the caller's `Authorization` header. While
[build agents](build-agent.md) are on, it also removes the `x-api-key` header. It has no other
model to fall back to. `inference.retry` and `inference.timeouts` apply as to any model (see
[`resilience.md`](resilience.md)), so a retry sends the prompt to your server again.

## Errors and what to do

A file that Helm refuses ends `make profile` with Helm's message, then
`the values of this run were refused; nothing was changed`. The messages below are for a provider named `local`.

| Message holds | What to do |
|---|---|
| `at '/providers/local/allowPlainHTTP': value must be true` (or `at '/providers/local': missing property 'allowPlainHTTP'`) | Your URL is `http`. Set `allowPlainHTTP: true`, or use `https` |
| `at '/providers/local/baseURL': '...' does not match pattern` | Fix the URL. The usual causes are a missing `/v1`, a host with no dot such as `localhost`, a port above 65535, or a trailing slash. The message quotes your URL |
| `providers.local.baseURL: must not be a loopback or link-local address` | Use an address that the cluster's gateway pod can reach |
| `providers.local.baseURL: must not name a Service or pod in kagent, ate-system, agentgateway-system, kube-system or the release namespace` | Put your server somewhere else |
| `providers.local.secretRef.name: names a Secret of drydock's own provider keys` | Create a Secret of your own (step 2). If your files set no `secretRef` there, a profile file set it: give your server a provider with a new name |
| `providers.local.secretRef.name: providers.other, of another type, names the same Secret` | Create a Secret of your own (step 2). If your files set no `secretRef` there, an earlier file set it: give your server a provider with a new name |
| `providers.local.baseURL: must not be OpenRouter; use a provider of type openrouter` | Use the [`openrouter` profile](openrouter.md) |
| `at '/providers/local': missing property 'baseURL'` (or `'modelIds'`) | Add the key |
| `at '/providers/local': 'not' failed` | Remove `region` or `hosts` |
| `at '/providers/local/modelIds/local-coder': 'not' failed` | The server name ends in `:cloud` or `-cloud`. Use a model that your server runs |
| `models.local-other: provider "local" has no modelIds entry for it; add the name its server uses` | Add the model's line under `modelIds` |
| `at '/models/local-coder/reasoningEffort': value must be one of` | Use a level up to `xhigh`, or none |
| `models.local-coder.api: decisions needs a provider of type mock or openrouter` | Remove `api: decisions` |

Other failures:

| What you see | What to do |
|---|---|
| `DRYDOCK_PLATFORM=disposable is mock-only` | Use another cluster |
| `the Secret local-model-key, which a selfhosted provider names, does not exist in namespace drydock-inference` | Create it (step 2), or correct `secretRef.name`. Nothing was changed |
| `could not look up the Secret local-model-key in drydock-inference` | Check that the cluster answers and that you may read Secrets in that namespace. Nothing was changed |
| `agentgatewaymodel/local-coder did not report ResolvedRefs=True within 120s` | The Secret has no key `Authorization`, or it was deleted during the run. The release is already upgraded: store the key again (step 2), then run `make profile` again |
| The orchestration filter logs `DRYDOCK_AGENT_DEFINITIONS holds an invalid agent definition` | The filter image is older than the type. Run `make orchestration` |
| A long task loses the start of the conversation (Ollama) | Raise `OLLAMA_CONTEXT_LENGTH` |

A reasoning model may also do worse over a long run of tool calls:
[kagent drops the model's reasoning between tool calls](https://github.com/kagent-dev/kagent/issues/4106), and
that issue is open.

## What is tested

In CI:

- the chart's output and its refusals (`charts/selfhosted_test.go`);
- `make profile`'s handling of the type, with stubbed tools (`profiles/profiles_test.go`);
- the request path through the gateway, with drydock's mock standing in for your server
  (`test/e2e/selfhosted_test.go`).

Not tested:

- vLLM, Ollama or any other real server, with their tool calls, streaming, reasoning and context limits;
- an `https` server with a real certificate;
- the block of step 2.
