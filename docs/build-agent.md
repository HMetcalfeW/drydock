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
the rules for build agents in the admission policy. It also changes `bedrock` and `mock` models, so that they
drop the `x-api-key` header from each request.

### Add your own build agent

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
        Finish by running drydock-patch once.
```

- `workspace: true` is required.
- The model must be on an `anthropic`, `bedrock` or `mock` provider, with no reasoning effort and no output
  schema.
- Start from the prompt in `charts/drydock/personas/build.yaml`. There is a patch only if the agent runs
  `drydock-patch`, and the prompt is what asks for that.
- **Give a build agent a name of its own. Do not switch an existing agent to `harness: build`.** The gateway
  names each repository run after the agent and its harness. After a switch, the agent's old runs are no longer
  listed for it, and an old receipt starts a second run.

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
and you name no agent, it may choose the build agent. Check the agent in the receipt before you approve.

## Get the patch

The patch is not in the reply. `drydock-patch` stages every change that Git does not ignore, new build outputs
included, and prints the difference from the commit in this frame:

```text
-----BEGIN DRYDOCK PATCH-----
base <the commit>
bytes <the length of the patch>
sha256 <the sha256 of the patch>

<the patch>
-----END DRYDOCK PATCH-----
```

That output is part of the task's transcript, which `get_task` without `summary` returns. A patch must be copied
byte for byte, so fetch it with a program and do not have an assistant retype it. With `make orchestrator`
running, from your drydock checkout:

```sh
umask 077
out="$(mktemp -d)"
.bin/jq -n --arg s '<session_id>' --arg t '<task_id>' \
  '{jsonrpc: "2.0", id: 1, method: "tools/call",
    params: {name: "get_task", arguments: {session_id: $s, task_id: $t, max_bytes: 1048576}}}' \
  >"$out/request.json"
hack/orchestrator.sh header |
  .bin/jq -r '"header = \"Authorization: \(.Authorization)\""' |
  curl -q -sS --fail --config - --noproxy localhost --cacert .kube/orchestration-ca.pem \
    -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
    -H 'MCP-Protocol-Version: 2025-06-18' \
    --data-binary "@$out/request.json" -o "$out/page.json" https://localhost:18443/mcp
.bin/jq -j '
  [ .result.structuredContent.items[]
    | (.message, .artifact) | .parts[]?
    | .data?.response?.result?
    | if type == "array" then map(.text) | add else . end
    | strings
    | select(contains("-----BEGIN DRYDOCK PATCH-----\nbase "))
  ] | last // empty' "$out/page.json" |
  sed -n '/^-----BEGIN DRYDOCK PATCH-----$/,$p' >"$out/block"
```

The token goes to curl on standard input. It is never in an argument, a variable or a file.

Check what you got before you use it:

```sh
sed -n '1,4p' "$out/block" | cat -v                  # the frame's first four lines
bytes=$(sed -n '3s/^bytes //p' "$out/block")
tail -n +6 "$out/block" | head -c "$bytes" >"$out/change.patch"
wc -c <"$out/change.patch"                           # must equal "bytes"
shasum -a 256 "$out/change.patch"                    # must equal "sha256" (on Linux: sha256sum)
echo "$out"
```

- `base` must be the commit that you sent.
- **If the length or the checksum differs, do not apply the patch.**
- If `block` is empty, the patch may be on a later page. `.bin/jq .result.structuredContent.next_item
  "$out/page.json"` prints a number when there is one. Add `from_item: <number>` to `arguments` and fetch again.
- If jq says `Cannot iterate over null`, the gateway refused the call. See
  `.bin/jq '.error // .result.content' "$out/page.json"`.

A matching checksum shows that your copy is what the sandbox printed. It does not show that the patch is good:
the sandbox can print anything. Results stay for [25 hours](orchestrator.md#cleanup) after the task's last
event, and nowhere after that.

## Read it, then apply it

Treat the patch as code from a stranger. Read all of it before you run anything.

```sh
less "$out/change.patch"                             # less shows control characters; cat would act on them
cd <your clone of the repository>
git apply --stat --summary "$out/change.patch"       # which files, new modes, new links
git worktree add --detach ../build-review <base>     # a fresh copy at the commit
cd ../build-review
git apply --check "$out/change.patch"
git apply "$out/change.patch"
git status
```

Look hardest at files that run on your machine or in your CI: `Makefile`, scripts, `.github/workflows`, `go.mod`
and `go.sum`, and `go:generate` lines. Look for removed or weakened tests, symbolic links (mode `120000`),
submodules (mode `160000`) and build outputs that do not belong. Never pass `--unsafe-paths` to `git apply`.
Commit and push yourself.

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
- **List public hostnames only.** The chart does not refuse a name inside the cluster, and such a name can open a
  service that relies on the sandbox not reaching it, such as the store of [uploaded folders](local-folders.md).
- `GOPROXY` and `GOSUMDB` are fixed to the two Go hosts above. Adding another proxy to the list does not make Go
  use it.
- **The memory and CPU limits are bookings on one worker.** With the defaults, two build sandboxes fill kind's
  worker, or one build sandbox and five other agents. A run that finds no room waits about 60 seconds and is then
  refused ([sizing](architecture.md#worker-and-actor-sizing)). A sandbox larger than the worker has nowhere to
  run.
- The memory limit does not cover the checkout, which is on the node's disk with no quota. `/tmp` is memory and
  stops at 192 MiB.
- `maxPatchKiB` bounds what `drydock-patch` prints. A program in the sandbox can override it, so it is not a
  security control. Claude Code shows an output of about 30 KB or more only as a preview, which is why the range
  stops at 24.
- The limits of [repository runs](orchestrator.md#limits-of-workspace-runs) apply too: 250 MiB per repository and
  20 run agents at once by default.
- drydock sets no limit on what a run spends.

## What a build sandbox can still do

The sandbox is gVisor, which gives the agent a kernel of its own, apart from the node's. The worker pods that
hold the sandboxes run privileged. Inside the sandbox, assume the worst: a hostile file in the repository, or a
hostile dependency, can take over the agent.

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
  model calls the agent uses an identity token of its own, made for that gateway. The gateway removes or
  replaces it before a request leaves the cluster.
- **No GitHub token.** The repository is public, so it is cloned with no credential. The gateway and the
  admission policy refuse a build run with a credential.
- **No Kubernetes service account.**
- **The egress list names no credential,** so Substrate adds none to the sandbox's requests.

So it cannot push with your rights, open a pull request as you, or read a private repository of yours. drydock
gives it nothing to do that with. It cannot protect a secret that you put in the message or the repository.

## Turn it off

1. Fetch the patches that you want, and wait for running tasks to end. What happens to a task that is running at
   that moment was not tried.
2. Take the build persona file (and your own build agents) out of your deployment files, and remove the `build`
   block or set `enabled: false`.
3. Run `make profile` with the remaining files in `DRYDOCK_VALUES`.

The chart then removes the Harness, the egress list and the build agents' rules. The image stays in the local
registry until `make down`.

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
| `this agent takes no effort; leave effort out` | remove `effort` |
| `permission_denied` for a build agent that is declared, after an upgrade | the gateway's image is old. Run `make orchestration` |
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

**No real model has been tried.** Every run so far used the mock, which follows a fixed script. Whether a real
model changes code well, runs the right checks and ends with `drydock-patch` is not known.

In CI on kind, `TestBuildHarnessProof` (`test/e2e/build_test.go`) builds the image, applies **its own copies** of
the Harness, the egress list, the models and the agent, and runs scripted turns through the gateway. It checks:

- the tool list that the model receives;
- the checkout is at the pinned commit;
- no provider key and no service account token is found in the sandbox, and the model receives no `x-api-key`
  header;
- a small program builds, tests and comes back as a whole patch, and a module download works;
- the Go module proxy answers, and a list of other addresses, `api.openai.com` and the Kubernetes API among them,
  does not;
- patches within the limit arrive whole, one over it is refused, and no change is refused;
- a lost worker fails the task, the input is not sent again, and the session takes a new message.

The chart's own objects are checked without a cluster: `TestBuildObjects`, `TestBuildOffRendersNothing` and
`TestBuildRejections` (`charts/build_test.go`). `TestBuildAdmission` in the same file reads the text of the
admission rules; it does not ask a cluster. The gateway's refusals are unit tests
(`internal/orchestration/build_test.go`), and `drydock-patch` has its own (`images/images_test.go`).

Not verified:

- The chart's objects and admission rules together with the gateway on a cluster.
- The `bedrock` and `anthropic` profiles with a build agent.
- The steps and commands on this page, run as written. The commands under [Get the patch](#get-the-patch) were
  written from the code and have never been run.
- A second message in a session that builds on the files of the first.
- What happens to a command that passes its time limit, to a sandbox that runs out of memory, and to a build when
  the worker is full.
- Large builds, which may need more than the 192 MiB that `/tmp` holds.
