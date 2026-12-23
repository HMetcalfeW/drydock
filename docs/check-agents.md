# Check a change, its documentation or a design with drydock

Three opt-in agents each do one narrow job and reply in a fixed format. `test-gaps` lists the negative tests
that one diff is missing. `docs-check` compares a repository's documentation with its code at one
commit. `threat-model` turns one design or plan into threats and the tests that would prove each defence. A
person reads the findings and decides what they mean. No agent approves or blocks anything.

## Which agent takes what

| Agent | Job | Input | Model and level | Overlay |
|---|---|---|---|---|
| `test-gaps` | list the negative tests one diff is missing | the message: a unified diff | `glm-5-3-flash` through OpenRouter, no level | `charts/drydock/personas/test-gaps.yaml` |
| `docs-check` | report documentation that disagrees with the code, and secrets or account details in it | a `workspace`: a repository at one commit | `deepseek-v4-1-flash` through OpenRouter, at `xhigh` | `charts/drydock/personas/docs-check.yaml` |
| `threat-model` | list the trust boundaries, the threats and the tests that would prove each defence | the message: a design or a plan | `claude-opus-5-6`, at `high` | `charts/drydock/personas/threat-model.yaml` |

For bugs and vulnerabilities, use [`security-review`](security-review.md) on a diff and
[`security-audit`](security-audit.md) on a whole repository.
To check the security findings that another agent reported on a repository, use
[`finding-check`](security-audit.md#check-the-findings-with-a-second-model).

You can ask [`general-deep`](orchestrator.md#general-purpose-agents-fast-and-deep) for any of these three jobs
in free text. These three agents add a fixed reply that you can check for completeness, rules against the known
mistakes of each job, and a description that the gateway can use to choose an agent.

## What they do not do

- **They run nothing.** All three run on the `kagent-default` harness, which has no shell. They build nothing,
  run no test and do not browse. The harness does offer file tools. `test-gaps` and `threat-model` are told to
  use no tool, and `docs-check` is told to read only. That is an instruction to a model and not a control, as
  for [`security-audit`](security-audit.md#what-it-does-and-does-not-do).
- **They are not a gate.** A person checks every finding.
- **`test-gaps` cannot see tests outside the diff.** It can name tests that you already have. The
  `covered_if` field of a finding says what such a test would assert. Search for that before you write a new one.
- **`docs-check` is not a secret scanner.** Keep `gitleaks`, or another scanner, as the gate. If it finds a
  real secret, revoke and replace it. It is committed, and for a public repository already public.
- **`threat-model` knows only what the design says.** Its prompt tells it to treat a defence that is not
  written down as missing, even one that you have built.

## Before you send anything

- **Every call is billed** on a live model, and every call is a new run. `test-gaps` and `docs-check` bill your
  OpenRouter account, so set a credit limit on the key first ([`openrouter.md`](openrouter.md#before-you-start)).
  `threat-model` bills the account behind your Claude backend. Where the mock answers, nothing is billed.
- **On a live model, what you send leaves your cluster.** `test-gaps` sends the diff to an OpenRouter host
  ([Where your data goes](openrouter.md#where-your-data-goes)). Do not send a change that you may not share
  with one. `threat-model` sends the design to the Claude backend. `docs-check` sends the files it reads to an
  OpenRouter host, as [an audit does](security-audit.md#before-you-send-anything).
- **Take secrets out of a message first.** Each prompt says to redact them in the reply. That does not stop
  them from reaching the provider.
- The rules on approval, untrusted replies and keychain prompts are the same as for
  [a diff review](security-review.md#before-you-send-anything).

## Install and admit

### Install

No profile declares `glm-5-3-flash` or `deepseek-v4-1-flash`. A deployment file for OpenRouter does, and the
maintainers' example (`examples/openrouter-deployment.yaml`) declares both. Under `openrouter` and
`anthropic,openrouter`, every run needs such a file. Under `mock`, `anthropic` and `bedrock`, leave it out: a
run that includes it is refused as a whole, `threat-model` included. What each run then installs:

| Profile | `test-gaps` and `docs-check` | `threat-model` |
|---|---|---|
| `mock` | refused: the models are served through OpenRouter, which the selection must name | installs; the mock answers |
| `anthropic` | refused, for the same reason | installs; live on `claude-opus-5-6`, billed to Anthropic |
| `bedrock` | refused, for the same reason | installs; live on `claude-opus-5-6`, billed to your AWS account. Not yet tried against AWS |
| `openrouter` | install; live, billed to OpenRouter | installs, but the mock answers: this profile serves the Claude names from the mock |
| `anthropic,openrouter` | install; live, billed to OpenRouter | installs; live on `claude-opus-5-6`, billed to Anthropic |

A run whose files do not declare a persona's model is refused before anything changes, with the chart's
message, for example:

```
agents.test-gaps.models: "glm-5-3-flash" is not declared under models
```

`make profile` applies exactly the files of its run, so list each overlay you want in `DRYDOCK_VALUES`. For
`threat-model` alone under `mock` or `anthropic`:

```sh
make profile INFERENCE_PROFILE=anthropic \
  DRYDOCK_VALUES=$PWD/charts/drydock/personas/threat-model.yaml
```

For all three under `openrouter` or `anthropic,openrouter`, list the overlays before your deployment file,
which can then rebind them:

```sh
make profile INFERENCE_PROFILE=anthropic,openrouter \
  DRYDOCK_VALUES=$PWD/charts/drydock/personas/test-gaps.yaml:$PWD/charts/drydock/personas/docs-check.yaml:$PWD/charts/drydock/personas/threat-model.yaml:$HOME/.config/drydock/deployment.yaml
```

A persona that is in no file of the run is removed, so list your other persona files too.
[Use a shipped persona](deployment.md#use-a-shipped-persona) has the file rules, and
[Rebind a shipped persona](deployment.md#rebind-a-shipped-persona) shows how to move an agent to another model.

Then wait for the agent and check its model. For `threat-model`:

```sh
.bin/kubectl --kubeconfig .kube/config --context kind-drydock \
  -n kagent wait --for=condition=Ready agent/threat-model --timeout=10m
.bin/kubectl --kubeconfig .kube/config --context kind-drydock \
  -n kagent get agenttemplate.api.kagent.dev/threat-model -o jsonpath='{.spec.modelConfig.name}{"\n"}'
```

Expect `claude-opus-5-6.high`, the model and the persona's level. Expect `deepseek-v4-1-flash.xhigh` for
`docs-check`, and `glm-5-3-flash` for `test-gaps`. These commands send no task. If an agent does not become
ready, run `make diag`.

### Admit

A task reaches an agent only when the gateway admits its name. `make orchestration` on local kind (run by
`make up`) admits `test-gaps`, `docs-check` and `threat-model` only when the release holds no
`orchestration.allowedAgents` yet. A release that already holds a list keeps it, so add the names to the
complete list in your deployment file. Helm replaces lists, so keep every name already admitted. See
[Admit it](deployment.md#admit-it). A deployed gateway also needs `DRYDOCK_GATEWAY_URL` and its own kubeconfig
(see [`orchestrator.md`](orchestrator.md)).

## Run

### `test-gaps` and `threat-model`

Both read only the message. Neither takes a `workspace`. Put a diff in one shell variable, or a design in
another, and send it from the drydock checkout:

```sh
hack/task.sh --agent test-gaps "$diff" >reply.txt
```

```sh
hack/task.sh --agent threat-model "$design" >reply.txt
```

[Make the diff and a private directory](security-review.md#make-the-diff-and-a-private-directory) shows how to
make `diff`. For `design`, use the text of your plan. A few lines before either one can say what the repository
is, or what to focus on. A reply can quote your diff or your design, so do not commit the file.

Over MCP, send the same text as `message` to `invoke_agent`, and keep
[approval on each call](orchestrator.md#require-approval-for-invocation). For a long run, use the
[asynchronous form](orchestrator.md#asynchronous-mcp-invocation-prepare_invoke-invoke_agent-and-find_invocation).
A request body is capped at 256 KiB. With `hack/task.sh`, keep the message under 100 KiB, and see
[Limits](security-review.md#limits) for why.

### `docs-check`

`docs-check` needs a repository, so it works over MCP only, with a `workspace` and `return_immediately: true`.
Follow [Run it on a repository](security-audit.md#run-it-on-a-repository), with `docs-check` as the agent. In
`message`, say which documents to check, or ask for all of them. It reads one commit of a `github.com`
repository, public or [listed as private](private-repos.md), with
[no history and no submodules](security-audit.md#where-the-repository-is), and the gateway
refuses a run whose files are over [the size limit](orchestrator.md#the-size-limit), 250 MiB by default (not
checked for a listed private repository).
Without a `workspace` it has no repository to read.

## Read the result

The prompt asks for JSON Lines: one coverage line, one line for each finding, then one end line. Save the
reply's text to `reply.txt` and run the command under
[Read the result](security-audit.md#read-the-result) in the security audit guide. It reads all three replies.

A reply can look finished when it is not. Check both:

1. **`complete` is `true`.** A reply that was cut off has no end line or a broken last line, so `complete` is
   `false`.
2. **The first coverage list is not empty.** That is `read`, or `boundaries` for `threat-model`. Each prompt
   says to leave it empty when there was nothing to work on: no diff, no design, or no repository files. Such a
   reply is complete and has no findings, and it is **not** a clean result.

A reply holds at most 20 findings, and `summary` should say how many were left out. Each string holds at most
600 characters.

| Agent | Coverage keys | Finding keys |
|---|---|---|
| `test-gaps` | `read`, `not_read`, `summary` | `id`, `file`, `line`, `evidence`, `failure`, `test`, `covered_if`, `priority`, `title` |
| `docs-check` | `read`, `not_read`, `summary` | `id`, `file`, `line`, `evidence`, `kind`, `source`, `correction`, `confidence`, `title` |
| `threat-model` | `boundaries`, `unclear`, `summary` | `id`, `boundary`, `evidence`, `threat`, `defence`, `status`, `severity`, `test`, `title` |

- `test-gaps`: `priority` is `high`, `medium` or `low`, the harm if the case breaks unnoticed. It also reports a
  negative test that the diff deletes or weakens, and `file` and `line` then point at the test. When the diff
  removes a check together with its test, that is one finding, on the file that lost the check.
- `docs-check`: `kind` is `mismatch` (the repository says otherwise), `absent` (the document names something
  the repository does not hold), `secret` or `account` (an account detail). `confidence` is `high`, `medium` or
  `low`. A `secret` or `account` finding at `medium` or `low` confidence may be a value that the document calls
  an example; its `source` says when it does.
- `threat-model`: `status` is `stated`, `partial` or `missing`, how far the design as written defends against
  the threat. `severity` is `high`, `medium` or `low`. `boundary` is the number of an entry in `boundaries`.
  `unclear` holds the questions that the design leaves open.

Compare each `evidence` with the source: the diff, the file at the pinned commit, or the design. A finding
whose quoted words are not there is wrong.

An example reply from `test-gaps`:

```
{"type":"coverage","read":["internal/upload/handler.go"],"not_read":["web/upload.css (no behaviour)"],"summary":"Checked the new upload size limit and its error path. The diff changes one test file."}
{"type":"finding","id":"F1","file":"internal/upload/handler.go","line":48,"evidence":"if size > maxUpload {","failure":"A body with no declared length has size -1, passes this check and is read without a limit.","test":"Send a chunked request with no Content-Length and a body one byte over maxUpload; assert status 413 and that nothing is stored.","covered_if":"A handler test sends a request of unknown length and asserts 413.","priority":"high","title":"Upload of unknown length over the limit, handler.go"}
{"type":"end","findings":1}
```

From `docs-check`:

```
{"type":"coverage","read":["README.md","docs/setup.md","cmd/server/main.go","Makefile"],"not_read":["docs/api.md (no room left)"],"summary":"Checked every command and flag in the README and the setup guide. Read docs/api.md next."}
{"type":"finding","id":"F1","file":"docs/setup.md","line":31,"evidence":"The server listens on port 8080 by default.","kind":"mismatch","source":"cmd/server/main.go:22: port := flag.Int(\"port\", 9090, \"listen port\")","correction":"The default port is 9090.","confidence":"high","title":"Wrong default port in docs/setup.md"}
{"type":"finding","id":"F2","file":"README.md","line":12,"evidence":"Run make bootstrap first.","kind":"absent","source":"Searched Makefile and every *.mk file for bootstrap; no target has that name.","correction":"Name the target that exists, make setup, or remove the step.","confidence":"high","title":"README.md names a make target that does not exist"}
{"type":"end","findings":2}
```

From `threat-model`:

```
{"type":"coverage","boundaries":["B1: caller to gateway: requests and a bearer token","B2: gateway to log store: request lines"],"unclear":["Who can read the log store?"],"summary":"The design protects each caller's stored reports. It is weakest where the gateway writes requests to the shared log."}
{"type":"finding","id":"F1","boundary":"B2","evidence":"The gateway logs each request for debugging.","threat":"1. A caller sends a valid bearer token. 2. The gateway logs the request with its headers. 3. Anyone who reads the log store replays the token and reads that caller's reports.","defence":"None is stated. The design does not say which parts of a request are logged.","status":"missing","severity":"high","test":"Send a request with a marked token, read every line the gateway wrote, and assert that the marker is in none of them.","title":"Bearer tokens in the shared log, B2"}
{"type":"end","findings":1}
```

## Limits

- **No live run of any of the three has been done.** Whether the prompts find real gaps, keep to the format or
  resist text planted in what they read is not shown.
- **The reply's shape is requested, not enforced.** Nothing in the chart or the gateway validates a reply.
- **One agent turn.** Each agent answers from what one turn and one context window hold. An empty `findings`
  list is not a clean bill.
- **`test-gaps` states no level.** Under the maintainers' example its model has none either, so it runs at the
  provider's default, `max` ([Reasoning effort](openrouter.md#reasoning-effort)). A level that high can spend
  the whole token limit on reasoning and return no answer. If that happens,
  [rebind the agent](deployment.md#rebind-a-shipped-persona).

## What is proved where

| Claim | Proved by |
|---|---|
| Each overlay adds exactly one agent on its model, with its description and prompt, under `openrouter`, `openrouter` with the mock endpoint and `anthropic,openrouter`; `threat-model` also under the chart's defaults, `mock`, `anthropic` and `bedrock` | chart tests |
| `test-gaps` and `docs-check` are refused with the chart's message, and render nothing, where their model is not declared; so is `threat-model` when its model is removed | chart tests |
| `test-gaps` states no level, `docs-check` runs at `xhigh` and `threat-model` at `high`; of the three, only `docs-check` takes a repository | chart tests |
| Each prompt holds its contract: everything it reads is untrusted, credentials are redacted, and the reply is JSON Lines with its own keys and an example that matches them. `test-gaps` and `threat-model` are told to answer from the message alone, `docs-check` to read only | chart tests |
| The reader command reads each prompt's example reply as complete. It reports not complete for a reply with no end line, one cut off inside a finding, a coverage line alone or a broken finding line. A clean result and "nothing to work on" differ by the first coverage list | chart tests, with the pinned `jq` |
| Under `openrouter`, an agent named in `orchestration.allowedAgents` has a route, a definition and a description, and `docs-check` is also on the filter's workspace list and the admission policy's. Not named, none has a route, a definition or a description, and `docs-check` is not on the workspace list | chart tests |
| `hack/local-gateway.sh` admits all three on a fresh release | `go test ./hack` |
| A run on a real diff, repository or design finds what is there, quotes it truthfully, keeps to the format and resists planted text, and the gateway chooses the right agent for a request that names none | only a live check. None has been done |

CI installs none of the three and sends none of them a task.
