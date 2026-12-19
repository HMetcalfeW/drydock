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

drydock is an independent project that provisions a local kind cluster with OpenTofu.
It runs [kagent](https://github.com/kagent-dev/kagent) with Agent Substrate’s gVisor sandboxes
and uses [agentgateway](https://github.com/agentgateway/agentgateway) as the single
OpenAI-compatible inference endpoint.

## Status

Available now:

- The stack on kind: kagent 1.0.1 and Agent Substrate 1.0.1 (gVisor sandboxes), agentgateway 1.8.1
  as the inference endpoint, a mock LLM as the default, the cluster created by OpenTofu.
- CI on GitHub Actions (`ubuntu-24.04-arm`): job `check` (lint, unit tests, build, image, drift) and
  job `e2e` on kind.
- The orchestration gateway serves MCP and A2A over one HTTPS origin and authenticates
  short-lived caller credentials. `make up` installs a private one on kind; `make task` sends work
  through it.
- The [GitHub issue triage pilot](docs/ticket-triage.md) has an issue form and an opt-in Haiku agent
  for maintainer-reviewed recommendations. GitHub Actions verifies dispatch through the HTTPS
  gateway on kind with the mock Haiku backend.
- The [security review pair](docs/security-review.md) has two opt-in, tool-free agents. `security-review`
  reads one diff the way an attacker would, on DeepSeek V4 Pro through OpenRouter, and you run it two or
  three times and pool the findings. `security-verify` tries to refute the pooled findings, on
  `claude-opus-5-5` through the Anthropic API. You or Claude Code do the pooling; no script does. Under
  `anthropic,openrouter` one release serves both live; with one backend at a time, the two run one after
  the other.
  GitHub Actions verifies dispatch for both against the mock.
- Inference profiles: `mock`, `anthropic` (API key), `bedrock` (Claude on Amazon Bedrock with a
  private values file; CI only for now, see below), `openrouter` (open-weight models through
  OpenRouter with an API key from your OS keyring) and an opt-in Claude subscription mode for personal use.
  One Claude backend and `openrouter` can run together in one install (`anthropic,openrouter`).
- drydock's own Kubernetes resources are a Helm chart, `charts/drydock`, installed as the release
  `drydock` by `make up` and `make profile` (see [The drydock chart](#the-drydock-chart)).

M2 is planned and not built: a Go CLI `drydock` driven by one `drydock.yaml`, and a catalog of
specialist agent personas dispatched from your local agent harness. See [Roadmap](#roadmap).

## Prerequisites

- Docker Desktop at 8 GiB memory and 6 CPUs or more (or Docker on Linux with the same room)
- Go, Docker and make, plus curl, tar, unzip and openssl. OpenTofu, tflint, golangci-lint, shellcheck and the rest are
  installed into `.bin/` by `make tools` at the versions in `install/versions.env`
- Apple Silicon macOS or Linux arm64 is exercised; amd64 is cross-built but not run

`make tools` downloads kubectl, helm, kind, kagent, jq, gitleaks, tflint, golangci-lint, shellcheck,
tofu and tflint-ruleset-aws into `.bin/`, verified by sha256. Nothing is written to `~/.kube`; the
cluster's kubeconfig lives in `.kube/config`. See [`AGENTS.md`](AGENTS.md) for the gates.

## Quickstart

```sh
make up                                    # kind, kagent, agentgateway, the drydock chart (mock model, sample agent), the orchestration gateway
```

Run a task in the sandboxed sample agent through the local orchestration gateway. The task forwards a
port to the gateway and mints its own short-lived token; there is nothing to export. To use a deployed
gateway instead, set its origin as described in the [orchestration guide](docs/orchestrator.md).

```sh
make task TASK="Say hello"
```

`make down` destroys the cluster.

`make help` lists every target. `make e2e` runs the end-to-end tests against a running cluster.
`make ui` is unavailable for now: see [Security model](#security-model).
`make orchestrator` forwards the local gateway to `https://localhost:18443` and prints the MCP registration
commands for Claude Code and Codex; keep it running while a harness is connected.

## Architecture

A task runs left to right. Your harness or `make task` reaches the cluster only through the
orchestration gateway. Behind it, the filter checks a short-lived Kubernetes token, the caller and who
owns the task. The agent runs in a gVisor sandbox. Its model calls leave through Substrate's egress to
the inference gateway, which adds the provider key, so no key enters the sandbox. The dashed line is a
one-time step (`make profile`), not part of each request. Details are in
[`docs/architecture.md`](docs/architecture.md).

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
      filter["orchestration-filter<br/>token, caller, task owner"]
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

Everything drydock itself puts in the cluster comes from one Helm chart, `charts/drydock`, installed
as release `drydock` in namespace `drydock-inference`: the gateway, the models (three by default), the
mock, the ModelConfigs, the `sample` agent, the security objects and, if you opt in, the subscription objects.
`make up` installs it (through `make profile`), and `make profile` re-runs it: it reverts out-of-band
edits and removes what the profile no longer renders (switching to `anthropic` removes `mock-llm`).

- Values are shaped like the planned M2 `drydock.yaml` (`providers`, `models`, `agents`), and the
  schema is strict: an unknown key is an error. A profile is an overlay in
  `charts/drydock/profiles/`.
- The NetworkPolicies always render. The orchestration Gateway and filter render when orchestration
  is enabled.
- The chart templates no Secret and takes no credential as a value. The Anthropic and OpenRouter keys
  and the subscription token are created out of band (below, in
  [`docs/openrouter.md`](docs/openrouter.md) and in [`docs/subscription.md`](docs/subscription.md)).
- An M1 cluster created before the chart is not supported in place; recreate it with
  `make down && make up`. That deletes the Secrets `claude-oauth-token`, `anthropic-api-key` and
  `openrouter-api-key`, so subscription users must store the token again (step 3 of
  [`docs/subscription.md`](docs/subscription.md)), anthropic users must re-run
  `make profile INFERENCE_PROFILE=anthropic`, openrouter users
  `make profile INFERENCE_PROFILE=openrouter` and users of `anthropic,openrouter` that selection again.

[`docs/architecture.md`](docs/architecture.md) has the values table, rollback and the live diff.

## Profiles and models

`INFERENCE_PROFILE` selects what sits behind the gateway: one profile name, or `openrouter` together with
one Claude backend (below). Agents never change when it does, with one exception: the `openrouter`
profile on its own moves `sample` onto DeepSeek, and any other selection moves it back.

| Profile | Backend | Credential |
|---|---|---|
| `mock` (default) | in-cluster mock LLM | none |
| `anthropic` | Anthropic API | `ANTHROPIC_API_KEY` from your OS keyring (`hack/secret.sh set ANTHROPIC_API_KEY`) |
| `bedrock` | Claude models on Amazon Bedrock, through the gateway | CI only, against the mock, until the follow-up to PR #12 brings credentials derived from your AWS sign-in; a private values file for your region and model IDs |
| `openrouter` | six open-weight models (DeepSeek, GLM, Qwen, MiniMax, Kimi) and the decision model Jev through OpenRouter, on a fixed list of hosts; the three Claude names are answered by the mock | `OPENROUTER_API_KEY` from your OS keyring (`hack/secret.sh set OPENROUTER_API_KEY`); every request is billed to your OpenRouter account |

In the `mock`, `anthropic` and `bedrock` profiles the gateway allows exactly three chat models:
`claude-opus-5-5`, `claude-sonnet-5-5` and `claude-haiku-5-5`. The `openrouter` profile allows those
three, served by the mock, and the six open-weight models named in
[`docs/openrouter.md`](docs/openrouter.md). Any selection that includes `mock` or `openrouter` (`anthropic,openrouter` and `bedrock,openrouter` too) also serves a decision
model, `jev-1-14`, on a separate gateway listener that only the orchestration filter can reach; it is not a
chat model and no agent can use it ([Decision model](docs/openrouter.md#decision-model)). Any other model
gets a 404. An agent picks one by naming the
kagent `ModelConfig` of the same name (the `sample` agent uses `claude-opus-5-5`, or
`deepseek-v4-1-flash` under `openrouter`).

To try the Anthropic profile by hand, use the [same configured orchestration gateway](docs/orchestrator.md)
to send a billed task.

```sh
hack/secret.sh set ANTHROPIC_API_KEY       # typed or pasted, not echoed; stored in your OS keyring (once)
make up
make profile INFERENCE_PROFILE=anthropic   # reads the key once: one keychain prompt, click Allow
make task TASK="Say hello"                 # no prompt: the token comes from kubectl create token
```

On macOS each key is stored with no trusted application, so each read shows a keychain prompt. Click Allow,
never Always Allow. Deny a keychain prompt that appears when you did not just apply a profile.

To try the OpenRouter profile by hand, store an OpenRouter key (a dedicated one with a credit limit, after
the account settings in [`docs/openrouter.md`](docs/openrouter.md)) and send a billed task the same way:

```sh
hack/secret.sh set OPENROUTER_API_KEY       # typed or pasted, not echoed; stored in your OS keyring (once)
make profile INFERENCE_PROFILE=openrouter   # reads the key once: one keychain prompt, click Allow
make task TASK="Say hello"                  # answered by DeepSeek through OpenRouter, and billed
```

[`docs/openrouter.md`](docs/openrouter.md) covers the models and hosts, what the gateway fixes on every
request, where your data goes, changing models and switching back. CI runs this profile only against the
mock and never calls OpenRouter.

To run Claude on your Anthropic key and the OpenRouter models in one install, name both in one
comma-separated selection; the order does not matter. Each backend keeps its own key in its own Secret,
and a key is used only by its own models. The three Claude names follow one backend, so a selection
cannot name two of `mock`, `anthropic` and `bedrock`, and `mock,openrouter` is refused because
`openrouter` alone already serves the Claude names from the mock. Store both keys, then:

```sh
make profile INFERENCE_PROFILE=anthropic,openrouter   # reads both keys: two keychain prompts, Anthropic then OpenRouter; click Allow on each
make task TASK="Say hello"                            # answered by Claude on your Anthropic key, and billed
```

Requests to the Claude names are billed to your Anthropic account and requests to the OpenRouter models
to your OpenRouter account. drydock meters and caps neither, so set a credit limit on the OpenRouter key.
`sample` stays on `claude-opus-5-5`, so `make task` bills Anthropic and checks the Claude half; an agent
that names a Claude model reaches Anthropic here, where under `openrouter` alone it reached the mock. The
live check is manual and needs a person at the keychain prompts. `bedrock,openrouter` is accepted too and
refuses on a workstation exactly as `bedrock` does; CI runs it only against the mock. `make e2e` refuses to
start while a live model is installed, so apply `mock` first.
[`docs/openrouter.md`](docs/openrouter.md#running-beside-the-anthropic-key) has the rules, what a denied
prompt leaves behind and what switching away removes.

The `bedrock` profile does not run on a workstation yet: drydock stores no AWS keys, and credentials
derived from your AWS sign-in come in the follow-up to PR #12. Until then `make profile
INFERENCE_PROFILE=bedrock` refuses and says so, and CI runs the profile against the mock. The AWS side
(an invoke role, a monthly budget and its stop) can be set up today with `make aws-plan` and
`make aws-up`. The private values file, the IAM policy, cost limits and the AWS Budgets stop are in
[`docs/bedrock.md`](docs/bedrock.md) and [`docs/aws-bootstrap.md`](docs/aws-bootstrap.md).

An opt-in alternative for personal use, running an agent on your own Claude plan through your own
`claude setup-token` token instead of an API key, is described in
[`docs/subscription.md`](docs/subscription.md). `make subscription-image` enables it by upgrading the
chart release with the subscription values; the planned M2 `drydock subscription` commands replace
that.

## Security model

The kagent controller lists, creates and runs agents. NetworkPolicies restrict access to its
listener to the orchestration filter and internal runtime peers. Kubernetes administration remains
separately controlled through RBAC.

The controller runs in `trusted-proxy` mode. The private gateway routes MCP and A2A to the filter,
which authenticates the bearer through Kubernetes TokenReview, checks the admitted subject and
agent, and forwards permitted calls with the caller's identity. The clients use the gateway over
HTTPS and authenticate with their own short-lived bearer.

`trusted-proxy` trusts a JWT's claims without checking its signature for tokens that are not
ServiceAccount tokens, so a token is attribution, not a lock for anyone who can reach the controller.
The real boundary is the NetworkPolicy plus operator-only Kubernetes RBAC (`pods/portforward`, token
minting and pod creation). Details: [`docs/architecture.md`](docs/architecture.md), "Controller
authentication".

The stock kagent CLI and UI cannot send a bearer token. See the
[orchestration guide](docs/orchestrator.md) for supported clients and
[`docs/subscription.md`](docs/subscription.md) for subscription-mode limits.

## Known gaps

There is no user login, the bundled database and object store are development-grade, worker pods are
privileged, the inference gateway relies on NetworkPolicy for access control, and the upstream APIs
are alpha. See [`docs/architecture.md`](docs/architecture.md).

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

Every pin lives in [`install/versions.env`](install/versions.env). Current values:

| Component | Version |
|---|---|
| Go | 1.27.4 |
| OpenTofu | 1.13.11 |
| kind / node image | 0.33.0 / Kubernetes 1.37.0 |
| kubectl / helm | 1.37.3 / 4.3.2 |
| kagent | 1.0.1 |
| Agent Substrate (chart pinned in `install/kagent-config.yaml`) | 1.0.1 |
| agentgateway | 1.8.1 |
| Gateway API | 1.7.0 |

The stock `kagent install` works on kind with Kubernetes 1.37 on Apple Silicon, gVisor included
(checked on 2026-12-05).

## Roadmap

Everything here is planned, not built.

M2:

- A Go CLI, `drydock`, with Docker as the only prerequisite and one `drydock.yaml` as input.
- An agent software factory: specialist personas (triage, scout, architect, implement, review, taste,
  ci-fix, docs) running sandboxed in the cluster. Your local agent harness (Claude Code, Codex CLI or
  Goose) is the orchestrator and dispatches them; agents never call each other.
- A Claude-only pilot, served by Anthropic or Bedrock (the Bedrock profile exists today, above);
  self-hosted and OpenAI models come after it.
- Per-run model choice, with usage-based fallback and token and dollar caps.
- A GitHub App, `drydock-bot`, that pushes to configurable `drydock/<persona>/<task>` branches and
  never merges.
- Opt-in OpenBao with External Secrets for provider keys.
- Opt-in observability, with `docs/telemetry.md` listing every signal; nothing leaves your cluster.
- Deployable to any conformant Kubernetes 1.37 cluster, with kind for local testing.
- OpenTofu leaves the local kind path (the CLI creates the cluster) and stays for cloud modules.

## Contributing

Read [`AGENTS.md`](AGENTS.md): the gates, the branch and commit rules, and the secrets rules.

## License

Apache-2.0. See [`LICENSE`](LICENSE).
