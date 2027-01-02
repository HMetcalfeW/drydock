# drydock chart

The Helm chart for drydock's own Kubernetes resources: the inference gateway and its models, the kagent model configs and agents, the controller NetworkPolicies, and the opt-in subscription, build agent and private orchestration objects.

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
| `templates/inference/` | The Gateway `inference-gateway` and its `AgentgatewayParameters`. One `AgentgatewayModel` per entry in `models`. The mock model server Deployment and Service. An `AgentgatewayPolicy` for timeouts and retry. The ConfigMap `inference-model-catalog`, which adds Claude model IDs to the gateway's model catalog ([`docs/architecture.md`](../../docs/architecture.md#decisions)). | The gateway and models always. The mock when a model uses a `mock` provider. The policy when `inference.timeouts` or `inference.retry` is set ([`docs/resilience.md`](../../docs/resilience.md)). The ConfigMap when an `anthropic` or `bedrock` provider serves `claude-opus-5-6`, or a `bedrock` provider serves an ID that contains one of the three Claude names, or an ARN that names no Claude model under one of those names ([`docs/bedrock.md`](../../docs/bedrock.md#reasoning-effort)). |
| `templates/kagent/` | One `ModelConfig` per model, and for each entry in `agents` one `AgentTemplate` and one thin `Agent` that references it. An agent with `allowedEfforts` adds one `AgentTemplate` `<agent>.<level>` for each level. A build agent has its `AgentTemplate` and no `Agent`. | Always. |
| `templates/orchestration/` | The private HTTPS gateway: a Gateway, an HTTPRoute, NetworkPolicies, and a token-verifying filter. The filter has a Deployment, a Service, a ServiceAccount, and a ClusterRole and binding for TokenReview. Its environment names the allowed subjects and agents. It also carries `DRYDOCK_AGENT_DEFINITIONS`, a JSON object of each allowed agent that `agents` declares (its first model name and that model's provider type), and `DRYDOCK_WORKSPACE_AGENTS`, a JSON list of those that set `workspace: true`, for which the filter may create a per-request Agent ([`docs/orchestrator.md`](../../docs/orchestrator.md#run-an-agent-on-one-repository-workspace)). `DRYDOCK_BUILD_AGENTS` is a JSON list of those declared with `harness: build`. `DRYDOCK_AGENT_EFFORTS` holds, for each agent in `DRYDOCK_WORKSPACE_AGENTS` with `allowedEfforts` (which needs `workspace: true`), its own level and the levels a caller may choose. Each of these variables is absent when it would be empty. With `orchestration.snapshotImage` set, it also renders the store for [uploaded folders](../../docs/local-folders.md): the Deployment, Service, ServiceAccount (no token, no grants) and NetworkPolicy `drydock-snapshots` in `kagent`, a `POST /snapshots` rule on the HTTPRoute, and `DRYDOCK_SNAPSHOT_STORE` and `DRYDOCK_SNAPSHOT_UPLOAD_MINUTES` on the filter ([the values](../../docs/local-folders.md#values)). The chart does not write the [DNS line](../../docs/local-folders.md#set-up) the store needs. `DRYDOCK_MAX_REPOSITORY_MIB` is always set, from `orchestration.maxRepositoryMiB` (250 by default), the [largest repository](../../docs/orchestrator.md#the-size-limit) such a run may check out. `DRYDOCK_MAX_RUNS` (20 by default), `DRYDOCK_RUN_START_MINUTES` (5), `DRYDOCK_RUN_MAX_AGE_HOURS` (24), `DRYDOCK_ROUTING_CONFIDENCE` (0.7), `DRYDOCK_RESULT_PAGE_KIB` (128) and `DRYDOCK_LIST_RUNS` (20) are always set too, from `orchestration.maxRuns`, `.runStartMinutes`, `.runMaxAgeHours`, `.routingConfidence`, `.resultPageKiB` and `.listRuns` ([the limits](../../docs/deployment.md#limits-of-workspace-runs-and-results)). | When `orchestration.enabled` is true. `make orchestration` sets it, and `make up` runs that target ([`docs/orchestrator.md`](../../docs/orchestrator.md)). |
| `templates/security/` | NetworkPolicies for the inference gateway, the mock, the kagent controller, the bundled PostgreSQL and the agentgateway controller (in `agentgateway-system`). Two cluster-wide ValidatingAdmissionPolicies with their bindings: one on the names in owner references, one on proxy connections by the garbage collector. The ServiceAccount and the read-only Role `drydock-orchestrator`. The per-request creator Role `drydock-per-request-creator` (bound to the orchestration filter only while orchestration is enabled), three more ValidatingAdmissionPolicies with their bindings and the ResourceQuota `drydock-agents` (the release's agents, plus 4, plus `orchestration.maxRuns`, 20 by default) (see [`docs/architecture.md`](../../docs/architecture.md#per-request-agent-admission)). | Always. No value turns them off. |
| `templates/subscription/` | The Harness, ModelConfig and EgressPolicy `claude-subscription`, and the Agent `subscription-probe`. | When `subscription.enabled` is true. `make subscription-image` sets it ([`docs/subscription.md`](../../docs/subscription.md)). |
| `templates/build/` | The Harness and EgressPolicy `drydock-build`, and a ModelConfig `<model>.build` for each model a build agent uses. No Agent: only a per-request Agent runs a build agent. The same switch adds `drydock-build` to the per-request admission policy, renders every `mock` model as `Custom` (Chat Completions and Messages), and removes the request header `x-api-key` from every chat model of the `mock`, `bedrock`, `openrouter` and `selfhosted` providers. | When `build.enabled` is true. |

`templates/_helpers.tpl` holds the shared helpers and the checks that the schema cannot express.

## Values

`values.yaml` is the mock profile with subscription mode off: the mock provider, the three `claude-*` models, the `sample` agent and no reasoning level. Its top-level keys:

- `providers` declares backends by name. Each has a `type`.
- `models` names the models. Each sets `provider` to a key of `providers`. A model set to `null` is removed. A chat model may also set `reasoningEffort` (see [Reasoning effort](#reasoning-effort)) and `maxOutputTokens` (1024 to 128000, or `null`; the three Claude names set 32000; see [`docs/deployment.md`](../../docs/deployment.md#set-the-output-limit-of-a-model)).
- `agents` names the kagent agents. Each sets `harness` (`kagent`, or `build` for a [build agent](#build-agents)), one entry in `models` with `use` naming a key of the top-level `models`, and `prompt.text`. `workspace: true` lets the agent take a repository; missing or `false`, it takes none. `description` is optional, and so is `reasoningEffort` on the `models` entry (see [Reasoning effort](#reasoning-effort)).
- `mock` holds the mock's `image` (the kind default, or a reference pinned by digest; see [`images/README.md`](../../images/README.md#images-on-another-cluster)) and `ephemeralStorageLimitMiB` (64 by default, 16 to 1024).
- `gateways` sets the limits of the two gateway proxy pods. `gateways.inference.memoryLimitMiB` and `gateways.orchestration.memoryLimitMiB` are 1024 by default (128 to 16384). `gateways.inference.ephemeralStorageLimitMiB` and `gateways.orchestration.ephemeralStorageLimitMiB` are 256 by default (64 to 4096), the disk a pod may use, its logs included. All four are required. The requests are fixed (100m of CPU, 128 MiB of memory, 64 MiB of ephemeral storage) and there is no CPU limit.
- `subscription`, `build`, `orchestration` and `inference` switch on the opt-in features above.

| Provider `type` | Required keys |
|---|---|
| `mock` | None. The mock takes no other key. |
| `anthropic` | `secretRef` |
| `bedrock` | `secretRef`, `region` and `modelIds`. `baseURL` is optional: an `https` URL, or the in-cluster mock for tests. |
| `openrouter` | `secretRef`, `hosts` and `modelIds`. `baseURL` accepts only the in-cluster mock, for tests. |
| `selfhosted` | `baseURL` (ends in `/v1`) and `modelIds`. `secretRef` is optional. An `http` `baseURL` also needs `allowPlainHTTP: true` ([`docs/selfhosted.md`](../../docs/selfhosted.md)). |

`values.schema.json` is strict. Every object sets `additionalProperties: false`, so an unknown key, a malformed name or a missing required key stops `helm template` and `helm install` with the path of the field. No value can hold a credential. A provider names its Secret in `secretRef.name`, and the caller creates that Secret before the install. See [`profiles/README.md`](../../profiles/README.md).

### Build agents

A build agent has a shell, changes code in a public `github.com` repository and hands back a patch that you apply. It holds no credential and cannot push. It is off by default:

| Key | Default | Range |
|---|---|---|
| `build.enabled` | `false` | |
| `build.image` | none | Required when enabled: the build image, pinned by digest ([`images/README.md`](../../images/README.md#build-agent)). |
| `build.memoryMiB` | 2000 | 1024 to 30720 |
| `build.cpuMillicores` | 2000 | 250 to 16000 |
| `build.commandMinutes` | 20 | 1 to 120, Claude Code's time limit for one command of its `Bash` tool. A background or detached program can outlive it, so it is not a security control |
| `build.maxPatchKiB` | 24 | 4 to 24 |
| `build.egressOrigins` | the Go proxy and checksum database, `github.com`, its release assets, `dl.k8s.io` and `get.helm.sh` | 1 to 16 `https://` hostnames |

`egressOrigins` is where a sandbox with a shell may connect, so whatever an origin accepts, the sandbox can send to it. The schema refuses some names that resolve inside the cluster: a name of one label, a name ending in `svc`, `local`, `internal`, `localhost`, `cluster`, `kagent` or `default`, and a name whose last label is not two or more letters (an `xn--` domain excepted). It cannot tell the two-label name of another namespace's Service, such as `vault.monitoring` (`<service>.<namespace>`), or a name under a cluster domain of your own, from a public domain, so those pass: list public hostnames only.

An agent with `harness: build` needs `build.enabled`, `workspace: true` and a model on an `anthropic`, `bedrock` or `mock` provider, and takes no reasoning level and no output schema. `personas/build.yaml` and `personas/security-test.yaml` each declare one. `drydock.validate` also refuses a model named `<name>.build`.

### Reasoning effort

`models.<n>.reasoningEffort` is optional. Its value is one of `none`, `minimal`, `low`, `medium`, `high` or `xhigh`, which is kagent's list, or `null`. The chart renders it unchanged, as a quoted string, into `spec.openAI.reasoningEffort` of that model's `ModelConfig`. A key that is absent or `null` renders nothing. A model with `api: decisions` has no `ModelConfig` and refuses any value but `null`. On a model, a value outside that list stops the render, and so does any value but `null` on a decision model, with or without schema validation. The message does not repeat the value. The schema alone refuses the key anywhere else.

`agents.<name>.models[].reasoningEffort` is the level of one agent. It takes the same list plus `max`, or `null`, and wins over the model's level. An agent with a level references a `ModelConfig` named `<model>.<level>`, rendered once for each pair. `max` is not in kagent's list: the chart renders a gateway model `<model>.max` that sets `reasoning: {"effort": "max"}`, the `ModelConfig` names it and states no level, and a model that is not served through OpenRouter refuses it. A later values file that sets `agents.<name>.models` replaces the whole list, level included. The persona files in `personas/` state a level (`triage`, `test-gaps`, `build` and `security-test` excepted). See [`docs/openrouter.md`](../../docs/openrouter.md#an-agents-level).

The chart sets no level on a model: neither `values.yaml` nor a profile file sets one. A model's level is a deployment's choice, set in a deployment file (`DRYDOCK_VALUES`) that goes after the profile files. The maintainers' own levels (`high` on `claude-opus-5-6`, `xhigh` on four OpenRouter models) are in their example deployment, which [`docs/openrouter.md`](../../docs/openrouter.md#reasoning-effort) names; nothing reads it unless you pass it. The cost and what is proved where are in that document, and the Bedrock caveat is in [`docs/bedrock.md`](../../docs/bedrock.md#reasoning-effort). A higher level can raise cost and latency on a billed profile. Which levels a provider accepts is the provider's business, and the chart does not check that.

Upgrade note. An earlier chart set `high` on `claude-opus-5-5` for every profile. This one does not, so the next apply of a release that carried it renders Opus with no level, unless a deployment file sets one.

Set it on the running release with the flags that [`docs/resilience.md`](../../docs/resilience.md) uses for an upgrade:

```sh
.bin/helm upgrade drydock charts/drydock --namespace drydock-inference \
  --kubeconfig .kube/config --kube-context kind-drydock \
  --server-side=true --force-conflicts --reset-then-reuse-values \
  --set models.<n>.reasoningEffort=high
```

That upgrade lasts only until the next `make profile`, which applies exactly the chart defaults, the profile files and the deployment files of its run, and carries forward only `orchestration` and `subscription`. A value you set this way is gone at that run, unless a deployment file holds it. To keep a level, or to clear one a file earlier in the run set, put `reasoningEffort: <level>` or `reasoningEffort: null` for that model in a deployment file, which `make profile` reads under every selection (`DRYDOCK_VALUES`, or the default file of `bedrock`) and passes after the profile files. That includes `claude-opus-5-6` under `anthropic` and `mock`, which carries no level unless a file sets one. Pass the file with each run. The same upgrade with `--set models.<n>.reasoningEffort=null` clears a level for a quick try. Read the result back after each change:

```sh
.bin/kubectl --kubeconfig .kube/config --context kind-drydock -n kagent \
  get modelconfig <n> -o jsonpath='{.spec.openAI.reasoningEffort}'
```

It prints nothing when no level is set. For an agent with a level, read the `ModelConfig` `<n>.<level>`. The chart sets no level on a model: those come from a deployment file (the maintainers' example sets five). The chart tests prove the render: a level in a deployment file renders on exactly that model, and `null` in a later file or by `--set` removes it and changes nothing else.

## Profiles

Each file in `profiles/` is wiring: a provider's `type` and Secret, and which provider serves the three `claude-*` names. A profile holds no host, model slug, model beyond those three, reasoning level or agent. Those are a deployment's choices, and a deployment file supplies them. The keys of the profile files are disjoint, so the order they are passed in does not change the render. The two Claude backends set the same three keys, and a selection never names both.

| File | What it sets |
|---|---|
| `mock.yaml` | The mock-backed decision model `jev-1-14` and `orchestration.decisionModel`. The three `claude-*` models use the mock by default, so it pins nothing else. |
| `anthropic.yaml` | Provider `anthropic` with the Secret `anthropic-api-key`, and the three models on it. |
| `bedrock.yaml` | Provider `bedrock` with the Secret `bedrock-credentials`, and the three models on it. It has no region and no model IDs, so it does not render alone. A private values file supplies them ([`docs/bedrock.md`](../../docs/bedrock.md)), outside the repository and every git work tree. |
| `openrouter.yaml` | Provider `openrouter` with the Secret `openrouter-api-key`. It has no host and no model slug, so it does not render alone. A deployment file supplies the `hosts`, the `modelIds`, the models and the rest ([`docs/openrouter.md`](../../docs/openrouter.md)). The `claude-*` names stay on the mock. |

The combinations `anthropic,openrouter` and `bedrock,openrouter` pass both profile files, then the deployment file. See [Running beside the Anthropic key](../../docs/openrouter.md#running-beside-the-anthropic-key).

Under every selection, `make profile` then passes each file that `DRYDOCK_VALUES` names (1 to 16 absolute paths separated by `:`) after the profile files, in the order written, so the last one wins. See [Use your own deployment file](../../docs/openrouter.md#use-your-own-deployment-file).

## Personas

`personas/` holds one overlay for each opt-in agent: `review`, `triage`, `security-review`, `security-verify`, `security-audit`, `security-audit-flash`, `security-audit-max`, `general-fast`, `general-deep`, `test-gaps`, `docs-check`, `finding-check`, `threat-model`, `build` and `security-test` (the last two are [build agents](#build-agents), which also need `build.enabled`). An overlay adds one agent under `agents` and sets nothing else. That agent's model, level and prompt are all in the file. Install one on the running release, which keeps the release's values for that command:

```sh
.bin/helm upgrade drydock charts/drydock --namespace drydock-inference \
  --kubeconfig .kube/config --kube-context kind-drydock \
  --server-side=true --force-conflicts --reset-then-reuse-values \
  -f charts/drydock/personas/triage.yaml
```

That install lasts only until the next `make profile`, which applies exactly the files of its run. To keep the agent, list the overlay in `DRYDOCK_VALUES`, before your deployment file if you have one, so that file can rebind it: `DRYDOCK_VALUES=$PWD/charts/drydock/personas/triage.yaml:$HOME/.config/drydock/deployment.yaml`. A tracked file in the repository is accepted under a selection that does not name `bedrock`.

Each overlay names the model its agent uses. Helm refuses an overlay whose model the release does not declare. `security-review` and `security-verify` use `claude-opus-5-6`, which every selection serves, so by default the same model reviews and verifies, and `threat-model` uses it too, as does `finding-check`, which checks the security findings of another agent against a repository and did not pass its trial ([the result](../../docs/security-audit.md#check-the-findings-with-a-second-model)). `security-audit`, `security-audit-max` and `general-deep` use `deepseek-v4-pro`, `security-audit-flash`, `general-fast` and `docs-check` use `deepseek-v4-1-flash`, and `test-gaps` uses `glm-5-3-flash`: they install only with a deployment file that declares that model, such as the maintainers' example. To run an overlay on a model of your own, set `agents.<name>.models` in a later file (Helm replaces a list), and declare that model in the same file or an earlier one:

```yaml
agents:
  security-review:
    models:
      - use: <a model your deployment declares>
        reasoningEffort: high   # optional; the list replaces the overlay's, level included
```

The per-persona guides are [`docs/security-review.md`](../../docs/security-review.md), [`docs/security-audit.md`](../../docs/security-audit.md), [`docs/check-agents.md`](../../docs/check-agents.md), [`docs/pr-review.md`](../../docs/pr-review.md) and [`docs/ticket-triage.md`](../../docs/ticket-triage.md). The two general-purpose agents are described in [`docs/orchestrator.md`](../../docs/orchestrator.md#general-purpose-agents-fast-and-deep).

## Rules

The rules for changing the chart are in [`AGENTS.md`](../../AGENTS.md#helm-chart). `make lint` runs `hack/lint-chart.sh` (`helm lint --strict` and `kubeconform`), and [`charts/README.md`](../README.md) describes the tests and the golden files.
