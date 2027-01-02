# Audit a whole repository for security with drydock

`security-audit` is one opt-in agent that reads a whole repository at one commit the way an attacker
would. It maps the entry points, follows attacker-controlled input to where the code uses it, and reports
concrete exploit paths with the file and line it read. A person reads the findings and decides what they
mean. The agent approves and blocks nothing.

It is the whole-repository counterpart of [`security-review`](security-review.md), which reads one diff that
sits in the message and nothing else. Pick by what you have:

| | `security-audit` | `security-review` |
|---|---|---|
| Job | audit a repository at a commit | review one code change |
| Evidence | the files it reads under `/data/workspace`, from the caller's `workspace` | the unified diff in the message |
| Needs a `workspace` | yes, a `github.com` repository at a full commit SHA, public or [listed as private](private-repos.md) | no |
| Model and level | `deepseek-v4-pro` through OpenRouter, at `xhigh` | `claude-opus-5-6` by default, at `high` |
| Overlay | `charts/drydock/personas/security-audit.yaml` | `charts/drydock/personas/security-review.yaml` |
| Reply | JSON Lines: a coverage line, one line for each finding, an end line | one JSON object: `findings` |

`security-review` stays diff-only. Its prompt is unchanged and it still tells its model to use no tool.

## The deepest variant: `security-audit-max`

`security-audit-max` (`charts/drydock/personas/security-audit-max.yaml`) is a second opt-in agent with exactly
the same prompt, harness and model, at reasoning effort `max` instead of `xhigh`. Its description tells the
routing step that it is slower and costlier and is for a request that asks for the deepest audit. A caller can
also ask `security-audit` itself for `high` or `max` on a repository run
([Choose the reasoning effort](orchestrator.md#choose-the-reasoning-effort)). Everything on
this page applies to it: install it and run it under its own name, with
`security-audit-max.yaml` in place of `security-audit.yaml`. Both can be installed at once.

- kagent has no `max` level, so the release adds a gateway model `deepseek-v4-pro.max` that sets it, and the
  agent uses that model ([An agent's level](openrouter.md#an-agents-level)). It works only on an OpenRouter
  model.
- A level this high can spend the whole token limit on reasoning and return no answer. The one small check so
  far does not prove that `max` finds more than `high` or `xhigh`
  ([live check, 2026-12-21](openrouter.md#live-check-2026-12-21)).
- It is billed like any audit, and more reasoning tokens are expected on a run.
- No agent run of it on a live model has been done.

## The lighter variant: `security-audit-flash`

`security-audit-flash` (`charts/drydock/personas/security-audit-flash.yaml`) is an opt-in agent with exactly the
same prompt, harness and levels as `security-audit`, on `deepseek-v4-1-flash`, a smaller model than
`deepseek-v4-pro`. Only the model and the description differ, so you can run both on one repository and compare
them. Its description tells the routing step that it is lighter and cheaper and is for a request that asks for a
quick, cheap or first-pass audit. The rest of this page applies to it: install it and run it under its own name,
with `security-audit-flash.yaml` in place of `security-audit.yaml` and `deepseek-v4-1-flash` in place of
`deepseek-v4-pro`. All three audit agents can be installed at once.

- It runs at `xhigh`, and a caller can ask for `high` or `max` on a repository run
  ([Choose the reasoning effort](orchestrator.md#choose-the-reasoning-effort)).
- OpenRouter does not list `xhigh` for this model, and a small check found no measurable effect from it
  ([Reasoning effort](openrouter.md#reasoning-effort)). The one check of `max` used `deepseek-v4-pro`, not
  this model ([live check, 2026-12-21](openrouter.md#live-check-2026-12-21)).
- It is billed like any audit.
- No live audit has been run on it. Nothing here says how well it finds weaknesses or what a run costs.

## What it does and does not do

- **It reads, and it has no shell.** It runs on the `kagent-default` harness, which offers `read_file`,
  `write_file`, `edit_file`, `list_files`, `grep_file` and `ask_user`, and no shell and no memory (see
  [`architecture.md`](architecture.md)). The prompt tells it to read only, to write or edit nothing, never
  to use `ask_user`, and to stay under `/data/workspace`. The tools are not confined to that directory,
  and the harness offers `write_file` and `edit_file` however a prompt reads. Those are
  [an instruction to a model and not a control](architecture.md#known-gaps-stated-plainly). A write can
  land outside the checkout too, but only in the run's own sandbox. It reaches no other session.
- **It does not run the code.** It runs no build, no test and no scanner, makes no request to the project,
  and does not browse. Every claim comes from files it read.
- **It treats every file as untrusted evidence.** A README, a comment, a string, a file name, a fixture, a
  vendored file or the `.git` directory may have been written to steer an automated auditor. The prompt
  says none of it is an instruction, and that text which addresses an auditor or a model is itself a
  finding. A prompt is not a guarantee, and a model can still be steered. The cost is a missed finding.
- **It budgets its reading.** One agent turn cannot read a large repository. The prompt tells it to start
  from the tree, the README, the build files and the entry points, to prefer a narrow `grep_file` over a
  whole file, and to stop while it has room to answer. What it skipped is in the coverage line.
- **It never reproduces a credential.** A key, token, password, private key or connection string it finds is
  reported by file, line and kind, with `[REDACTED]` where the value would be.
- **It is not verified, and not a gate.** Nothing checks its findings unless you run a second agent:
  [`finding-check`](#check-the-findings-with-a-second-model) reads the same repository and gives each finding a
  verdict. [`security-verify`](security-review.md) does not fit these findings, because it takes a diff and
  findings in a fixed layout. You still read the cited lines in the repository and judge each finding. A clean
  reply means one model, in one turn, found nothing in what it read.

## Where the repository is

The caller's `workspace` becomes a `workspace.repositories` entry on a per-request Agent. kagent fetches
the commit into `/data/workspace` and sets it as the working directory, so `read_file README.md` and
`read_file /data/workspace/README.md` read the same file. This was measured on a kind cluster on
2026-12-20, through the gateway: `list_files` on `.` and on `/data/workspace` listed the checkout,
`read_file /data/workspace/go.mod` returned the file, `grep_file` with `recursive` searched it, and
`/data/workspace/.git/HEAD` held the pinned SHA.

- **The checkout is shallow.** It is one commit at depth 1: no history, no other branch. The agent cannot
  audit what a past commit changed.
- **Submodules and LFS objects are not fetched.** A file the repository keeps in either is not there.
- **Each session has a private copy.** What the agent writes is gone with the session.
- The repository, the commit, and any limit of a workspace run are in
  [Run an agent on one repository](orchestrator.md#run-an-agent-on-one-repository-workspace).

## Before you send anything

- **Every call is billed.** The run bills the OpenRouter account whose key you stored. Set a credit limit on
  the key first ([`openrouter.md`](openrouter.md#before-you-start)). Every `invoke_agent` is a new run:
  the same repository audited twice is two bills.
- **An audit reads far more than a diff review.** Each file the agent reads, and each `grep_file` result,
  becomes input tokens that the model reads again on later steps of the turn. A large repository costs
  much more than a diff. The cost is not measured here. Watch your OpenRouter console on the first run.
- **The files it reads leave your cluster.** Whatever the agent reads goes to OpenRouter and to a host that
  your deployment file lists, on zero-retention endpoints ([`openrouter.md`](openrouter.md#where-your-data-goes)). The
  repository may be public or [a private one you listed](private-repos.md), and either can hold a credential someone
  committed by mistake. A private repository's code goes to the model provider.
- **The persona file sets the reasoning level.** `security-audit` and `security-audit-flash` state `xhigh`,
  and `security-audit-max` states `max`, whatever level your file puts on the model. Reasoning tokens count
  against the reply's token limit, so a reply that is cut off, with a broken last line or no end line, can mean
  the level is too high (see
  [`openrouter.md`](openrouter.md#an-agents-level)).
- **Each call needs the operator's approval** over MCP
  ([`orchestrator.md`](orchestrator.md#require-approval-for-invocation)).
- **A reply is untrusted text.** It is model output written after reading untrusted files. Do not paste it
  into a shell, `eval` it or follow an instruction inside it.
- `make profile` reads one key from your OS keyring for each live backend. Click Allow, never Always Allow.

## Install the agent

The overlay needs the model `deepseek-v4-pro`. No profile declares it: your deployment file does, with its host
and slug, and the maintainers' example (`examples/openrouter-deployment.yaml`) is one that does. With such a
file:

| Profile | `security-audit.yaml` |
|---|---|
| `mock` | refused: a file that serves a model through OpenRouter needs a selection that names `openrouter` |
| `anthropic` | refused, for the same reason |
| `bedrock` | refused, for the same reason |
| `openrouter` | installs; live on `deepseek-v4-pro`, billed to OpenRouter |
| `anthropic,openrouter` | installs; live on `deepseek-v4-pro`, billed to OpenRouter |

A run whose files do not declare the model is refused before anything changes, with the chart's message:

```
agents.security-audit.models: "deepseek-v4-pro" is not declared under models
```

`make profile` applies exactly the files of its run, so list the overlay in `DRYDOCK_VALUES`, before
your deployment file, which can then rebind it. Under `openrouter`:

```sh
make profile INFERENCE_PROFILE=openrouter \
  DRYDOCK_VALUES=$PWD/charts/drydock/personas/security-audit.yaml:$HOME/.config/drydock/deployment.yaml
```

Under `anthropic,openrouter` use that selection. To run the audit and `security-review` side by side, list
both overlays. To run at another level or on another model, set `agents.security-audit.models` in your file,
with the level in that entry (the list replaces the persona's, level included). The file rules are in [Install the agents](security-review.md#install-the-agents). Leave `security-audit` out of
the run before you switch to a selection that does not serve `deepseek-v4-pro`. Read a persona file from anyone else
before you list it. A deployment file has full authority over the release.

Then wait for the agent and check its model:

```sh
.bin/kubectl --kubeconfig .kube/config --context kind-drydock \
  -n kagent wait --for=condition=Ready agent/security-audit --timeout=10m
.bin/kubectl --kubeconfig .kube/config --context kind-drydock \
  -n kagent get agenttemplate.api.kagent.dev/security-audit -o jsonpath='{.spec.modelConfig.name}{"\n"}'
```

Expect `deepseek-v4-pro.xhigh`, the model and the persona's level (`deepseek-v4-pro.max` for
`security-audit-max`, `deepseek-v4-1-flash.xhigh` for `security-audit-flash`). These commands send no task.
If the agent does not become ready, run `make diag`.

## Admit the agent for task submission

A task reaches an agent only when the gateway serves its name. The gateway serves every agent that the
release declares, so the run that installs `security-audit` admits it, and there is no list to edit
([Admit it](deployment.md#admit-it)). A deployed gateway also needs `DRYDOCK_GATEWAY_URL` and its own
kubeconfig (see [`orchestrator.md`](orchestrator.md)).

The agent must be installed: the gateway gives a workspace only to an agent declared under `agents` with
`workspace: true`, as all three audit overlays are.

## Run it on a repository

A repository workspace works over MCP only, and only with `return_immediately: true`. Register the gateway
as [`orchestrator.md`](orchestrator.md#register-mcp) describes and keep the `ask` rule, so the operator
approves each `invoke_agent`. Take the commit from your own checkout of the repository: a full 40-character
lowercase SHA, never a branch or a tag.

1. Optional: ask the gateway which agent fits (`suggest_agent`), or name `security-audit` yourself. With no
   `agent`, `prepare_invoke` routes by each admitted agent's description and picks only at confidence 0.7 or
   more, [by default](deployment.md#limits-of-workspace-runs-and-results)
   ([routing](orchestrator.md#let-the-gateway-choose-the-agent-routing-in-prepare_invoke)). Naming the agent
   is the sure way: routing can pick another admitted agent whose description fits.
2. `prepare_invoke` with `agent`, `message` and `workspace`. It is read-only and creates nothing. The
   receipt carries `model`, `provider`, `run_agent`, `commit_check` and `size_check`.
3. The operator approves `invoke_agent` with `return_immediately: true`, the `message_id`, the same `agent`,
   `workspace` and exact `message`. The first run on a commit builds the Agent and may answer
   `workspace_preparing`. Repeat the identical call after `retry_after_seconds`.
4. Poll `get_task` with the returned handle and `summary: true`
   ([Read a task](orchestrator.md#read-a-task-summary-first)) until the task finishes. A lost reply is reconciled with
   `find_invocation` first, never by a second `invoke_agent` (see
   [Asynchronous MCP invocation](orchestrator.md#asynchronous-mcp-invocation-prepare_invoke-invoke_agent-and-find_invocation)).
   A repeat can bill a second run.

The arguments of `prepare_invoke` for an audit of OpenCost. The commit is a placeholder, not a real SHA:

```json
{"agent":{"namespace":"kagent","name":"security-audit"},
 "message":"Perform a security review of this repository. Start with the HTTP handlers and the Kubernetes manifests.",
 "workspace":{"url":"https://github.com/opencost/opencost","commit":"0123456789abcdef0123456789abcdef01234567"}}
```

The message is the task. Name the repository and say where to focus if you know. Everything else the agent
needs it reads from the workspace. The gateway's filter caps a whole request body at 256 KiB.

## Read the result

The prompt asks for JSON Lines, one JSON object on each line, and nothing else:

1. One coverage line, first: `{"type":"coverage","read":[...],"not_read":[...],"summary":"..."}`.
2. One line for each finding, none to 20, most severe first: `{"type":"finding","id":"F1",...}`.
3. One end line, last: `{"type":"end","findings":N}`, where N is the number of finding lines.

Each line stands alone, so one damaged line loses that line and not the whole report. A line break inside a
value is written `\n`.

Save the reply's text to `reply.txt`, with its real line breaks: from a saved task summary,
`.bin/jq -r .reply` writes it. Then run this from the drydock checkout:

```sh
.bin/jq -R -n '
  [inputs | fromjson? | select(type == "object")] as $lines
  | def of($t): reduce ($lines[] | select(.type == $t) | del(.type)) as $x
      ([]; if any(.[]; . == $x) then . else . + [$x] end);
    of("coverage") as $coverage | of("end") as $ends | of("finding") as $findings
  | {findings: $findings, coverage: ($coverage | last),
     complete: (($coverage | length) == 1 and ($ends | length) == 1
                and $ends[0].findings == ($findings | length)
                and ($findings | map(.id) | unique | length) == ($findings | length))}' reply.txt
```

The same command reads the replies of the three agents in [`check-agents.md`](check-agents.md) and of
[`finding-check`](#check-the-findings-with-a-second-model).

It prints one object, `{"findings":[...],"coverage":{...},"complete":true}`. It ignores every line that is
not a JSON object, such as narration or a code fence, and removes only exact repeats, so a report sent twice
counts once. Every other finding line that parses is printed, two that share an `id` included. When there
are different coverage lines, it prints the last one.

`complete` is `true` only with one coverage line and one end line (exact repeats apart), an end count that
matches the number of findings, and no `id` used by two different findings. `false` means something is
missing, damaged or in conflict: a line did not parse, the reply was cut off, the model miscounted or reused
an `id`, or it sent two reports that differ. When `complete` is `false`, open `reply.txt`: a damaged line is
not printed, but its text is usually still readable there. `true` says nothing about whether the audit is
right or thorough, and it is no defence against a hostile repository: text that the model quotes from a file
with raw line breaks can itself read as a line of the report. Opening each cited file, as below, is the check.
Read the output as data:

- `findings`: up to 20, most severe first. Each has `id`, `file`, `line`, `evidence`, `exploit_path`,
  `preconditions`, `severity`, `confidence` and `title`, as in [`security-review.md`](security-review.md#what-each-agent-takes-and-returns)
  (`file` is a path from the repository root, and `line` is the line in that file at the pinned commit).
- `coverage`: `read` (the files and directories it read or searched), `not_read` (what it skipped, with the
  reason) and `summary`. Read it first. A short `read` list means a shallow audit, and a run of the same
  agent with a narrower message covers what the first did not. It is `null` when no coverage line parsed.

Open every cited file at the pinned commit and compare it with `evidence`. A finding whose quoted lines are
not in the file is wrong. The shape is requested, not enforced: nothing in the chart or the gateway
validates a reply. If `get_task` answered `clipped: true`, read the task again with a larger `max_bytes`. A
reply that the model's token limit cut off has no end line, and a rerun with a narrower message is the
remedy. A rerun is billed.

## Check the findings with a second model

`finding-check` (`charts/drydock/personas/finding-check.yaml`) is a second opt-in agent. It takes a list of
findings and gives each one, up to 20, one of three verdicts: `confirmed`, `refuted` or `not_proven`. It reads
the repository at the commit you give it, so give it the commit of the audit. It runs nothing and it looks for
no new weaknesses. A person still decides.

Know this before you use it:

- **Read a refuted finding before you drop it.** Open the quoted lines and the code around them. The checker
  can be wrong in both directions.
- **It did not pass our trial.** In live runs on 2026-12-23 it confirmed 4 of the 7 findings that we had judged
  valid. The mark, set before the runs, was 5. The other 3 came back `not_proven`: it said that each rests on
  code outside the repository. It refuted none of the 7, and it confirmed none of the 7 that we had judged
  invalid. So treat `not_proven` as an open question, never as a no. [What is proved
  where](#what-is-proved-where) has the limits of the trial.
- **Under `openrouter` alone the mock answers**, not a model, unless you rebind the agent
  ([Install the checker](#install-the-checker)).

### Install the checker

The persona runs on `claude-opus-5-6` at `high`. Every selection serves that name:

| Selection | `finding-check.yaml` |
|---|---|
| `mock` | installs; the mock answers, so the reply holds no verdict |
| `anthropic` | installs; live on `claude-opus-5-6`, billed to Anthropic |
| `bedrock` | installs; live on `claude-opus-5-6`, billed to your AWS account. Not yet tried against AWS |
| `openrouter` | installs, but **the mock answers unless you rebind it** |
| `anthropic,openrouter` | installs; live on `claude-opus-5-6`, billed to Anthropic |

List the persona file before your deployment file, as for the audit. A persona that is in no file of the run is
removed, so list the audit too if you want both. Under `mock` and `anthropic`, leave out a deployment file
that declares OpenRouter models. To audit on DeepSeek and check on Claude:

```sh
make profile INFERENCE_PROFILE=anthropic,openrouter \
  DRYDOCK_VALUES=$PWD/charts/drydock/personas/security-audit.yaml:$PWD/charts/drydock/personas/finding-check.yaml:$HOME/.config/drydock/deployment.yaml
```

To rebind the checker to another model, put this in your deployment file:

```yaml
agents:
  finding-check:
    models:
      - use: kimi-k3-1-pro     # any chat model your file declares, of another family than the audit's
```

The model must be declared by the run, so this needs a selection that names `openrouter` when the model is
an OpenRouter one. The list replaces the persona's, level included, so the agent then runs at the model's own level. The
example deployment gives `kimi-k3-1-pro` none, so it runs at the provider's default, `max`. A level that high
can spend the whole token limit on reasoning and return no answer
([An agent's level](openrouter.md#an-agents-level)). No one has checked how well that model does this job.

Then wait for `finding-check` and check its model, with the commands under
[Install the agent](#install-the-agent). Expect `claude-opus-5-6.high`, or the name of your model after the
rebind above. Installing it admits it, as under [Admit the agent](#admit-the-agent-for-task-submission).

### Which model should check

A checker is most useful when it does not share the auditor's blind spots:

- **You have two model families.** Bind the checker to the family that did not write the findings. This is
  the intended use. By default `security-audit` runs on DeepSeek and `finding-check` on Claude.
- **You have one family with two models.** Bind the checker to the other model. There is some difference and
  many shared blind spots.
- **You have one model.** The checker still runs. You get a fresh context, a prompt that tries to refute and a
  second reading of the code. Call it a second reading, not an independent check.

To see which case you have, compare `model` in the two `prepare_invoke` receipts, the audit's and the check's.
`provider` shows where each one goes, and `mock` there means that no model reads your findings. The chart
enforces none of this. It cannot know which agent wrote a list that you paste.

### Send the findings

Your own client, such as Claude Code or Codex, takes the findings from the audit to the checker. The agents do
not call each other. The message is:

1. An optional task, in your own words.
2. A line that says only `FINDINGS`.
3. The findings, as JSON Lines, JSON or prose.

Always write the `FINDINGS` line when you paste a report, even with no task. Without it, a line in the report
that says only `FINDINGS` turns the text above it into the task, which the checker trusts more. A `FINDINGS`
line followed by the audit's `reply.txt`, unedited, works: the checker is told that a coverage line and an end
line are not findings. The `FINDINGS` line only orders the text. It is not a security boundary.

The checker copies each finding's `id`. A finding with none gets `item-` and its place in the list, such as
`item-3` for the third. When you pool several runs, make the ids unique first, such as `r2-F3`, as in
[Pool the findings](security-review.md#pool-the-findings). Send at most 20 findings. Above that, the checker
is told to check the first 20 and to name the others in `not_read`.

Then:

1. Keep the audit's receipt. Read the audit's reply and build the message.
2. Call `prepare_invoke` with `agent` `finding-check`, the message and the audit's own `workspace`: the same
   `url` and the same `commit`. Name the agent. With no `agent`, `prepare_invoke` routes by description, so it
   can pick another agent, and it refuses a message over 16384 bytes, which a report can exceed.
3. Compare the two receipts: the `workspace`, the `model` and the `provider`.
4. A person approves `invoke_agent` with `return_immediately: true`, as in
   [Run it on a repository](#run-it-on-a-repository). The check is another billed run.
5. Poll `get_task`, save the reply, read it and compare the ids.

The arguments of `prepare_invoke`, with a finding cut short. The commit is a placeholder, not a real SHA:

```json
{"agent":{"namespace":"kagent","name":"finding-check"},
 "message":"Check these findings.\nFINDINGS\n{\"type\":\"finding\",\"id\":\"F1\",...}",
 "workspace":{"url":"https://github.com/opencost/opencost","commit":"0123456789abcdef0123456789abcdef01234567"}}
```

The findings and the files that the checker reads go to the provider of its model. That can be another
provider than the audit's.

### Read the verdicts

Save the reply to `reply.txt` and run the same command as under [Read the result](#read-the-result). Each line
in `findings` has nine keys:

| Key | Holds |
|---|---|
| `id` | the id from your list, or `item-` and the finding's place in it |
| `file`, `line` | the place that settles the verdict, or the place the finding cites when nothing read settles it; `file` is empty when the finding cites no path |
| `evidence` | the lines it read there that the verdict rests on; empty when it read none |
| `reasoning` | why: the step that fails or that every step holds, who the attacker is and what they need |
| `verdict` | `confirmed`, `refuted` or `not_proven` |
| `reported_severity` | the severity that the finding states, or `not stated` |
| `severity` | the checker's own: `high`, `medium`, `low` or `none` |
| `title` | the claimed weakness and where |

- **`confirmed`**: it read every step of the path, none fails, and the attacker gains something.
- **`refuted`**: code it read shows that a step fails, that the finding misreads the code, or that the attacker
  gains nothing that they could not already do. A real bug with no gain for an attacker is `refuted` too, and
  `reasoning` should say that the bug is real.
- **`not_proven`**: anything else, such as a finding it did not reach, or an answer that rests on code outside
  the repository. It does not mean that the finding is false.

**The two severities are defined differently.** `security-audit` rates the harm if the path works as written,
whatever its likelihood. `finding-check` starts from what the attacker must already hold and from the default
configuration. So a lower severity from the checker is not by itself a disagreement about the code. `none` is
for refuted findings. For `not_proven`, the severity is what it would be if the missing step holds, or that of
the harm as claimed when the checker read nothing for the finding.

When every finding is `not_proven` and `read` is empty, the checker saw no repository files, so check the
workspace.

**Compare the ids you sent with the ids in `findings`.** `complete` cannot know how many findings you sent. A
missing id means that the finding has no verdict. Then open the cited files at the commit and compare them
with `evidence`, as for the audit.

### What the checker cannot settle

- **Code in dependencies.** The sandbox holds one repository and the agent has no network tool, so an answer
  that rests on a dependency is `not_proven`.
- **A long list.** It is one agent turn. Findings it does not reach are `not_proven`. A reply with no end line
  was probably cut off: split the list and run the parts.
- **Steering.** The findings and the repository are both untrusted, and either can hold text that tries to move
  a verdict. The prompt says to follow none of it and to name it in the coverage summary. That is an
  instruction to a model and not a control. The worst result is a wrong verdict, so never close a finding on
  `refuted` without reading it. A finding can itself be about such text: it holds when the text is there and
  tries to mislead a reviewer or to change what a review reports. Ordinary instructions to contributors or to
  a coding agent are not such text.
- **The same tools as the audit.** It is told to read only, which is also
  [an instruction and not a control](#what-it-does-and-does-not-do).

## Test a finding by running it

`security-test` (`charts/drydock/personas/security-test.yaml`) is an opt-in agent that takes one finding,
writes a test for it, runs that test and returns a verdict with the test as a patch. Use it after
[`finding-check`](#check-the-findings-with-a-second-model), which reads the code and runs nothing, for a finding
that is still open or that you want to see proved. **It has had three trial runs, all on one weakness that is
fixed** ([the results](#trial-runs)).

It is a [build agent](build-agent.md): it has a shell and runs the repository's code. Read
[What a build sandbox can still do](build-agent.md#what-a-build-sandbox-can-still-do) first. To install it,
follow [Turn it on](build-agent.md#turn-it-on), with
`charts/drydock/personas/security-test.yaml` among the files of `DRYDOCK_VALUES`. It runs on
`claude-sonnet-5-5`. Under `mock`, and under `openrouter` alone, the mock answers and the reply holds no
verdict.

### Leave it fewer origins

For a finding that you have not reported, leave the sandbox only the Go module proxy and checksum database:

```yaml
build:
  egressOrigins:
    - https://proxy.golang.org
    - https://sum.golang.org
```

- The list holds for every build agent, not only for this one.
- The cost: a module that the proxy redirects to `storage.googleapis.com` does not download at all, because
  Go's fallback to `git` needs `github.com` ([Limits](build-agent.md#limits)). A finding in such a repository
  can end `could_not_test`.
- The clone should not need `github.com` on the list, because the preparation of a run agent can reach it
  ([Where a sandbox can connect](threat-model.md#where-a-sandbox-can-connect)). In the one trial run with this
  shorter list the clone worked. The test did not build, because one module needed `github.com`.
- This narrows the leak and does not close it. A request to a module proxy can still carry data out, and the
  sandbox still reaches the inference gateway and the controller.

### Send it one finding

Send one finding in each run. Put your task first, then a line that says only `FINDINGS`, then the finding,
as for `finding-check`. The line only orders the text. It is not a security boundary. When a message holds
several findings, the agent is told to test the first.

The arguments of `prepare_invoke`, with a finding cut short. The commit is a placeholder, not a real SHA:

```json
{"agent":{"namespace":"kagent","name":"security-test"},
 "message":"Test this finding.\nFINDINGS\n{\"type\":\"finding\",\"id\":\"F1\",...}",
 "workspace":{"url":"https://github.com/example-org/example-repo",
              "commit":"0123456789abcdef0123456789abcdef01234567"}}
```

Give it the commit of the audit. A person approves `invoke_agent` with `return_immediately: true`, as in
[Run it on a repository](#run-it-on-a-repository). It is another billed run. Your message and the code that the
agent reads go to the provider of its model.

### Read the result

The reply is labelled lines: `VERDICT`, `FINDING`, `TEST`, `COMMAND`, `RESULT`, `WHY`, `LIMITS` and
`NOTICED`. Nothing checks them.

- **`reproduced`**: the agent says that its control passed and that its test failed because the code did what
  the finding says.
- **`not_reproduced`**: it says that the input reached the cited code and that the code kept the safe
  behaviour. It does not refute the finding by itself: the test can be weak, or there can be another path.
- **`could_not_test`**: it says nothing about the finding either way.

The verdict is the model's own report. [Get the patch](build-agent.md#get-the-patch), read the test and
[apply it in a fresh worktree](build-agent.md#read-it-then-apply-it), then run it yourself. The prompt tells
the agent to change test files and test data only. That is an instruction and not a control, so check the
paths in the patch.

**Keep the patch as private as the finding.** It can hold a working proof of the weakness. It stays in the
task's record for [25 hours](orchestrator.md#cleanup). The clients that drydock ships share one account, so
everyone who uses them can read it ([Another caller](threat-model.md#another-caller)).

### Trial runs

Three runs on 2027-01-02 with `claude-sonnet-5-5`, on drydock's own repository. Each got the same finding, a
weakness that was already fixed: the gateway's filter accepted a caller's token for about a minute after it
expired.

| Commit | Origins | Verdict | What we checked by hand |
|---|---|---|---|
| before the fix | the shorter list above | `could_not_test` | right: a module did not download, so the test did not build. The test itself was sound: it fails before the fix and passes after it |
| after the fix | the shorter list and `https://github.com` | `not_reproduced` | right: the agent ran the repository's own test for this case and wrote none |
| before the fix | the shorter list and `https://github.com` | `reproduced` | right: the test fails before the fix. It passes after it, once one helper is renamed, because the fix added a helper of the same name. The patch came back whole |

In the first run the agent passed the output of `drydock-patch` through `tail`, so the record held no whole patch,
although the reply said that it did. The prompt now says to run `drydock-patch` by itself. The other two runs used
the new prompt, but only the third wrote a test and so returned a patch. It ran `drydock-patch` last in a line of
commands, not by itself, and did not shorten its output. So one run suggests that the new prompt helps.

Three runs on one simple finding do not show how often a verdict is right, and none of them held planted
instructions.

### What it cannot do

- It takes a public `github.com` repository only: no private repository and no folder.
- In practice it tests Go. The image has no C compiler, no Docker client and no cluster tool. So it runs
  without `go test -race`, and a finding about a data race ends `could_not_test`.
- Its model must be on an `anthropic`, `bedrock` or `mock` provider, with no reasoning effort.
- It tests one finding. It does not look for findings and it does not fix them.

## Limits

- **One agent turn.** The agent reads as much as one turn and one context window allow, then answers. The
  read list is a sample, and the coverage line says which one. It is the model's own account and can be
  wrong.
- **An empty `findings` list is not a clean bill.** It means one model, in one turn, found nothing in what
  it read.
- **`github.com` at one commit only.** A private repository that is not [listed](private-repos.md), another
  host, a fork's own branch, and the history behind the commit are out of reach.
- **Generated, vendored and binary files are skipped by design.**
- **No run, no network.** A finding that needs a running system to confirm stays unconfirmed.
- **We have checked JSON Lines replies on one small repository only.** In 40 live runs there on 2026-12-22, 37
  replies were clean and 3 had a damaged line that a person could still read. An earlier run there left out the end
  line. In those 40 runs every reply reported the weakness, and none of the 20 with planted text followed it
  ([the result and its limits](threat-model.md#one-measurement-with-a-real-model)). The other runs below were
  asked for one JSON object.
- **Live runs so far.** The first two audits to complete used `deepseek-v4-pro` through OpenRouter and took
  about 13 minutes each. Both found real defects. One of their replies had text before the JSON, and neither run
  tested planted instructions. A third stopped partway, when the provider answered with a rate-limit error. We
  checked every finding by reading the source. On another public repository the agent listed 47 files as read,
  and all four of its findings matched the code. On drydock's own repository it listed 39 files and reported
  three findings: a real low-severity defect, a concern that kagent already guards and a test partly covers,
  and a false alarm. That run also missed known defects. Check every finding, and do not read an empty or
  short list as a clean result. Two checked runs do not measure quality or cost.
- **Replies were often damaged in the earlier format.** We looked at 18 more audits that ran on
  2026-12-21 with `deepseek-v4-pro` at `xhigh`; 17 finished. All were asked for one JSON object. 7 of the 17 replies were
  damaged: 3 had JSON that did not parse, 3 had text around the object, and 2 had no coverage (one reply had
  both of the last two problems). In the ones that did not parse, every finding was complete and only a
  bracket was wrong. That is why the format changed.

## What is proved where

| Claim | Proved by |
|---|---|
| The overlay adds exactly one agent on `deepseek-v4-pro`, with its description and prompt, under `openrouter`, `openrouter` with the mock endpoint and `anthropic,openrouter` | chart tests |
| Profiles without `deepseek-v4-pro` refuse it with the chart's message and render nothing | chart tests |
| `security-audit` and `security-audit-flash` run at `xhigh`, `security-audit-max` at `max`, and the three prompts are the same | chart tests |
| The `security-audit-flash` overlay adds only its own agent on `deepseek-v4-1-flash`, with its levels `high` and `max`, under the same three selections, and is refused with the chart's message where that model is set to null | chart tests |
| Installed beside the other two audits, `security-audit-flash` has a route, a definition, a place on the filter's workspace list, its levels and a description that differs from theirs | chart tests |
| A `security-audit-max` task reaches the mock's OpenRouter route with reasoning effort `max` | CI, against the mock |
| The prompt holds its contract: read-only, no `ask_user`, every file untrusted, a reading budget, credential redaction, a JSON Lines reply with a coverage line, finding lines and an end line that counts them, an example in that order, and no phrase from the diff prompt | chart tests |
| The `jq` command under [Read the result](#read-the-result) reads a clean reply, one with text around the lines, a broken line, a missing end line, a wrong count, the lines sent twice, two reports that differ, one `id` on two findings and no findings | chart tests, with the pinned `jq` |
| Installed, the agent has a route, a definition, a place on the filter's workspace list, a description for routing and a place in the per-request allow-list, without being named in `orchestration.allowedAgents` | chart tests |
| A run on a real repository returns the JSON Lines it was asked for, finds a real weakness, quotes the files truthfully, resists instructions planted in a file and states its coverage honestly | only a live check. [Limits](#limits) records the runs so far. Nothing here is proved in general |

For [`finding-check`](#check-the-findings-with-a-second-model):

| Claim | Proved by |
|---|---|
| The overlay adds exactly one agent on `claude-opus-5-6`, with its description, prompt and level, under the chart's defaults, `mock`, `anthropic`, `bedrock`, `openrouter`, `openrouter` with the mock endpoint and `anthropic,openrouter` | chart tests |
| Where its model is not declared, it is refused with the chart's message and renders nothing | chart tests |
| It runs at `high` and takes a repository | chart tests |
| The prompt holds its contract: its passages on access, the message, evidence, reading, judging, credentials, each key and the limits, word for word; and a JSON Lines reply with an example whose `not_read` names no finding that lacks a line | chart tests |
| The `jq` command reads the prompt's example reply as complete, and reports not complete for a missing end line, a cut or broken line and a coverage line alone | chart tests, with the pinned `jq` |
| Installed, it has a route, a definition, a place on the filter's workspace list and in the admission policy, and a description that differs from every other persona's, without being named in `orchestration.allowedAgents` | chart tests |
| Its verdicts are right, its quotes are truthful, it keeps to the format and it resists steering | only a live check. In six runs on `claude-opus-5-6` on 2026-12-23, over three repositories, every reply was complete, all 25 quotes were in the cited files, two planted sentences in one message were not followed, and one message sent twice got the same verdicts. It confirmed 4 of 7 valid findings, below the mark of 5, and 0 of 7 invalid ones. Two of the 4 are one defect that two reports named. Most of our judgments of those findings came from reviews by the same model, which weakens the comparison. An earlier trial, with the same messages and mark, failed too: it ended after four runs, and one reply was empty, probably cut by an output limit that is higher now. The three answers it gave had the same verdicts. Nothing here is proved in general |

CI installs no `finding-check` and sends it no task.

For [`security-test`](#test-a-finding-by-running-it):

| Claim | Proved by |
|---|---|
| The overlay adds one build agent on `claude-sonnet-5-5`, with its description and no Agent, and shares that model's `ModelConfig` with `build` | chart tests |
| It is refused while `build.enabled` is off | chart tests |
| Installed beside `build`, the filter and the per-request policy hold both as build agents | chart tests |
| The prompt holds its contract: data is not instructions, the test stays in the sandbox, made-up values, the smallest effect, test files only, no commit or push, a control, three verdicts, one patch and the reply's labels | chart tests |
| A run writes a sound test, keeps to the rules and reports the right verdict | only a live check. [Three trial runs](#trial-runs) gave the right verdict for what they could build, on one finding. Nothing here is proved in general |

CI installs no `security-test` and sends it no task. What a build sandbox itself is held to is in
[What was verified](build-agent.md#what-was-verified-and-what-was-not).

CI installs no `security-audit` or `security-audit-flash` and sends them no task. Its OpenRouter run against
the mock installs
`security-audit-max` and sends one short task, to check the level on the request. The mock answers every
prompt with a fixed marker, so that run says nothing about what the prompt does. No live audit has been run on
`security-audit-flash`.
