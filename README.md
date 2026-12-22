<p align="center">
  <img src="docs/drydock.png" width="128" alt="Gopher holding a wrench aboard a tugboat">
</p>
<h1 align="center">drydock</h1>

<p align="center">
  <strong>Start a local Kubernetes sandbox for AI agents with <a href="#quickstart"><code>make up</code></a>.</strong><br>
  Try the default mock model without API keys or inference fees.
</p>

<p align="center">
  <a href="#prerequisites">Prerequisites</a> ·
  <a href="#architecture">Architecture</a> ·
  <a href="#profiles-and-models">Models</a>
</p>

drydock is an independent project. It uses OpenTofu to create a local kind cluster.
The cluster runs [kagent](https://github.com/kagent-dev/kagent) with Agent Substrate's gVisor sandboxes.
[agentgateway](https://github.com/agentgateway/agentgateway) is the single OpenAI-compatible
inference endpoint.

## Status

Available now:

- The stack on kind: kagent 1.1.0 and Agent Substrate 1.1.0 (gVisor sandboxes), with agentgateway 1.8.1
  as the inference endpoint. A mock LLM is the default model. OpenTofu creates the cluster.
  metrics-server 0.9.2 runs in `kube-system`, so `kubectl top` works and a HorizontalPodAutoscaler can
  read resource metrics (the first data can take up to about a minute after install). A cluster created
  earlier gets it with `make metrics-server`, with no recreate.
- CI runs on GitHub Actions (`ubuntu-24.04-arm`). Job `check` runs lint, unit tests, build, image and
  drift. Job `e2e` runs on kind.
- The orchestration gateway serves MCP and A2A over one HTTPS origin. It authenticates short-lived
  caller credentials. `make up` installs a private gateway on kind, and `make task` sends work through it.
- Over MCP, a caller can ask an agent that sets `workspace: true` for one run on one `github.com`
  repository at a full commit SHA, public or [a private one you list](docs/private-repos.md), by adding a
  `workspace` to `prepare_invoke`, `invoke_agent` and
  `find_invocation`. A repository over `orchestration.maxRepositoryMiB` (250 MiB of files by default), as
  listed or as its `.gitattributes` could make it at checkout, is
  refused (a listed private repository is not checked). The gateway creates a thin per-request Agent for it, waits
  until it is Ready and sends the message, under the same per-call approval
  and no-automatic-resubmit rules as every invocation. The gateway removes these Agents on its own (an
  Agent that never became Ready after 6 minutes, any Agent after 24 hours, and the oldest ones when more
  than 15 remain; these numbers are
  [defaults you can change](docs/deployment.md#limits-of-workspace-runs-and-results)), and kagent expires
  every idle session 25 hours after its last activity. See
  [`docs/orchestrator.md`](docs/orchestrator.md#run-an-agent-on-one-repository-workspace).
- With a decision model, `prepare_invoke` can choose the agent when the call names none: it picks only at
  confidence 0.7 or more (also a default). Otherwise it answers `routing_undecided`: no agent gets the message,
  but it was sent to the decision model. See
  [`docs/orchestrator.md`](docs/orchestrator.md#let-the-gateway-choose-the-agent-routing-in-prepare_invoke).
- The [GitHub issue triage pilot](docs/ticket-triage.md) has an issue form and an opt-in Haiku agent.
  A maintainer reviews the agent's recommendations. GitHub Actions verifies dispatch through the HTTPS
  gateway on kind with the mock Haiku backend.
- The [security review pair](docs/security-review.md) is two opt-in agents that have no shell. Each runs on the
  `kagent-default` harness and holds only its file tools and `ask_user`, inside its own sandbox. Its own
  workspace starts empty and holds no copy of the repository, so it sees only the message about the change.
  Neither takes a repository.
  `security-review` reads one diff the way an attacker would. `security-verify` tries to refute its
  findings. By default both run on `claude-opus-5-6`, so the same model reviews and verifies. A deployment
  file can rebind either, for example the reviewer onto DeepSeek V4 Pro through OpenRouter for another model
  family. You run `security-review` two or three times and pool the findings before `security-verify`. You or Claude Code do the
  pooling. No script does. Under `anthropic,openrouter`, one release serves both agents live. With one
  backend at a time, the two agents run one after the other. GitHub Actions verifies dispatch for both
  against the mock.
- The [`security-audit` agent](docs/security-audit.md) is the whole-repository counterpart: a caller pins one
  `github.com` repository at a full commit SHA as the run's `workspace`, and the agent reads it with
  its file tools, with no shell, and reports exploit paths with file and line evidence, and what it
  did and did not read. It runs on DeepSeek V4 Pro through OpenRouter at reasoning effort `xhigh`;
  `security-audit-max` is the same audit at `max`, slower and costlier. At least nineteen live
  audits have completed, none of `security-audit-max` and none with the JSON Lines reply it now asks for. A
  person must check every finding it reports.
- Three opt-in [checking agents](docs/check-agents.md): `test-gaps` lists the negative tests one diff is
  missing, `docs-check` compares a repository's documentation with its code, and `threat-model` turns
  one design into threats and the tests that would prove each defence. Each replies in JSON Lines for a
  person to check. No live run of these has been done.
- Inference profiles: `mock`, `anthropic` (API key), `bedrock`, `openrouter` and an opt-in Claude
  subscription mode for personal use. `bedrock` runs Claude on Amazon Bedrock with a private values
  file. It runs in CI only for now (see below). `openrouter` serves chat models through
  OpenRouter with an API key from your OS keyring and the models of your own deployment file
  ([`docs/deployment.md`](docs/deployment.md)). One Claude backend and `openrouter` can run together
  in one install (`anthropic,openrouter`).
- drydock's own Kubernetes resources are a Helm chart, `charts/drydock`. `make up` and `make profile`
  install it as the release `drydock` (see [The drydock chart](#the-drydock-chart)).

M2 is planned and not built. It is a Go CLI `drydock` driven by one `drydock.yaml`, and a catalog of
specialist agent personas. Your local agent harness dispatches the personas. See [Roadmap](#roadmap).

## Prerequisites

- Docker Desktop with at least 8 GiB of memory and 6 CPUs, or Docker on Linux with the same resources
- Go, Docker and make, plus curl, tar, unzip and openssl. `make tools` installs OpenTofu, tflint,
  golangci-lint, shellcheck and the other tools into `.bin/`, at the versions in `install/versions.env`
- Apple Silicon macOS or Linux arm64. These are the platforms drydock is tested on. amd64 is cross-built
  but not run

`make tools` downloads kubectl, helm, kind, kagent, jq, gitleaks, tflint, golangci-lint, shellcheck,
tofu and tflint-ruleset-aws into `.bin/`. It verifies each download by sha256. drydock writes nothing to
`~/.kube`. The cluster's kubeconfig is `.kube/config`. [`AGENTS.md`](AGENTS.md) describes the gates.

## Quickstart

```sh
make up                                    # kind, metrics-server, kagent, agentgateway, the drydock chart (mock model, sample agent), the orchestration gateway
```

Run a task in the sandboxed sample agent through the local orchestration gateway. `make task` forwards a
port to the gateway and mints its own short-lived token, so you export nothing. To use a deployed
gateway instead, set its origin as the [orchestration guide](docs/orchestrator.md) describes.

```sh
make task TASK="Say hello"
```

`make down` destroys the cluster.

`make help` lists every target. `make e2e` runs the end-to-end tests against a running cluster.
`make ui` is unavailable for now. See [Security model](#security-model).
`make orchestrator` forwards the local gateway to `https://localhost:18443` and prints the MCP registration
commands for Claude Code and Codex. Keep it running while a harness is connected.

## Architecture

In the diagram, a task runs left to right. Your harness or `make task` reaches the cluster only through
the orchestration gateway. Behind the gateway, the filter checks the short-lived Kubernetes token and the
caller, and that the caller owns any task or session a message continues. For task reads and cancel, the
kagent controller checks ownership. The agent runs in a gVisor sandbox. Its model calls leave through
Substrate's egress and reach the inference gateway. The inference gateway adds the provider key, so no
key enters the sandbox. The dashed line is a one-time step (`make profile`). It is not part of each request.
[`docs/architecture.md`](docs/architecture.md) has the details.

```mermaid
flowchart LR
  subgraph machine["Your machine"]
    harness["Claude Code or Codex<br/>(MCP)"]
    task["make task<br/>(A2A)"]
    keyring[("OS keyring<br/>Anthropic or OpenRouter API key")]
  end
  subgraph cluster["kind cluster drydock (OpenTofu, make up)"]
    subgraph orch["Orchestration (drydock)"]
      ogw["orchestration gateway<br/>agentgateway, HTTPS"]
      filter["orchestration-filter<br/>token, caller, continuation owner"]
    end
    subgraph kagent["kagent"]
      ctrl["kagent-controller<br/>sessions, tasks"]
    end
    subgraph substrate["Agent Substrate"]
      router["atenet-router"]
      actor["agent actor<br/>gVisor sandbox"]
      egress["atenet-egress<br/>allowlist, no keys"]
    end
    subgraph inference["Inference (drydock)"]
      igw["inference gateway<br/>agentgateway, OpenAI-compatible"]
      secret[("Secret<br/>provider key or credentials")]
      mock["mock LLM<br/>(default)"]
    end
  end
  anthropic["Anthropic API"]
  bedrock["Amazon Bedrock"]
  openrouter["OpenRouter"]

  harness -->|"HTTPS, short-lived token"| ogw
  task -->|"HTTPS, short-lived token"| ogw
  ogw --> filter --> ctrl --> router --> actor --> egress --> igw
  keyring -.->|"make profile"| secret
  secret --> igw
  igw --> mock
  igw --> anthropic
  igw --> bedrock
  igw --> openrouter
```

## The drydock chart

Everything that drydock itself puts in the cluster comes from one Helm chart, `charts/drydock`. Helm
installs it as release `drydock` in namespace `drydock-inference`. The chart holds the gateway, the models
(three by default), the mock, the ModelConfigs, the `sample` agent, the security objects and, if you opt
in, the subscription objects. `make up` installs the chart (through `make profile`). `make profile` runs
the install again. It reverts out-of-band edits and removes what the run no longer declares. For
example, switching to `anthropic` removes `mock-llm`.

- The values are shaped like the planned M2 `drydock.yaml` (`providers`, `models`, `agents`). The
  schema is strict, so an unknown key is an error. A profile is an overlay in
  `charts/drydock/profiles/` that wires one provider, and your own choices go in a deployment file
  ([`docs/deployment.md`](docs/deployment.md)).
- The NetworkPolicies always render. The orchestration Gateway and filter render when orchestration
  is enabled.
- The chart contains no Secret and takes no credential as a value. You create the Anthropic and
  OpenRouter keys and the subscription token outside the chart (see below,
  [`docs/openrouter.md`](docs/openrouter.md) and [`docs/subscription.md`](docs/subscription.md)).
- An M1 cluster that was created before the chart is not supported in place. Recreate it with
  `make down && make up`. That deletes the Secrets `claude-oauth-token`, `anthropic-api-key` and
  `openrouter-api-key`, and any [repository token Secret](docs/private-repos.md). Then store the secrets again.
  Subscription users store the token again (step 3 of
  [`docs/subscription.md`](docs/subscription.md)). Anthropic users re-run
  `make profile INFERENCE_PROFILE=anthropic`. OpenRouter users re-run
  `make profile INFERENCE_PROFILE=openrouter`. Users of `anthropic,openrouter` re-run that selection.

[`docs/architecture.md`](docs/architecture.md) has the values table, rollback and the live diff.

## Profiles and models

`INFERENCE_PROFILE` selects the backend behind the gateway. Give it one profile name, or `openrouter`
together with one Claude backend (described below). A profile is provider wiring only: the provider, the
Secret that holds its key and, for a Claude backend, the three Claude names. Your own choices (models,
hosts, reasoning levels, agents) live in a deployment file that you pass with `DRYDOCK_VALUES`, and the chart
holds the defaults. [`docs/deployment.md`](docs/deployment.md) explains the three layers. Agents do not
change when you switch, unless your deployment file moves them.

| Profile | Backend | Credential |
|---|---|---|
| `mock` (default) | in-cluster mock LLM | none |
| `anthropic` | Anthropic API | `ANTHROPIC_API_KEY` from your OS keyring (`hack/secret.sh set ANTHROPIC_API_KEY`) |
| `bedrock` | Claude models on Amazon Bedrock, through the gateway | CI only, against the mock, until the follow-up to PR #12 adds credentials derived from your AWS sign-in. It also needs a private values file for your region and model IDs |
| `openrouter` | the models your deployment file declares, through OpenRouter, on the hosts it lists. It needs that file: the profile names no host and no model. The example holds the maintainers' choices: eight chat models (DeepSeek, GLM, Qwen, MiniMax, Kimi) and the decision model Jev. In December 2026 seven of the eight were open-weight, and MiniMax M4's weights were announced but not published. The mock answers the three Claude names | `OPENROUTER_API_KEY` from your OS keyring (`hack/secret.sh set OPENROUTER_API_KEY`). OpenRouter bills every request to your OpenRouter account |

Claude Opus 5.6 needs 30-day data retention. Under zero data retention the Claude API answers 400, unless
Anthropic has confirmed that your organization may use the model that way.
[`docs/deployment.md`](docs/deployment.md#keep-claude-opus-5-5) shows how to keep `claude-opus-5-5`.

In the `mock`, `anthropic` and `bedrock` profiles, the gateway allows exactly three chat models:
`claude-opus-5-6`, `claude-sonnet-5-5` and `claude-haiku-5-5`. The `openrouter` profile allows those
three, which the mock serves, and the models that your deployment file declares.

To choose your own models, hosts, reasoning levels or agents, name a deployment file with
`DRYDOCK_VALUES`, one absolute path or several separated by `:`. Every selection reads it, and the later
file wins. A selection that names `openrouter` needs one and exits 2 without it.
[`examples/openrouter-deployment.yaml`](examples/openrouter-deployment.yaml) holds the
maintainers' own OpenRouter choices. Copy it outside the repository and edit it, then run
`DRYDOCK_VALUES=/abs/path/file.yaml make profile INFERENCE_PROFILE=openrouter`. Nothing reads the example
unless you pass it. [`docs/deployment.md`](docs/deployment.md) shows how to pick your own models, set
levels, define and admit a persona and rebind a shipped one, and
[Use your own deployment file](docs/openrouter.md#use-your-own-deployment-file) has the location rules. `make profile` applies the files of its run and carries forward only `orchestration` and `subscription`, so a persona or a setting you
install by hand with `helm upgrade` lasts only until the next run, unless a deployment file holds it.

Two opt-in general-purpose agents ship as persona overlays, `general-fast` and `general-deep`, on two
OpenRouter models (see [`docs/orchestrator.md`](docs/orchestrator.md#general-purpose-agents-fast-and-deep)).
A caller names one, or names none and lets the decision model choose. A caller cannot pick a model: each
agent the operator declared has its own. It also has its own reasoning level, and for a repository run a
caller may choose another only from the levels the operator listed for that agent
([`docs/orchestrator.md`](docs/orchestrator.md#choose-the-reasoning-effort)).

An agent's definition states how hard its model thinks: `agents.<name>.models[].reasoningEffort`, up to
`max` on an OpenRouter model. The shipped persona files set it (`triage` and `test-gaps` excepted), so one
block holds a persona's name, prompt, model and level. The chart sets no level on any model. A deployment file can set one on a chat model, as the
default for agents that state none: the example sets `high` on `claude-opus-5-6` and `xhigh` on four
OpenRouter models. A level can raise cost and latency on a billed profile; no rise in reasoning tokens was
measured for the four `xhigh` models. [`docs/openrouter.md`](docs/openrouter.md#reasoning-effort) has the
table, what is proved and not yet, and how to turn a level off.

The `mock` profile also serves a decision model, `jev-1-14`, and a deployment file can declare one on
OpenRouter (the example does), under `openrouter`, `anthropic,openrouter` and `bedrock,openrouter` too.
The gateway serves it on a separate listener that only the orchestration filter can reach. It is not a
chat model, and no agent can use it. See [Decision model](docs/openrouter.md#decision-model).

The gateway answers any other model with a 404. An
agent picks a model by naming the kagent `ModelConfig` that has the same name. The `sample` agent uses
`claude-opus-5-6`, or `deepseek-v4-1-flash` when you pass the example deployment file.

To try the Anthropic profile by hand, send a billed task through the
[same configured orchestration gateway](docs/orchestrator.md).

```sh
hack/secret.sh set ANTHROPIC_API_KEY       # typed or pasted, not echoed; stored in your OS keyring (once)
make up
make profile INFERENCE_PROFILE=anthropic   # reads the key once: one keychain prompt, click Allow
make task TASK="Say hello"                 # no prompt: the token comes from kubectl create token
```

On macOS, `hack/secret.sh` stores each key with no trusted application, so every read shows a keychain
prompt. Click Allow, never Always Allow. Deny a keychain prompt that appears when you did not just apply
a profile.

To try the OpenRouter profile by hand, first apply the account settings in
[`docs/openrouter.md`](docs/openrouter.md). Then store a dedicated OpenRouter key that has a credit limit,
and send a billed task the same way. The profile needs a deployment file; this one passes the tracked
example, which is the maintainers' own choices (copy and edit it for yours):

```sh
hack/secret.sh set OPENROUTER_API_KEY       # typed or pasted, not echoed; stored in your OS keyring (once)
DRYDOCK_VALUES=$PWD/examples/openrouter-deployment.yaml \
  make profile INFERENCE_PROFILE=openrouter # reads the key once: one keychain prompt, click Allow
make task TASK="Say hello"                  # answered by DeepSeek through OpenRouter, and billed
```

[`docs/openrouter.md`](docs/openrouter.md) covers the example's models and hosts, what the gateway fixes on
every request, where your data goes, how to edit your deployment file and how to switch back. CI runs this profile only
against the mock. It never calls OpenRouter.

To run Claude on your Anthropic key and the OpenRouter models in one install, name both in one
comma-separated selection. The order does not matter. Each backend keeps its own key in its own Secret.
A key is used only by its own models. The three Claude names follow one backend, so a selection cannot
name two of `mock`, `anthropic` and `bedrock`. `mock,openrouter` is refused too, because `openrouter`
alone already serves the Claude names from the mock. Store both keys, then run:

```sh
DRYDOCK_VALUES=/abs/path/deployment.yaml \
  make profile INFERENCE_PROFILE=anthropic,openrouter # reads both keys: two keychain prompts, Anthropic then OpenRouter; click Allow on each
make task TASK="Say hello"                            # answered by the model your file gives sample, and billed
```

Anthropic bills requests to the Claude names to your Anthropic account. OpenRouter bills requests to the
OpenRouter models to your OpenRouter account. drydock meters and caps neither, so set a credit limit on
the OpenRouter key. The chart's `sample` stays on `claude-opus-5-6`, so with a file that does not move it
`make task` bills Anthropic and checks the Claude half. The example moves `sample` onto DeepSeek, which
checks the OpenRouter half. Under `openrouter` alone, an agent that names a Claude model reaches the mock. Here it
reaches Anthropic. The live check is manual and needs a person at the keychain prompts.
`bedrock,openrouter` is accepted too. On a workstation it refuses exactly as `bedrock` does. CI runs it
only against the mock. `make e2e` refuses to start while a live model is installed, so apply `mock`
first. [`docs/openrouter.md`](docs/openrouter.md#running-beside-the-anthropic-key) has the rules, what a
denied prompt leaves behind and what switching away removes.

The `bedrock` profile does not run on a workstation yet. drydock stores no AWS keys. Credentials derived
from your AWS sign-in come in the follow-up to PR #12. Until then, `make profile INFERENCE_PROFILE=bedrock`
refuses and says why. CI runs the profile against the mock. You can set up the AWS side today with
`make aws-plan` and `make aws-up`. That side is an invoke role, a monthly budget and the budget's stop.
[`docs/bedrock.md`](docs/bedrock.md) and [`docs/aws-bootstrap.md`](docs/aws-bootstrap.md) cover the
private values file, the IAM policy, cost limits and the AWS Budgets stop.

For personal use, you can opt in to run an agent on your own Claude plan. It uses your own
`claude setup-token` token instead of an API key. [`docs/subscription.md`](docs/subscription.md)
describes it. `make subscription-image` enables it by upgrading the chart release with the subscription
values. The planned M2 `drydock subscription` commands are meant to replace that step.

## Security model

The [threat model](docs/threat-model.md) lists what drydock protects, which test shows it, what no test shows
and what you should do.

The kagent controller lists, creates and runs agents. NetworkPolicies limit access to its listener to
the orchestration filter and internal runtime peers. `make install` also applies a base policy that
admits no pod, so with the chart uninstalled no pod can reach the controller on a cluster that enforces
NetworkPolicy, except one that runs on the host network or privileged. RBAC controls Kubernetes administration
separately.

The controller runs in `trusted-proxy` mode. The private gateway routes MCP and A2A to the filter. The
filter authenticates the bearer through Kubernetes TokenReview and checks the admitted subject and
agent. It forwards permitted calls with the caller's identity. Clients reach the gateway over HTTPS and
authenticate with their own short-lived bearer.

For tokens that are not ServiceAccount tokens, `trusted-proxy` trusts a JWT's claims without checking
its signature, so a token only attributes a call to a caller. It does not stop anyone who can reach the
controller. The real boundary is the NetworkPolicy plus operator-only Kubernetes RBAC
(`pods/portforward`, token minting and pod creation). For details, see
[`docs/architecture.md`](docs/architecture.md), "Controller authentication".

The stock kagent CLI and UI cannot send a bearer token. The [orchestration guide](docs/orchestrator.md)
lists the supported clients. [`docs/subscription.md`](docs/subscription.md) lists the limits of
subscription mode.

## Known gaps

drydock has no user login. The bundled database and object store are development-grade. Worker pods are
privileged. The inference gateway relies on NetworkPolicy for access control. The upstream APIs are
alpha. See the [threat model](docs/threat-model.md).

## Repository layout

Each folder below has its own README, except `internal/` and `.github/`.

| Path | What |
|---|---|
| [`charts/`](charts/README.md) | the drydock Helm chart (templates, strict values schema, profile and persona overlays) and its golden tests |
| [`cmd/`](cmd/README.md) | the programs: the mock model server, the orchestration filter and the PR review client |
| [`docs/`](docs/README.md) | guides and reference, grouped by what you want to do |
| [`hack/`](hack/README.md) | the scripts behind the make targets, and their tests |
| [`images/`](images/README.md) | the Dockerfiles for the Claude subscription, Claude review and orchestration filter images |
| [`infra/`](infra/README.md) | the OpenTofu modules: the kind cluster and the AWS side of the `bedrock` profile |
| [`install/`](install/README.md) | pinned versions and checksums, kagent config and export, CRD schemas, controller-auth values |
| `internal/` | the Go packages behind `cmd/`, documented in Go package comments |
| [`profiles/`](profiles/README.md) | the secrets helpers (`profiles/secrets/k8s/put-secret.sh`, `put-aws-secret.sh`) |
| [`test/`](test/README.md) | end-to-end tests (run by `make e2e`) and the gateway acceptance tests |
| `.github/` | the CI workflow, the issue form and the Dependabot settings |

## Versions

Every pin lives in [`install/versions.env`](install/versions.env). The current values are:

| Component | Version |
|---|---|
| Go | 1.27.4 |
| OpenTofu | 1.13.11 |
| kind / node image | 0.33.0 / Kubernetes 1.37.0 |
| kubectl / helm | 1.37.3 / 4.3.2 |
| kagent | 1.1.0 |
| Agent Substrate (chart pinned in `install/kagent-config.yaml`) | 1.1.0 |
| agentgateway | 1.8.1 |
| Gateway API | 1.7.1 |
| metrics-server | 0.9.2 |

The stock `kagent install` works on kind with Kubernetes 1.37 on Apple Silicon, gVisor included
(checked on 2026-12-05).

## Roadmap

Everything here is planned, not built.

M2:

- A Go CLI, `drydock`, with Docker as the only prerequisite and one `drydock.yaml` as input.
- An agent software factory. Specialist personas (triage, scout, architect, implement, review, taste,
  ci-fix, docs) run sandboxed in the cluster. Your local agent harness (Claude Code, Codex CLI or
  Goose) is the orchestrator and dispatches the personas. Agents never call each other.
- A Claude-only pilot, served by Anthropic or Bedrock. The Bedrock profile exists today (see above).
  Self-hosted and OpenAI models come after the pilot.
- Per-run model choice, with usage-based fallback and token and dollar caps.
- A GitHub App, `drydock-bot`, that pushes to configurable `drydock/<persona>/<task>` branches and
  never merges.
- Opt-in OpenBao with External Secrets for provider keys.
- Opt-in observability. `docs/telemetry.md` lists every signal. Nothing leaves your cluster.
- Deployment to any conformant Kubernetes 1.37 cluster, with kind for local testing.
- OpenTofu leaves the local kind path, because the CLI creates the cluster. OpenTofu stays for cloud
  modules.

## Contributing

Read [`AGENTS.md`](AGENTS.md). It has the gates, the branch and commit rules, and the secrets rules.

## License

Apache-2.0. See [`LICENSE`](LICENSE).
