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
| `templates/kagent/` | One `ModelConfig` per model, and for each entry in `agents` one `AgentTemplate` and one thin `Agent` that references it. | Always. |
| `templates/orchestration/` | The private HTTPS gateway: a Gateway, an HTTPRoute, NetworkPolicies, and a token-verifying filter. The filter has a Deployment, a Service, a ServiceAccount, and a ClusterRole and binding for TokenReview. Its environment names the allowed subjects and agents. It also carries `DRYDOCK_AGENT_DEFINITIONS`, a JSON object of each allowed agent that `agents` declares (its first model name and that model's provider type), which lets the filter create a per-request Agent for it ([`docs/orchestrator.md`](../../docs/orchestrator.md#run-an-agent-on-one-repository-workspace)). The variable is absent when no allowed agent is declared. | When `orchestration.enabled` is true. `make orchestration` sets it, and `make up` runs that target ([`docs/orchestrator.md`](../../docs/orchestrator.md)). |
| `templates/security/` | NetworkPolicies for the inference gateway, the mock, the kagent controller and the kagent UI. The ServiceAccount and the read-only Role `drydock-orchestrator`. The per-request creator Role `drydock-per-request-creator` (bound to the orchestration filter only while orchestration is enabled), three ValidatingAdmissionPolicies with their bindings and the ResourceQuota `drydock-agents` (see [`docs/architecture.md`](../../docs/architecture.md#per-request-agent-admission)). | Always. No value turns them off. |
| `templates/subscription/` | The Harness, ModelConfig and EgressPolicy `claude-subscription`, and the Agent `subscription-probe`. | When `subscription.enabled` is true. `make subscription-image` sets it ([`docs/subscription.md`](../../docs/subscription.md)). |

`templates/_helpers.tpl` holds the shared helpers and the checks that the schema cannot express.

## Values

`values.yaml` is the mock profile with subscription mode off. Its top-level keys:

- `providers` declares backends by name. Each has a `type`.
- `models` names the models. Each sets `provider` to a key of `providers`. A model set to `null` is removed. A chat model may also set `reasoningEffort` (see [Reasoning effort](#reasoning-effort)).
- `agents` names the kagent agents. Each sets `harness: kagent`, one entry in `models` with `use` naming a key of the top-level `models`, and `prompt.text`. `description` is optional.
- `subscription`, `orchestration` and `inference` switch on the opt-in features above.

| Provider `type` | Required keys |
|---|---|
| `mock` | None. The mock takes no other key. |
| `anthropic` | `secretRef` |
| `bedrock` | `secretRef`, `region` and `modelIds`. `baseURL` is optional. |
| `openrouter` | `secretRef`, `hosts` and `modelIds`. `baseURL` accepts only the in-cluster mock, for tests. |

`values.schema.json` is strict. Every object sets `additionalProperties: false`, so an unknown key, a malformed name or a missing required key stops `helm template` and `helm install` with the path of the field. No value can hold a credential. A provider names its Secret in `secretRef.name`, and the caller creates that Secret before the install. See [`profiles/README.md`](../../profiles/README.md).

### Reasoning effort

`models.<n>.reasoningEffort` is optional. Its value is one of `none`, `minimal`, `low`, `medium`, `high` or `xhigh`, which is kagent's list, or `null`. The chart renders it unchanged, as a quoted string, into `spec.openAI.reasoningEffort` of that model's `ModelConfig`. A key that is absent or `null` renders nothing. A model with `api: decisions` has no `ModelConfig` and refuses any value but `null`. On a model, a value outside that list stops the render, and so does any value but `null` on a decision model, with or without schema validation. The message does not repeat the value. The schema alone refuses the key anywhere else.

`values.yaml` sets `high` on `claude-opus-5-5`, so every profile carries it. `profiles/openrouter.yaml` sets `xhigh` on `deepseek-v4-1-flash`, `deepseek-v4-1-flash-1214`, `deepseek-v4-pro` and `qwen4-35b-a3b`. No other model has one. The per-model table, the reasons, the cost and what is proved where are in [`docs/openrouter.md`](../../docs/openrouter.md#reasoning-effort), and the Bedrock caveat is in [`docs/bedrock.md`](../../docs/bedrock.md#reasoning-effort). A higher level can raise cost and latency on a billed profile. Which levels a provider accepts is the provider's business, and the chart does not check that.

Upgrade notes. The Opus level is a chart default, so the first `helm upgrade` of the release from this chart turns it on, whoever runs it (`make profile`, `make subscription-image`, `hack/local-gateway.sh`, `hack/orchestration-kind.sh`, or a persona or resilience command in the docs). On a billed Claude backend that means Opus at `high` from then on. The `xhigh` levels wait for a `make profile` that names `openrouter`. A level you set before this change on one of those four models is replaced by `xhigh` at that run. To keep your own, put it in a deployment file (`DRYDOCK_VALUES`), which goes after the profile files.

Set it on the running release with the flags that [`docs/resilience.md`](../../docs/resilience.md) uses for an upgrade:

```sh
.bin/helm upgrade drydock charts/drydock --namespace drydock-inference \
  --kubeconfig .kube/config --kube-context kind-drydock \
  --server-side=true --force-conflicts --reset-then-reuse-values \
  --set models.<n>.reasoningEffort=high
```

That upgrade lasts only until the next `make profile`, which applies exactly the chart defaults, the profile files and the deployment files of its run, and carries forward only `orchestration` and `subscription`. A value you set this way is gone at that run, unless a deployment file holds it. To keep a level, or to clear one, shipped or your own, put `reasoningEffort: <level>` or `reasoningEffort: null` for that model in a deployment file, which `make profile` reads under every selection (`DRYDOCK_VALUES`, or the default file of `bedrock`) and passes after the profile files. That includes `claude-opus-5-5` under `anthropic` and `mock`. Pass the file with each run. The same upgrade with `--set models.<n>.reasoningEffort=null` clears a level for a quick try. Read the result back after each change:

```sh
.bin/kubectl --kubeconfig .kube/config --context kind-drydock -n kagent \
  get modelconfig <n> -o jsonpath='{.spec.openAI.reasoningEffort}'
```

It prints nothing when no level is set. The chart tests prove the render, which is that `null` removes the shipped level and changes nothing else.

## Profiles

Each file in `profiles/` is a values overlay that selects a backend. The three `claude-*` models and the `sample` agent exist in every profile.

| File | What it sets |
|---|---|
| `mock.yaml` | The three `claude-*` models on the mock provider. |
| `anthropic.yaml` | Provider `anthropic` with the Secret `anthropic-api-key`, and the three models on it. |
| `bedrock.yaml` | Provider `bedrock` with the Secret `bedrock-credentials`, and the three models on it. It has no region and no model IDs, so it does not render alone. A private values file supplies them ([`docs/bedrock.md`](../../docs/bedrock.md)), outside the repository and every git work tree. |
| `openrouter.yaml` | Provider `openrouter` with the Secret `openrouter-api-key`, eight chat models, `reasoningEffort: xhigh` on four of them, and the `sample` agent on one of them. It pins the `claude-*` names to the mock ([`docs/openrouter.md`](../../docs/openrouter.md)). |

The combinations `anthropic,openrouter` and `bedrock,openrouter` pass `openrouter.yaml` first and the Claude backend's file second. Helm merges maps and replaces lists from left to right, so the second file takes the `claude-*` names and the `sample` agent back, and the OpenRouter models stay. Reverse the order and the install is plain `openrouter`. See [Running beside the Anthropic key](../../docs/openrouter.md#running-beside-the-anthropic-key).

Under every selection, `make profile` then passes each file that `DRYDOCK_VALUES` names (1 to 16 absolute paths separated by `:`) after the profile files, in the order written, so the last one wins. See [Use your own deployment file](../../docs/openrouter.md#use-your-own-deployment-file).

## Personas

`personas/` holds one overlay for each opt-in agent: `review`, `triage`, `security-review`, `security-verify`, `security-audit`, `general-fast` and `general-deep`. An overlay adds one agent under `agents` and sets nothing else. Install one on the running release, which keeps the release's values for that command:

```sh
.bin/helm upgrade drydock charts/drydock --namespace drydock-inference \
  --kubeconfig .kube/config --kube-context kind-drydock \
  --server-side=true --force-conflicts --reset-then-reuse-values \
  -f charts/drydock/personas/triage.yaml
```

That install lasts only until the next `make profile`, which applies exactly the files of its run. To keep the agent, list the overlay in `DRYDOCK_VALUES`, after your deployment file if you have one: `DRYDOCK_VALUES=$HOME/.config/drydock/deployment.yaml:$PWD/charts/drydock/personas/triage.yaml`. A tracked file in the repository is accepted under a selection that does not name `bedrock`.

Each overlay names the model its agent uses. Helm refuses an overlay whose model the release does not declare. `security-review`, `security-audit` and `general-deep` need the `openrouter` profile for `deepseek-v4-pro`, and `general-fast` for `deepseek-v4-1-flash`. The per-persona guides are [`docs/security-review.md`](../../docs/security-review.md), [`docs/security-audit.md`](../../docs/security-audit.md), [`docs/pr-review.md`](../../docs/pr-review.md) and [`docs/ticket-triage.md`](../../docs/ticket-triage.md). The two general-purpose agents are described in [`docs/orchestrator.md`](../../docs/orchestrator.md#general-purpose-agents-fast-and-deep).

## Rules

The rules for changing the chart are in [`AGENTS.md`](../../AGENTS.md#helm-chart). `make lint` runs `hack/lint-chart.sh` (`helm lint --strict` and `kubeconform`), and [`charts/README.md`](../README.md) describes the tests and the golden files.
