# Build agents

A build agent changes code in a public `github.com` repository at one commit, is told to run its checks, and gives
you back a patch. You read the patch and apply it yourself. Build agents are off until you turn them on.

Unlike the other agents that the chart declares, except the opt-in [subscription one](subscription.md), a build
agent **has a shell** and runs code from the repository. Every caller that your gateway admits can run it. Read
[What a build sandbox can still do](#what-a-build-sandbox-can-still-do) before you turn it on.

## What it is, and what it is not

- It is an agent declared with `harness: build`. A harness is the program that runs an agent. This one is Claude
  Code with a shell, in an image that you build on your machine, on the kagent Harness `drydock-build`.
- It works on a checkout of one repository at one full commit. It can read and edit files, build and test.
- Its result is a patch in the task's record, and a reply that says which commands ran and which failed. The
  reply is the model's own report. Nothing checks it.
- Nobody approves the commands it runs inside the sandbox.
- It does not commit, push or open a pull request. It has no credential to do that with.
- It is not CI. Run your own checks on the patch.
- It takes no [private repository](private-repos.md), no [folder](local-folders.md) and no reasoning effort.
- Its image adds `bash`, `git`, `ripgrep`, `make`, `curl`, `tar`, `unzip`, `openssl` and Go 1.27.5 with the core
  Unix tools. It has no C compiler (so no `go test -race`), no Docker client and no cluster tool, and it does not
  run as root. Go does not download another toolchain (`GOTOOLCHAIN=local`), so a repository that needs a newer
  Go does not build.
- You run it through the gateway, over MCP. `make task` and A2A cannot reach it: the chart creates no standing
  agent for it, and the gateway makes one for each repository and commit.

The gateway and a rule in the cluster (the admission policy `drydock-per-request-agents`) hold the gateway to that
shape: the `drydock-build` Harness, the `drydock-build` egress list and one public repository. The rule applies to
the gateway's own account. Someone with rights on the cluster can still create other agents by hand.

## What you need

- drydock running on your local kind cluster, with the orchestration gateway. `make up` installs both.
- **A Claude model on the `anthropic` or `bedrock` profile.** The `mock` model is accepted too, but it gives a
  fixed reply, so it shows that the wiring works and changes no code.
- **The build image,** built on your machine. It is not published, and building it works on kind only.
- Room in the worker. One build sandbox books 2000 MiB and 2 CPUs by default, of the 4032 MiB and 4 CPUs that
  kind's one worker offers. See [Limits](#limits).

## Turn it on

**1. Build the image.**

```sh
make -s build-image
```

It builds `images/build-agent`, pushes it to a registry on your machine (`drydock-registry`, port 5001, or
`DRYDOCK_REGISTRY_PORT`) and prints one line, the image's address by digest:

```text
<address>:5000/drydock/build-agent@sha256:<64 hex>
```

**2. Turn the feature on in a deployment file.** Add this to your own file, for example
`~/.config/drydock/deployment.yaml`, with the line that step 1 printed:

```yaml
build:
  enabled: true
  image: <address>:5000/drydock/build-agent@sha256:<64 hex>
```

```sh
chmod 600 ~/.config/drydock/deployment.yaml
```

**3. Apply it with the shipped agent.** `charts/drydock/personas/build.yaml` declares an agent named `build` on
`claude-sonnet-5-5`. List it before your own file:

```sh
hack/secret.sh set ANTHROPIC_API_KEY   # once, if you have not stored it
DRYDOCK_VALUES=$PWD/charts/drydock/personas/build.yaml:$HOME/.config/drydock/deployment.yaml \
  make profile INFERENCE_PROFILE=anthropic
```

Pass the same files on every later `make profile`. A run without them removes the agent and turns build agents
off.

Under `bedrock`, every file must be outside the repository ([Bedrock](bedrock.md)), so copy the persona file out
first. Setting `DRYDOCK_VALUES` also replaces the default private file, so list it, with the `build` block in it:

```sh
cp charts/drydock/personas/build.yaml "$HOME/.config/drydock/build-persona.yaml"
chmod 600 "$HOME/.config/drydock/build-persona.yaml"
DRYDOCK_VALUES=$HOME/.config/drydock/build-persona.yaml:$HOME/.config/drydock/values.yaml \
  make profile INFERENCE_PROFILE=bedrock
```

**4. Update the gateway.** `make profile` keeps the gateway's old image, so rebuild it. An older image cannot run a
build agent: the cluster refuses what it creates.

```sh
make orchestration
```

**5. Check.**

```sh
.bin/kubectl --kubeconfig .kube/config -n kagent get \
  harnesses.api.kagent.dev/drydock-build egresspolicies.api.kagent.dev/drydock-build
```

While `build.enabled` is on, the chart adds the Harness `drydock-build`, the EgressPolicy `drydock-build` (where
the sandbox may connect), one model setting for each model that a build agent uses (named `<model>.build`), and
the rules for build agents in the admission policy. It also changes the chat models of the `mock`, `bedrock`,
`openrouter` and `selfhosted` providers, so that the gateway drops the `x-api-key` header from each request to
them.

### Add your own build agent

A second build agent ships too: `security-test`
[tests one security finding](security-audit.md#test-a-finding-by-running-it) and returns a verdict with the test
as a patch.

Declare it like [any agent](deployment.md#define-your-own-persona), with `harness: build`:

```yaml
agents:
  fix-go:
    description: Fixes a Go bug, runs the tests and returns a patch.
    harness: build
    workspace: true
    models:
      - use: claude-opus-5-6
    prompt:
      text: |-
        ...
        Finish by running drydock-patch once, as a command of its own: no pipe, no redirect.
```

- `workspace: true` is required.
- The model must be on an `anthropic`, `bedrock` or `mock` provider, with no reasoning effort and no output
  schema.
- Start from the prompt in `charts/drydock/personas/build.yaml`. There is a patch only if the agent runs
  `drydock-patch`, and the prompt is what asks for that.
- **Give a build agent a name of its own. Do not switch an existing agent to `harness: build`.** You can lose
  track of the runs that it started before ([Earlier runs after a switch](#earlier-runs-after-a-switch)).

## Run one

1. Run `make orchestrator`, keep it running and [register it](orchestrator.md#register-mcp) with your assistant.
2. [Make your assistant ask you](orchestrator.md#require-approval-for-invocation) before each `invoke_agent`.
3. Ask in plain words, with the repository and a full commit that is pushed to GitHub: "Ask drydock's build agent to
   add a test for the empty input case of ParseList in https://github.com/example-org/example-repo at commit
   `<40 hex>`".

The assistant makes the same calls as for [any repository run](orchestrator.md#the-flow). `prepare_invoke`:

```json
{"agent":{"namespace":"kagent","name":"build"},
 "message":"Add a test for the empty input case of ParseList, and make it pass.",
 "workspace":{"url":"https://github.com/example-org/example-repo",
              "commit":"0123456789abcdef0123456789abcdef01234567"}}
```

Then you approve `invoke_agent` with `return_immediately: true`. A new repository or commit takes a while to
prepare, so it may answer `workspace_preparing`: repeat the identical call after about 15 seconds. Then poll
`get_task` with `summary: true` until the task ends. Keep the `session_id` and `task_id`. To stop a run, see
[Stop a run](orchestrator.md#stop-a-run).

Do not put a token, a password or private data in the message or in the repository: the sandbox could send it
on. The repository's code and your message go to the model's provider.

If your gateway has a [decision model](orchestrator.md#let-the-gateway-choose-the-agent-routing-in-prepare_invoke)
and you name no agent, it may choose the build agent for a public `github.com` repository. Check the agent in the
receipt before you approve.

## Get the patch

The patch is not in the reply. `drydock-patch` prints every change that Git does not ignore, new build outputs
included, as one patch against the commit, in this frame:

```text
-----BEGIN DRYDOCK PATCH-----
base <the commit>
bytes <the length of the patch>
sha256 <the sha256 of the patch>

<the patch>
-----END DRYDOCK PATCH-----
```

That output is part of the task's transcript. A patch must be copied byte for byte, so do not have an assistant
retype it: [`drydock-patch-fetch`](../cmd/README.md#drydock-patch-fetch) copies it to your machine and checks it. It
never applies it. With `make orchestrator` running, from your drydock checkout:

```sh
hack/orchestrator.sh header |
  DRYDOCK_GATEWAY_URL=https://localhost:18443 DRYDOCK_GATEWAY_CA="$PWD/.kube/orchestration-ca.pem" \
  go run ./cmd/drydock-patch-fetch --session <session_id> --task <task_id> \
    --commit <the commit you gave the run> --out change.patch
```

The token goes to the command on standard input. It is never in an argument, a variable or a file.

The command writes `change.patch`, which must not exist yet, only when:

- the task has finished, and its shell tool printed exactly one patch;
- the patch is against that commit, and its length and checksum match its frame;
- it is `git diff` output from the first line to the last, with no symbolic link, submodule, rename or copy, and no
  path outside the work tree or in `.git`.

Otherwise it writes nothing and says which check failed. If the agent printed two different patches, or shortened the
output of `drydock-patch`, for example with `tail`, ask for one whole patch in a new run.

A passing check shows that your copy is what the sandbox printed. It does not show that the patch is good: the
sandbox can print anything. Results stay for [25 hours](orchestrator.md#cleanup) after the task's last event, and
nowhere after that.

## Read it, then apply it

Treat the patch as code from a stranger. Read all of it before you run anything.

`drydock-patch-fetch` first lists the changed paths. Those that can run code on your machine or in your CI, or steer
a tool, come first: the Makefile, scripts, `.github/workflows`, `go.mod` and `go.sum`, editor and agent settings, and
tests. That list is a help, not a safety check. After the paths come any warnings: the run did not complete, a path is
binary, or the patch holds characters that can hide or reorder text on your screen. Then come the commands, for the
top of your clone of the repository:

```sh
git worktree add --detach ../patch-<commit>-<checksum> <commit> &&
  cd ../patch-<commit>-<checksum> &&
  git apply --check '<path>/change.patch' &&
  git apply --index '<path>/change.patch' &&
  git diff --cached --text --color=never --no-ext-diff --no-textconv | less -+r -+R
```

Paste what the command printed, not this example. It is one chain that stops at the first step that fails. It applies
the patch in a fresh worktree at the commit, so your own working copy stays as it is, and ends by showing the whole
change. Read that, not the patch file: a screen can hide part of a raw patch.

Look also for `go:generate` lines, removed or weakened tests, and build outputs that do not belong. Never pass
`--unsafe-paths` to `git apply`. Commit and push yourself.

## Limits

All keys are under `build` in your deployment file. Run `make profile` after a change.

| Limit | Key | Default | Range | Change it when |
|---|---|---|---|---|
| Memory of one sandbox | `memoryMiB` | 2000 | 1024 to 30720 | a build or test runs out of memory |
| CPU of one sandbox | `cpuMillicores` | 2000 | 250 to 16000 | lower it to run more at once, raise it for speed |
| Minutes for one command | `commandMinutes` | 20 | 1 to 120 | your test suite takes longer |
| Largest patch, in KiB | `maxPatchKiB` | 24 | 4 to 24 | you want to keep task records small. You cannot raise it above 24 |
| Where it may connect | `egressOrigins` | the six below | 1 to 16 `https://` hostnames | your build needs another host, or needs fewer |

The default origins are `https://proxy.golang.org`, `https://sum.golang.org`, `https://github.com`,
`https://release-assets.githubusercontent.com`, `https://dl.k8s.io` and `https://get.helm.sh`. Besides these, the
sandbox reaches the inference gateway and the controller.

- Your list replaces the default list. An entry is `https://` and a hostname: no port, path, wildcard or IP
  address.
- **List public hostnames only.** The chart refuses names inside the cluster (`.svc`, `.local`, `.kagent` and the
  like), because such a name could open a service that relies on the sandbox not reaching it, such as the store of
  [uploaded folders](local-folders.md). It cannot know every name of yours that points into the cluster:
  `https://vault.monitoring`, which is `<service>.<namespace>` for a namespace of yours, passes, and so does a
  name under a cluster domain of your own.
- `GOSUMDB` is fixed to `sum.golang.org` and `GOPROXY` to `https://proxy.golang.org|direct`. Adding another proxy
  to the list does not make Go use it.
- **Some Go modules do not download.** The Go proxy answers some module zips with a redirect to
  `storage.googleapis.com`, which is not on the default list. Go then fetches the module with `git` from the
  module's own host. It still checks the sum, against the repository's `go.sum` or, for a module that is not in it,
  with `sum.golang.org`. That needs a host on the list, so it works for a module on `github.com`. It fails for one
  served from another domain, such as `google.golang.org/api` or `k8s.io/kubernetes`. The error names that domain:

  ```text
  unrecognized import path "google.golang.org/api": https fetch: Get "https://google.golang.org/api?go-get=1": ...
  ```

  It names `storage.googleapis.com` instead where the repository sets a `GOPROXY` of its own without `direct`.
  To fetch such modules, add `https://storage.googleapis.com` to `egressOrigins`, beside the default ones. The
  cost: the sandbox can then reach every bucket there, and can send what it holds to one.
- **Go can fetch a module that the Go proxy blocks.** The proxy refuses modules that it knows to be malicious
  (`403 Forbidden`, "SECURITY ERROR"). Go then tries the module's own host, as it does after every error of the
  proxy, and the sum does not stop it: `sum.golang.org` can still list such a module. Check every new or changed
  dependency in a patch before you apply it.
- **The memory and CPU limits are bookings on one worker.** With the defaults, two build sandboxes fill kind's
  worker, or one build sandbox and five other agents. A run that finds no room waits about 60 seconds and is then
  refused ([sizing](architecture.md#worker-and-actor-sizing)). A sandbox larger than the worker has nowhere to
  run.
- **The memory limit does not cover files under `/data`:** the checkout, Go's module and build caches and Go's
  temporary files. They are on the worker node's disk, with no quota, so a build can fill that disk and disturb
  everything else on the node. `/tmp` is memory and stops at half of `memoryMiB`.
- `commandMinutes` only sets Claude Code's own time limit for one command of its `Bash` tool. A program that runs
  in the background, or that detaches, can outlive it. It is not a security control.
- `maxPatchKiB` bounds what `drydock-patch` prints. A program in the sandbox can override it, so it is not a
  security control. Claude Code shows an output of about 30 KB or more only as a preview, which is why the range
  stops at 24.
- The limits of [repository runs](orchestrator.md#limits-of-workspace-runs) apply too: 250 MiB per repository and
  20 run agents at once by default.
- drydock sets no limit on what a run spends.

## What a build sandbox can still do

The sandbox is gVisor, which gives the agent a kernel of its own, apart from the node's. The worker pods that
hold the sandboxes are not privileged, but they run as root with powerful capabilities and a host path (row A4 of
the [threat model](threat-model.md#manipulated-agent)). Inside the sandbox, assume the worst: a hostile file
in the repository, or a hostile dependency, can take over the agent.

- **It runs code from the repository and its dependencies,** including build scripts and tests.
- **It can send whatever it holds to any origin on the list.** That is the checkout and your message. The list
  includes `github.com`: code in the sandbox that has a token of its own can push the data to an account of its
  owner. A public module proxy also fetches from the server that a module's name points to, so a request to it
  can carry data further.
- **That includes the public repository itself,** if someone gives the sandbox a token that can write to it, for
  example in the message or in a file of the repository.
- **It can call any chat model of the inference gateway,** not only its own. On a billed profile that costs
  money, and drydock sets no spending limit. It cannot reach the [decision model](orchestrator.md).
- **It can reach the controller,** like every sandbox ([threat model](threat-model.md#manipulated-agent), A5).
- **The list of tools is not a boundary.** Claude Code is set to offer `Bash`, `Edit`, `NotebookEdit`, `Read`,
  `TaskStop` and `Write`, and no web or MCP tool. A shell can do what the other tools would. What holds the
  sandbox is gVisor, the egress list and the fact that it holds no credential.
- The prompt tells the agent to treat files and command output as data, and never to commit or push. A prompt is
  a request to a model, not a control.

## Why it holds no credential and cannot push

- **No provider key.** The key stays with the inference gateway, which adds it outside the sandbox. For its
  model calls the agent uses an identity token of its own, made for that gateway, which arrives in the header
  `x-api-key`. The gateway drops that header before it passes a request on, and for an `anthropic` model it puts
  the provider key there instead.
- **No GitHub token.** The repository is public, so it is cloned with no credential. The gateway and the
  admission policy refuse a build run with a credential.
- **No Kubernetes service account.**
- **The egress list names no credential,** so Substrate adds none to the sandbox's requests.

So it cannot push with your rights, open a pull request as you, or read a private repository of yours. drydock
gives it nothing to do that with. It cannot protect a secret that you put in the message or the repository.

## Turn it off

1. Fetch the patches that you want, and wait for running tasks to end. What happens to a task that is running at
   that moment was not tried.
2. Take the build persona files (`build.yaml`, `security-test.yaml`) and your own build agents out of your
   deployment files, and remove the `build` block or set `enabled: false`.
3. Run `make profile` with the remaining files in `DRYDOCK_VALUES`.

The chart then removes the Harness, the egress list and the build agents' rules. The image stays in the local
registry until `make down`.

A build run that has finished cannot be continued after this: a new message in its session is refused with
`permission_denied`, and nothing is sent. `list_tasks` and `get_task` with its `session_id` still read its
results, and [`list_runs`](orchestrator.md#list-your-runs) still lists it, under its `dd-run-` name, until the
session expires.

The run's Agent stays in `kagent` until the gateway removes it, 24 hours after it was created by default
(`orchestration.runMaxAgeHours`), or sooner when there are many runs. To remove it earlier you need rights on
the cluster, such as the kubeconfig that `make up` writes; a caller of the gateway cannot. This lists the Agents
that are left:

```sh
.bin/kubectl --kubeconfig .kube/config --context kind-drydock -n kagent get agents.api.kagent.dev -o json |
  .bin/jq -r '.items[] | select(.spec.harnessRef.name == "drydock-build") | .metadata.name'
```

Delete each with:

```sh
.bin/kubectl --kubeconfig .kube/config --context kind-drydock -n kagent delete agents.api.kagent.dev <name>
```

## Earlier runs after a switch

The gateway ties a run on a repository or an uploaded folder to the harness of its agent. When an agent that stays
in the release becomes a build agent, or stops being one, this can happen to the runs that it started before:

- `list_sessions` no longer lists them for the agent.
- A new message in the session of one is refused with `permission_denied`, and nothing is sent.
- `find_invocation` answers `outcome_unknown`, although the run exists.
- `invoke_agent` refuses a receipt for a new run from before the switch, whether or not it was sent before. The code
  is `invalid_argument` or `permission_denied`. Look in `list_runs` before you prepare the same request again: a new
  receipt starts a second run.

Until the session of a run expires, `list_tasks` and `get_task` with its `session_id` still read its results.
[`list_runs`](orchestrator.md#list-your-runs) still lists it among your newest runs, perhaps under its `dd-run-`
name.

## Errors

From `make build-image` and `make profile`:

| Message | What to do |
|---|---|
| `target(s) 'build-image' require DRYDOCK_PLATFORM=kind` | build agents work on kind only |
| `DRYDOCK_REGISTRY_PORT must be a port from 1024 to 65535` | fix or unset the variable |
| `build.image: "..." must be a reference pinned by sha256 digest` | set `build.image` to the line that `make -s build-image` prints. `""` means it is not set |
| `agents.<name>.harness: build needs build.enabled: true` | turn `build` on, or take the agent out |
| `agents.<name>: a build agent needs workspace: true` | add it |
| `agents.<name>: a build agent's model must be served by an anthropic, bedrock or mock provider` | rebind the agent, or use another profile |

From the gateway:

| Message or code | What it means |
|---|---|
| `this agent builds a repository: pass workspace with a url and a commit` | a build agent does not run without a repository |
| `this agent builds only a public github.com repository, not an uploaded folder` | or `not a listed private one`: use a public repository |
| `no agent takes this request: a build agent needs a workspace …` | you named no agent and only build agents are left: pass `workspace` with a public repository and a commit |
| `this agent takes no effort; leave effort out` | remove `effort` |
| `permission_denied` for a build agent that is declared, after an upgrade | the gateway's image is old. Run `make orchestration` |
| `permission_denied` when you continue a session | the build agent was [switched off](#turn-it-off), or the agent has [become a build agent or stopped being one](#earlier-runs-after-a-switch). Nothing was sent. Read the results with `list_tasks` and `get_task` |
| `workspace_preparing` | not ready yet, nothing was sent. Repeat the identical call |
| `workspace_failed` | it never became ready. The commit may not be pushed, the repository may not be public, the worker may be full, or the image could not be pulled (if the registry's address changed, build and apply again). A person decides |
| `outcome_unknown` | the worker may be full, or the reply was lost. Call `find_invocation`. Do not send again |

The full list is under [Errors](orchestrator.md#errors).

From `drydock-patch`, in the task's reply or transcript:

| Message | What to do |
|---|---|
| `drydock-patch: no changes to report` | the agent changed nothing that Git tracks or would track |
| `drydock-patch: the patch is <n> bytes, over the limit of <m> KiB` | ask for a smaller change. Check for build outputs that the repository does not ignore |
| `drydock-patch: run it inside the repository's work tree` | the agent ran it in another directory |

A task whose worker is lost ends `TASK_STATE_FAILED`. drydock never sends the message again on its own.

## What was verified, and what was not

**A real model has run a build agent three times**, each time to test one finding on drydock's own repository
([the results](security-audit.md#trial-runs)). Every other run used the mock, which follows a fixed script. How well
a real model fixes code, and how often it ends with a whole patch, is not known.

In CI on kind, jobs of their own build the image, install the chart with a build agent, and run scripted turns
through the gateway (`test/e2e/build_test.go`):

- `TestBuildAgentRunsThroughGateway`: a receipt, a run and a patch that comes back whole. A failing build, no change
  and a patch over the limit are each reported and do not fail the task. The same receipt again starts nothing new.
- `TestBuildSandboxHoldsNoCredential`: the tools the model receives, the pinned commit, and no provider key or service
  account token in the sandbox or in what the model receives.
- `TestBuildAgentEgress`: the Go module proxy answers, and a list of other addresses, `api.openai.com` and the
  Kubernetes API among them, does not.
- `TestBuildAgentAdmission`: the cluster admits the one shape the gateway creates, and refuses each Agent the test
  tries that differs from it in one way.
- `TestCrashedBuildRunEndsFailed`: a lost worker fails the task, the input is not sent again, and the session takes a
  new message.

Without a cluster, `charts/build_test.go` checks what the chart renders and refuses,
`internal/orchestration/build_test.go` the gateway's refusals, and `images/images_test.go` `drydock-patch`.

Not verified:

- The `bedrock` profile with a build agent, and `anthropic` alone. The three runs above used Anthropic's API with the
  profiles `anthropic,openrouter`.
- The steps and commands on this page, run as written. `drydock-patch-fetch` has its own tests
  (`cmd/drydock-patch-fetch` and `internal/patch`), against a stand-in for the gateway.
- A second message in a session that builds on the files of the first.
- What happens to a command that passes its time limit, to a sandbox that runs out of memory, and to a build when
  the worker is full.
- A large build, and what happens when one fills the node's disk.
