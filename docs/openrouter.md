# OpenRouter profile

The `openrouter` inference profile serves models through [OpenRouter](https://openrouter.ai), behind the
same agentgateway as the other profiles. The profile is wiring only: it declares the provider type and the
Secret that holds your key. It names no host and no model. Which models, slugs, hosts and reasoning levels
you serve is your choice, and it lives in your deployment file ([Edit your deployment file](#edit-your-deployment-file),
[`deployment.md`](deployment.md)). A selection that names `openrouter` with no deployment file exits 2.
[`examples/openrouter-deployment.yaml`](../examples/openrouter-deployment.yaml) holds the maintainers' own
choices: eight chat models (DeepSeek, GLM, Qwen, MiniMax and Kimi), one decision model, Jev, which only the
orchestration filter can reach (see [Decision model](#decision-model)), and `sample` on DeepSeek. This page
describes that example's models, because they are the ones that were checked. In December 2026, seven of
its eight chat models are open-weight. MiniMax M4 is not: MiniMax has announced its weights but had not
released them. The OpenRouter key lives in your OS keyring, and only the gateway uses it.

**Every request to an OpenRouter model is billed to the OpenRouter account whose key you stored.**
Nothing in CI, `make up`, `make lint`, `make test` or `make e2e` reaches OpenRouter. CI runs this
profile against the in-cluster mock with a placeholder key. The live check in [Run it](#run-it) is
manual and opt-in.

On its own, this profile serves the three Claude names (`claude-opus-5-6`, `claude-sonnet-5-5`,
`claude-haiku-5-5`) from the mock, not from Anthropic, because the chart's defaults put them there. To run
the OpenRouter models beside the Claude names on your Anthropic key, name both in one selection:
`anthropic,openrouter`. See [Running beside the Anthropic key](#running-beside-the-anthropic-key).

## What the profile does

```
actor (gVisor) -> atenet-egress -> inference-gateway :8080     (unchanged; no OpenRouter key here)
  AgentgatewayModel deepseek-v4-1-flash: provider Openrouter
  model -> deepseek/deepseek-v4.1-flash, provider routing object fixed (see below)
  Authorization: Bearer <the key in Secret openrouter-api-key>
    -> https://openrouter.ai/api/v1/chat/completions
```

- The key reaches the cluster only as a Secret that the gateway reads. No sandbox ever holds it.
- The Secret `openrouter-api-key` in `drydock-inference`, key `Authorization`, holds the raw key. The
  gateway adds the `Bearer ` prefix. The chart only names the Secret. `hack/profile.sh` creates it from
  your keyring when it is missing, and again with `--rotate-keys`. CI stores it on every run.
- Each model has a drydock name (`deepseek-v4-1-flash`) and an OpenRouter slug
  (`deepseek/deepseek-v4.1-flash`), which your deployment file pairs under `providers.openrouter.modelIds`.
  Agents use the drydock name through a kagent `ModelConfig` of the same name, as with every other profile.
  The gateway swaps in the slug.

## Before you start

drydock changes nothing in your OpenRouter account. Do these steps by hand on openrouter.ai first. They
are your main spend and privacy controls. The fixed request settings below back them up. They do not
replace them.

1. Create a key used only for drydock, with a credit limit. The limit caps what this profile can spend.
   drydock does not meter or cap spend for it.
2. In the account's privacy settings, do not allow your prompts and completions to be used for
   training. Do not allow OpenRouter to log them. If the account offers it, allow only
   zero-data-retention endpoints. These settings change over time, so read the current page.
3. If the account offers guardrails, restrict the key to the models and hosts listed on this page.
4. Keep presets out of the account. A preset can change a request's model and routing. The settings
   below are meant to be the only thing that does.

## Run it

```sh
hack/secret.sh set OPENROUTER_API_KEY       # typed or pasted, not echoed; stored in your OS keyring (once)
make up                                     # skip if the cluster is already up
DRYDOCK_VALUES=$PWD/examples/openrouter-deployment.yaml \
  make profile INFERENCE_PROFILE=openrouter # first apply: one keychain prompt, click Allow
make task TASK="Say hello"                  # the live check
```

The file passed here is the tracked example, which is one deployment: the maintainers' choices. For your own
models, copy it outside the repository and edit the copy ([Edit your deployment file](#edit-your-deployment-file)).

- Paste the key as OpenRouter shows it: the raw value, without `Bearer `.
- On macOS the key is stored with no trusted application, so every read shows a keychain prompt. Click
  Allow, never Always Allow. Deny a prompt that appears when you did not just apply a profile.
- Off CI the key is read only while the cluster has no Secret `openrouter-api-key`. A later apply keeps the
  Secret, prints one line that names it and reads nothing. To replace the key, see
  [Switching away](#switching-away).
- An apply checks only that the Secret exists, not that the key in it works. A wrong, expired or revoked key
  goes unnoticed until a model call fails.
- A key exported in your shell is ignored, with a warning that names the variable. Only CI reads the
  environment.
- With no key stored and no Secret in the cluster, `make profile INFERENCE_PROFILE=openrouter` exits 2 before it
  changes anything in the cluster. It prints the store command, `hack/secret.sh set OPENROUTER_API_KEY`.
- With no deployment file, `make profile INFERENCE_PROFILE=openrouter` exits 2 before it reads the keyring,
  because the profile names no host and no model. See [Errors](#errors).
- The profile run ends with `profile.sh: profile openrouter ready; requests to its OpenRouter models are billed to the account whose key you stored`.

### The first live check

`make task TASK="Say hello"` sends a task to `sample`, which the example puts on DeepSeek, through the local orchestration
gateway (see [`orchestrator.md`](orchestrator.md)). `hack/task.sh --agent sample "Say hello"` is the
same call. Run it by hand, never from CI or from an agent session that has no credential. It is the
first time OpenRouter sees what the gateway sends. CI cannot prove that OpenRouter accepts it (see
[What is proved where](#what-is-proved-where)).

- **A good answer** is ordinary prose from the model, and the command exits 0. A reply of
  `DRYDOCK-MOCK-OK model=...` came from the mock. The agent used a Claude name, which this profile
  serves from the mock, so the request never reached OpenRouter. Your deployment file moves `sample`
  onto an OpenRouter model, as the example does.
- **Confirm the model and host** on the Activity page of your OpenRouter account. The request should
  show the model `deepseek/deepseek-v4.1-flash` and one of the [hosts](#the-examples-models) below as the host
  that served it.
- **An error from OpenRouter** usually names the cause in its message. A 404 saying no endpoints were
  found usually means no listed host matched the request's routing settings. A 400 usually means
  OpenRouter refused the request body. See [Errors](#errors).
- When you are done, `make profile INFERENCE_PROFILE=mock` returns to the mock.

## The example's models

The tracked example declares these eight chat models. Your file may declare others, and these notes then
do not apply to them.

| drydock name | OpenRouter slug | Note |
|---|---|---|
| `deepseek-v4-1-flash` | [`deepseek/deepseek-v4.1-flash`](https://openrouter.ai/deepseek/deepseek-v4.1-flash) | the example's `sample` agent uses it |
| `deepseek-v4-1-flash-1214` | [`deepseek/deepseek-v4.1-flash-1214`](https://openrouter.ai/deepseek/deepseek-v4.1-flash-1214) | a pinned December snapshot of `deepseek-v4-1-flash` |
| `deepseek-v4-pro` | [`deepseek/deepseek-v4-pro-0813`](https://openrouter.ai/deepseek/deepseek-v4-pro-0813) | a pinned snapshot; you can rebind the `security-review` persona to it ([`security-review.md`](security-review.md)) |
| `glm-5-3-flash` | [`z-ai/glm-5.3-flash`](https://openrouter.ai/z-ai/glm-5.3-flash) | |
| `qwen4-35b-a3b` | [`qwen/qwen4-35b-a3b`](https://openrouter.ai/qwen/qwen4-35b-a3b) | two listed hosts serve it |
| `minimax-m3-1-flash` | [`minimax/minimax-m3.1-flash`](https://openrouter.ai/minimax/minimax-m3.1-flash) | |
| `kimi-k3-1-pro` | [`moonshotai/kimi-k3.1-pro`](https://openrouter.ai/moonshotai/kimi-k3.1-pro) | a costly one |
| `minimax-m4` | [`minimax/minimax-m4`](https://openrouter.ai/minimax/minimax-m4) | weights announced, not published; one listed host serves it |

Prices change, so this page lists none. Each model's OpenRouter page shows its prices and hosts.

The host notes in this section were checked on 2026-12-23 against OpenRouter's
[live list of zero-retention endpoints](https://openrouter.ai/api/v1/endpoints/zdr). Hosts come and go, so
read that list for the current ones.

- **Kimi** is a costly model. Its output tokens cost many times those of `deepseek-v4-1-flash`,
  `glm-5-3-flash`, `qwen4-35b-a3b` and `minimax-m3-1-flash`. This page does not say whether
  `deepseek-v4-pro` costs more or less than Kimi. Check the OpenRouter page of `deepseek-v4-pro` or Kimi
  before you point an agent at either model. To drop a model, delete its two lines (under `models` and
  under `modelIds`) from your deployment file. Dropping `deepseek-v4-pro` makes a rebinding of
  `security-review` onto it fail to render.
- **Qwen** had two listed hosts, `coreweave` and `deepinfra`, serving it on zero-retention endpoints with
  tool support in December 2026. Check its page. If no listed host serves it, requests for it fail.
- **MiniMax M4** is not published as open weights yet. MiniMax has announced them but had not released
  them in December 2026. One listed host, `fireworks`, served it on a zero-retention endpoint then.
  MiniMax's own API is not in the host list, so no request goes to the lab. Check its page. If
  `fireworks` stops serving it, requests for it fail.
- **DeepSeek V4.1 Flash 1214** is a pinned December snapshot of DeepSeek V4.1 Flash, with open weights.
  In December 2026, eight of the listed hosts served it on zero-retention endpoints: `fireworks`,
  `together`, `deepinfra`, `coreweave`, `parasail`, `crusoe`, `baseten` and `digitalocean`. The unpinned
  `deepseek-v4-1-flash` stays as it is, and `sample` keeps using it. Check its page, as for any pin.
- **DeepSeek V4 Pro** is pinned to a dated snapshot, `-0813`. In December 2026, six of the listed hosts
  served that snapshot, and fewer served the unpinned slug. A fallback stays inside your host list, so a
  pin that no listed host serves makes every request fail. Check its page. To move the pin, edit
  [your deployment file](#edit-your-deployment-file).

The example allows these hosts, one list for every OpenRouter model: `deepinfra`, `fireworks`, `together`,
`parasail`, `baseten`, `crusoe`, `coreweave`, `nebius`, `digitalocean`, `sambanova`, `amazon-bedrock`
and `azure`, plus `typesafe`, which the decision model needs. They are established inference hosts, not
the labs. The list belongs to the provider, so `typesafe` is also an allowed host for the eight chat
models. The profile fixes none of them: `providers.openrouter.hosts` is a key of your file.

Any model your file does not declare gets a 404 `model_not_found` from the gateway. So does the name of the decision
model on the chat listener (port 8080), because it is served only on its own listener.

## Decision model

`jev-1-14` is a different kind of model. It does not write text. A caller sends it a state and one or
more questions, each a choice among named options (or a score, or a yes/no), and it answers each with a
choice, a confidence and, for a choice, a probability per option. Its OpenRouter slug is
[`typesafe/jev-1.14`](https://openrouter.ai/typesafe/jev-1.14), and the host `typesafe` is in the example's
host list for it. OpenRouter listed it at $0.042 per million input tokens and $0 for output on
2026-12-18. Check the page, because prices change.

How it is served:

- It is an `AgentgatewayModel` with `api: decisions` in the chart (`models.jev-1-14.api`), rendered with
  provider `Custom` and the `Decisions` format, because provider `Openrouter` refuses a decisions
  request. It reads the same Secret `openrouter-api-key` as the chat models and carries the same six
  fixed settings from the table below, with the model slug `typesafe/jev-1.14`. No new credential, no new
  provider type and no keyring entry exist for it.
- It accepts only `POST /v1/decisions`. A chat request to it is refused.
- It is attached to a second gateway listener, `decisions`, on port 8081. The chat models are not on that
  listener, and this one is not on the chat listener (8080).
- Only the orchestration filter can reach port 8081. The `inference-gateway` NetworkPolicy gains one
  ingress rule, from the pod labelled `app.kubernetes.io/name: orchestration-filter` in `kagent`, on TCP
  8081 only, and only while `orchestration.enabled` is on and `orchestration.decisionModel` is set.
  Sandboxes, other pods in `kagent` and the egress gateway cannot reach it, and the egress gateway's
  8080 rule is unchanged. No agent can use it: the chart refuses an agent whose model has
  `api: decisions`, and no ModelConfig is rendered for it.
- `orchestration.decisionModel` names it, and the filter gets it as `DRYDOCK_DECISIONS_MODEL`, with the
  gateway URL in `DRYDOCK_DECISIONS_URL`, and the descriptions of the allowed agents the chart declares as
  `DRYDOCK_AGENT_DESCRIPTIONS` (a JSON object, left out when none has a description). `suggest_agent`,
  the filter's read-only tool that uses them, is described in [`orchestrator.md`](orchestrator.md).

The `mock` profile declares the same name, `jev-1-14`, on the mock, with `orchestration.decisionModel`, so
the path can be tested with no key and no spend.

A decision model is served when some file of the run declares one. The `mock` profile file does, on the
mock. The `openrouter`, `anthropic` and `bedrock` profile files do not, so under those selections your
deployment file declares it, as the example does (`jev-1-14` with `api: decisions` on `openrouter`, and
`orchestration.decisionModel: jev-1-14`). A deployment file with no decision model under `openrouter`,
`anthropic,openrouter` or `bedrock,openrouter` serves none. `anthropic` or `bedrock` alone serves none
either, unless your file declares one that the mock or `openrouter` provider backs.

What the live check proves, and what it does not. With the `openrouter` profile and the example applied and the
orchestration gateway up, ask an MCP client registered as in [`orchestrator.md`](orchestrator.md) to call
`suggest_agent` with a short task, from a session you run by hand. A result with `"source":"decision-model"`
and `"model":"jev-1-14"` shows that OpenRouter accepted the key and the request on its decisions
endpoint. On the Activity page of your OpenRouter account, the request should show the model
`typesafe/jev-1.14` and the host `typesafe`. The same call also checks that the gateway opens TLS to
OpenRouter through provider `Custom`. CI never does this: it proves the rendering and the gateway path
against the mock only.

**Passed on 2026-12-19.** The live check ran on kind with agentgateway 1.8.1 and the chart at PR #61.
`suggest_agent` returned `"source":"decision-model"` and `"model":"jev-1-14"`, with probabilities the mock
never gives. This showed four things:

- OpenRouter accepts the fixed routing object on the decisions endpoint. That includes
  `data_collection: "deny"`, `zdr: true` and the host list with `typesafe`.
- So on that date OpenRouter treated TypeSafe's endpoint as zero-retention.
- OpenRouter accepts `models`, `route` and `preset` as `null` and `plugins` as `[]` there.
- agentgateway reaches `https://openrouter.ai/api/v1` through provider `Custom`.

OpenRouter can change any of this, so run the check again after you change the routing settings or the
pins.

If a later run fails, the answer shows which side refused:

- **OpenRouter refused the request.** You get an OpenRouter error body: a JSON `error` object, a 400, 401
  or 404. The connection worked. If TypeSafe's endpoint stops counting as zero-retention, `suggest_agent`
  returns this kind of error instead of an answer. That is the safe failure, and the chart does not work
  around it.
- **The gateway could not connect.** You get a 5xx or a connection error (a TLS or upstream-connect
  failure) with no OpenRouter error body, and no request on your OpenRouter Activity page.

The task text a caller passes to `suggest_agent` leaves the cluster for OpenRouter, like any other prompt
to this profile ([Where your data goes](#where-your-data-goes)).

## What the gateway fixes on every request

The chart sets these fields on each OpenRouter model, whatever the client sent. They are in the
template, not in the values. The only value that reaches them is the host list, and no key loosens the
rest. A `<model>.max` gateway model ([An agent's level](#an-agents-level)) carries the same fields and also
sets `reasoning` to `{"effort": "max"}`.

| Field | Value | Why |
|---|---|---|
| `model` | the model's slug | the drydock name never reaches OpenRouter, and a client cannot pick another slug |
| `provider` | `{"only": [<hosts>], "allow_fallbacks": true, "data_collection": "deny", "zdr": true}`, replacing any `provider` object the client sent | see below |
| `models`, `route`, `preset` | set to `null` | each can change routing or spend on OpenRouter (fallback models, the routing mode, an account preset), so no client value for them gets through |
| `plugins` | set to an empty list (`[]`) | billed plugins such as web search can add spend, so no client value gets through. The value is an empty list and not `null`, because OpenRouter refuses `"plugins": null` with a 400 |

The gateway writes all four of `models`, `route`, `plugins` and `preset` into every request it sends to
OpenRouter, whether or not the client set them. The model resource has no way to remove a key. So each
one must carry a value that OpenRouter accepts and that does nothing: `null` for three of them, an
empty list for `plugins`.

The `provider` object has four keys. OpenRouter's
[provider routing](https://openrouter.ai/docs/features/provider-routing) documentation describes them.

- `only` is the host list above. OpenRouter serves the request from one of those hosts or not at all.
- `allow_fallbacks: true` lets OpenRouter try another host of that list when one refuses the request
  before answering, for example with a 429. The list is the limit: by OpenRouter's documentation, a
  fallback stays inside `only`. One request's prompt can therefore reach two listed hosts, the one that
  refused and the one that answered. With no listed host left, the request fails.
- `data_collection: "deny"` allows only endpoints whose provider does not collect your data.
- `zdr: true` allows only zero-data-retention endpoints, as OpenRouter classifies them.

With fallbacks off, each request would go to one host, and that host's rate limit would fail the call.
Failover happens inside OpenRouter, before the answer begins. Once a host has accepted a request, a later failure
arrives inside the answer and nothing retries it. The gateway's own retry is a separate, opt-in setting
([`resilience.md`](resilience.md#refused-model-calls)). The example deployment file turns it on.

drydock has not tested the failover itself: a provider's refusal cannot be forced on demand. It rests on
OpenRouter's documentation, as does the statement that a fallback stays inside `only`.

The chart renders the same entries into both the `transformations` and the `finalTransformations`
lists, so the gateway applies them before and after it converts a request to chat completions. The chart
does this because the gateway also accepts Anthropic Messages and OpenAI Responses requests. The entries
are a second guard. The first guard, in the next paragraph, keeps those two formats from reaching the
model at all.

OpenRouter models accept only `POST /v1/chat/completions`. Each carries an `authorization` policy, fixed
in the template with no value key. The policy allows a request only when its method is `POST` and its
path is `/v1/chat/completions`. The gateway refuses a request in the Anthropic Messages or OpenAI
Responses format to an OpenRouter model and never sends it on. OpenRouter serves both endpoints too, and
nothing shows that the routing rules above govern them. They would bypass those rules. A kagent agent
on an OpenRouter model must therefore use the OpenAI-compatible `ModelConfig`, as the chart's do. Models on
the `anthropic` and `bedrock` providers accept Anthropic Messages as well and nothing else
([`bedrock.md`](bedrock.md#what-the-profile-does)). Models on the mock are not restricted.

Other details:

- `require_parameters` is not set. Setting it would restrict routing to hosts that support every
  parameter kagent's client sends. With a host list and zero retention already narrowing the choice,
  the restriction can leave no eligible host.
- The `x-drydock-via` header belongs to the mock profile. It is not sent to OpenRouter.
- The chart refuses slugs with a variant suffix (such as `:online` or `:nitro`) and `@preset/...`
  slugs. Each would change routing or billing outside the fixed settings.

The chart blocks only `models`, `route`, `plugins` and `preset`. A client can still send
`web_search_options`, which can turn on billed web search for models with native search, and `n`, which
asks for several completions. Nothing but the credit limit on the key caps `max_tokens` or `reasoning`.
Set a credit limit on the key ([Before you start](#before-you-start)).

The decision model carries the same six settings, and its own `authorization` policy admits only
`POST /v1/decisions`. It is the one OpenRouter model that does not accept `POST /v1/chat/completions`.

The profile moves no agent. The chart's `sample` agent runs on `claude-opus-5-6`. The example's
`agents.sample` block moves it onto `deepseek-v4-1-flash`, under every selection that names `openrouter`.
Delete that block from your copy to keep `sample` on a Claude name. Applying `mock`, `anthropic` or
`bedrock` without the file puts `sample` back on `claude-opus-5-6`. Other agents keep the model they name.
Under `openrouter` alone, the mock answers an agent that names a Claude name.

## Where your data goes

In December 2026, seven of the example's eight chat models were open weights from Chinese labs (DeepSeek,
Qwen, Z.ai, MiniMax and Moonshot). The eighth, MiniMax M4, is also from a Chinese lab, and its weights were
announced but not published. Your requests go to the hosts in your deployment file, through OpenRouter, on
zero-retention endpoints. Pick the models and hosts you are willing to send your prompts to.

- The labs' own APIs are not in the example's list, so no request goes to them.
- There is no fallback outside the list. OpenRouter can try a second listed host when one refuses, so one
  request's prompt can reach two listed hosts, both on zero-retention endpoints.
- drydock does not choose or check the region in which a host runs your request.

This does not cover:

- OpenRouter itself. It sees every prompt and reply. Its terms and your account settings govern how it
  handles them ([Before you start](#before-you-start)).
- Each host's practices beyond OpenRouter's own zero-retention classification, which drydock relies on.
- Anything an agent puts in a prompt, such as file contents or tool output. It leaves your machine.
- The gateway's own outbound traffic. The chart has no egress policy for the gateway, so nothing in the
  cluster stops a compromised gateway from sending the key or the prompts elsewhere (see
  [`architecture.md`](architecture.md#known-gaps-stated-plainly)).

## Edit your deployment file

Slugs, hosts, models and reasoning levels are data, and OpenRouter changes them often. They live in your
deployment file, a plain Helm values file that `DRYDOCK_VALUES` names. Neither the chart nor the profile
holds them. [`deployment.md`](deployment.md) walks through writing one, setting a level, defining a
persona and rebinding a shipped one. This page has the rules for the file and the
OpenRouter-specific checks.

An annotated example, placeholders only:

```yaml
providers:
  openrouter:
    hosts: [<host-slug>, <host-slug>]       # required: the hosts every OpenRouter model may use
    modelIds:                               # required: key = drydock model name
      <alias>: <author>/<model-slug>
models:
  <alias>: {provider: openrouter}           # one entry for each alias in modelIds
```

The file. This part covers `DRYDOCK_VALUES` under every selection, not only `openrouter`: every
selection except `bedrock` cites this page in its messages, `mock` and `anthropic` included.

- `DRYDOCK_VALUES` names the deployment file, and every selection reads it, `mock` and `anthropic`
  included. When it is unset or empty, no file is read and the script prints
  `no deployment file (DRYDOCK_VALUES is not set): installing the chart defaults for <selection>`, except
  that a selection naming `openrouter` exits 2 instead ([Errors](#errors)). There is no default path,
  except for `bedrock` ([`bedrock.md`](bedrock.md#the-private-file)), whose file also counts as the
  deployment file of `bedrock,openrouter`. Set the variable for the one
  command and do not export it. An exported file reaches every `make profile` run, so one written for
  `bedrock` would reach an `openrouter` run, and the install would fail on a provider with no type.
  [`make apply`](deployment.md#apply-with-one-command) takes the files from `apply.env` and refuses to run
  with the variable set.
- It may hold 1 to 16 absolute paths separated by `:`. The script prints
  `applying the deployment file after the profile files, the last one winning: <path>`, with "files" and
  the paths separated by spaces when there are several. They go to Helm as `-f`, after the profile files
  and in the order written, so the last one wins. Helm merges maps and replaces lists. A path that
  contains `:` cannot be named, because `:` is the separator.
- The list is judged as a whole, before the keyring and before any cluster call. An empty element (a
  leading, trailing or doubled `:`), a relative path, a seventeenth file or a comma in any element exits 2
  with a message that names the problem and this page. A comma is refused because Helm's `-f` would read
  it as several files. The same refusal applies to a comma in a file's resolved physical path, which
  `hack/profile.sh` sees only after it follows a link, and to the `bedrock` default path.
- Each path must name an existing regular file that is yours, is not a link and is not writable by its
  group or by others. Under the other selections a link is refused as a symbolic link, before the
  location is looked at. Under `bedrock` the location is checked first, so a link into a repository gets
  the "resolves to" message. A resolved path with a newline in it is refused. Any of these file checks,
  and the location rule below, exits 1 before Helm runs (a comma exits 2, as above). A file that is set
  but missing stops `mock` and `anthropic` too. Outside `bedrock`, every file check runs right after the
  list is split, before any tool, cluster call or keyring read. Under `bedrock` the order is unchanged.
- Where it may live depends on the selection. Under a selection that names `bedrock`, every file must
  lie outside the repository and outside every git work tree, as in
  [`bedrock.md`](bedrock.md#the-private-file), because a real AWS account, ARN, region or Bedrock model
  ID must never enter any repository. Under the others, a file outside every git work tree is accepted.
  A file inside a work tree, this repository included, is accepted only when git tracks it there. A
  tracked file with uncommitted edits is fine. Tracked means that git, run from the file's physical
  directory, lists exactly one entry for exactly that path, and that it is a regular file: a tracked
  directory, link or submodule of that name does not count. An untracked or ignored file inside a work
  tree is refused. So is a file inside a nested repository that the outer work tree does not track as a
  submodule (a real submodule passes). On a case-insensitive file system, a path typed in a different
  case from git's tracked path is refused. A file reached through a link is refused when its path as
  typed and its physical path are not in the same git work tree: name the physical path. Without `git`
  installed, a run with a deployment file stops at the file check. Under `bedrock` the file check skips only
  the work-tree check, as [`bedrock.md`](bedrock.md#the-private-file) says, and the run then stops at the
  chart check, which needs `git` too. The reason is the threat model: it
  trusts the tracked files of the commit you checked out and distrusts the repository's other files.
  Slugs and hosts are public, and no chart value key can hold a credential. A work-tree root that is a
  symlink is accepted, and so is a linked worktree of the same repository nested in the checkout. A tracked
  file reached through a symlinked directory into another work tree (a dotfiles `~/.config`) stays refused:
  name the physical path. A `.` or `..` component in a path exits 2. A work tree that git places somewhere
  other than where the nearest `.git` above the file is, as a configured `core.worktree` or a planted
  repository can do, is refused, so a planted repository config cannot steer the check.
- Under a selection that names `openrouter` the file must hold `hosts`, `modelIds` and the `models` that
  use them, because the profile holds none. It can also hold agents, reasoning levels, the decision model
  and inference settings. Under a selection without `openrouter` it is useful for agents, reasoning
  levels, inference settings and models that the mock serves. A file there that serves an
  OpenRouter model is refused before any change and before the keyring ([Switching away](#switching-away)).
  Every selection accepts a [`selfhosted`](selfhosted.md) model.
  Helm merges whatever is in the file. The chart's schema is closed and has no key that can hold a
  credential.

The chart's schema checks the values, and the render checks them again. Skipping schema validation does
not get past the render's checks. The render's messages name the key and never repeat the value.

- A drydock name is lowercase letters, digits and hyphens. It starts and ends with a letter or a digit,
  has at most 63 characters, and does not end in `-` and eight digits (a date suffix).
- A slug is `<author>/<model>`, at most 128 characters, matching
  `^[a-z0-9][a-z0-9-]*/[a-z0-9][a-z0-9._-]*$`. It has no colon and no leading `@`, which is why variants
  and presets are refused.
- `hosts` has 1 to 32 distinct entries of at most 64 characters. Each entry matches
  `^[a-z0-9][a-z0-9-]*(/[a-z0-9][a-z0-9.-]*)*$`. It is an OpenRouter provider slug, or an endpoint tag,
  which adds `/segment` parts to a slug.
- Every model of the provider needs a `modelIds` entry. Without one, the render fails with
  `models.<m>: provider "<p>" has no modelIds entry for it; add its OpenRouter model slug
  (docs/openrouter.md)`.
- `baseURL` accepts only the in-cluster mock endpoint. CI uses it to point the provider at the mock.
  No file can send your key to another host.
- `region` is refused.

`make profile` applies the chart defaults, the profile files and your files of that run, plus the two
carried keys (see [Use your own deployment file](#use-your-own-deployment-file)), so an
alias you delete from the profile or from your file is gone at the next run. Before any keyring read
or change, the script asks Helm what the values come to, offline. A file that the schema or a template
refuses ends the run with exit 1, Helm's message and "nothing was changed". See [Switching away](#switching-away).

**Rename `claude-opus-5-5` in your copy.** The chart's Opus name is now `claude-opus-5-6`. A copy of an
earlier example sets `models.claude-opus-5-5.reasoningEffort`. Rename that key to `claude-opus-5-6`, or the
run is refused before anything changes:

```
- at '/models/claude-opus-5-5': 'anyOf' failed
  - at '/models/claude-opus-5-5': missing property 'provider'
  - at '/models/claude-opus-5-5': got object, want null
```

[`deployment.md`](deployment.md#opus-is-now-claude-opus-5-6) has the other places the name can appear.

### Use your own deployment file

The tracked example, [`examples/openrouter-deployment.yaml`](../examples/openrouter-deployment.yaml),
holds the maintainers' own choices: the hosts, the slugs, the eight chat models, the four `xhigh` levels,
`high` on Opus, the decision model and `sample` on DeepSeek. The file is there to copy and edit, and nothing
reads it unless you pass it. Passing it unchanged gives the maintainers' own setup.

1. Copy it outside the repository, or into your own repository, and edit it. Change models, hosts,
   levels or agents:

   ```sh
   install -d -m 700 ~/.config/drydock
   install -m 600 examples/openrouter-deployment.yaml ~/.config/drydock/deployment.yaml
   ```

   If `~/.config` is inside a dotfiles work tree, and git does not track the file there, the script
   refuses the path and says so. Use a directory that is not.

2. Apply it for that one command:

   ```sh
   DRYDOCK_VALUES=$HOME/.config/drydock/deployment.yaml make profile INFERENCE_PROFILE=openrouter
   ```

3. To layer a second file, for example a shipped persona or a team's agents beside your models, list
   both. The last one wins:

   ```sh
   DRYDOCK_VALUES=$PWD/charts/drydock/personas/review.yaml:$HOME/.config/drydock/deployment.yaml \
     make profile INFERENCE_PROFILE=openrouter
   ```

Your file holds the whole OpenRouter model list: the profile holds none, so a model you leave out is not
served. [`deployment.md`](deployment.md) has the rest.

**Before you upgrade to this version.** The `openrouter` profile no longer holds your models, hosts or
levels, so a run needs your file ([Upgrading from an earlier version](deployment.md#upgrading-from-an-earlier-version)
has the whole list of changes). Separately, `make profile` used to keep whatever you added to the release
by hand. It now applies only what its run declares, and carries forward only `orchestration` and
`subscription`. A persona you installed with `helm upgrade -f charts/drydock/personas/<x>.yaml`, and any
`inference`, `resilience` or other setting you put there, is removed at the next `make profile` unless a
deployment file holds it. The script logs what left the release. Put each one into your deployment file
first. To see what the release holds today (read-only, no credential):

```sh
KUBECONFIG=.kube/config .bin/helm get values drydock -n drydock-inference -o json |
  .bin/jq '{agents: (.agents // {} | keys), models: (.models // {} | keys),
            other: (keys - ["agents","models","providers","orchestration","subscription"])}'
```

For each persona it lists, add the file to
`DRYDOCK_VALUES` (`...:$PWD/charts/drydock/personas/<x>.yaml`) or copy its block under `agents`. Add
each key under `other` to your file. Then run `make profile` with the file once, before you update, to see
that it changes nothing. If a run drops something you wanted, add it to the file and run again, or restore
the previous release with `helm rollback drydock <revision> -n drydock-inference`. A persona of your own
needs no list entry: declaring it makes it callable through the gateway
([Admit it](deployment.md#admit-it)).

**Two keys are carried, not declared.** `orchestration` (without `decisionModel` and `privateRepositories`)
and `subscription` belong to `make orchestration` and `make subscription-image`. `make profile` copies the
rest of both from the release's previous values, and says so with the key names only, for example
`carrying from the release, which make orchestration and make subscription-image own: orchestration (allowedAgents enabled hostname),
subscription (enabled image)`. So a value written to one of them, by those targets or by a deployment
file, is kept until something overwrites it. A key that your file once
wrote there does not go when you delete it from the file. To change `orchestration.allowedAgents`, write the
complete list in the file: the file's list replaces the carried one. A name you drop from it stops being
callable, unless your values declare an agent of that name. Rerunning `make orchestration` does not clear it
either: it rewrites the gateway's own
keys (`enabled`, `hostname`, `tlsSecretRef`, `publicPort`, `filterImage`, `allowedSubjects`) and leaves a
list it finds. To change any other carried key, set it in the file, or run `make subscription-image` for
the `subscription` keys it writes.

### Reasoning effort

A level can sit in two places. `models.<alias>.reasoningEffort` is the default for every agent that uses
the model and states none of its own. `agents.<name>.models[].reasoningEffort` is that agent's level, and it
wins over the model's ([An agent's level](#an-agents-level)).

`models.<alias>.reasoningEffort` is one of `none`, `minimal`, `low`, `medium`, `high` or `xhigh`, or `null`.
The chart renders it into the `spec.openAI.reasoningEffort` of that model's `ModelConfig`. The decision
model refuses any value but `null`. Which levels a model or a host accepts is the provider's business, and
the chart does not check it. [`charts/drydock/README.md`](../charts/drydock/README.md#reasoning-effort)
shows how to set and clear a level on a running release.

**The chart sets no level on a model.** Neither `values.yaml` nor a profile sets one. A model has a level
only when a deployment file sets it, and `claude-opus-5-6` is no exception. The example sets five. This
table is the one place that lists them, with the reason for each choice. "Provider default" is what
OpenRouter's public model list said on 2026-12-19 (for Opus, what Anthropic documents). drydock has not
verified any of it.

| Model | Level in the example | What it does | Provider default |
|---|---|---|---|
| `claude-opus-5-6` | `high` | meant to raise it; Anthropic accepts it, but nobody has measured its effect; the mock ignores it | medium |
| `deepseek-v4-1-flash`, `deepseek-v4-1-flash-1214`, `deepseek-v4-pro` | `xhigh` | requests with it returned 200 with no error. No measurable effect on reasoning in the [2026-12-20 check](#live-check-2026-12-20). `xhigh` is not in the levels OpenRouter lists for these models. DeepSeek's API reference maps `xhigh` to `high`; how OpenRouter treats it on other hosts is not published | high |
| `qwen4-35b-a3b` | `xhigh` | requests with it returned 200 with no error. Fewer reasoning tokens with a level than without, in both trials of the [2026-12-20 check](#live-check-2026-12-20) | high |
| `minimax-m3-1-flash`, `minimax-m4` | none | they list `xhigh`, but their default `max` is above it, and `xhigh` is the highest level a model's `ModelConfig` can state, so a level on the model would lower it | max |
| `glm-5-3-flash`, `kimi-k3-1-pro` | none | their default `max` is above `xhigh`, the highest level a model's `ModelConfig` can state, and they do not list `xhigh`. OpenRouter does not publish how it translates an unlisted level, so a level on the model would be equal or lower, never higher | max |
| `claude-sonnet-5-5`, `claude-haiku-5-5` | none | the example leaves them at the provider's default | |
| `jev-1-14` | none | the decision model refuses a value | |

Under the example, `sample` states no level and runs on `deepseek-v4-1-flash` at the model's `xhigh`. A
shipped persona states its own level ([An agent's level](#an-agents-level)). If you rebind
`security-review` onto `deepseek-v4-pro` with an entry that states none (see
[`deployment.md`](deployment.md#rebind-a-shipped-persona)), it runs at the model's `xhigh`.

**When a level turns on.** A level turns on at the first apply of a file that sets it. The chart's defaults
set none, so an Opus model with no agent level runs at the provider's default until your file sets one.
A shipped persona file does set one: installing or upgrading `review`, `security-review`,
`security-verify`, `threat-model` or `finding-check` runs its Opus calls at `high`, on a billed Claude backend too
(`anthropic` or `bedrock`, alone or in a combination). Each of these upgrades
the release: `make profile` (which applies exactly the files of its run with `--reset-values`),
`make subscription-image`, `hack/local-gateway.sh`, `hack/orchestration-kind.sh`, and the persona and
resilience upgrade commands in these docs (the others pass `--reset-then-reuse-values`).

**Change a model's level you took from the example.** Edit your copy of the file. A run applies only its own files,
so the file is the one place where a level lasts, and a level that you set on a running release by hand
lasts only until the next `make apply` or `make profile`.

**Cost and latency.** On a billed profile a level can raise both, on every agent turn that uses the model.
For Opus at `high` that is expected and unverified. For the four `xhigh` models the
[2026-12-20 check](#live-check-2026-12-20) measured no rise in reasoning tokens. Reasoning tokens count against the reply's token limit, so a reply that stops short or ends in cut-off JSON
is the sign of a level that is too high for that limit
([`maxOutputTokens`](deployment.md#set-the-output-limit-of-a-model) sets it for agents). OpenRouter's documentation says `xhigh` can take
most of the output limit. In the [2026-12-20 check](#live-check-2026-12-20) no reply from the four `xhigh`
models was cut off at a limit of 6000 tokens. On a longer prompt a level of `high`, `xhigh` or `max` can spend
the whole token limit on reasoning and return no answer ([2026-12-21 check](#live-check-2026-12-21)).

**Turn a model's level off.** Delete the `reasoningEffort` line from your file, or set it to `null` to be
explicit (a later file can use `null` to switch off a level that an earlier file set). This does not change a
level that an agent states. Two ways:

- In a deployment file, named in `apply.env` or in `DRYDOCK_VALUES` for the command. This lasts: every
  `make apply` or `make profile` that reads the file applies it.

  ```yaml
  models:
    deepseek-v4-pro:
      reasoningEffort: null
  ```

- On the running release with `--set models.<alias>.reasoningEffort=null` (the upgrade command in the chart
  README). This lasts only until the next `make apply` or `make profile`, which drops everything you set by
  hand, so only a deployment file lasts.

After either, read the level back:

```sh
.bin/kubectl --kubeconfig .kube/config --context kind-drydock -n kagent \
  get modelconfig <alias> -o jsonpath='{.spec.openAI.reasoningEffort}'
```

It prints nothing when no level is set. Read the level back after each change. The chart tests prove the render, which is that a `null`
removes a level and changes nothing else.

**Bedrock.** The `bedrock` profile sets no level either. Opus carries one there only if the file you pass
sets it, on the model or on an agent. See [`bedrock.md`](bedrock.md#reasoning-effort).

**What is proved where.** The render, the opt-out by `null` and the fact that the chart's defaults and the
profile files hold no level on a model are proved by chart tests. CI, against the mock, uses the example as the
fixture of its OpenRouter run. It proves that a `sample` task under it arrives at the mock's OpenRouter
route with `xhigh`, that Opus's `high` and the Sonnet and Haiku agents' lack of a level reach the mock as
the example sets them, and that the installed ModelConfigs read back the table. What requests with
`xhigh` did on the four models is in the
[live check of 2026-12-20](#live-check-2026-12-20) below, with the later runs of Opus at `high` on Anthropic.
[What is proved where](#what-is-proved-where) lists what is still open.

#### An agent's level

An agent states its level beside the model it names:

```yaml
agents:
  security-audit-max:
    models:
      - use: deepseek-v4-pro
        reasoningEffort: max
```

The value is one of `none`, `minimal`, `low`, `medium`, `high`, `xhigh` or `max`, or `null` for none. The
agent's level wins over the model's. An agent with a level uses a `ModelConfig` named `<model>.<level>`, one
for each pair that some agent states, so two levels of one model need no second model key. An agent with
none uses the model's own `ModelConfig`, at the model's level if it has one.

- `none` to `xhigh` are the levels kagent's `ModelConfig` has. That `ModelConfig` states the level and kagent
  sends it as `reasoning_effort`. The gateway has nothing new.
- `max` is not one of them, so the gateway sets it. The release gains a gateway model `<model>.max`: the
  same route, slug, key and fixed fields as `<model>`, plus `"reasoning": {"effort": "max"}`, which
  replaces a `reasoning` object the caller sent. The agent's `ModelConfig` names `<model>.max` and states no
  level. Any caller of the chat listener can name `<model>.max`, as any other model. The gateway does not
  remove a `reasoning_effort` that a direct caller sends beside it, and which of the two OpenRouter would
  follow has not been checked.
- `max` works only on an OpenRouter model. The chart refuses it on any other (`anthropic`, `bedrock`, `mock`).

**Levels a caller may choose.** An agent's entry can also list `allowedEfforts`, 1 to 7 of the same levels,
none repeated and none equal to the agent's own level (its `reasoningEffort`, else the model's). The agent
must also set `workspace: true`, because a level is chosen only for a repository run:

```yaml
      - use: deepseek-v4-pro
        reasoningEffort: xhigh
        allowedEfforts: [high, max]
```

For each listed level the release holds an AgentTemplate `<agent>.<level>`, the agent's template with the
`ModelConfig` `<model>.<level>`, and for `max` the gateway model `<model>.max`. There is no further `Agent`
object. An MCP client chooses one for a repository run
([Choose the reasoning effort](orchestrator.md#choose-the-reasoning-effort)). `max` needs an OpenRouter model
here too, and `<agent>.<level>` must be at most 63 characters. `security-audit` and `general-deep` list
`high` and `max`.

The shipped persona files state these levels, so each file says how its agent thinks:

| Persona | Level |
|---|---|
| `security-audit-max` | `max` |
| `security-audit`, `general-deep`, `general-fast`, `docs-check` | `xhigh` |
| `review`, `security-review`, `security-verify`, `threat-model`, `finding-check` | `high` |
| `triage`, `test-gaps` | none: they run at the provider's default |

A later file that sets `agents.<name>.models` replaces the whole list, the level included, because Helm
replaces lists. State the level in that entry to keep one; without it the agent runs at the new model's level.

#### Live check, 2026-12-21

**Live check, 2026-12-21.** One prompt (audit one 90-line Go file) went to `deepseek-v4-pro` through the inference
gateway, with `max_tokens` 48000. Reasoning tokens per run, and how many of the 12 distinct issues seen across all
runs each finished answer named (matched roughly by title):

| Level | Runs | Reasoning tokens | Issues named | No answer |
|---|---|---|---|---|
| low | 2 | 16783, 20517 | 7, 6 | 0 |
| high | 3 | 9687, 44203, 48000 | 8, 7 | 1 (token limit) |
| xhigh | 3 | 43054, 34089 | 7, 11 | 1 (the client gave up after 520 seconds) |
| max | 6 | 35395, 38012, 29036, 41987, 48000, 48000 | 10, 9, 8, 9 | 2 (token limit) |

Three of the six `max` runs sent the `reasoning` object and three `reasoning_effort`; both returned 200. Runs landed on
different hosts. `low` used less than most others; `high`, `xhigh` and `max` overlap, so this small check does not
prove that `max` finds more. A level this high can spend the whole token limit on reasoning and return no answer.
An agent run of the persona on a live model has not been done.

#### Live check, 2026-12-20

This record is history. It measured the levels that the example now holds: before this version, the chart's
`values.yaml` and `openrouter.yaml` shipped them as defaults. The numbers describe those levels on those
models, wherever they are set.

**Ran on 2026-12-20.** The check ran on kind with kagent 1.1.0, Agent Substrate 1.1.0, agentgateway 1.8.1
and the chart at PR #68, under the `openrouter` profile alone. So the mock served `claude-opus-5-5`, and
nothing went to Anthropic or Bedrock. It showed:

- After `make profile INFERENCE_PROFILE=openrouter`, the ModelConfigs read back `high` on `claude-opus-5-5`,
  `xhigh` on the four models of the table and no level on the other six. (The example now sets those
  same levels, with the Opus one on `claude-opus-5-6`.)
- Two agent tasks through the orchestration gateway (`hack/task.sh`) worked. A `sample` task on
  `deepseek-v4-1-flash` returned a correct answer, with HTTP 200 from OpenRouter and 171 reasoning tokens of
  326 output tokens. A `security-review` task on `deepseek-v4-pro` over a small diff returned complete, valid
  JSON with the expected finding in 19 seconds, with 688 reasoning tokens of 901 output tokens and finish
  reason `stop`.
- A direct comparison, through an operator port-forward to the inference gateway, sent the same prompt to
  each of the four `xhigh` models with `reasoning_effort` unset, `high` and `xhigh`, two trials each, with
  `max_tokens` 6000 (24 requests). All 24 returned 200 with finish reason `stop`, and none was cut off.
  Reasoning tokens, trial 1 and trial 2:

| Model | unset | `high` | `xhigh` |
|---|---|---|---|
| `deepseek-v4-1-flash` | 1346, 1791 | 2012, 3674 | 2369, 1799 |
| `deepseek-v4-1-flash-1214` | 809, 662 | 542, 610 | 691, 621 |
| `deepseek-v4-pro` | 2537, 3712 | 2788, 2020 | 2035, 2432 |
| `qwen4-35b-a3b` | 1012, 1036 | 794, 858 | 767, 804 |

All requests that carried `xhigh`, on all four models, returned 200 with no error.

For the three DeepSeek models, no increase in reasoning from `xhigh` over `high`, or over no level, shows:
two runs of the same setting differ as much as any two settings do. Two trials on one prompt cannot prove
that the level does nothing, so read it as no measurable effect in this check.

`qwen4-35b-a3b` differs. With a level set it used fewer reasoning tokens than with none, in both trials,
and `xhigh` was about equal to `high`. Two runs of one setting differed by 24 to 64 tokens, and any run
with a level against any run without one by 154 to 269. Two trials on one prompt cannot establish this. It also sits oddly with
the provider default the table lists for Qwen, and this check cannot explain it.

The data cannot tell a level that was applied from one that was accepted and ignored.

This check did not include `claude-opus-5-6` at `high` against Anthropic. That ran on 2026-12-23, in six runs of
[`finding-check`](security-audit.md#check-the-findings-with-a-second-model) with the default limit of 32000
output tokens. Anthropic accepted the level, and all six replies were complete to their last line. In an earlier
trial at the same level, when the limit was 4096, one reply of four came back empty, probably because reasoning
used up the limit. The reasons that Anthropic gave for ending each reply were not read, six runs do not show that
no reply is ever cut short, and there was no run without a level to compare with.

Not yet run:

- Anything on Bedrock.
- A large diff through `security-review` at `xhigh`.

## Switching away

`make profile INFERENCE_PROFILE=mock` (or `anthropic`, or `bedrock`) leaves no OpenRouter model and puts
`sample` back on `claude-opus-5-6`. The script has no removal code. A run applies the chart
defaults, the profile files and your deployment files (and carries only `orchestration` and
`subscription`), and none of them declares an OpenRouter model under
that selection, so the new release holds none. Switching away needs no OpenRouter key.

- A deployment file that serves an OpenRouter model, a decision model included, is refused under `mock`,
  `anthropic` or `bedrock`, before any change and before the keyring. Only the `openrouter` profile declares
  the provider's type, so Helm refuses a file that leaves the type out with
  `at '/providers/openrouter': missing property 'type'`, exit 1. If the file declares the type itself, the script
  names the type and exits 2. Pass the run without that file, or take `providers.openrouter`, its models and
  whatever names them (agents, `orchestration.decisionModel`) out of it. A [`selfhosted`](selfhosted.md) model
  is accepted under every selection.
- The script asks Helm what the values come to, offline, after the key presence check and before any
  keyring read. A file that Helm refuses ends the run with exit 1, Helm's message and "nothing was
  changed".
- The script logs what left the release since the last apply, one line for models and one for agents,
  only when something left: `removed since the last apply, which the values of this run no longer declare,
  models: <names>` (and `... agents: <names>`).
- After the upgrade, an `AgentgatewayModel` in the namespace that the values do not declare is an error
  (exit 1; the release has been upgraded by then) that names the objects and the `kubectl delete` command.
  It is one that a failed upgrade left, or that someone applied by hand, and a request to an OpenRouter one would still reach OpenRouter with the stored key.
- The decision model follows the files of the run. The `mock` profile file declares `jev-1-14` on the mock,
  and the `openrouter`, `anthropic` and `bedrock` profile files say nothing of it. So `anthropic` or
  `bedrock` alone has none: no decision model, no `decisions` listener and no `mock-llm` remain. `mock`
  points it at the mock. Under a selection that names `openrouter` it is served only when your file
  declares it, as the example does. The script does not carry `orchestration.decisionModel` from the old
  release, so it names a model only when the new run's files declare one. `orchestration` and
  `subscription` are the two keys the script does carry.
- A persona that still uses a removed model makes the dry run fail with the chart's message,
  `agents.<n>.models: "<m>" is not declared under models`, and nothing is changed. A persona is in the
  files of the run or it is not installed, so leave its file out of `DRYDOCK_VALUES` for the switch, or
  point the agent at another model in the file. A shipped persona on a Claude name, `security-review`
  included, installs under every selection, so only a rebinding onto an OpenRouter model needs this: drop
  the rebinding from the file for the switch. See
  [`security-review.md`](security-review.md#install-the-agents).
- From `anthropic,openrouter`, switching to `anthropic` or `mock` leaves no OpenRouter model the same way.
  Switching to `openrouter` moves the Claude names to the mock. The table in
  [Switching away from the combination](#switching-away-from-the-combination) has the three cases.
- The Secret stays, as `anthropic-api-key` does. Nothing uses it once the models are gone. To delete it:

  ```sh
  KUBECONFIG=$PWD/.kube/config .bin/kubectl -n drydock-inference delete secret openrouter-api-key
  ```

- To rotate the key, create a new one on openrouter.ai and run `hack/secret.sh set OPENROUTER_API_KEY`. Then
  run `hack/profile.sh --rotate-keys openrouter` (or your pair), with the same `DRYDOCK_*` settings as your
  applies, `DRYDOCK_VALUES` among them. Before you revoke the old key, send one request with the new one, and
  check on openrouter.ai that the new key served it: drydock tests only for Bedrock that a running gateway takes
  up a replaced Secret without a restart. An apply keeps a Secret that exists, and `make profile` has no such flag.
  Revoking a key at the provider and changing it in the keyring does not change the copy in the cluster; the
  rotate command does. On a server that nobody sits at,
  [replace the Secret by hand](deployment.md#a-server-that-nobody-sits-at).
- `hack/secret.sh delete OPENROUTER_API_KEY` removes the key from your keyring.
- Recreating the cluster (`make down && make up`) destroys the Secret. Run
  `make profile INFERENCE_PROFILE=openrouter` again, with your deployment file, to store it.

## Running beside the Anthropic key

`INFERENCE_PROFILE` takes one name or a comma-separated selection. `anthropic,openrouter` serves the
three Claude names from the Anthropic API and the OpenRouter models from OpenRouter in one install. Each
backend has its own key in its own Secret (`anthropic-api-key` and `openrouter-api-key`). A key is used
only by its own models.

```sh
hack/secret.sh set ANTHROPIC_API_KEY                   # typed or pasted, not echoed; stored in your OS keyring (once)
hack/secret.sh set OPENROUTER_API_KEY                  # once
make up                                                # skip if the cluster is already up
DRYDOCK_VALUES=$HOME/.config/drydock/deployment.yaml \
  make profile INFERENCE_PROFILE=anthropic,openrouter  # first apply: two keychain prompts, click Allow on each
make task TASK="Say hello"                             # answered by the model your file gives sample, and billed
```

Your deployment file is required here too, because the `openrouter` half of the selection names no host and
no model. If your `sample` agent runs on a Claude name, Claude answers on your Anthropic key. The example
moves `sample` onto DeepSeek, so under the example OpenRouter answers.

The selection:

- The names come from `mock`, `anthropic`, `bedrock` and `openrouter`. The first three are the Claude
  backends. Each serves all three Claude names, so a selection names at most one of them.
  `openrouter` is additive and brings its own model names.
- Accepted: each name alone, `anthropic,openrouter` and `bedrock,openrouter`. Order does not matter.
  `openrouter,anthropic` is the same selection, and the output spells it `anthropic,openrouter`.
- `bedrock,openrouter` takes its AWS credentials from your AWS sign-in, as `bedrock` does (see
  [`bedrock.md`](bedrock.md#credentials)), and then reads the OpenRouter key. CI runs it against the mock.
- Refused: two Claude backends (`anthropic,bedrock`, `mock,anthropic`); `mock,openrouter`, because
  `openrouter` alone already serves the Claude names from the mock; and any name that is not one of the
  four, an empty element, a repeated name, a space or any character other than lowercase letters and
  commas. Each refusal exits 2 before the keyring, the deployment file or the cluster is touched.
  See [Errors](#errors).
- The script passes the deployment files to Helm after the profile files, in the order written. With
  `anthropic,openrouter` they work as under `openrouter` alone
  ([Edit your deployment file](#edit-your-deployment-file)), and a file is required, since the profile holds
  no host and no model. With `bedrock,openrouter` the files are held to the bedrock location rule, and the
  bedrock file is required. It is also the deployment file: it holds your `providers.bedrock` keys and
  your `providers.openrouter`, `models` and `agents`.

### Keychain prompts

On macOS an apply of the combination that reads both keys shows two keychain prompts, in this order:
Anthropic, then OpenRouter. That is an apply with neither Secret in the cluster, or one with `--rotate-keys`. They
look the same, because the keychain names each item by its service, `drydock`. Before the first read,
the script prints a line that names the keys in the order it reads them and says how many prompts to
expect. Click Allow on each, never Always Allow. Deny a prompt beyond that count. On Linux the Secret
Service normally shows none.

- Off CI a key is read only while its Secret is not in the cluster. A Secret that exists is kept, with one line
  that names it: with one of the two there you see one prompt, and with both none. To replace a key, run
  `hack/secret.sh set <name>`, then `hack/profile.sh --rotate-keys anthropic,openrouter` with your deployment
  file, which reads and stores both. `make profile` has no such flag, so it does not pick up a key that changed
  only in the keyring. CI stores every key on every run.
- A key that the run has to read and the keyring lacks exits 2 before anything changes. The combination checks
  every such key first and prints one `error:` line per missing key, the Claude backend's key first. One run
  therefore reports a missing pair. Each line names the key and, on a workstation, its store command,
  `hack/secret.sh set <name>`. The script checks presence without reading the value, so a missing key
  never costs a prompt.
- The script writes each Secret whose key it read before Helm runs, the Anthropic one first. If a store fails, for
  example because you denied its prompt, the run stops before Helm. It says that Secret was not changed and the
  Helm release was not changed. If the second store failed, the line goes on to say that the first
  Secret was rewritten earlier in this run with the current value of its key. If you stored a new
  key since the last apply, that Secret now holds the new one. Run the command again when you are ready to
  answer the prompts. It keeps a Secret that exists, so after a failed `--rotate-keys` run, pass the flag again.

### What changes for agents and for billing

**Both accounts are billed.** Requests to the Claude names are billed to your Anthropic account, and
requests to the OpenRouter models to your OpenRouter account, each on the key you stored. The run ends
with `profile.sh: profile anthropic,openrouter ready; requests to the Claude models are billed to the Anthropic account and requests to the OpenRouter models to the OpenRouter account whose keys you stored`.
drydock does not meter or cap either account. The credit limit on the OpenRouter key
([Before you start](#before-you-start)) caps that half. Any limit on the Anthropic side is one you set
with Anthropic.

- An agent that names a Claude model now reaches Anthropic. Under `openrouter` alone, the mock answered
  the same agent. Look at your agents before you apply the combination.
- `sample` is on whatever your file says. The chart's `sample` runs on `claude-opus-5-6`, so a file that
  does not move it leaves `make task` checking the Claude half: Claude answers on your Anthropic key, you
  are billed for Opus, and no request reaches OpenRouter. The example moves `sample` onto
  `deepseek-v4-1-flash` under every selection that names `openrouter`, so with the example `make task`
  checks the OpenRouter half instead. Delete the `agents.sample` block from your copy to keep `sample` on
  Opus.
- To check the half that `sample` does not use, send a task to an agent whose ModelConfig is one of the
  other backend's models (`hack/task.sh --agent <name> "Say hello"`). Then look at the Activity page of your OpenRouter account,
  as in [The first live check](#the-first-live-check). If you have no such agent, check the OpenRouter
  half alone first (`make profile INFERENCE_PROFILE=openrouter`, `make task`). Then apply the
  combination.
- Jev, the decision model, is one of the OpenRouter models your file declares. With a file that declares
  it, as the example does, `anthropic,openrouter` and `bedrock,openrouter` serve it on the `decisions`
  listener, on the OpenRouter key, exactly as `openrouter` alone does. The Claude backend's file says
  nothing of it, so the filter's `suggest_agent` keeps using it. A file that does not declare it serves
  none.
- No `mock-llm` is deployed. Every Claude name goes to Anthropic.

`make e2e` refuses to start while a model that could send a request outside the cluster is installed.
The combination installs such a model. Apply `mock` first (`make profile INFERENCE_PROFILE=mock`).

### Switching away from the combination

Each row assumes the same deployment file for a switch to `openrouter` and no file for the others.

| To | OpenRouter models | Claude names | `sample` |
|---|---|---|---|
| `anthropic` | gone, each with its ModelConfig, because nothing declares them. So is Jev, the decision model, and `orchestration.decisionModel` is not carried | stay on Anthropic | on `claude-opus-5-6`, the chart default |
| `openrouter` | stay | move to the mock, and `mock-llm` is deployed again | as your file says (the example moves it to `deepseek-v4-1-flash`) |
| `mock` | gone, as above. Jev is repointed to the mock, which declares it | move to the mock | on `claude-opus-5-6` |

A switch from the combination normally reads no key, because both Secrets are in the cluster. If you deleted
one that the new selection uses, the run reads that key, with one keychain prompt. A persona
that still names a removed model fails the dry run before anything changes, as described in [Switching away](#switching-away).

A switch never deletes a Secret. The key stays in its Secret, unused, and in your keyring. After you
switch to a selection that no longer uses a Secret, delete it with:

```sh
KUBECONFIG=$PWD/.kube/config .bin/kubectl -n drydock-inference delete secret openrouter-api-key
KUBECONFIG=$PWD/.kube/config .bin/kubectl -n drydock-inference delete secret anthropic-api-key
```

Recreating the cluster (`make down && make up`) destroys both Secrets. Run the same `make profile`
command again to store them.

## What is proved where

| Claim | Proved by |
|---|---|
| With no key, the profile refuses and changes neither the Helm release nor the models | CI, against the mock |
| After `hack/profile.sh openrouter` with a placeholder key, the example as the deployment file and an overlay that points the provider at the mock, the gateway accepts every model. The eight OpenRouter chat models use provider `Openrouter` and the mock's base path. The three Claude models still use provider `OpenAI` and point at the mock. `sample` is on `deepseek-v4-1-flash` (the example's choice) | CI, against the mock |
| A chat completion to each OpenRouter name, streaming and not, with and without `tools`, reaches the mock's OpenRouter route (`/api/v1/chat/completions`). It carries the Secret's value as the bearer, the slug as `model`, the fixed `provider` object, and no value for `models`, `route`, `plugins` or `preset`. The reply comes back through the gateway | CI, against the mock |
| A request that carries its own `provider`, `models`, `route`, `plugins` and `preset` arrives with the fixed `provider` object and with no value for the other four. The test logs whether those four arrive as JSON `null` or as an empty array | CI, against the mock |
| A body with `"plugins": null` is refused by the mock with 400 and OpenRouter's own error body (`plugins: Invalid input: expected array, received null`), so a chart that sends it fails every OpenRouter chat check | CI, against the mock |
| Anthropic Messages and OpenAI Responses requests to an OpenRouter name, clean or carrying those fields, JSON or SSE, are refused at the gateway with a status that is not 2xx (the test logs the status and does not pin it). The mock sees no arrival and no other path | CI, against the mock |
| Only OpenRouter chat models carry the chat-completions `authorization` rule. The decision model carries exactly the decisions rule | chart tests |
| The decision model renders as provider `Custom` with the `Decisions` format on the `decisions` listener only, with the same Secret, the same six settings under both lists and no ModelConfig. The listener exists only with a decision model. The filter gets `DRYDOCK_DECISIONS_MODEL` and `DRYDOCK_DECISIONS_URL`. The gateway policy admits the filter on 8081 and nothing else | chart tests |
| An agent cannot use a decision model, and `orchestration.decisionModel` must name a declared one | chart tests |
| A decision model is served exactly when a file of the run declares one: the `mock` profile file on the mock, or your deployment file under a selection that names `openrouter`. `anthropic` and `bedrock` alone have none, as after switching from `anthropic,openrouter` to `anthropic`, because no file declares one. `mock` repoints it, and the combinations keep the one your file declares. Switching profiles works as described in [Switching away](#switching-away). A model object that the values do not declare, still installed after the upgrade, fails the run. A declared decision model is awaited, and `svc/inference-gateway` must expose port 8081 while one exists | script tests |
| An OpenRouter name never reaches the mock's ordinary chat route. A Claude name never reaches the OpenRouter route. An unknown model gets 404 `model_not_found`. No request reaches another path under `/api/v1/` | CI, against the mock |
| A call straight to the mock's OpenRouter route with no `Authorization` header gets 401 | CI, against the mock |
| A `sample` task runs through the profile, and its request carries the fixed `provider` object | CI, against the mock |
| `hack/profile.sh mock` after the profile, with no OpenRouter key, leaves no OpenRouter model, ModelConfig or release value, with no removal code. It leaves the three Claude names, returns `sample` to `claude-opus-5-6` and stops routing a removed name | CI, against the mock |
| The refusal for a missing key, the refusal of a selection that names `openrouter` with no deployment file (before the keyring), the checks on the deployment files, the keyring reads | script tests |
| A chat completion to an OpenRouter name with `reasoning_effort` arrives at the mock's OpenRouter route with the value, in JSON and SSE, and the mock records it as `reasoning_effort` in `openrouter.last`. A request without it, a hostile one and a direct request that omits it record none | CI, against the mock |
| A `sample` task under the example arrives at that route with `xhigh`, the level the example sets on `deepseek-v4-1-flash`. The installed ModelConfigs read back the [example's levels](#reasoning-effort): `claude-opus-5-6` reads `high`, and the models without a level read back none | CI, against the mock |
| The example's levels render on exactly the models in the table, the chart's defaults and the profile files set none, and `null` in a later file or `--set` removes one | chart tests |
| An agent's level renders a `ModelConfig` `<model>.<level>`, once for each pair. An agent with none renders as before. `max` also renders the gateway model `<model>.max`, which sets the `reasoning` object, and is refused on an `anthropic`, `bedrock` or `mock` model. The shipped persona files state the levels in [the table](#an-agents-level) | chart tests |
| `hack/profile.sh` takes the `<model>.max` gateway model that the values imply for a declared one, and refuses one that they do not imply | script tests |
| A request to `<model>.max` arrives at the mock's OpenRouter route governed like any other, with `reasoning.effort` `max` even when the caller sent another, and other model names arrive with no `reasoning` object. A `security-audit-max` task arrives with `max` | CI, against the mock |
| With `sample` allowed `max`, a repository run at `effort` `max` through the private gateway uses the AgentTemplate `sample.max`, and its request arrives with `reasoning.effort` `max` and no `reasoning_effort` | CI, against the mock |
| What `max` does to the answer on a live host | only the live check ([2026-12-21](#live-check-2026-12-21): direct requests; no agent run of the persona) |
| OpenRouter accepts the `provider` object and the request body the gateway sends | only the live check |
| OpenRouter tries another listed host when one refuses, and never one outside `only` | only the documentation. A live check can confirm that the hosts that served are on the list |
| OpenRouter answers 200 to `reasoning_effort: xhigh` on the four models that carry it, and what `xhigh` does to their reasoning and to reply length | only the live check (ran 2026-12-20: requests with `xhigh` returned 200 with no error on all four, no reply cut off, no measurable effect on reasoning on the DeepSeek models and fewer reasoning tokens with a level on Qwen; see the [record](#live-check-2026-12-20)) |
| Anthropic accepts `high` on `claude-opus-5-6`, and whether Opus replies are cut short at it | only the live check (ran 2026-12-23: accepted; six of six replies complete with a limit of 32000 output tokens, one of four empty with 4096; see the [record](#live-check-2026-12-20)) |
| A large diff through `security-review` at `xhigh` | only the live check, not yet run |
| OpenRouter accepts the decisions request, including zero-retention routing to the `typesafe` host | only the live check (passed 2026-12-19) |
| agentgateway starts TLS to `https://openrouter.ai/api/v1` through provider `Custom` (the spikes and CI use `http`). A failure is a 5xx or connection error from the gateway with no OpenRouter error body | only the live check (passed 2026-12-19) |
| The example's eight chat model slugs, the Jev slug and thirteen host names are current | only the live check |
| kagent's request finds a zero-retention host that serves the model | only the live check |
| Your key's limit and your account's privacy settings | only OpenRouter, and you |

CI proves two backends in one install with `bedrock,openrouter` against the mock. CI cannot install an
Anthropic model: the schema gives an `anthropic` provider no `baseURL`, and the e2e suite refuses to
start with one installed.

| Claim | Proved by |
|---|---|
| For each accepted selection, the script passes Helm the profile files, then the deployment files in the order written, with no `--set`. The profile files hold disjoint keys, so their order is not pinned. With no key Secret in the cluster, it stores one Secret per live backend, with each key arriving on stdin and in no argument or output. It waits for the right objects and prints its ready line. `openrouter,anthropic` gives the same run as `anthropic,openrouter` | script tests |
| Every refusal of a selection (two Claude backends, `mock,openrouter`, a malformed list) exits before any keyring, kubectl or Helm call. A missing key that the run has to read exits after a presence check, which never prompts, and before any Helm call and any change to the cluster | script tests |
| With stubbed `security` and `secret-tool` and neither Secret in the cluster, the combination reads each of its two keyring entries once, Anthropic first. A denied second read stops before Helm. The keyring line gives the number of prompts to expect | script tests |
| Off CI a key Secret that exists is kept: the script looks it up by name before any keyring call, reads and stores nothing for it and prints one line. `--rotate-keys` reads and stores every key of the selection. CI makes no lookup | script tests |
| The render of `anthropic,openrouter`: the Claude names on Anthropic with Secret `anthropic-api-key`, every OpenRouter model with the fixed routing object, Secret `openrouter-api-key` and the chat-completions rule, no `mock-llm`, `sample` on `claude-opus-5-6` unless the file moves it. The two profile files in either order render the same release. The combinations keep the OpenRouter decision model that the file declares, its `decisions` listener, the 8081 rule and the filter's environment. The renders after a switch to `anthropic`, `mock` and `openrouter` equal those profiles | chart tests |
| The AWS credentials without `OPENROUTER_API_KEY`, and the OpenRouter key without the AWS variables, each exit 2, name what is missing and change neither the release nor the models | CI, against the mock |
| After `hack/profile.sh bedrock,openrouter` with synthetic AWS credentials and a placeholder key, `claude-opus-5-6` and `claude-sonnet-5-5` use provider `Bedrock` and `claude-haiku-5-5` provider `OpenAI`, all at the mock. Every OpenRouter model uses provider `Openrouter` at the mock's `/api/v1`. Both Secrets exist and `sample` is on `claude-opus-5-6` | CI, against the mock |
| No credential crosses backends. A chat to `claude-opus-5-6` reaches only the mock's Bedrock route, signed with the run's access key. A chat to `deepseek-v4-1-flash` reaches only the mock's OpenRouter route and carries the fixed `provider` object. The ordinary chat route sees neither OpenRouter name. No request reaches another path under `/api/v1/` | CI, against the mock |
| A `sample` task completes through the Bedrock route while the OpenRouter models are installed | CI, against the mock |
| `hack/profile.sh bedrock` after that, with no OpenRouter key, leaves no OpenRouter model in the cluster or the release and logs what left the release. It stops routing a removed name (404 `model_not_found`), leaves the Claude names on Bedrock and `sample` on `claude-opus-5-6`, and leaves the Secret `openrouter-api-key` | CI, against the mock |
| Anthropic and OpenRouter both answer in one install | only the live check |
| The macOS keychain shows two prompts for an `anthropic,openrouter` apply that reads both keys, Anthropic first | only the live check |

The mock does not check a key. It accepts exactly one `Authorization` header, with one fixed placeholder
bearer value. CI stores that value in the Secret. The mock answers 401 to anything else. It records the
model and the `provider` object. It records which of `models`, `route`, `plugins` and `preset` arrived,
and whether each came with a value, as JSON `null` or as an empty array. It records whether `tools`
arrived, the `reasoning_effort` string when one arrived (an empty string counts as none) and the `effort` of a
`reasoning` object, recorded as `reasoning`. It records no header value and no message content. Like OpenRouter, it answers 400 to
`"plugins": null`. It accepts an empty array there.

## Errors

| Symptom | Likely cause | Fix |
|---|---|---|
| `make profile` exits 2 naming `OPENROUTER_API_KEY` | no key in the keyring, and no Secret `openrouter-api-key` in the cluster yet (or the run has `--rotate-keys`) | `hack/secret.sh set OPENROUTER_API_KEY`. On a server that nobody sits at, [make the Secret by hand](deployment.md#a-server-that-nobody-sits-at) |
| `could not look up the Secret openrouter-api-key in drydock-inference; nothing was changed` (or `anthropic-api-key`), exit 1 | `kubectl get secret` failed: the cluster does not answer, or you may not read Secrets there | fix the access and run the command again |
| `hack/profile.sh` exits 2 before the keyring and before any cluster call, with `error: the openrouter profile is wiring only and declares no host and no model; name a deployment file in DRYDOCK_VALUES, for example a copy of examples/openrouter-deployment.yaml (docs/openrouter.md)` | the selection is `openrouter` or `anthropic,openrouter` and `DRYDOCK_VALUES` is unset or empty. The profile declares no host and no model. Under `bedrock,openrouter` the bedrock private file counts as the deployment file, and a missing one gets bedrock's own message | pass your deployment file: `DRYDOCK_VALUES=/abs/path/deployment.yaml make profile INFERENCE_PROFILE=openrouter`. For the maintainers' choices, pass a copy of `examples/openrouter-deployment.yaml` ([Use your own deployment file](#use-your-own-deployment-file)) |
| `hack/profile.sh` exits 2 before any tool, the keyring and the cluster, and cites this page or [`bedrock.md`](bedrock.md) | `DRYDOCK_VALUES` has an empty element (a leading, trailing or doubled `:`), a path that is not absolute, a `.` or `..` component in a path (`the private values file path '<p>' holds a . or .. component; name the file by its path without them ...`), more than 16 files, or a comma in a path (`the private values file path '<p>' holds a comma ...`) or in a file's resolved path (`private values file <f> resolves to <t>, which holds a comma ...`) | name 1 to 16 absolute paths separated by `:`, none with a comma |
| `hack/profile.sh` exits 1 before Helm, with a message that starts `private values file` (or `git not found`, or `git places the work tree of private values file <f> at <top>, which is not where the nearest .git above the file is`) and cites this page, or `bedrock.md` under `bedrock` | a file is missing, is a symbolic link, is not yours, is writable by its group or by others, or has a newline in its resolved path; or, inside a git work tree, is not tracked by git as a regular file (`... is inside the git work tree <dir> and git does not track it (untracked or ignored, or a tracked directory, link or submodule of that name)`), sits in an untracked nested repository, is reached through a link into another work tree, or is typed in a different case from the tracked path; or `git` is not installed; under `bedrock`, any file inside a work tree | the message names the reason. Fix the file, track it in its own repository, name its physical path, or move it outside every work tree |
| the render fails naming `models.<m>` | a model has no `modelIds` entry | add its slug to `modelIds` |
| the render fails naming `hosts` or a slug | a value does not match its pattern | see [Edit your deployment file](#edit-your-deployment-file) |
| `agents.<a>.models: reasoningEffort max is set by the gateway, and only for an OpenRouter model` | an agent asks for `max` on a model of another provider type | use an OpenRouter model, or a level up to `xhigh` |
| `models.<n>.api: decisions needs a provider of type mock or openrouter` | a decision model names another provider type | use the `mock` or `openrouter` provider |
| Helm refuses with `at '/providers/openrouter': missing property 'type'` (exit 1, nothing changed) | the file declares `providers.openrouter` keys under a selection that does not name `openrouter`, so no profile file declares the provider's type | name `openrouter` in the selection, or take those keys out of the file |
| `agents.<a>.models: "<m>" is a decision model; an agent needs a chat model` | an agent uses a model with `api: decisions` | name a chat model |
| `orchestration.decisionModel: "<m>" is not a declared decision model` | the name is undeclared, null or a chat model | name a model with `api: decisions`, or set it to `null` |
| 404 from OpenRouter saying no endpoints were found | usually no listed host matched the request's routing settings. The slug was renamed or retired, the host list is out of date, or your account settings or guardrail exclude every listed host | check the model's page on openrouter.ai, then fix the slug or hosts |
| 400 from OpenRouter | usually OpenRouter refused part of the request body | read its message |
| 429 from OpenRouter, or a task that fails with `429 Too Many Requests` | usually a host's own rate limit, on every listed host that was tried. A new account can also meet OpenRouter's own limit of requests a minute on some paid models, whose message starts `Rate limit reached: new accounts are limited to` | read the message in the request on your OpenRouter Activity page. For a wait and another try, see [`resilience.md`](resilience.md#refused-model-calls). For a host's limit, list more hosts that serve the model |
| 401, 402 or 403 from OpenRouter | usually a problem with the key: wrong, revoked or out of credit or limit | check the key and its limit on openrouter.ai. An apply checks only that the Secret exists, so it keeps a bad key. To replace the key, store the new one with `hack/secret.sh set OPENROUTER_API_KEY` and run `hack/profile.sh --rotate-keys openrouter` (or your pair) with the same `DRYDOCK_*` settings. On a server that nobody sits at, [run the by-hand block](deployment.md#a-server-that-nobody-sits-at) with the new key |
| 404 `model_not_found` from the gateway | the request named a model the release does not declare, or the decision model on the chat listener, or a chat model on the decisions listener | use a model your deployment file declares or a Claude name on 8080; decisions go to the filter's `suggest_agent` |
| a reply of `DRYDOCK-MOCK-OK model=...` | the agent uses a Claude name, which this profile serves from the mock | name a model your deployment file declares in the agent |
| `the openrouter profile installed no OpenRouter model`, or `the anthropic,openrouter profile ...` or `the bedrock,openrouter profile ...` for a combination (it names the selection you ran) | after the upgrade the cluster has no model that uses OpenRouter | check the profile and your file |
| `agents.<n>.models: "<m>" is not declared under models` when you switch away | an agent still uses a removed model | see [Switching away](#switching-away) |
| `the values of this run serve models through provider type <t>, which the selection <s> does not name; add <t> to INFERENCE_PROFILE or remove its models from the deployment file; nothing was changed`, exit 2 | a deployment file declares a provider, its `type` included, that the selection does not name, and a model on it, such as an OpenRouter model under `mock` | pass the run without that file, remove its models, or name the backend in the selection |
| `helm refuses the values of this run (helm said:)`, Helm's message, then `the values of this run were refused; nothing was changed`, exit 1 | a file you passed fails the schema or a template, for example `agents.<n>.models: "<m>" is not declared under models`. The script found out from an offline dry run, before any keyring read | fix the file, or leave the persona file out of `DRYDOCK_VALUES` |
| `the values of this run hold a model, an agent or a provider type whose name is not a plain one (lowercase letters, digits and -, at most 63 characters); nothing was changed` | a key of the values is not a plain name, which the script will not print | rename the key in your file |
| `error: AgentgatewayModels that the values of this run do not declare are being deleted but still installed after 30s, held by a finalizer or the controller that owns it, so requests to them still reach their provider: <names>; deleting them again changes nothing: find what holds them (kubectl -n drydock-inference get agentgatewaymodel -o yaml, under metadata.finalizers) and fix that`, exit 1, after the log line `waiting for AgentgatewayModels that are being deleted: <names>` | an `AgentgatewayModel` that the values of this run no longer declare was still being deleted when the 30-second wait ended: a finalizer, or the controller that owns it, holds it. The release has been upgraded by then, and while it is held a request to it may still reach its provider | find what holds it under `metadata.finalizers` of `kubectl -n drydock-inference get agentgatewaymodel <name> -o yaml` and fix that, then run the command again. Deleting it again changes nothing |
| `AgentgatewayModels that the values of this run do not declare are installed after the upgrade, so requests to them still reach their provider: <names>; delete them with: kubectl -n drydock-inference delete agentgatewaymodel <names>`, exit 1 | an object that a failed upgrade left, or that someone applied out of band (with `kubectl apply`), which no release value holds. The release has been upgraded when this fires. A model on OpenRouter still reaches it with the stored key | run the `kubectl delete` command in the message, and delete the Secret `openrouter-api-key` if you no longer want it |
| `svc/inference-gateway does not expose port 8081, which the decision models (provider Custom) need` | a decision model is installed (or awaited) and the Gateway's Service lacks the `decisions` listener's port, so the gateway has not applied the listener yet or the Gateway was changed by hand | wait for the Gateway to reconcile and run the command again; if it persists, check `kubectl -n drydock-inference get gateway inference-gateway -o yaml` for the `decisions` listener |
| `could not read the values of the drydock release in drydock-inference; nothing was changed` | `helm get values`, which the script reads to carry `orchestration` and `subscription`, failed for a reason other than "no release yet" (the cluster is unreachable, or you cannot read Helm's release Secret), or answered nothing readable | fix the access and run the command again; nothing was changed |
| `make profile` exits 2 with `both serve the Claude names` and `a selection names at most one of mock, anthropic and bedrock` | the selection names two Claude backends, such as `anthropic,bedrock` | name one: `anthropic,openrouter` or `bedrock,openrouter` |
| `make profile` exits 2 with `openrouter alone already serves the Claude names from the mock` | the selection is `mock,openrouter` | use `openrouter` |
| `make profile` exits 2 with `usage: profile.sh mock\|anthropic\|bedrock\|openrouter\|anthropic,openrouter\|bedrock,openrouter` | the selection has a name that is not one of the four, an empty element, a repeated name, a space, an uppercase letter or any other character | write the names in lowercase, separated by commas, with no spaces |
| `make profile INFERENCE_PROFILE=anthropic,openrouter` exits 2 naming `ANTHROPIC_API_KEY` or `OPENROUTER_API_KEY` | a key that the run has to read is not in the keyring. The script read no key and changed nothing. When both are missing, the message has one line for each, the Anthropic key first | store each key with the command on its line |
| the run stops and says `that Secret was not changed and the Helm release was not changed` | a Secret could not be written, for example because you denied its keychain prompt. The Secret the line names is as it was. If it was the second Secret, the line goes on to name the first as `rewritten earlier in this run with the current value of its key`; if you stored a new key since the last apply, that Secret now holds the new one | run the command again and click Allow on each prompt. It reads only a key whose Secret is missing, so after a failed `--rotate-keys` run, pass the flag again ([Keychain prompts](#keychain-prompts)) |
