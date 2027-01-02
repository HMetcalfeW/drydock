# charts

This folder holds drydock's Helm chart and the Go tests that render it. `make profile` installs the chart. CI and `make test` run the tests.

Work here when you change a template, a value, the values schema, or a profile or persona overlay. The chart's own README lists what it installs: [`drydock/README.md`](drydock/README.md).

## What is here

| Path | What it is |
|---|---|
| [`drydock/`](drydock/README.md) | The chart: templates, default values, the strict values schema, and the profile and persona overlays. |
| `charts_test.go` | Renders the chart with `helm template` for each case and compares the output with its golden. The cases include the defaults, each profile (the openrouter ones with the example deployment passed after the profile file), the `anthropic,openrouter` combination, the `security-review` persona bound to its default and rebound, subscription mode and private orchestration. The `bedrock,openrouter` combination has no golden: the test checks it against invariants instead. Also checks the schema is closed, that bad values are refused, that no template renders a Secret or uses `lookup` or `.Files`, and that the security objects are always present. |
| `personas_test.go` | Checks that every overlay in `drydock/personas/` adds one agent, named after the file, and nothing else. For `security-review` and `security-verify` it also checks the render, the refusals and the prompt contract. |
| `orchestration_test.go` | Checks the private orchestration gateway objects, and that missing or wrong `orchestration` values fail. |
| `resilience_test.go` | Checks the `inference.timeouts` and `inference.retry` policy and its limits. |
| `reasoning_effort_test.go` | Checks `models.<n>.reasoningEffort`. The key renders into that model's `ModelConfig` for each provider type and changes no other object. Each level in kagent's list renders as the same string. The chart sets no level on a model: the levels the example deployment sets render on exactly those models under each selection that passes it, and on no other ModelConfig. No profile file mentions the key. An operator's level wins over the example's, and `null` (by `--set` or a last values file) removes it and changes nothing else. An absent key and `null` on a model without a level render exactly as before. The schema refuses the key where it has no effect. A bad value and any value but `null` on a decision model are refused with and without schema validation. The chart's list equals the one in `install/crd-schemas`. It uses the overlay `testdata/overlay/reasoning-effort.yaml`. |
| `selfhosted_test.go` | Checks the `selfhosted` provider type: the whole `AgentgatewayModel` and `ModelConfig` of a model with a key and one without, the same render beside the other backends, reasoning levels, and the URLs, names and keys that are refused, with and without schema validation. |
| `wiring_test.go` | Keeps the chart to mechanism. A profile file holds wiring only (`providers.<n>.type`, `providers.<n>.secretRef.name`, and `models.<claude name>.provider`; `mock.yaml` also the decision model), and their keys are disjoint, so the order they are passed in does not matter. `values.yaml` holds no level, no fourth model, no second provider and no second agent. Nothing under `drydock/` names the examples directory. `security-review` binds to `claude-opus-5-6` and a later file rebinds it with one list. |
| `example_deployment_test.go` | Checks that the example deployment (`examples/openrouter-deployment.yaml`) holds no wiring. Every test that needs its hosts, slugs, models, levels, decision model or `sample`'s model reads them from it through one loader in `charts_test.go`; the tests keep no table of their own. |
| `general_purpose_test.go` | Checks the `general-fast` and `general-deep` overlays (agents on `deepseek-v4-1-flash` and `deepseek-v4-pro`): each renders one AgentTemplate and Agent under the openrouter selections with a deployment that declares its model, such as the example, and is refused without its model; an agent entry is closed (one declared model by key, and a level from the list); once installed they reach the filter, the route and the admission policy without being named in `allowedAgents`. Also the variants an operator can declare with values alone (two model keys on one slug, and Claude names). |
| `agent_effort_test.go` | Checks `agents.<n>.models[].reasoningEffort`. Each level in kagent's list renders one `ModelConfig` `<model>.<level>` for each distinct pair, and no gateway object; an agent with none renders as before; the agent's level wins over the model's. `max` adds the gateway model `<model>.max` and is refused on any provider type but `openrouter`. Unknown levels, wrong types and a level on a decision model are refused. The chart's list equals the one in `install/crd-schemas` plus `max`. It pins the level of every persona file. |
| `allowed_efforts_test.go` | Checks `agents.<n>.models[].allowedEfforts`. Each listed level renders one AgentTemplate `<agent>.<level>`, equal to the agent's but for its name and `ModelConfig`, and no `Agent`; a pair shared by several agents renders once; the admission policy gains the names and nothing else; the filter gets `DRYDOCK_AGENT_EFFORTS`, absent when no callable agent has a list. Bad lists are refused with and without schema validation. It pins the lists of the persona files. |
| `security_audit_test.go` | Checks the `security-audit` overlay (a whole-repository auditor on `deepseek-v4-pro`): it renders one AgentTemplate and Agent under the openrouter selections with a deployment that declares its model, such as the example, and is refused with Helm's message without its model; its prompt holds the read-only, untrusted-evidence, budget, redaction and JSON Lines contract (a coverage line, finding lines and an end line that counts them), and a guard test shows each phrase, key and line is checked; the `jq` command of [`docs/security-audit.md`](../docs/security-audit.md) that reads a reply runs with the pinned `.bin/jq` on clean and damaged replies; once installed it reaches the filter, the route and the admission policy, named in `allowedAgents` or not. `security-audit-max` renders the same way, its prompt must equal `security-audit`'s, and it has a definition when named in `allowedAgents`. `security-audit-flash`, whose prompt must equal `security-audit`'s too, adds only its own objects on `deepseek-v4-1-flash`, is refused when that model is set to null, and beside the other two audits has a definition, a route and its levels (`workspace_agents_test.go` checks its place on the workspace list, and `report_personas_test.go` that no two shipped personas have the same description). |
| `security_test_persona_test.go` | Checks the `security-test` overlay (a build agent that tests one security finding): it adds its template on the build model and no `Agent`, shares that `ModelConfig` with `build`, is refused while `build.enabled` is off, reaches the filter's and the policy's lists of build agents, and its prompt holds its contract. |
| `report_contract_test.go` | The checker that the prompts which reply in JSON Lines share: the phrases a prompt must and must not hold, the keys of its coverage and finding lines, the allowed values and the example reply. |
| `report_personas_test.go` | Checks the `test-gaps`, `docs-check`, `finding-check` and `threat-model` overlays: what each adds under the selections that serve its model, the refusal without it, the prompt contract with its guard test, the `jq` command of [`docs/security-audit.md`](../docs/security-audit.md) on their replies, and the gateway objects of the installed agents. |
| `callable_agents_test.go` | Checks which agents the orchestration gateway serves. Without a list, every declared agent is in the route, `DRYDOCK_ALLOWED_AGENTS`, the definitions, descriptions, workspace list and efforts. The list only adds names (a listed name that no file declares gets a route and no definition) and keeps its order. The two together name 1 to 31 agents, also with schema validation skipped, and any number with the gateway off. A change of the declared agents leaves the gateway's own objects as they are, so it does not restart. `subscription-probe` is callable only by the list. An agent set to `null` is not callable, and a later file cannot set another file's agent to `null`. |
| `triage_test.go` | Checks the `triage` overlay and the ticket issue form in `.github/ISSUE_TEMPLATE/ticket.yml`. |
| `admission_test.go` | Pins the per-request creator's grant, the three admission policies and the Agent quota, and shows that a change to each is detected. No release agent or orchestration route can take a `dd-run-` name. |
| `cluster_policies_test.go` | Pins the two cluster-wide admission policies and their bindings in full, in every render case, and shows that the check notices a changed policy or binding, a missing policy and an extra object. |
| `private_repositories_test.go` | Checks `orchestration.privateRepositories`: the render, that a list needs one caller, and that bad entries fail. |
| `snapshots_test.go` | Checks `orchestration.snapshotImage`: no snapshot store renders without it, the store's objects, limits and values, who may reach it, and which snapshot URLs the per-request policy admits. |
| `workspace_agents_test.go` | Checks `agents.<n>.workspace`: which templates the per-request policy lists and which agents the filter gets in `DRYDOCK_WORKSPACE_AGENTS`. |
| `limits_test.go` | Checks the limits of workspace runs and the size of the filter's pod: each key's variable, default and range, and the Agent quota that follows `maxRuns`. |
| `dns_test.go` | Checks the `dnsConfig` of the filter's pod, and that every host name the filter is given or holds has a dot. |
| `decisions_test.go` | Checks decision models: the second listener, the NetworkPolicy rule that admits only the filter to it, the filter's variables and the refusals, with and without schema validation. |
| `output_limit_test.go` | Checks `models.<name>.maxOutputTokens`: every `ModelConfig` of the model carries it, the defaults on the three Claude names, and the refusals. |
| `model_catalog_test.go` | Checks when the model catalog renders and under which upstream id, and the upgrade note on the Opus rename in [`docs/deployment.md`](../docs/deployment.md). |
| `no_memory_test.go` | Checks that no rendered Harness turns kagent memory on. |
| `gateway_hardening_test.go` | Checks that the agentgateway pins are well formed and that each `AgentgatewayParameters` is pinned by digest, `ClusterIP` and restricted under Pod Security, and that a deviation is detected. |
| `gateway_limits_test.go` | Checks `gateways.<gateway>.memoryLimitMiB` and `ephemeralStorageLimitMiB`: the defaults and the fixed requests, that each end of a range changes that gateway only, and that a value out of range, a wrong type, a missing key and an unknown key are refused. |
| `platform_network_policies_test.go` | Pins the NetworkPolicies of the bundled PostgreSQL and of agentgateway's controller, shows that a change is detected, and checks that they select neither the snapshot store nor the kagent controller. The namespaces that the controller's policy admits must be those of `gateway_namespaces` in `hack/install-gateway.sh`. |
| `mock_image_test.go` | Checks `mock.image`: the default for kind, a reference pinned by digest, the pull policy of each, and that any other value is refused, with and without schema validation. |
| `pod_hardening_test.go` | Checks that every rendered Deployment meets the restricted Pod Security Standard, turns service links off, limits memory and disk, and mounts no ServiceAccount token unless it calls the Kubernetes API. It also checks the ranges of the two `ephemeralStorageLimitMiB` keys, and that the snapshot store's disk limit covers its volume. |
| `dryrun_facts_test.go` | Runs the `jq` program of `hack/profile.sh` on Helm's dry run and compares the models and agents it derives with what the same arguments render. |
| `testdata/golden/` | One file per render case: the full `helm template` output. |
| `testdata/overlay/` | Synthetic values files that the tests and `hack/lint-chart.sh` layer on a profile, such as the stand-in for the private Bedrock values file. They hold no real account, Region or model ID. |

## Run the tests

The tests call the pinned `helm` from `.bin/`. Run `make tools` once, then put `.bin` first on `PATH`:

```sh
PATH="$PWD/.bin:$PATH" go test ./charts
```

A different `helm` version fails the tests with a message that names the pin. Pins are in [`install/versions.env`](../install/versions.env).

## Change a golden

Goldens change only through the test's `-update` flag. Run it with the pinned `helm` on `PATH`, then read the diff of `testdata/golden/` line by line before you commit.

```sh
PATH="$PWD/.bin:$PATH" go test ./charts -update
```

A file in `testdata/golden/` that no case names fails the test. Delete it by hand.

## Rules

The rules for the chart and its tests are in [`AGENTS.md`](../AGENTS.md#helm-chart).
