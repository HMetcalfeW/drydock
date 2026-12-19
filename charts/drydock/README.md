# drydock chart

The Helm chart for drydock's own Kubernetes resources: the inference gateway and its models, the kagent model configs and agents, the controller NetworkPolicies, and the opt-in subscription and private orchestration objects.

The chart does not install kagent, Agent Substrate or agentgateway. `make install` and `make gateway` do that first. `make profile` then installs this chart as release `drydock` in the namespace `drydock-inference`:

```sh
make profile INFERENCE_PROFILE=mock
```

`INFERENCE_PROFILE` is `mock` (the default), `anthropic`, `bedrock`, `openrouter`, `anthropic,openrouter` or `bedrock,openrouter`. `hack/profile.sh` chooses the values files for it.

To render the chart without a cluster:

```sh
.bin/helm template drydock charts/drydock --namespace drydock-inference
```

## What it installs

Inference objects go to the release namespace. kagent objects go to `kagent`.

| Folder | Objects | When it renders |
|---|---|---|
| `templates/inference/` | The Gateway `inference-gateway` and its `AgentgatewayParameters`. One `AgentgatewayModel` per entry in `models`. The mock model server Deployment and Service. An `AgentgatewayPolicy` for timeouts and retry. | The gateway and models always. The mock when a model uses a `mock` provider. The policy when `inference.timeouts` or `inference.retry` is set ([`docs/resilience.md`](../../docs/resilience.md)). |
| `templates/kagent/` | One `ModelConfig` per model and one `Agent` per entry in `agents`. | Always. |
| `templates/orchestration/` | The private HTTPS gateway: a Gateway, an HTTPRoute, NetworkPolicies, and a token-verifying filter. The filter has a Deployment, a Service, a ServiceAccount, and a ClusterRole and binding for TokenReview. | When `orchestration.enabled` is true. `make orchestration` sets it, and `make up` runs that target ([`docs/orchestrator.md`](../../docs/orchestrator.md)). |
| `templates/security/` | NetworkPolicies for the inference gateway, the mock, the kagent controller and the kagent UI. The ServiceAccount and the read-only Role `drydock-orchestrator`. | Always. No value turns them off. |
| `templates/subscription/` | The Harness, ModelConfig and EgressPolicy `claude-subscription`, and the Agent `subscription-probe`. | When `subscription.enabled` is true. `make subscription-image` sets it ([`docs/subscription.md`](../../docs/subscription.md)). |

`templates/_helpers.tpl` holds the shared helpers and the checks that the schema cannot express.

## Values

`values.yaml` is the mock profile with subscription mode off. Its top-level keys:

- `providers` declares backends by name. Each has a `type`.
- `models` names the models. Each sets `provider` to a key of `providers`. A model set to `null` is removed.
- `agents` names the kagent agents. Each sets `harness: kagent`, one entry in `models` with `use` naming a key of the top-level `models`, and `prompt.text`. `description` is optional.
- `subscription`, `orchestration` and `inference` switch on the opt-in features above.

| Provider `type` | Required keys |
|---|---|
| `mock` | None. The mock takes no other key. |
| `anthropic` | `secretRef` |
| `bedrock` | `secretRef`, `region` and `modelIds`. `baseURL` is optional. |
| `openrouter` | `secretRef`, `hosts` and `modelIds`. `baseURL` accepts only the in-cluster mock, for tests. |

`values.schema.json` is strict. Every object sets `additionalProperties: false`, so an unknown key, a malformed name or a missing required key stops `helm template` and `helm install` with the path of the field. No value can hold a credential. A provider names its Secret in `secretRef.name`, and the caller creates that Secret before the install. See [`profiles/README.md`](../../profiles/README.md).

## Profiles

Each file in `profiles/` is a values overlay that selects a backend. The three `claude-*` models and the `sample` agent exist in every profile.

| File | What it sets |
|---|---|
| `mock.yaml` | The three `claude-*` models on the mock provider. |
| `anthropic.yaml` | Provider `anthropic` with the Secret `anthropic-api-key`, and the three models on it. |
| `bedrock.yaml` | Provider `bedrock` with the Secret `bedrock-credentials`, and the three models on it. It has no region and no model IDs, so it does not render alone. A private values file supplies them ([`docs/bedrock.md`](../../docs/bedrock.md)). |
| `openrouter.yaml` | Provider `openrouter` with the Secret `openrouter-api-key`, six open-weight models, and the `sample` agent on one of them. It pins the `claude-*` names to the mock ([`docs/openrouter.md`](../../docs/openrouter.md)). |

The combinations `anthropic,openrouter` and `bedrock,openrouter` pass `openrouter.yaml` first and the Claude backend's file second. Helm merges maps and replaces lists from left to right, so the second file takes the `claude-*` names and the `sample` agent back, and the OpenRouter models stay. Reverse the order and the install is plain `openrouter`. See [Running beside the Anthropic key](../../docs/openrouter.md#running-beside-the-anthropic-key).

## Personas

`personas/` holds one overlay for each opt-in agent: `review`, `triage`, `security-review` and `security-verify`. An overlay adds one agent under `agents` and sets nothing else. Install one on the running release, which keeps the release's profile:

```sh
.bin/helm upgrade drydock charts/drydock --namespace drydock-inference \
  --kubeconfig .kube/config --kube-context kind-drydock \
  --server-side=true --force-conflicts --reset-then-reuse-values \
  -f charts/drydock/personas/triage.yaml
```

Each overlay names the model its agent uses. Helm refuses an overlay whose model the release does not declare. `security-review` needs the `openrouter` profile for `deepseek-v4-pro`. The per-persona guides are [`docs/security-review.md`](../../docs/security-review.md), [`docs/pr-review.md`](../../docs/pr-review.md) and [`docs/ticket-triage.md`](../../docs/ticket-triage.md).

## Rules

The chart renders no Secret, calls no `lookup`, reads no `.Files`, and keeps its schema closed. Each new schema rule needs a negative test. The full rules are in [`AGENTS.md`](../../AGENTS.md#helm-chart). `make lint` runs `hack/lint-chart.sh` (`helm lint --strict` and `kubeconform`). The tests and the golden files are described in [`charts/README.md`](../README.md).
