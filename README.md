# drydock

drydock stands up a self-hosted stack for sandboxed AI agents on a local kind cluster with one
command. It wires together [kagent](https://github.com/kagent-dev/kagent) with Agent Substrate (gVisor
sandboxes) and [agentgateway](https://github.com/agentgateway/agentgateway) as the single
OpenAI-compatible inference endpoint. The cluster is created with Terraform. It is an independent
project. The default profile uses a mock model, so the whole path runs at zero cost with no secrets.

## Status

Works today (milestone M1, merged to `main`):

- The stack on kind: kagent 1.0.1 and Agent Substrate 1.0.1 (gVisor sandboxes), agentgateway 1.8.1
  as the inference endpoint, a mock LLM as the default, the cluster created by Terraform.
- CI on GitHub Actions (`ubuntu-24.04-arm`): job `check` (lint, unit tests, build, image, drift) and
  job `e2e` on kind.
- Controller authentication: trusted-proxy mode, ServiceAccount TokenReview and NetworkPolicies.
  `make task` sends work with a short-lived token over a port-forward.
- Inference profiles: `mock`, `anthropic` (API key), `bedrock` (Claude on Amazon Bedrock, with your
  own AWS credentials and a private values file) and an opt-in Claude subscription mode for personal use.
- drydock's own Kubernetes resources are a Helm chart, `charts/drydock`, installed as the release
  `drydock` by `make up` and `make profile` (see [The drydock chart](#the-drydock-chart)).

M2 is planned and not built. The approved design is
[`docs/plans/m2-design.md`](docs/plans/m2-design.md): a Go CLI `drydock` driven by one `drydock.yaml`,
and a catalog of specialist agent personas dispatched from your local agent harness. See
[Roadmap](#roadmap).

## Prerequisites

- Docker Desktop at 8 GiB memory and 6 CPUs or more (or Docker on Linux with the same room)
- Go, Docker and make, plus curl, tar and unzip. Terraform, tflint, golangci-lint, shellcheck and the rest are
  installed into `.bin/` by `make tools` at the versions in `install/versions.env`
- Apple Silicon macOS or Linux arm64 is exercised; amd64 is cross-built but not run

`make tools` downloads kubectl, helm, kind, kagent, jq, gitleaks, terraform, tflint, golangci-lint and
shellcheck into `.bin/`, verified by sha256. Nothing is written to `~/.kube`; the cluster's kubeconfig
lives in `.kube/config`. See [`AGENTS.md`](AGENTS.md) for the gates.

## Quickstart

```sh
make up                                    # kind, kagent, agentgateway, then the drydock chart: mock model, sample agent
make task TASK="Say hello"                 # run a task in the sandboxed sample agent
make down                                  # destroy the cluster
```

Anything that handles a secret or a credential (the anthropic and bedrock profiles, `secret`, `task`, the AWS
module, the orchestrator helper) runs as `drydock VERB`, a launcher that lives outside the checkout and checks
that the checkout is what your signed HEAD says before it runs anything. Install it once, from a HEAD you have
reviewed: `hack/install-launcher.sh <your gpg fingerprint>`. See [`AGENTS.md`](AGENTS.md), "The launcher". The mock
quickstart above holds no secret and runs with plain `make`.

`make help` lists every target. `make e2e` runs the end-to-end tests against a running cluster.
`make ui` is unavailable for now: see [Security model](#security-model).
`make orchestrator` lets a local Claude Code or Codex session drive the cluster: see [`docs/orchestrator.md`](docs/orchestrator.md).

## The drydock chart

Everything drydock itself puts in the cluster comes from one Helm chart, `charts/drydock`, installed
as release `drydock` in namespace `drydock-inference`: the gateway, the three models, the mock, the
ModelConfigs, the `sample` agent, the security objects and, if you opt in, the subscription objects.
`make up` installs it (through `make profile`), and `make profile` re-runs it: it reverts out-of-band
edits and removes what the profile no longer renders (switching to `anthropic` removes `mock-llm`).

- Values are shaped like the planned M2 `drydock.yaml` (`providers`, `models`, `agents`), and the
  schema is strict: an unknown key is an error. A profile is an overlay in
  `charts/drydock/profiles/`.
- The NetworkPolicies, ServiceAccount and Role always render; there is no switch to turn them off.
- The chart templates no Secret and takes no credential as a value. The Anthropic key and the
  subscription token are created out of band (below and in [`docs/subscription.md`](docs/subscription.md)).
- An M1 cluster created before the chart is not supported in place; recreate it with
  `make down && make up`. That deletes the Secrets `claude-oauth-token` and `anthropic-api-key`, so
  subscription users must store the token again (step 3 of
  [`docs/subscription.md`](docs/subscription.md)) and anthropic users must re-run
  `make profile INFERENCE_PROFILE=anthropic`.

[`docs/architecture.md`](docs/architecture.md) has the values table, rollback and the live diff.

## Profiles and models

`INFERENCE_PROFILE` selects what sits behind the gateway. Agents never change when it does.

| Profile | Backend | Credential |
|---|---|---|
| `mock` (default) | in-cluster mock LLM | none |
| `anthropic` | Anthropic API | `ANTHROPIC_API_KEY` from your OS keyring (`drydock secret set`) |
| `bedrock` | Claude models on Amazon Bedrock, through the gateway | temporary AWS credentials (`AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`) from your environment, and a private values file for your region and model IDs |

The gateway allows exactly three models: `claude-opus-5-5`, `claude-sonnet-5-5` and
`claude-haiku-5-5`. Any other model gets a 404. An agent picks one by naming the kagent
`ModelConfig` of the same name (the `sample` agent uses `claude-opus-5-5`).

To try the Anthropic profile, by hand, never in CI:

```sh
drydock secret set ANTHROPIC_API_KEY    # typed or pasted, not echoed; stored in your OS keyring (once)
drydock profile anthropic               # the script reads it from the keyring, after cleaning its environment
drydock task "Say hello"
```

On macOS each read of the key shows a keychain prompt (the item has no trusted application): click Allow, never
Always Allow. A keychain prompt that appears when you did not just run `drydock` is an attack: deny it.

The `bedrock` profile is also manual and billed to your AWS account. It needs a private values file
outside the repository and temporary credentials, and `drydock bedrock-live` sends two tiny requests
to check it. Setup, the IAM policy, cost limits and the AWS Budgets stop are in
[`docs/bedrock.md`](docs/bedrock.md). CI runs the profile only against the mock.

An opt-in alternative for personal use, running an agent on your own Claude plan through your own
`claude setup-token` token instead of an API key, is described in
[`docs/subscription.md`](docs/subscription.md). `make subscription-image` enables it by upgrading the
chart release with the subscription values; the planned M2 `drydock subscription` commands replace
that.

## Security model

The kagent controller (`svc/kagent-controller`, port 8083) is the control plane: it lists, creates
and runs agents. Without protection, a prompt-injected sandboxed agent could reach it as an
administrator. Two layers protect it:

- **NetworkPolicy** (`charts/drydock/templates/security/`): the controller accepts connections only from the
  Substrate egress gateway and the kagent UI; the inference gateway only from the egress gateway;
  the mock only from the gateway. A pod in any other namespace reaches none of them.
- **Authentication** (`install/values/kagent.yaml`): controller mode `trusted-proxy` plus Kubernetes
  TokenReview for ServiceAccount tokens. A request with no bearer token gets 401.

`trusted-proxy` trusts a JWT's claims without checking its signature, because it expects a proxy in
front to have done that. drydock has no such proxy, so a token is attribution, not a lock: anyone who
can reach the controller can send a made-up token. The real boundary is the NetworkPolicy plus
Kubernetes RBAC on `pods/portforward` in namespace `kagent`: whoever may port-forward to the
controller pod may call it. On a kind cluster the kubeconfig is cluster-admin, so that is you.
Elsewhere, bind the Role `drydock-orchestrator` (`charts/drydock/templates/security/rbac.yaml`) only to the people and
CI identities allowed to dispatch tasks. That Role covers every pod in `kagent`, because RBAC cannot
pin the controller pod by name; a controller-only proxy is the later fix.

`make task` mints a 10 minute token, port-forwards to the controller and sends the task over A2A. The
stock kagent CLI and UI cannot send a bearer token, so they do not work against this cluster; the M2
`drydock ui` is planned to fix that. Details and evidence: [`docs/m1.md`](docs/m1.md), "Security fix:
controller authentication". The subscription token's handling and its limits are in
[`docs/subscription.md`](docs/subscription.md).

## Known gaps

There is no user login, the bundled database and object store are development-grade, worker pods are
privileged, the gateway has no authentication of its own (only a NetworkPolicy keeps other pods away),
and the upstream APIs are alpha. See [`docs/architecture.md`](docs/architecture.md).

## Repository layout

| Path | What |
|---|---|
| `terraform/kind` | the kind cluster |
| `charts/drydock` | the drydock Helm chart (templates, strict values schema, profile overlays) and its golden tests (`charts/testdata`) |
| `install/` | pinned versions and checksums, kagent config and export, controller-auth values |
| `profiles/` | the secrets helpers (`profiles/secrets/k8s/put-secret.sh`, `put-aws-secret.sh`) |
| `cmd/mock-llm`, `internal/mockllm` | the mock model server |
| `images/` | the Claude subscription wrapper image |
| `hack/` | the scripts behind the make targets, and their tests |
| `test/e2e` | end-to-end tests (run by `make e2e`) |
| `docs/` | `architecture.md`, `bedrock.md`, `m0.md`, `m1.md`, `subscription.md`, `plans/` |

## Versions

Every pin lives in [`install/versions.env`](install/versions.env). Current values:

| Component | Version |
|---|---|
| Go | 1.27.4 |
| Terraform | 1.17.3 |
| kind / node image | 0.33.0 / Kubernetes 1.37.0 |
| kubectl / helm | 1.37.3 / 4.3.2 |
| kagent | 1.0.1 |
| Agent Substrate (chart pinned in `install/kagent-config.yaml`) | 1.0.1 |
| agentgateway | 1.8.1 |
| Gateway API | 1.7.0 |

[`docs/m0.md`](docs/m0.md) records the run showing that the stock `kagent install` works on kind with
Kubernetes 1.37 on Apple Silicon, gVisor included.

## Roadmap

Everything here is planned, not built. Source of truth: [`docs/plans/m2-design.md`](docs/plans/m2-design.md).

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
- Terraform leaves the local kind path (the CLI creates the cluster); OpenTofu comes later for cloud
  modules.

## Contributing

Read [`AGENTS.md`](AGENTS.md): the gates, the branch and commit rules, and the secrets rules.

## License

Apache-2.0. See [`LICENSE`](LICENSE).
