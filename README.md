# drydock

drydock stands up a self-hosted stack for sandboxed AI agents on a local kind cluster with one
command. It wires together [kagent](https://github.com/kagent-dev/kagent) with Agent Substrate (gVisor
sandboxes), [agentgateway](https://github.com/agentgateway/agentgateway) as the single
OpenAI-compatible inference endpoint, and Terraform for the cluster. It is an independent project.

The default profile uses a mock model, so the whole path runs at zero cost with no secrets.

## Prerequisites

- Docker Desktop at 8 GiB memory and 6 CPUs or more (or Docker on Linux with the same room)
- Go and Terraform (versions in `install/versions.env`)
- Apple Silicon macOS or Linux arm64 is exercised; amd64 is cross-built but not run

`make tools` downloads kubectl, helm, kind, kagent, jq and gitleaks into `.bin/`, verified by sha256.
Nothing is written to `~/.kube`; the cluster's kubeconfig lives in `.kube/config`.

## Quickstart

```sh
make up                                    # kind, kagent, agentgateway, mock model, sample agent
make task TASK="Say hello"                 # run a task in the sandboxed sample agent
make down                                  # destroy the cluster
```

`make help` lists every target. `make e2e` runs the end-to-end tests against a running cluster.
`make ui` is unavailable for now: see "Security model".

## Security model

The kagent controller (`svc/kagent-controller`, port 8083) is the control plane: it lists, creates
and runs agents. It requires authentication, and two layers protect it:

- **NetworkPolicy** (`install/security/`): the controller accepts connections only from the
  Substrate egress gateway (the path a sandboxed agent takes, carrying that agent's own actor JWT)
  and from the kagent UI. The inference gateway accepts only the egress gateway, the mock only the
  gateway, and the UI nothing. A pod in any other namespace reaches none of them.
- **Authentication** (`install/values/kagent.yaml`): controller mode `trusted-proxy`, plus
  Kubernetes TokenReview for ServiceAccount tokens (audience `kagent-invocation`, authority
  `drydock`). A request with no bearer token gets 401.

`trusted-proxy` trusts the JWT's claims without checking its signature, because it expects a proxy
in front to have done that. drydock has no such proxy, so a token is attribution, not a lock: anyone
who can reach the controller can send a made-up token. The real boundary is therefore the
NetworkPolicy plus Kubernetes RBAC on `pods/portforward` in namespace `kagent`: whoever may
port-forward to the controller pod may call it. On a kind cluster the kubeconfig is cluster-admin,
so that is you. RBAC cannot pin the controller pod by name (it changes), so `pods/portforward` in the Role covers every pod in `kagent`; a controller-only proxy is the later fix. Elsewhere, bind the Role `drydock-orchestrator` (`install/security/rbac.yaml`) only
to the people and CI identities allowed to dispatch tasks.

`make task` mints a 10 minute token for ServiceAccount `drydock-orchestrator`, port-forwards to the
controller on a random local port, and sends the task over A2A. The token lives only in the script's
memory. The stock kagent CLI and UI cannot send a bearer token, so they no longer work against this
cluster. `make ui` fails with a message until the M2 `drydock ui` can open the UI with an injected
token. Details and evidence: [`docs/m1.md`](docs/m1.md), "Security fix: controller authentication".

## Profiles and models

`INFERENCE_PROFILE` selects what sits behind the gateway. Agents never change when it does.

| Profile | Backend | Credential |
|---|---|---|
| `mock` (default) | in-cluster mock LLM | none |
| `anthropic` | Anthropic API | `ANTHROPIC_API_KEY` from your environment |

The gateway allows exactly three models: `claude-opus-5-5`, `claude-sonnet-5-5` and
`claude-haiku-5-5`. Any other model gets a 404. An agent picks one by naming the kagent
`ModelConfig` of the same name (the `sample` agent uses `claude-opus-5-5`).

To try the Anthropic profile, by hand, never in CI:

```sh
export ANTHROPIC_API_KEY=...        # from your shell only; never written to a file
INFERENCE_PROFILE=anthropic make profile
make task TASK="Say hello"
```

An opt-in alternative for personal use, running an agent on your own Claude plan through your own
`claude setup-token` token instead of an API key, is described in
[`docs/subscription.md`](docs/subscription.md).

## Versions

Every pin lives in [`install/versions.env`](install/versions.env). Current values:

| Component | Version |
|---|---|
| Go | 1.27.4 |
| Terraform | 1.14.7 |
| kind / node image | 0.33.0 / Kubernetes 1.37.0 |
| kubectl / helm | 1.37.3 / 4.3.2 |
| kagent (installs Substrate 1.0.0) | 1.0.1 |
| agentgateway | 1.8.1 |
| Gateway API | 1.7.0 |

## What M0 proved

The stock `kagent install` runs on kind with Kubernetes 1.37 on Apple Silicon with no feature
gates: 17 pods, gVisor sandboxes on arm64, and an agent task whose model call leaves through
Substrate's egress gateway. Details in [`docs/m0.md`](docs/m0.md).

## Known gaps

There is no user login (the UI is unavailable, see "Security model"), the bundled database and
object store are development-grade, worker pods are privileged, the gateway has no authentication of
its own (only a NetworkPolicy keeps other pods away), and the upstream APIs are alpha. See [`docs/architecture.md`](docs/architecture.md). OpenBao, Bedrock and local profiles,
tracing and cloud clusters are later milestones.

## License

Apache-2.0. See [`LICENSE`](LICENSE).
