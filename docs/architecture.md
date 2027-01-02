# Architecture (M1)

drydock is an independent open-source project. It combines kagent, Agent Substrate and
agentgateway into a reproducible local stack for sandboxed agents. This page describes the shape of
that stack and the decisions that other parts of the repo rely on.

<p align="center"><img src="images/components.svg" alt="The path of a request through the parts of agentgateway, drydock, kagent and Agent Substrate, from MCP and A2A clients to the model providers or the mock model." width="880"></p>

## Shape

```
make up
  tools     hack/tools.sh             sha256-verified kubectl, helm, kind, kagent, jq, gitleaks, tflint,
                                      golangci-lint, shellcheck, tofu, tflint-ruleset-aws, grype -> .bin/
  cluster   infra/kind                kind cluster "drydock", kubeconfig -> .kube/config (repo-local)
  metrics   hack/install-metrics-server.sh  metrics-server v0.9.2 in kube-system (kubectl top, HPA resource metrics)
  install   hack/install-kagent.sh    the kagent Namespace and the controller's deny-all base
                                      NetworkPolicy, then kagent install with install/kagent-config.yaml.
                                      The kagent and Substrate charts are pulled by the digests of
                                      install/oci-digests.txt first; an image by tag stops the install
  gateway   hack/install-gateway.sh   Gateway API CRDs v1.7.1 + agentgateway v1.8.1 charts, by digest
  image     Dockerfile                drydock/mock-llm:dev, loaded into kind
  profile   hack/profile.sh           helm upgrade --install drydock charts/drydock -f charts/drydock/profiles/<name>.yaml
                                      for each name in $INFERENCE_PROFILE: one name, or openrouter with one Claude
                                      backend, as anthropic,openrouter, then -f for each file of $DRYDOCK_VALUES
                                      (the layers: "The drydock chart")
                                      (gateway, models (three by default), mock, a ModelConfig for each model, Agent
                                      sample, orchestrator ServiceAccount, read-only Role and NetworkPolicies), then
                                      waits for readiness
```

After `profile`, `make up` runs `make orchestration` (`hack/local-gateway.sh`). That step builds the
`orchestration-filter` and `snapshot-store` images, loads them into kind and upgrades the release with the
chart's orchestration values. It adds the private HTTPS orchestration Gateway and its token-reviewing filter
in front of the kagent controller, and the store for [uploaded folders](local-folders.md). It also writes one
line into ConfigMap `kube-system/coredns`, the one thing it changes outside drydock's own objects.

The stock `kagent install` works on kind with Kubernetes 1.37 on Apple Silicon, gVisor included (checked on
2026-12-05).

Request path under test:

```
client (MCP or A2A over HTTPS, caller bearer) -> orchestration Gateway -> orchestration-filter
  -> kagent-controller -> actor (gVisor) -> atunnel -> atenet-egress
  -> http://inference-gateway.drydock-inference.svc.cluster.local:8080/v1/chat/completions
  -> AgentgatewayModel <requested model> (404 model_not_found if the profile does not declare it)
  -> mock-llm:8080 | api.anthropic.com | bedrock-runtime.<region>.amazonaws.com (SigV4, docs/bedrock.md)
     | openrouter.ai (docs/openrouter.md)
     | a model server you run (docs/selfhosted.md)
```

Substrate's chart runs its own agentgateway build, `v0.0.0-alpha.9dcde506` (a pre-release made after 1.8.1),
in `atenet-egress` and `atenet-router`, and pins it by digest. `AGENTGATEWAY_VERSION` does not move it, so
check an agentgateway security advisory against this build too.

## Contract

| Thing | Value |
|---|---|
| Go module | `github.com/HMetcalfeW/drydock` |
| kind cluster / context | `drydock` / `kind-drydock` |
| Kubeconfig | `<repo>/.kube/config` |
| Tool directory / download cache | `<repo>/.bin/` / `<repo>/.cache/` (both gitignored) |
| Namespaces | `kagent`, `ate-system`, `podcertificate-controller-system` (kagent install); `agentgateway-system`; `drydock-inference`, which enforces the `restricted` Pod Security level |
| Metrics | metrics-server 0.9.2 in `kube-system`, installed by `make metrics-server` (a step of `make up`, right after `cluster`, which only `DRYDOCK_UP_METRICS_SERVER=skip` leaves out, as CI does in every e2e shard but `main`; it also runs alone on a kind cluster made earlier, with no recreate; the first data can take up to about a minute; it supports only `DRYDOCK_PLATFORM=kind` and refuses `existing` and `disposable`). `hack/install-metrics-server.sh` downloads upstream's `components.yaml` for the pinned version, checks its sha256, and applies it with three edits: the image is pinned by digest, the container gets `--kubelet-insecure-tls` (kind kubelets serve self-signed certificates), and the CPU request drops to 25m for the 2 vCPU node (the memory request stays 200Mi). It serves APIService `v1beta1.metrics.k8s.io`. The pins are `METRICS_SERVER_VERSION`, `METRICS_SERVER_SHA256` and `METRICS_SERVER_IMAGE_DIGEST` in `install/versions.env`. The script stops with "unexpected shape" if a bumped manifest changed where it is edited |
| Gateway | `inference-gateway` in `drydock-inference`, class `agentgateway`, listener `http` on 8080. `allowedRoutes` is `namespaces.from: Same` with kinds `AgentgatewayModel` and `HTTPRoute`. A second listener, `decisions` (HTTP 8081, the same `allowedRoutes`), renders only while some model has `api: decisions`, and only decision models attach to it. The `AgentgatewayParameters` `inference-gateway` (and the opt-in `orchestration`) sets the data-plane Service type to `ClusterIP`, pins the proxy image by digest with pull policy `IfNotPresent`, sets security contexts that meet the PSA `restricted` level, and limits the proxy's memory and disk ([values](deployment.md#limits-of-the-gateway-proxies)). `hack/install-gateway.sh` installs the controller pinned by digest, with security contexts that also meet the PSA `restricted` level, and limits the controller's write RBAC to `kagent` and `drydock-inference` |
| Gateway URL | `http://inference-gateway.drydock-inference.svc.cluster.local:8080/v1` |
| Model IDs (the allow-list) | `claude-opus-5-6`, `claude-sonnet-5-5`, `claude-haiku-5-5`. Write them exactly, with no date suffix. The `openrouter` profile adds no model name: it declares only the provider type and the Secret. A deployment file declares the OpenRouter models, and the tracked example, `examples/openrouter-deployment.yaml`, holds the maintainers' eight chat model names (`deepseek-v4-1-flash`, `deepseek-v4-1-flash-1214`, `deepseek-v4-pro`, `glm-5-3-flash`, `qwen4-35b-a3b`, `minimax-m3-1-flash`, `minimax-m4`, `kimi-k3-1-pro`). Those names are deployment data. The `mock` profile adds one decision model, `jev-1-14`, and the example declares `jev-1-14` on OpenRouter (slug `typesafe/jev-1.14`). A decision model is served when a file of the run declares one. `anthropic` or `bedrock` alone does not |
| Gateway models | One `AgentgatewayModel` (`agentgateway.dev/v1alpha1`) in `drydock-inference` for each entry under `models`, named after its model ID. A chat model has `parentRefs` that point at Gateway `inference-gateway`, section `http`. Every profile has the three Claude names, and a deployment file can add models (the example adds eight). A decision model (`api: decisions`) attaches to section `decisions` instead (see the "Decision model" row) |
| Decision model | A model with `api: decisions` (`jev-1-14` in the `mock` profile and in the example deployment). It is an `AgentgatewayModel` with `parentRefs` section `decisions` only, provider `Custom`, `custom.formats: [{type: Decisions}]` and an `authorization` policy that admits only `POST /v1/decisions`. Under `mock`, its `baseURL` is the mock's `/v1`. When it is on OpenRouter, it is OpenRouter's API root (or the in-cluster mock's `/api/v1` when the provider's `baseURL` is set), with the Secret `openrouter-api-key` and the six fixed transformations. It has no ModelConfig, and an agent cannot use it. `orchestration.decisionModel` names it and gives the filter `DRYDOCK_DECISIONS_MODEL` and `DRYDOCK_DECISIONS_URL` (`http://inference-gateway.<ns>.svc.cluster.local:8081/v1/decisions`). It also gives the filter `DRYDOCK_AGENT_DESCRIPTIONS`, a JSON object of the descriptions of the agents declared under `agents` (left out when none has one). See [`openrouter.md`](openrouter.md#decision-model) |

| Mock | Deployment and Service `mock-llm`, port 8080. The image is the value `mock.image`: `drydock/mock-llm:dev` by default, with `imagePullPolicy: Never`, or a reference pinned by digest, with `IfNotPresent` (see [`images/README.md`](../images/README.md#images-on-another-cluster)) |
| Mock marker | The reply content is exactly `DRYDOCK-MOCK-OK model=<requested model>`, unless the request is a script or asks for JSON by schema (next two rows). A last chat message (system messages after it aside) with role `user` that contains `DRYDOCK-MOCK-FAULT status=<429\|500\|503\|529> until=<1\|2\|3>` (429 and 503 also take `retry-after=<1-9>`), `DRYDOCK-MOCK-FAULT delay=<1-9>s` or `DRYDOCK-MOCK-FAULT midstream` makes the mock fail, stall or break off that request. The Bedrock routes and `POST /v1/messages` read it too, and take `midstream status=<429\|500\|503\|529>`, except that `/v1/messages` refuses 503, for which Anthropic documents no error (see [`resilience.md`](resilience.md#the-mocks-fault-marker)) |
| Mock script | A last `user` message that is exactly, or whose last text part is exactly, `DRYDOCK-MOCK-SCRIPT {"steps":[{"call":"<tool>","args":{}}],"probes":{"<id>":"<literal>"}}` makes `POST /v1/chat/completions`, `POST /v1/messages` and the Bedrock routes call one tool per turn (at most 24), then reply `DRYDOCK-MOCK-OK model=<model> script=done calls=<n> stream=<0\|1> tools=<names> tools_other=<n> seen.<id>=<regions>`. `tools_other` counts the tool entries with no name it can show, and a `tools` value that is not an array. When that message has more than one content part, the reply also holds `parts=<n> roles=<letters>`: the number of parts, and one letter (`s`, `u`, `a`, `t`, or `o` for another role) for each of the last 64 messages. A marker in any other part of that message gets 400. The regions say where a probe's literal occurred in the request (`s` system, `d` tools, `u` user, `a` assistant, `t<N>` Nth tool result, `o` anywhere else but the script's own text), never the literal; `-` means the literal is not in the request as contiguous text (base64 or split text is not found). A script is read from the last `user` message only. On `/v1/messages` and on a Bedrock route that means the last text block from the user: tool results arrive in `user` messages there and do not count. A malformed script, a tool not offered, too many tool results or `response_format` gets 400 ([`script.go`](../internal/mockllm/script.go) holds the bounds) |
| Mock structured output | `POST /v1/chat/completions` with a `response_format` of type `json_schema` replies with JSON synthesized from the schema instead of the marker. A last `user` message that contains `DRYDOCK-MOCK-STRUCTURED-INVALID` gets `{"drydock_mock_invalid":true}` instead. A missing or bad schema, or one that the mock does not support, gets 400 and is not counted. Another type, such as `json_object`, leaves the reply as it was. `/stats` counts every accepted request that has a `response_format`, of any type, in a top-level `structured_output` object, `{"requests":N,"last":{...}}`. `last` holds the `type` and, where the request has them, `name`, `strict` and `schema_sha256` |
| Via header | `x-drydock-via: agentgateway` |
| Mock stats | `GET /stats` returns `{"chat_completions":N,"via_gateway":N,"streamed":N,"models":{"<model>":N},"api_key_headers":{}}`, plus a `bedrock` object and an `openrouter` object. Each appears once one of its routes is first hit (see the two route rows). A top-level `messages` count of accepted `POST /v1/messages` requests appears with the first one. `via_gateway`, `streamed` and `models` count those requests with the chat completions, and `chat_completions` does not. A top-level `decisions` object appears once `POST /v1/decisions` is first hit: `{"requests":N,"via_gateway":N,"rejected":N,"models":{"<model>":N}}`. A top-level `max_tokens` object, `{"<model>":N}`, holds for each model the output limit of the latest accepted request for it, on any of the chat completions, OpenRouter, Anthropic Messages (`/v1/messages`), Bedrock Messages and Converse routes: the body's `max_tokens`, or `inferenceConfig.maxTokens` on Converse. Only a JSON integer above 0 is recorded (`max_completion_tokens` is not read). A request that states none, or another value, drops its model's entry, and the object is absent while no model has one. At most 64 models of up to 128 bytes are listed. A top-level `reasoning_effort` object appears once `POST /v1/chat/completions` first receives a body with a JSON string `reasoning_effort`: `{"requests":N,"last":{"model":"<model>","effort":"<value>"}}`. `requests` counts such requests and `last` is the latest one. Both strings are cut to 128 bytes. The mock does not check the value against a list. An absent key and JSON `null` are not counted. Any other JSON type gets 400 and is not counted. The OpenRouter route does not move this object (see the next row). A top-level `authorization` object, `{"<model>":{"marker":N,"other":N}}`, appears once `POST /v1/chat/completions` receives a request with an `Authorization` header. It counts those requests for each requested model: `marker` where the header is exactly the mock's fixed placeholder bearer, `other` for any other value. It never holds the value. At most 64 models of up to 128 bytes are listed, and the rest count under `other`. A top-level `api_key_headers` object, `{"<model>":{"token":N,"placeholder":N,"other":N}}`, is always present and counts by class, never by value, the `x-api-key` header values of the accepted requests for each model on the chat completions, OpenRouter, Anthropic Messages, Bedrock Messages and Converse routes, under the same bound on models: `token` for three base64url parts joined by dots of which the first starts with `eyJ`, `placeholder` for exactly `kagent-credential-injected`, and `other` for the rest |
| drydock chart | `charts/drydock`, release `drydock` in `drydock-inference`. It installs every drydock-owned object in the rows below |
| Anthropic Secret | `anthropic-api-key` in `drydock-inference`, key `Authorization`. `put-secret.sh` creates it from `ANTHROPIC_API_KEY` in the OS keyring (in CI, from the environment). The chart never creates it |
| OpenRouter Secret | `openrouter-api-key` in `drydock-inference`, key `Authorization`. The value is the raw key with no `Bearer ` prefix, because the gateway adds the prefix. `put-secret.sh` creates it from `OPENROUTER_API_KEY` in the OS keyring (in CI, from the environment). The chart never creates it |
| Bedrock Secret | `bedrock-credentials` in `drydock-inference`, keys `accessKey`, `secretKey` and `sessionToken` (agentgateway's names). `put-aws-secret.sh NAMESPACE NAME` or `make bedrock-credentials` creates it. On a workstation the values come from `aws sts assume-role` into the invoke role, with your AWS sign-in. In CI they come from the environment variables `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN`, all three required. The script records when they expire, if it knows, as the annotation `drydock.hmetcalfew.github.io/credentials-expire-at`. The chart never creates the Secret |
| Private repository Secrets | The Secrets that `orchestration.privateRepositories` names, in `kagent`, key `authorization`, value `Basic ` and the base64 of `x-access-token:<token>`. The operator creates them. The chart never creates one. See [`private-repos.md`](private-repos.md) |
| Deployment file | `$DRYDOCK_VALUES`: 1 to 16 absolute paths separated by `:`, read under every selection. Unset or empty means no file, except under `bedrock`, which falls back to `<your home directory>/.config/drydock/values.yaml` (the home of the password database; `XDG_CONFIG_HOME` is ignored). The script prints the files it applies. They go to Helm as `-f` after the profile files, in the order written, and the last wins. Each must be an absolute path, a regular file that is yours, not a link, and not writable by its group or others. Under a selection that names `bedrock`, every file must also be outside the repository and every git work tree. Under the others, a file inside a work tree, this repository included, is accepted if git tracks it there as a regular file (modified is fine), and an untracked or ignored file there is refused. A comma in a path is refused, because Helm's `-f` would split it. Outside `bedrock`, the file checks run right after the list is split, before any tool or keyring read. A selection that names `openrouter` with no file exits 2 before the keyring. See [`deployment.md`](deployment.md), [`openrouter.md`](openrouter.md#use-your-own-deployment-file) and the tracked example `examples/openrouter-deployment.yaml`, which nothing reads unless you pass it. `bedrock,openrouter` follows the `bedrock` rule, so its files may also carry `providers.openrouter` keys |
| Mock Bedrock routes | `POST /anthropic/v1/messages` (Anthropic Messages, JSON and SSE), `POST /model/<id>/converse` (JSON) and `POST /model/<id>/converse-stream` (AWS's binary event stream). Each verifies the SigV4 signature, the session token's expiry and the models the session allows, and refuses with 403 and an AWS-shaped body ([`docs/bedrock.md`](bedrock.md#what-is-proved-where)). They accept only credentials the test suite issues. The Messages route answers 400 to a request with no `max_tokens`, or whose tool calls and results do not pair up, as Anthropic's API does. `/stats` counts them under `bedrock`, apart from `chat_completions`: `bedrock.messages` for the Messages route and `bedrock.converse`, left out until the first one, for the other two. The other `bedrock` keys cover all three. `bedrock.rejected` counts the refusals and `bedrock.rejections` counts them by AWS error type. `bedrock.last` also records the latest request's `thinking.type` as `thinking`, its `output_config.effort` as `effort`, and `budget_tokens: true` when `thinking.budget_tokens` arrived (on Converse, inside `additionalModelRequestFields`). Each is left out when absent or of another JSON type |
| Mock Messages route | `POST /v1/messages` (Anthropic Messages, JSON and SSE), for a gateway model that passes Messages through (provider `Custom`, format `Messages`). It asks for no credential. It answers as the Bedrock Messages route does, the same 400s included, with every error in Anthropic's shape, and records no header value and no message content |
| Mock OpenRouter route | `POST /api/v1/chat/completions` (chat completions, JSON and SSE, `tools` accepted). It requires exactly one `Authorization` header, with a fixed placeholder bearer value. It answers 400 to `"plugins": null`, as OpenRouter does. Any other path under `/api/v1/` gets a 404, counted as `other_paths`. It records no header value and no message content. `/stats` counts the route under `openrouter`, apart from `chat_completions`. The counts are: arrivals, rejections, replies by kind, the received model, the received `provider` object, which of `models`, `plugins`, `preset` and `route` arrived (with a value, or as JSON `null` or an empty array), and whether `tools` arrived. It also records the `reasoning_effort` string of the latest request, as `reasoning_effort` in `openrouter.last`. The field is left out when the key is absent, empty or not a string. It records the `effort` of a `reasoning` object the same way, as `reasoning` |
| Mock decisions routes | `POST /v1/decisions` has no authorization requirement. It is the route of the mock-profile decision model. `POST /api/v1/decisions` follows the OpenRouter route's authorization rule: exactly one `Authorization` header, with the fixed placeholder bearer. `/stats` counts it as `decisions` inside the `openrouter` object, and records the received model and `provider` object as it does for chat. Both routes give deterministic answers per question, so a test can predict the winner. A question whose `instructions` contain `DRYDOCK-MOCK-REFUSE` gets a refusal |
| Inference policy | An optional `AgentgatewayPolicy` `inference-gateway` in `drydock-inference`, targeting the Gateway `inference-gateway`. The chart renders it only when `inference.timeouts` or `inference.retry` is set. `retry.backoff` is at most 60 s. Nothing is set by default, and no profile sets it; the example deployment file sets a retry. See [`resilience.md`](resilience.md#refused-model-calls) |
| ModelConfigs | One per chat model in `kagent` (a decision model has none; see the "Decision model" row), named after the model: `claude-opus-5-6`, `claude-sonnet-5-5`, `claude-haiku-5-5`, plus each chat model a deployment file declares (the example declares eight), plus one named `<model>.<level>` for each model and level that an agent states. Its `model` field equals the model's name, or `<model>.max` for level `max`. It carries `spec.openAI.reasoningEffort` only where a level is set: the model's `reasoningEffort`, or for a `<model>.<level>` one the agent's level (`max` excepted, which the gateway sets). The chart and the profiles set none. The example sets one on `claude-opus-5-6` and on four OpenRouter models, and on no other |
| Agent | `sample` in `kagent`. Each chart agent renders as an AgentTemplate of its own name, which holds the prompt, description, ModelConfig `claude-opus-5-6` and any output schema, plus a thin Agent that references it (`spec.template.ref`) and names `harnessRef: kagent-default`. The chart puts it on `claude-opus-5-6`, and a deployment file may move it: the example moves it to `deepseek-v4-1-flash` under every selection that names `openrouter`. A [build agent](build-agent.md) (`harness: build`) is the exception: the chart renders its AgentTemplate and no Agent |
| Mock tool names | `/stats` has a top-level `tools` object, `{"<function name>":N}`, once a request carrying a `tools` array arrives on the OpenAI chat completions, the OpenRouter or the `/v1/messages` route. For a named tool, N counts the requests that offered it to the model (a name repeated in one request counts once). It keeps at most 64 distinct names of at most 128 bytes each and reads at most 256 entries of a request's `tools` array. Any other name is counted under `other`, once per name per request, together with a tool actually named `other`, as the `models` object does; each entry past the 256th also adds one to `other`. It records names only, never a description, schema, message content or header value |
| Agent tools | An agent on the `kagent-default` harness holds `read_file`, `write_file`, `edit_file`, `list_files`, `grep_file` and `ask_user`, inside its own sandbox, and no shell. kagent adds those built-in tools to every agent on that harness whatever its spec says. The file tools accept any path in the sandbox, not only the workspace, and kagent 1.1.1 has no switch for `write_file` or `edit_file`, for one agent or for all (see [Known gaps](#known-gaps-stated-plainly)). `install/values/kagent.yaml` sets `config.runtimeDefaults.builtinTools.disableBash: true`, which covers every agent on that harness and no other. An agent on kagent's Claude Code harness (the opt-in subscription mode) runs that harness's own tools, shell included, and this setting does not cover it. kagent memory is off for every drydock agent (no Harness sets `spec.kagent.memory`, so the model is offered no `save_memory` or `load_memory`), and `TestPersonaModelRequestHasNoShell` and `TestNoHarnessHasMemory` fail if that changes. The workspace of a release agent starts empty and its sandbox holds no copy of the repository under review, so a diff reviewer sees only the message about the change. A per-request Agent is the exception: it is created for one repository at one commit (public, or one the operator listed) or for one uploaded folder, and kagent prepares its workspace from that checkout (see [Per-request Agent admission](#per-request-agent-admission)). `TestPersonaModelRequestHasNoShell` reads the mock's `tools` counts after a persona task and requires `read_file` and no `bash`. A [build agent](build-agent.md), off by default, runs instead on the Harness `drydock-build`, kagent's Claude Code harness in drydock's own image. It has a shell: the tools it is offered are `Bash`, `Edit`, `NotebookEdit`, `Read`, `TaskStop` and `Write` (`images/build-agent/managed-settings.json`; `TestBuildSandboxHoldsNoCredential` checks the list). The list is not a boundary |
| kagent tool server | Off. `install/values/kagent.yaml` sets `kagent-tools.enabled: false`, because kagent 1.1.1's chart installs it with a ClusterRole that grants every verb on every resource. drydock's agents use none of its tools. `TestKagentToolsHoldsNoClusterAdmin` and the e2e `TestKagentServiceAccountsAreNotClusterAdmin` fail if that changes |
| Profile selector | The environment variable `INFERENCE_PROFILE`: `mock` (the default), `anthropic`, `bedrock` or `openrouter`. It can also be `anthropic,openrouter` or `bedrock,openrouter`, in either order. `mock`, `anthropic` and `bedrock` each serve all three Claude names, so a selection names at most one of them. The script exits 2 before it touches the keyring or the cluster when the selection names two of them, names `mock,openrouter` (`openrouter` alone already serves the Claude names from the mock), or is a malformed list |
| Controller authentication | kagent chart `config.server.auth`: `mode: trusted-proxy`, `serviceAccount.authority: drydock`; TokenReview audience `kagent-invocation` |
| Caller identity | A short-lived Kubernetes ServiceAccount bearer for the private kind gateway. The filter verifies it with TokenReview for `kagent-invocation` and admits it by exact username |
| Legacy Kubernetes discovery | Role `drydock-orchestrator` in `kagent` grants get/list on agents to existing bindings |
| Per-request creator | Role `drydock-per-request-creator` in `kagent`: create, delete, get, list and watch on agents, no update or patch. It renders in every case and is bound (RoleBinding of the same name) to the ServiceAccount `kagent/orchestration-filter` only while `orchestration.enabled` is on. `drydock-orchestrator` never holds it. See [Per-request Agent admission](#per-request-agent-admission) |
| Admission policies | Five `ValidatingAdmissionPolicy` objects with bindings of the same name, `failurePolicy: Fail` and `validationActions: [Deny]`, rendered in every case: `drydock-per-request-agents`, `drydock-per-request-names-reserved` and `drydock-kagent-controller-no-config-writes` (see [Per-request Agent admission](#per-request-agent-admission)), and `drydock-ownerreference-names` and `drydock-garbage-collector-no-proxy`, which act on the whole cluster (see [the threat model](threat-model.md#admission-rules-and-gateway-limits)) |
| Agent quota | `ResourceQuota` `drydock-agents` in `kagent`: `count/agents.api.kagent.dev` is the number of agents the release declares, plus 4 (one for the subscription probe, three for Agents an operator or the e2e suite applies), plus `orchestration.maxRuns` for per-request Agents (20 by default) |
| NetworkPolicies | `kagent-controller-base` admits no pod to the controller; `make install` applies it, not the chart. The chart's `kagent-controller` admits 8083 from Substrate egress and the opt-in orchestration filter. The inference gateway admits 8080 from Substrate egress. It admits 8081 only while `orchestration.enabled` is on and `orchestration.decisionModel` is set, and only from the pods labelled `app.kubernetes.io/name: orchestration-filter` in `kagent`. `mock-llm` admits 8080 from the inference gateway. The snapshot store admits 8443 from Substrate egress and 8080 from the orchestration filter, and may open no connection. `kagent-database` admits 5432 from the kagent controller and the Substrate API server. `agentgateway-controller`, in `agentgateway-system`, admits 9978 from gateway pods in `kagent` and `drydock-inference`. |
| Snapshot store | Deployment and Service `drydock-snapshots` in `kagent`, one replica, rendered only when `orchestration.enabled` is on and `orchestration.snapshotImage` is set. It takes uploads on 8080 (`write`, from the filter) and serves them read-only over TLS on 8443 behind Service port 443 (`https`), with a pod certificate that Substrate's `servicedns` signer issues. A snapshot's URL is `https://drydock-snapshots.kagent.svc/<16 hex>/<40 hex>`. It holds the files on an `emptyDir` and its index in memory, so a restart empties it (see [Local folders](local-folders.md)) |
| Snapshot DNS line | `rewrite name exact drydock-snapshots.kagent.svc drydock-snapshots.kagent.svc.cluster.local` in the `.:53` block of `kube-system/coredns`, after `ready`. The preparation of a run asks for the short name, which cluster DNS does not answer by itself. `make orchestration` writes it on kind; on another cluster an operator does, and `make cluster-check` reports it. The chart does not touch `kube-system` |
| Private orchestration | `orchestration` Gateway in `kagent`, HTTPS 443 at the configured DNS hostname with a preexisting TLS Secret. `orchestration-filter` is the sole route backend. |

## Decisions

**OpenTofu owns only the cluster.** OpenTofu creates the kind cluster and nothing else in the local
stack. One root module, `infra/kind`, does it. There is no child module and no cluster-profile
variable. A cloud cluster would add `infra/<cloud>`, which exposes the same outputs
(`kubeconfig_path`, `context_name`, `endpoint`). State is local and gitignored, because it holds the
local cluster's client key. OpenTofu already runs `infra/kind` and `infra/aws/bedrock`. M2 plans to
drop OpenTofu from the local kind path and keep it for cloud modules. M2 is not built.

**Inference URL.** A Gateway named `inference-gateway` in `drydock-inference` has one HTTP listener
on 8080. While a decision model exists, it has a second one, `decisions`, on 8081. agentgateway names the data-plane Service after the Gateway, so the URL in the contract
table stays stable. `AgentgatewayParameters` `inference-gateway` keeps that Service type `ClusterIP`.
The Service is reachable only inside the cluster and never through a cloud load balancer. Port 8080
avoids a privileged port. A dedicated namespace keeps profile Secrets out of reach of kagent's controller, which
reads Secrets in `kagent` only. It does not separate them from upstream parts with cluster-wide rights:
agentgateway's controller can read every Secret in the cluster
([threat model](threat-model.md#what-drydock-does-not-defend-against)).

**Three models, named by their Anthropic IDs.** drydock supports `claude-opus-5-6`,
`claude-sonnet-5-5` and `claude-haiku-5-5`, written exactly so. Each has a kagent `ModelConfig`
named after it, with provider `OpenAI`, the gateway base URL and no `apiKeySecret`. An agent picks
a model by naming a ModelConfig. Nothing on the kagent side knows about profiles. A deployment file can
add models beside the three, as the example does with eight OpenRouter models. Each has a ModelConfig of
its own. Their names are deployment data, not part of the three Claude IDs.

**The model catalog overlay.** agentgateway turns `reasoning_effort` into adaptive thinking only for an
upstream model ID that its model catalog tags `adaptive_thinking`. For any other ID it sends
`thinking: enabled` with a token budget, which Claude Opus 5.6 refuses with a 400. The pinned agentgateway's
catalog does not have `claude-opus-5-6`. So while a Claude backend serves that name, the chart renders the
ConfigMap `inference-model-catalog` and names it in the inference Gateway's `AgentgatewayParameters`, which
lays it over the built-in catalog. The entry is under the ID the gateway sends upstream: the name itself on
`anthropic`, your `modelIds` value on `bedrock`.
On `bedrock` the chart also adds IDs of `claude-sonnet-5-5` and `claude-haiku-5-5`, because the gateway looks an
ID up whole and its catalog holds no ARN ([`bedrock.md`](bedrock.md#reasoning-effort) has the rule). When the
rules add no ID, as when the mock serves every name, the chart renders neither.
The lists of names are in `drydock.modelCatalog` (`templates/_helpers.tpl`). Drop a name from `$untagged` once
the pinned agentgateway's catalog has it.

A chat model can set `maxOutputTokens` (1024 to 128000), which the chart renders into `spec.openAI.maxTokens`
of each of its ModelConfigs, the `<model>.<level>` ones included. The three Claude names set 32000, and no other
model has a default ([`deployment.md`](deployment.md#set-the-output-limit-of-a-model)).

A chat model can also set `reasoningEffort`, which the chart renders unchanged into
`spec.openAI.reasoningEffort` of that model's ModelConfig. The chart accepts kagent's list (`none`,
`minimal`, `low`, `medium`, `high`, `xhigh`). Which of those levels a provider accepts is the provider's
business, and the chart does not check it. The chart and the profiles set no level on a model, so a model
has none until a deployment file sets one. The example sets `high` on `claude-opus-5-6` and `xhigh` on four OpenRouter
models, and no level on the others. A level can raise cost and latency on a billed profile; no rise in reasoning tokens was measured for the four `xhigh` models
(see [`openrouter.md`](openrouter.md#live-check-2026-12-20)). The per-model table, the reason for each
choice, the cost and how to turn a level off with `null` are in
[`openrouter.md`](openrouter.md#reasoning-effort). How to set one is in
[`deployment.md`](deployment.md#set-a-reasoning-effort-level). The Bedrock caveat is in
[`bedrock.md`](bedrock.md#reasoning-effort).

An agent can state its own level, `agents.<n>.models[].reasoningEffort`, which wins over the model's and may
also be `max`. The chart renders one ModelConfig `<model>.<level>` for each pair, and the agent's
AgentTemplate references it. kagent has no `max`, so for that level the chart renders a gateway model
`<model>.max`, the model's OpenRouter route plus `reasoning: {"effort": "max"}`, and the ModelConfig names it
and states no level. The shipped persona files state levels
([`openrouter.md`](openrouter.md#an-agents-level)).

An agent can also list `agents.<n>.models[].allowedEfforts`, the levels an MCP client may choose for a
repository run; the schema takes it only with `workspace: true` on the agent. For each one the chart renders
an AgentTemplate `<agent>.<level>`, the agent's template with that level's ModelConfig, and no `Agent`. The admission policy lists these names beside the agents' own, and
the filter gets the levels in `DRYDOCK_AGENT_EFFORTS`.

**Three layers: the chart, a profile and a deployment file.** The chart holds mechanism and product
defaults, and what renders with no input: the mock provider, the three Claude names on it, the `sample`
agent on `claude-opus-5-6`, and no reasoning level. A profile (`charts/drydock/profiles/<name>.yaml`) is
provider wiring for one backend: the provider's type, the Secret the script stores for it and, for a Claude
backend, the three Claude names pointed at it. It holds nothing an operator would choose differently. A
deployment file (the files `DRYDOCK_VALUES` names) holds one operator's choices: hosts, model slugs, models,
reasoning levels, the decision model, agents and any further names the gateway admits. A persona is an
`agents.<name>` entry: what the agent is (description, harness, prompt, and `workspace` when it takes a
repository) plus one binding, `models[].use`, which the deployment decides. [`deployment.md`](deployment.md) shows how to write one.

**A profile is a set of `AgentgatewayModel` resources.** Each resource is named after one allowed
model ID and attached to the Gateway listener. The gateway passes the requested model through
unpinned. A request for any other model gets 404 `model_not_found` at the gateway, which is the
allow-list. Every Claude backend serves the same three Claude names, so switching between `mock`,
`anthropic` and `bedrock` is a `helm upgrade` that replaces the provider. It never touches an agent
or a ModelConfig. In the chart, a Claude profile is a values file that repoints the three models.

The `openrouter` profile is the exception: it is five lines, the provider type `openrouter` and the Secret
`openrouter-api-key`. It adds no model, no host and no level, so it does not render alone, and a selection
that names it with no deployment file exits 2 before the keyring. The three Claude names stay on the mock,
because the chart's defaults put them there. The deployment file holds the models, the hosts and the
slugs, and moves `sample` if it wants to: the example moves it onto `deepseek-v4-1-flash`, so that
`make task` answers through OpenRouter. The profile files hold disjoint keys, so the order in which the
script passes them does not matter.

`make profile` applies exactly what the run declares, apart from the two carried keys (see "The drydock
chart" below), so a switch away leaves no OpenRouter model:
nothing in the new run's files declares one. The script has no removal code. A deployment file
that serves a model through a provider type the selection does not name (an OpenRouter model under `mock`
or `anthropic`, for example) is refused before any change and before the keyring: by the chart's schema
(exit 1) when the file leaves the provider's `type` to the profile, and by the script (exit 2) when it
declares the type. `selfhosted` is the exception: every selection accepts it, except on
`DRYDOCK_PLATFORM=disposable` ([`selfhosted.md`](selfhosted.md)). An agent that still uses a model the new
values do not declare fails the render with
`agents.<n>.models: "<m>" is not declared under models`.

**A decision model is served beside the chat models, not as one.** A decision model answers structured
questions (choose among options, with probabilities). It does not generate text. The gateway's native
`Openrouter` provider refuses a decisions request. So the chart renders a model with `api: decisions` as
provider `Custom` with the `Decisions` format. It attaches to its own listener on 8081, which chat models
do not. A NetworkPolicy rule admits only the orchestration filter to that port, so no sandbox and no agent
reaches it.

The gateway serves a decision model exactly when a file of the run declares one. The `mock` profile
declares `jev-1-14` on the mock. The `openrouter`, `anthropic` and `bedrock` profiles say nothing of it, so
under a selection that names `openrouter` your deployment file declares it, as the example does, on
OpenRouter. `anthropic,openrouter` and `bedrock,openrouter` therefore keep the one the file declares.
`anthropic` or `bedrock` alone has none, because nothing declares one and the release holds only
what the run declares. `orchestration.decisionModel` is one of two orchestration keys the script does not
carry forward from the previous release, for the same reason: a carried name could point at a model the
new values do not hold. The other is `orchestration.privateRepositories`, so that a repository removed from
the files is not listed any more. A model that a selected file declares is left to that file (`mock` repoints
`jev-1-14` to the mock). See [`openrouter.md`](openrouter.md#decision-model).

**A selection can name `openrouter` beside one Claude backend.** `anthropic,openrouter` serves the
three Claude names from Anthropic and the OpenRouter models from OpenRouter in one install. `mock`,
`anthropic` and `bedrock` each serve all three Claude names, so a selection names at most one of
them. `openrouter` is additive: the profile brings the provider, and your deployment file brings the model
names. The chart already serves several providers in one release. The combination is therefore a matter of
which profile files the script applies, and no template or schema changes. `hack/profile.sh` applies
`charts/drydock/profiles/openrouter.yaml` and the Claude backend's file. They hold disjoint keys, so their
order does not matter: the Claude backend's file points the Claude names at its provider, and
`openrouter.yaml` leaves them alone. Nothing in the combination uses the mock, so no `mock-llm` is
deployed. With `openrouter` alone, the Claude names stay on the mock. `mock,openrouter` is refused because
it would be that state under a second spelling.

**Proof of the gateway hop.** Each mock-profile model sets the request header
`x-drydock-via: agentgateway`. The mock counts chat completions in total, those carrying the header
and those per model, and serves the counts at `GET /stats`. The e2e suite reads `/stats` before and
after each task. For a model with that header it requires that the task's model counter and
`via_gateway` rose. A request to a self-hosted model counts in `chat_completions` but not in
`via_gateway`, because it carries no such header. The tests of the
Claude models and of `reasoningEffort` also require that `chat_completions` and `via_gateway` rose by
the same amount. The header exists only on the mock-provider models, so nothing extra is sent to
Anthropic or OpenRouter. The OpenRouter models are counted apart, under `openrouter`.

**What CI proves about `reasoningEffort`.** `TestReasoningEffortReachesTheModel` renders the chart with a
test overlay that sets `reasoningEffort: high` on a mock-served model, applies the rendered `ModelConfig`,
`AgentgatewayModel` and `Agent`, and deletes them afterwards. It checks that the API server keeps the field
and enforces kagent's list, that a chat completion sent through the gateway with `reasoning_effort: low`
arrives at the mock with that value, and that a task on the agent that uses the test model arrives with
`high`. The OpenRouter run also installs `security-audit-max` and checks that a request to its `.max` model,
and a task of that agent, arrive at the mock with a `reasoning` object of effort `max`, and that other model
names arrive with none. Chart tests pin that the chart's defaults and the profile files set no level, the render of the
example's levels, and that `null` in a later values file or with `--set` removes one. The e2e suite also
proves, against the mock, with the example as the fixture of its OpenRouter run, that Opus's `high` and the
Sonnet and Haiku agents' lack of a level reach the mock as the example sets them, that a `sample` task
arrives at the mock's OpenRouter route with `xhigh`, and that the installed ModelConfigs read back the
table in [`openrouter.md`](openrouter.md#reasoning-effort). `TestOpenRouterProfileThroughMock` checks that the same
field, sent through the gateway to an OpenRouter name, arrives at the mock's OpenRouter route and that
requests without it record none. These checks cover what reaches the mock, and nothing about what a
provider does with the value. Tasks under the `bedrock` profile still succeed in CI with the level set, and the e2e
suite checks that a chat completion for `claude-opus-5-6` with `reasoning_effort: high` reaches the mock's
Bedrock route as adaptive thinking with effort `high` and no token budget.
A manual live check on 2026-12-20, under the `openrouter` profile alone (when the chart still shipped the
levels the example now holds), showed that requests with
`xhigh` on the four models that carry it returned 200 with no error and no reply was cut off. It measured no
rise in reasoning on the DeepSeek models and a fall on Qwen
(the record is in [`openrouter.md`](openrouter.md#live-check-2026-12-20)). Anthropic accepted `high` on
`claude-opus-5-6` on 2026-12-23, and with the default limit of 32000 output tokens all six replies were complete
([`openrouter.md`](openrouter.md#live-check-2026-12-20) has the limits of that). Anything on Bedrock is proved
only by a live check that has not yet run.

**Profiles and secrets.** The mock profile points the three models at the in-cluster mock
over plain HTTP, with no credentials. The anthropic profile uses provider `Anthropic` and reads the
key from the Secret `anthropic-api-key`, which the chart only names.
`profiles/secrets/k8s/put-secret.sh` creates that Secret from the OS keyring (in CI, from the
environment). The shell builtin `printf` writes the value into
`kubectl create secret ... --from-file=Authorization=/dev/stdin --dry-run=client -o yaml`, and a
pipe carries the result to `kubectl apply --server-side`. The value is never on disk, never in any
process's argv and never in a `last-applied-configuration` annotation. The live Anthropic call is
manual and never runs in CI.

The bedrock profile uses provider `Bedrock` and reads session credentials from the Secret
`bedrock-credentials`, which the chart only names. On a workstation it holds one-hour credentials that
`put-aws-secret.sh` gets from `aws sts assume-role` into the invoke role, with your AWS sign-in. In CI it
holds generated values for the mock, from `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and
`AWS_SESSION_TOKEN`. Either way the script writes them as above: builtin `printf` and a pipe, with no
file, no argv and no here-document. The session token is required, so it refuses a long-lived IAM key.
The gateway holds the only AWS credential in the cluster and signs with SigV4. No sandbox holds one.
The region and the Bedrock model IDs are not in the repository. The profile has neither, and
`hack/profile.sh bedrock` passes a private deployment file as the last `-f` (see the contract
table).
The live call is manual and never runs in CI. See [`docs/bedrock.md`](bedrock.md).

The openrouter profile uses provider `Openrouter`, the gateway's native OpenRouter provider. It
reads the key from the Secret `openrouter-api-key`, which the chart only names. `put-secret.sh`
creates that Secret from the OS keyring (in CI, from the environment) the same way as the Anthropic
Secret. On its own the profile leaves the three Claude names on the chart's default, the mock, so
`mock-llm` stays deployed.

Each OpenRouter model carries the same six `transformations` entries. One template builds them from
the model's slug and the provider's `hosts`:

- `model` is set to the slug.
- `provider` is set to the fixed routing object: `only` from `hosts`, `allow_fallbacks: true`,
  `data_collection: "deny"` and `zdr: true`. OpenRouter may try a second host of the list when one
  refuses a request, so one prompt can reach two listed hosts.
- `models`, `route` and `preset` are set to `null`.
- `plugins` is set to an empty list (`[]`).

The gateway writes `models`, `plugins`, `preset` and `route` into every outgoing request, and the
CRD cannot remove a key, so each of the four carries an empty value. `plugins` is an empty list and
not `null`, because OpenRouter refuses `"plugins": null` with a 400. The chart renders the same six
entries under `finalTransformations` too. The gateway also accepts Anthropic Messages and OpenAI
Responses requests, and the CRD text does not say which list sees a field set on a body that is then
converted. The routing object is fixed in the template and has no value key. Each OpenRouter model
also carries a fixed `authorization` policy (`action: Allow`, matching only
`POST /v1/chat/completions`). The gateway therefore refuses the Anthropic Messages and OpenAI
Responses formats for that model. Those formats would bypass the routing rules. A model on the `anthropic`
or `bedrock` provider carries such a policy too, for `POST` to `/v1/chat/completions` or `/v1/messages`, so
its credential serves no other path. A model on the mock carries none.

Slugs and hosts come from a deployment file named by `$DRYDOCK_VALUES`: the profile holds none, and a
selection that names `openrouter` refuses to run without one. `hack/profile.sh` passes the files as the
last `-f` arguments (under `bedrock` the variable has a default path). The chart interpolates both into CEL, so the schema and `drydock.validate` give each a closed
pattern. `baseURL` is closed to the in-cluster mock, so a values file cannot send the key to another
host. The live call is manual and never runs in CI. See [`docs/openrouter.md`](openrouter.md).

A selection with two credentialed backends stores one Secret for each, the Claude backend first and
then OpenRouter. Each Secret takes one call of `put-secret.sh` (or `put-aws-secret.sh`), and all
calls finish before Helm runs. `profile.sh` never holds a key. Each helper reads its own key and
pipes it to kubectl on stdin. Off CI a key Secret that is already in the cluster is kept: the script looks it
up by name before it touches the keyring, and reads a key only when its Secret is missing. `--rotate-keys`,
before the selection, reads and stores every key of the selection; `make profile` has no such flag. CI stores
every key on every run, and the Bedrock credentials are made on every run. For example, `anthropic,openrouter`
with neither Secret shows two macOS keychain prompts. Before the first read, the script prints one line that
names the keys and the number of prompts to expect.

If a Secret cannot be written, Helm does not run. The release and that Secret stay unchanged. If the
failed Secret was the second one and this run had stored the first, the first holds the current keyring
value, and the message names it. The script finds a missing key before any read, and a combination
reports every missing key. The gateway holds both keys, and each key serves only its own models. A
switch away leaves no model of the dropped backend and never deletes a Secret. On a workstation, a
selection that names `bedrock` checks the AWS CLI, the profile's name and the account before the keyring. See
[`docs/openrouter.md`](openrouter.md#running-beside-the-anthropic-key).

### Worker and actor sizing

**The worker is sized, and its limits are the capacity.** `install/values/kagent.yaml` sets the Substrate
worker pool's resources (`substrateWorkerPool.template.resources`): requests of CPU 500m and memory 1Gi,
limits of CPU 4 and memory 4Gi. Substrate reads a worker's capacity from the worker's limits (through the
downward API) minus a 64Mi reserve, and books each actor at exactly its configured size. An unsized worker
reports the whole node as capacity, so two of them would double-book it, and it is a BestEffort pod, the
first evicted under node pressure. The requests let the worker schedule on a small node; the limits bound the
bookings.

The default actor size is `config.runtimeDefaults` (CPU 250m, memory 384Mi), which replaces kagent's 1 CPU
and 1Gi. The booking is an accounting number: a live actor with a repository checked out uses about 32 to
47 MB, and 384Mi is about 8x the 47 MB peak measured for kagent's Go harness. The checkout does not count
as actor memory: it is on the node's disk, with no quota (see the list of limits below). The capacity is
therefore CPU 4000m / 250m = 16 and memory (4096 - 64) Mi / 384 Mi = 10 (4032 / 384 is 10.5, rounded down),
so **about 10 concurrent agents on kind**; the memory figure is the one that binds. That figure is computed
from the formula (capacity is the limits minus 64Mi, and each actor books its size), not measured at this
configuration. The spike measured the formula at 2 CPU and 2Gi with 512Mi actors: 3 ran at once and the
router refused exactly the 4th. The numbers were measured on kagent 1.1.0 and Substrate 1.1.0, and only for
the Go ADK harness. The Claude Code and Codex harnesses are not measured. The subscription Harness
(`charts/drydock/templates/subscription/harness.yaml`) sets no resources and inherits this default, so size
it before you use subscription mode. Changing `runtimeDefaults` rebuilds every Agent's golden snapshot.

**A build agent is much larger.** While `build.enabled` is on, each run of a [build agent](build-agent.md)
books `build.cpuMillicores` and `build.memoryMiB`, by default 2000m and 2000 MiB, in place of
`runtimeDefaults` (`charts/drydock/templates/build/harness.yaml`). By the same formula, two builds at the
default size fill the worker's CPU. One build and five default agents fit beside each other. Golden
preparation of a build run books this size too. A build that does not fit waits and then fails, as below.
These figures are computed, not measured.

**Each sandbox has a memory limit, and the worker has one for all of them.** Substrate runs each sandbox in a
cgroup of its own, with a memory limit equal to the size that it books for the actor, and stops a sandbox that
stays over it. On a kernel without pressure stall information it cannot do this, and a sandbox that goes over
its limit can restart the worker. This is read from Substrate's source at the pinned version
(`cmd/ateworker-gvisor/memlimit.go`); drydock has not measured it. The worker's 4Gi memory limit is a real
cgroup ceiling for all its actors together. If their combined use exceeds it, the kernel OOM-kills a process in the worker's
cgroup, which may be one actor or the whole worker. At worst every in-flight turn ends, as
`TASK_STATE_FAILED` once Substrate reports its runtime as crashed
([Crashed runs](resilience.md#crashed-runs)). The test of this deletes the worker pod. No test runs the worker
out of memory. Keep the actor size well above what a harness uses, as above.

**Headroom on kind.** The worker can grow to 4Gi, on a Docker VM that also runs the rest of the stack
(about 2.5 to 3 GiB measured on a 7.75 GiB VM). Give Docker enough memory for both; a larger VM allows
larger limits. The [README](../README.md#prerequisites) asks for at least 8 GiB.

**One worker, on purpose.** The pool runs one worker. On a small node, such as the 8 GiB kind VM, a second
worker on the same node would add places to book, but no CPU or memory behind them. Each session's own sandbox
is the security boundary. A second worker would not add a stronger one, because the workers on one node share
a writable directory of that node
([Substrate issue 197](https://github.com/kagent-dev/substrate/issues/197)). Golden builds use the same room:
each Agent books a golden actor while kagent prepares it. Change the worker pool or `runtimeDefaults` when no
run is in progress: the first replaces the worker pod and the second rebuilds every golden snapshot. No test
makes either change during a run. `TestCrashedRunEndsFailed` covers a worker that is lost during a run: it
force-deletes the worker pod.

**A full pool makes new work wait, then fail.** Substrate's router parks a request that finds no room for
about 60 seconds (`requestParking.budget` in its config), and the session runs as soon as another one ends.
After that it refuses the request, and the refused input never reaches the model. A caller reconciles and
retries only as [Orchestrator](orchestrator.md) describes ("A full worker pool").
`TestWorkerIsSized` checks that the committed kagent values carry these numbers.
`TestWorkerPoolIsSized` checks that the running worker does and that the pool has one worker.
`TestParallelRunsOverlap` starts three runs at once and checks that they overlap. No test fills the pool.

## Controller authentication

kagent's default is `config.server.auth.mode: insecure`. In that mode, a request with no
`Authorization` header counts as the administrator `admin@kagent.dev`, and the authorizer does
nothing. kagent adds the controller (`:8083`) to every sandboxed agent's egress. Substrate's egress
gateway swaps in the agent's actor JWT only when the request already carries an `Authorization`
header. Under the default, a request without that header from any agent reached the controller
unchanged and could list and run other agents.

The fix is `mode: trusted-proxy` plus ingress NetworkPolicies on the controller, in two layers.
`make install` applies `kagent-controller-base`, which admits no pod, before kagent starts. The
chart, installed by `make profile`, adds `kagent-controller`, which admits the controller's callers.
NetworkPolicies add up: a pod is admitted when either policy admits it. In that mode the controller
rejects a request with no credentials. A2A and MCP get a 401. The gRPC-Web management API gets
HTTP 200 with `Grpc-Status: 16`, `UNAUTHENTICATED`. The controller does not verify JWT signatures.
For most tokens, a token is attribution and not a second lock, because anyone who can reach the
controller can make one up. ServiceAccount tokens are the exception. A token with a `kubernetes.io`
claim or a `system:serviceaccount:` subject is checked with TokenReview (audience
`kagent-invocation`), and it never falls back to the unsigned path. The boundary is therefore:

1. The NetworkPolicies, which leave the controller reachable only from the Substrate egress
   gateway and, when private orchestration is enabled, the orchestration filter.
2. Kubernetes RBAC that operators hold. That means `pods/portforward` in `kagent`, plus token
   minting and pod creation. `pods/portforward` matters because the container runtime makes a
   port-forward inside the pod's network namespace, so no NetworkPolicy applies to it. The Role
   `drydock-orchestrator` grants only read access to agent metadata, and it is deliberately not
   bound to its ServiceAccount. A token request that names the ServiceAccount needs no binding. A
   binding would add only read access (get, list) to agents through the Kubernetes API. On kind the
   kubeconfig is cluster-admin. Elsewhere an administrator decides who holds these privileges.

Orchestration clients do not reach the controller directly. They call the private orchestration
gateway over HTTPS with a short-lived `drydock-orchestrator` bearer. The filter behind the gateway
checks the token with TokenReview, the exact subject and the approved agent before it forwards the
call (see [Private orchestration for kind](#private-orchestration-for-kind) and
[`orchestrator.md`](orchestrator.md)).

`hack/task.sh` mints a token for the task's deadline
(`kubectl create token drydock-orchestrator --audience kagent-invocation`). It keeps the token in a
shell variable, gives it to curl in a config on stdin and sends A2A `SendMessage` through the
gateway. It exits 0 only when the task state is `TASK_STATE_COMPLETED`, or when the agent answers
`SendMessage` directly with a message and no task. It sends under a message ID of the form
`task-<epoch>-<nonce>-<bind>`. kagent, as read from its source at the pinned version, treats a repeat
of the same message ID as the same run. drydock relies on this behavior: a send whose answer was lost
is sent again under the same ID, and `--message-id` picks a run up later. See
[`resilience.md`](resilience.md).

kagent's web UI is not installed (`ui.enabled: false` in `install/values/kagent.yaml`). It cannot work
in this mode, because it calls the controller over gRPC-Web with no bearer token. The only upstream ways
to give it one are oauth2-proxy with an OIDC provider, or a UI build that registers a token source in
code. Neither is configurable from chart values. `make ui` therefore exits 1 with a message. The stock
`kagent` CLI has no bearer-token flag, so it cannot authenticate either.

**The controller's rights stop at `kagent`.** `global.watchNamespaces` is `[kagent]`, so the controller
watches that namespace only, and it holds its rights there through Roles, not ClusterRoles. The one
cluster-wide right left is creating TokenReviews, which authentication needs. The controller cannot read
or change a Secret in any other namespace, the provider keys in `drydock-inference` included.
It still reads and writes every Secret in `kagent`. These include the Claude subscription token, the
tokens of listed private repositories, the gateway's TLS key and the database connection settings, with
the password if your database has one. The bundled database takes a certificate instead.
An object that kagent must see goes in `kagent`, because one anywhere else is ignored without an error.
`TestKagentControllerRightsStayInKagent` checks the rights.

**To update an existing stack,** wait until no run is in progress, because both commands restart parts
that runs use. Run `make install`, then `make profile` with your usual `INFERENCE_PROFILE` and
`DRYDOCK_VALUES`. You do not need to recreate the cluster. A live profile keeps a key Secret that is in the
cluster and shows no prompt for that key. If `DRYDOCK_KAGENT_CONFIG` names your own kagent configuration, first
add `global.watchNamespaces: [kagent]`, `config.sessions.automaticRecovery: true` and `ui.enabled: false`
to its values file. Before it contacts the cluster, `make install` refuses a configuration without that
scope, or one that changes it through `rbac.namespaces`, `config.kubernetes.watchNamespaces` or
`namespaceOverride`, or one whose own `connection.namespace` is not `kagent`. It does not check the other two
settings, so those are yours to add. The check covers only these scope keys, so rights that a values file
adds by other means, such as `extraObjects`, are the operator's own.

**The NetworkPolicies are enforced on kind.** kind's CNI, kindnet, enforces NetworkPolicy. A check
confirmed this. A pod in `default` opened TCP connections by ClusterIP before and after the policies
were applied. `kagent-controller:8083` and `inference-gateway:8080` went from open to blocked, and
the Kubernetes API (the control) stayed open. `TestNetworkPoliciesIsolateTheStack` repeats this on
every e2e run for the controller, the gateways, the mock, the filter, the database and agentgateway's
controller. It connects by Service and by pod address, from a pod in `default` and from an unlabelled pod in
`kagent`. The second source fails a policy widened to the whole namespace.

With the policies in place, these still work:

- `kubectl port-forward` to the controller works for an operator.
- Agent tasks still complete. A sandbox's traffic goes through the egress gateway, which the policies admit to
  the controller and to the inference gateway. kagent's list of allowed destinations for each agent decides
  which of the two a sandbox may use: an agent on the `kagent-default` harness both, a build agent both, the
  subscription agent only the controller.
- Kubelet probes pass.
- The e2e suite's `kubectl proxy` through the API server still reaches the gateway and the mock,
  because kindnet does not filter traffic that comes from the node.

`TestControllerRequiresAuthentication` keeps the 401 results as a regression test.
`TestDispatcherRoleAllowsOnlyAgentDiscovery` checks that a binding to the Role can read agent
metadata and cannot mint tokens, port-forward, read Secrets or Services, exec or delete agents. A
CNI that ignores NetworkPolicy would leave authentication as the only protection.

**The base policy stays when the chart goes.** `TestControllerPolicySurvivesChartUninstall`
uninstalls the chart and checks that pods still cannot reach the controller. Because it destroys the
release, it runs only in CI's `cluster` shard, or where `DRYDOCK_E2E_UNINSTALL=true`. The base policy
has a limit. kindnet applies a policy to a new pod only once it has seen the pod's address, so a
controller pod that has just started can be reached for a short time. The estimate is 1 to 3 seconds;
it is not measured. kindnet also passes traffic while it is down, and it never filters traffic from
the node, so a pod on the host network is not held back. Applying the policy before kagent starts
closes the long gaps (between `make install` and `make profile`, and after an uninstall), not these. On a cluster whose CNI does not enforce NetworkPolicy there is no network barrier at all.

### Per-request Agent admission

The orchestration filter creates per-request Agents: one thin Agent per request, named `dd-run-<20
lowercase hex>`, that runs a release agent's AgentTemplate against one repository at a fixed
commit, public or one the operator listed. [How the filter uses them](#per-request-runs-through-the-filter) follows
the objects below.
Every object renders from `templates/security/` with no value to turn it off.

- **The creator.** Only the filter's ServiceAccount, `kagent/orchestration-filter`, may create these
  Agents, through Role `drydock-per-request-creator` (create, delete, get, list and watch on agents in
  `kagent`). Creating an Agent starts a preparation workload, so this is a pod-creating privilege held by
  an operator-installed component, not by callers: callers keep `drydock-orchestrator`, which cannot
  create or delete an Agent. On install Helm may apply the RoleBinding before the policies, and a policy
  takes effect a moment after it is created. So the filter does not read the policy bindings, which
  would prove only that they exist. Before every create it asks the API server, with a server-side dry
  run, to admit the same Agent plus one forbidden label. It creates only if `drydock-per-request-agents`
  denies that request by name, which proves the policy is enforcing now. Its own grant is unchanged.
- **`drydock-per-request-agents`** matches the creator's writes to agents and allows exactly one shape,
  and a second one while `build.enabled` is on (below). `spec` carries only `template.ref.name` (for an agent that sets `workspace: true` under `agents`, its
  AgentTemplate and `<agent>.<level>` for each of its `allowedEfforts`), `harnessRef.name`
  (`kagent-default`, which has no shell and no memory) and at most one
  `workspace.repositories` entry with `url` `https://github.com/<owner>/<repo>` and `ref` a full 40- or
  64-character lowercase hex commit SHA, and never a `credentialProvider`. The entry may instead be a
  snapshot of a folder: `url` `https://drydock-snapshots.kagent.svc/<16 hex>/<40 hex>`, that one Service and
  no other, with `ref` equal to its last segment and no `credentialRef`. A `credentialRef` is refused
  unless the URL, byte for byte, is a key of the policy's `privateRepos` variable, which holds
  `orchestration.privateRepositories`. Then the entry must carry one with that repository's Secret name and
  the key `authorization`, and nothing else ([`private-repos.md`](private-repos.md)). `metadata`
  carries only the name and namespace: no `generateName`, labels, annotations, finalizers or
  `ownerReferences`. Every key is on an allow-list, so a field a kagent upgrade adds is refused until it
  is named in the policy. UPDATE is refused; DELETE is allowed only for `dd-run-` names, so the creator
  cannot remove a release Agent.
  With `build.enabled` on, the policy also admits the shape of a [build agent](build-agent.md). For the
  template of an agent with `harness: build`, `harnessRef.name` must be `drydock-build`, a Harness with a
  shell, `egressPolicyRefs` must be exactly `[{name: drydock-build}]`, and the one repository must be a
  public `github.com` one: no `credentialRef` and no snapshot. Every other template keeps the shape above,
  without `egressPolicyRefs`. `TestBuildAdmission` checks the text of these rules in the rendered policy.
- **`drydock-per-request-names-reserved`** refuses CREATE and UPDATE of an Agent whose name starts with
  `dd-run-` from any other identity, the cluster administrator included. It checks the object's final
  name, so a `generateName: dd-run-` request is refused too. DELETE stays open for operator
  cleanup and the namespace controller. One UPDATE stays open to every identity: removing finalizers from
  an Agent that is already being deleted, with `spec` and every other metadata key unchanged (only
  `managedFields` and `resourceVersion` may differ) and no finalizer added. A foreground or orphan delete
  adds a finalizer that the garbage collector removes with such an UPDATE, so without the exception the
  Agent would stay Terminating and keep its quota slot. The creator's own policy still refuses every
  UPDATE: the creator never needs one, because the garbage collector, not the creator, removes that
  finalizer. The values schema refuses an `agents` key or an `orchestration.allowedAgents` entry with
  that prefix.
- **`drydock-kagent-controller-no-config-writes`** refuses CREATE, UPDATE and DELETE of the main resource
  of every `api.kagent.dev` kind (`resources: ["*"]`) by `system:serviceaccount:kagent:kagent-controller`
  and by `system:serviceaccount:kagent:kagent-tools`. kagent's management API writes with the controller's
  own identity, so without this rule anyone who reached that API could create an Agent of any shape. The
  kagent-tools server is disabled (see the "kagent tool server" row above), so its ServiceAccount does not
  exist; its name stays in the rule as a tripwire, because the chart (0.3.2, installed with kagent 1.1.1)
  binds that ServiceAccount to a cluster-admin ClusterRole if someone re-enables the server. It never
  needs to write these kinds, so it has no exception. A kind a kagent upgrade adds is refused to both
  until it is named in the policy. `*` matches
  no subresource, so the reconciler's `/status` writes pass. The kagent 1.1.1 kinds have no other
  subresource, so a finalizer write is an UPDATE of the main resource and is matched. That is why the one
  exception exists, for the controller only: a SandboxTemplate UPDATE that leaves `spec` and every
  metadata key but `finalizers` (and `managedFields` and `resourceVersion`) unchanged, which is how the
  reconciler adds and removes its preparation finalizer. A kagent upgrade that adds a finalizer to
  another kind is refused until it is named in the policy; `TestKagentControllerCannotWriteConfig`
  watches for that (see below). Not covered: the controller's own role can still write Secrets and
  ConfigMaps in `kagent`.
- **`drydock-agents`**, a `ResourceQuota` in `kagent`, bounds the number of Agent objects there at the
  release's agents, plus 4 (one for the subscription probe, three for Agents an operator or the e2e suite
  applies), plus `orchestration.maxRuns` for per-request Agents (20 by default), because each Agent books a
  golden actor while it prepares. It bounds the object count, not concurrency: the worker runs about 10 actors
  at once on kind (see [Worker and actor sizing](#worker-and-actor-sizing)), so not all per-request Agents can
  run at once. An Agent whose commit does not exist retries its golden build without end; the filter's sweep
  bounds that (by default it removes an Agent that has never been Ready after 6 minutes,
  `orchestration.runStartMinutes` and one more), not the quota. The quota is one shared count, and no part of it
  is reserved: per-request Agents can fill the 4 spare slots too, until the sweep trims them to fifteen by
  default (three quarters of `orchestration.maxRuns`).
  That Kubernetes enforces an object-count quota is its own behaviour and is not tested again here.

The e2e tests `TestPerRequestCreatorRBAC`, `TestPerRequestAgentAdmission`,
`TestPerRequestPrefixIsReserved`, `TestPerRequestAgentFinalizerRemoval`,
`TestKagentControllerCannotWriteConfig`, `TestKagentControllerFinalizerException` and `TestAgentQuota` check these on the cluster, each refusal as
a server-side dry run. `TestPerRequestAgentFinalizerRemoval` deletes real Agents with foreground and
orphan propagation and requires them to disappear, and holds one Agent in Terminating (a ConfigMap that
blocks its owner's deletion; the sequence runs again if the garbage collector lost the race) to show that
only a finalizer-only update is admitted, an ownerReference included among the refusals.
`TestKagentControllerFinalizerException` creates a SandboxTemplate and shows that a finalizer-only update by
the controller's identity is admitted and a label patch is refused.
`TestKagentControllerCannotWriteConfig` reads the API server's
`apiserver_validating_admission_policy_check_total` (deny series of the controller rule). That counter
rises only on a refusal or an evaluation error, never on an allowed request, and has no series before the
first refusal, so the test treats a missing series as zero before its refusals and fails if it is missing
after them. It requires each deliberate refusal to add one count (two for a patch or delete, which the API
server may retry), then requires the counter not to move over a 30-second window in which the test sends
nothing, and requires that the controller's log, from its start (and the previous container's, if it
restarted), never names the rule. It does not compare the counter with its value since the cluster
started: that also holds earlier runs on a long-lived cluster and retries. So a kagent upgrade whose
controller starts writing a main resource during the test's window fails the suite instead of breaking
quietly; a refusal before the test started is caught by the log only while the log still holds it.

### Per-request runs through the filter

A caller asks for one over MCP: `prepare_invoke`, `invoke_agent` and `find_invocation` take an optional
`workspace` of `url` and `commit` (see [`orchestrator.md`](orchestrator.md#run-an-agent-on-one-repository-workspace)
for the flow and the errors). The filter does the rest.

- **Which agents.** The allowed agents that set `workspace: true` under `agents`. The chart gives the
  filter their names in `DRYDOCK_WORKSPACE_AGENTS`, a JSON list. It also gives it
  `DRYDOCK_AGENT_DEFINITIONS`, a JSON object of each allowed and declared agent to its drydock model name
  and provider type, and nothing else (no region, model ID, base URL or Secret name). Each variable is left
  out when it would be empty. The harness is the constant `kagent-default`, or the constant `drydock-build`
  for an agent with `harness: build`, whose names the filter gets in `DRYDOCK_BUILD_AGENTS`. The host is the
  constant `github.com`, or, for a snapshot of a folder, the constant name of drydock's own store. None is a
  value. A build agent takes a public `github.com` repository only, and the filter refuses it a run without
  one (`TestBuildAgentRefusals`).
- **A folder.** `POST /snapshots` on the gateway takes one upload from `drydock-snapshot`. The filter
  authenticates it as it does `/mcp` and relays it to the store under the caller's principal fingerprint, so
  the URL names who uploaded it. A run takes a snapshot URL only from that caller, and only while the store
  says it holds it; no call goes to GitHub. The store checks that the upload is one commit with no parent,
  holds exactly that commit's files and is within `orchestration.maxRepositoryMiB`. It removes it
  `orchestration.snapshotKeepMinutes` (60 by default) after the last upload. See
  [`local-folders.md`](local-folders.md).
- **The name and the spec.** `dd-run-` and the first 20 hex of a SHA-256 over the caller's principal
  fingerprint (gateway origin, username and UID), the AgentTemplate (`<agent>`, or `<agent>.<level>` for a
  chosen reasoning effort), the harness, the URL and the commit. The filter derives it, so it keeps no state, a retried create is a no-op, and only the caller who would
  derive the same name can reach the Agent. The filter creates the Agent only in `kagent`, with exactly
  the three spec fields the policy allows (four for a build agent, `egressPolicyRefs` being the fourth) and no
  label or annotation. It reuses an existing Agent only when
  its spec is exactly that shape for these inputs, and otherwise answers `internal` and sends nothing.
- **Create, wait, send.** The filter reads the Agent. When it is absent, the filter asks GitHub whether the
  commit is served and how large it is (not for a listed private repository; for a snapshot it asks the store
  instead), runs the admission dry run above and creates it. It polls until the Agent's `Ready`
  condition is true, for about 25 seconds at most, and then sends the message through the controller with
  the caller's own bearer, as for any agent. A create that races another gets a 409 and continues as an
  existing Agent. The filter holds no lock; Kubernetes is the lock. An Agent that has never been Ready
  (not Ready, and `status.latestSuccessfulRevision` empty; kagent sets that field with the first
  `Ready=True` and keeps it) and is 5 minutes old by default (`orchestration.runStartMinutes`) is deleted,
  with its UID as a precondition, when a caller returns, and the call answers `workspace_failed`. An Agent
  that was Ready and lost it answers `workspace_preparing`; only the sweep removes it. No loop runs on the
  request path between calls.
- **The sweep.** One goroutine in the filter lists the `dd-run-` Agents at start-up and once a minute, and
  deletes by three rules read from the object's name, creation time and Ready state and from the count: an
  Agent that has never been Ready and is at least 6 minutes old; any Agent at least 24 hours old; and, while
  more than 15 remain, the oldest ones at least 6 minutes old. These are the defaults: 6 minutes is
  `orchestration.runStartMinutes` and one more, 24 hours is `orchestration.runMaxAgeHours` and 15 is three
  quarters of `orchestration.maxRuns`, rounded down
  ([the keys](deployment.md#limits-of-workspace-runs-and-results)). Nothing younger than 6 minutes (by default), no
  release Agent and no Agent already being deleted is ever chosen. Each delete carries the Agent's UID. The
  sweep holds only the Agent client (get, list, delete): no controller client, no bearer, no create, so it
  cannot send. It keeps no state, so a restart loses nothing, and a list that fails, is too large or does not
  decode deletes nothing. It uses the filter's existing list and delete rights and adds no identity, verb,
  route or policy. The defaults and ranges are in `internal/orchestration/limits.go`, and a test fails if they
  differ from the chart's or if the quota's text moves without the sweep's count.
- **Sessions.** The filter deletes none: sessions belong to the caller's principal. kagent's
  `config.sessions.idleTtl`, 25 hours in `install/values/kagent.yaml`, expires every session (every agent's,
  cluster-wide) 25 hours after its last task event and never one with an unfinished task. It is an hour
  longer than a receipt's 24 hours because kagent keeps its record that a message ID ran in the session.
  Deleting an Agent does not stop a turn in flight or remove its sessions.
- **The Kubernetes client.** Plain `net/http` against the API server, with the filter's ServiceAccount
  token re-read on every call and the mounted CA. It does five things (get, list, create, a dry-run create and
  delete of one Agent) and refuses any name that does not match `^dd-run-[0-9a-f]{20}$` before it builds a
  URL, so a bug in a caller cannot reach a release Agent.
- **MCP only.** The HTTPRoute lists the allowed agents' exact A2A paths, and no path for a `dd-run-`
  name. The filter also refuses that name in A2A. It sends to a per-request Agent only for an MCP tool call
  that derived the name.
- **Reading a run's sessions** needs nothing more, and keeps working after the Agent is removed, until the
  session expires. Continuing such a session first checks that the Agent exists and otherwise answers
  `workspace_gone`. The Agent's spec and name must also still be exactly what the gateway wrote for this caller
  (`internal` otherwise), and the gateway must still offer the run's agent, on the
  harness that the run has (`permission_denied`).
- **The commit check** is one of the filter's three kinds of call out of the cluster: an anonymous Git fetch request to
  `github.com` for one commit, 5 seconds, no redirect, no proxy, no credential. It fails open. See
  [`orchestrator.md`](orchestrator.md#what-commit_check-means).
- **Resolving a `ref`** is another: `prepare_invoke` with a `ref` makes one anonymous Git `ls-refs` request to
  the same `github.com` origin, with the same client and bounds (5 seconds, no redirect, no proxy, no
  credential, the reply read to 64 KiB). It fails closed (`workspace_unresolved`). See
  [`orchestrator.md`](orchestrator.md#what-ref-means).
- **The size check** is the third: an anonymous request to `api.github.com` for the list of the commit's
  files, with the same client rules (10 seconds, the reply read to 32 MiB as a stream). The repository's
  `.gitattributes` files can make a checkout larger than the list says (`ident` about 12 times,
  `working-tree-encoding` 4 times), so when 48 times the sum is over the limit it also reads them from
  `raw.githubusercontent.com`, at most 16 requests within the same 10 seconds, takes only the listed blobs, and
  multiplies the sum by what they name. A check so costs one of the API's requests, whatever the repository
  holds. `prepare_invoke` asks before the receipt, and `invoke_agent` before it creates the Agent;
  `invoke_agent` asks nothing when the Agent exists. A repository over the limit is `workspace_too_large` and
  an incomplete or unusable answer `workspace_size_unknown`. Only the request limit (60 an hour for an
  address), met on the list, lets a run go on unchecked, and not for a commit whose list was cut short or of
  which a file could not be read before. Complete answers, and such commits, are kept in memory, for up to 256
  commits in all. See
  [`orchestrator.md`](orchestrator.md#the-size-limit).
- **A listed private repository** gets none of these three calls: the commit is not checked, the size is not
  compared with the limit, and a `ref` is refused. The filter gets the list as `DRYDOCK_PRIVATE_REPOSITORIES`,
  a JSON object of repository URL to Secret name, and does not start on a malformed one. It adds a
  `credentialRef` to the thin Agent. kagent gives that credential only to the preparation of the Agent, and
  the Substrate egress gateway puts it on the requests to `github.com`. A call that continues a session of a
  run on a repository whose entry was removed or names another Secret answers `permission_denied` and sends
  nothing. See [`private-repos.md`](private-repos.md).
- **Routing.** When the caller names no agent and the filter has a decision model, `prepare_invoke` asks it
  to choose among the agents that take the request (a build agent only with a public `github.com` repository) and
  picks only at confidence 0.7 or more by default (`orchestration.routingConfidence`). Otherwise it
  answers `routing_undecided`: no agent gets the message, but it was sent to the decision model. See
  [`orchestrator.md`](orchestrator.md#let-the-gateway-choose-the-agent-routing-in-prepare_invoke).

## The drydock chart

All of drydock's own Kubernetes objects come from `charts/drydock`. Nothing under `install/` or
`profiles/` is applied with `kubectl` any more. kagent, Agent Substrate, agentgateway and the Gateway
API CRDs are still installed by their own scripts before the chart.

- **Release.** Name `drydock`, namespace `drydock-inference`. The chart templates no Namespace.
  `hack/profile.sh` creates it first, and also creates the Secret of each live backend the selection
  names (`anthropic-api-key`, `openrouter-api-key`). Objects in `kagent` name that namespace
  literally.
- **Install.** `make profile` runs
  `helm upgrade --install drydock charts/drydock --namespace drydock-inference --server-side=true
  --force-conflicts --reset-values -f <carry> -f charts/drydock/profiles/<name>.yaml`. `<carry>` is a
  private file that holds only `orchestration` (without `decisionModel` and `privateRepositories`) and
  `subscription`, read from the
  previous release's values: they belong to `make orchestration` and `make subscription-image`. It passes
  one `-f` for each name in the selection, in the order below. It adds a last `-f` for each deployment
  file, under every selection, when `DRYDOCK_VALUES` is set (under `bedrock` it has a default path). It
  prints the files it applies, or `no deployment file (DRYDOCK_VALUES is not set)`. After the key presence
  check (which never prompts), the CRD check and the read of the carry, and before any keyring read or
  change, it asks Helm for an offline dry run of the same files, so a file the schema or a template
  refuses ends the run with exit 1 and "nothing was changed". The release then holds the chart defaults, the profile files
  and the deployment files of this run, and the carry, and nothing else: a persona or a setting added by a
  hand-run `helm upgrade` is gone unless a deployment file holds it. The carry copies all of
  `orchestration` (without `decisionModel` and `privateRepositories`) and all of `subscription` from the release,
  so any other key that a
  deployment file once wrote under either stays when the file drops it: the value is kept until something
  overwrites it, and a file's value for the same key does overwrite it. The script logs what left the release
  since the last apply (one line for models, one for agents, only when something left), and `helm rollback drydock <revision> -n drydock-inference` restores the previous
  one. Right after the upgrade it fails (exit 1) if a model object in the namespace is one the values do
  not declare, naming the `kubectl delete` command. Then it waits for
  the rollouts and for Gateway `inference-gateway` to report `Programmed=True` at its current
  generation. It refuses a data-plane Service that is not `ClusterIP` or that sets `externalIPs`.
  Last, it waits for the model conditions and, when the run declares the agent `sample`, for
  `agent/sample`. `--force-conflicts` makes the
  chart the source of truth, so a re-run reverts out-of-band edits. `--reset-values` makes the run the
  source of truth for the values too. The script reports a missing CRD by name
  before Helm runs. It awaits `mock-llm` only when a model is served by the mock (`mock`, and
  `openrouter` alone).

  The files go in one rule: the profile files of the selection, then the deployment files in the order
  written. Helm layers `-f` files left to right, and the later file wins, so your files override the
  chart defaults and the profiles. The profile files hold disjoint keys (a provider and its Secret, and
  for a Claude backend the three Claude names), so their order does not matter, and a chart test renders
  both orders to the same release. Script tests pin the exact arguments.
- **Values.** They mirror the planned `drydock.yaml`, and `values.schema.json` is closed
  (`additionalProperties: false` throughout).

  | `drydock.yaml` (planned) | Chart value | Rendered |
  |---|---|---|
  | `providers.<n>.type` | `providers.<n>.type` (`mock`, `anthropic`, `bedrock`, `openrouter`, `selfhosted`) | the `AgentgatewayModel` body; `mock` also deploys `mock-llm` when a model uses it |
  | `providers.<n>.credentials` | `providers.<n>.secretRef.name` | the Secret the gateway reads; the caller creates it |
  | `models.<n>.provider` | `models.<n>.provider` (`models.<n>: null` removes the model) | `AgentgatewayModel` and `ModelConfig` `<n>` |
  | none | `models.<n>.api` (optional, `chat` or `decisions`; `decisions` needs a `mock` or `openrouter` provider) | with `decisions`, the Custom `AgentgatewayModel` on the `decisions` listener and no `ModelConfig`. The listener renders only then |
  | none | `models.<n>.maxOutputTokens` (optional: 1024 to 128000, or `null`; chat models only). Shipped: 32000 on the three Claude names | `spec.openAI.maxTokens` of each `ModelConfig` of the model. Unset and `null` render nothing |
  | none | `models.<n>.reasoningEffort` (optional: `none`, `minimal`, `low`, `medium`, `high` or `xhigh`, or `null`; set it on a chat model, because a model with `api: decisions` refuses any value but `null`). Shipped: none on a model. The example sets `high` on `claude-opus-5-6` and `xhigh` on four OpenRouter models, per [`openrouter.md`](openrouter.md#reasoning-effort). `agents.<n>.models[].reasoningEffort` sets it for one agent and may also be `max` on an OpenRouter model; the shipped persona files do | `spec.openAI.reasoningEffort` of the model's `ModelConfig`, as a quoted string. Unset and `null` render nothing |
  | `providers.<n>.region`, `.modelIds`, `.baseURL` | the same keys. `bedrock` only. All required except `baseURL`, which must be an `https` URL or the in-cluster mock. The private file supplies them | `bedrock.region`, a `model` transformation to the ID for each model, and an optional `baseURL` on the `AgentgatewayModel` |
  | `providers.<n>.hosts`, `.modelIds`, `.baseURL` | the same keys. `openrouter` only. `hosts` and `modelIds` are required. `baseURL` is optional and closed to the in-cluster mock endpoint. `hosts` is 1 to 32 OpenRouter provider slugs or endpoint tags. `modelIds` maps each drydock model name to an OpenRouter slug | the `only` list of the fixed `provider` object, a `model` transformation to the slug for each model, and an optional `baseURL` on the `AgentgatewayModel` |
  | `providers.<n>.baseURL`, `.modelIds`, `.allowPlainHTTP` | the same keys. `selfhosted` only, with an optional `secretRef` ([`selfhosted.md`](selfhosted.md)). `baseURL` and `modelIds` are required. `baseURL` is an `http` or `https` URL that ends in `/v1`; `http` needs `allowPlainHTTP: true`. `modelIds` maps each drydock model name to the server's name | the Custom `AgentgatewayModel` with the `Completions` format on the `http` listener, a `model` transformation to the server's name, and the Secret's key, or the removal of the caller's `Authorization` header |
  | `agents.<n>.harness` | `agents.<n>.harness` (`kagent` or `build`) | `kagent`: `harnessRef` `kagent-default`. `build`: no Agent, only the AgentTemplate, and each run uses `drydock-build` |
  | none | `build.*`: `enabled`, `image`, `memoryMiB`, `cpuMillicores`, `commandMinutes`, `maxPatchKiB`, `egressOrigins` ([`build-agent.md`](build-agent.md#limits)) | with `build.enabled`: Harness and EgressPolicy `drydock-build` in `kagent`, a `ModelConfig` `<model>.build` for each build agent's model, and the wider admission rule |
  | `agents.<n>.models[].use` | `agents.<n>.models[].use` (exactly one) | the AgentTemplate's ModelConfig |
  | none | `agents.<n>.models[].allowedEfforts` (optional) | one AgentTemplate `<agent>.<level>` and one `ModelConfig` `<model>.<level>` for each, and `DRYDOCK_AGENT_EFFORTS` for an admitted agent |
  | `agents.<n>.prompt.file` | `agents.<n>.prompt.text` | the AgentTemplate's `systemPrompt` |
  | `agents.<n>.description` (optional; single-line, 1-256 chars) | `agents.<n>.description` | `AgentTemplate.spec.description` |
  | none | `agents.<n>.outputSchemaJSON` (optional: a non-empty JSON object written as a string, at most 32768 bytes), `agents.<n>.outputSchemaStrict` (optional boolean; needs `outputSchemaJSON`) | `AgentTemplate.spec.outputSchema` and `.outputSchemaStrict` |
  | none | `subscription.enabled`, `subscription.image` | the four subscription objects |
  | none | `orchestration.enabled`, `.hostname`, `.publicPort`, `.tlsSecretRef`, `.filterImage`, `.allowedSubjects`, `.allowedAgents` | private orchestration Gateway and filter |
  | none | `orchestration.maxRepositoryMiB` (integer, 1 to 102400; 250 by default) | the filter's `DRYDOCK_MAX_REPOSITORY_MIB` |
  | none | `orchestration.privateRepositories` (optional map of `<owner>/<repo>` to `{secretName}`, at most 32; `{}` by default; with an entry, `allowedSubjects` holds one subject) | the filter's `DRYDOCK_PRIVATE_REPOSITORIES` and the per-request policy's `privateRepos` variable |
  | none | `orchestration.maxRuns` (integer, 4 to 200; 20 by default) | the Agent quota and the filter's `DRYDOCK_MAX_RUNS` |
  | none | `orchestration.runStartMinutes` (integer, 1 to 30; 5 by default) | the filter's `DRYDOCK_RUN_START_MINUTES` |
  | none | `orchestration.runMaxAgeHours` (integer, 1 to 24; 24 by default) | the filter's `DRYDOCK_RUN_MAX_AGE_HOURS` |
  | none | `orchestration.routingConfidence` (number, 0.1 to 1; 0.7 by default) | the filter's `DRYDOCK_ROUTING_CONFIDENCE` |
  | none | `orchestration.resultPageKiB` (integer, 32 to 1024; 128 by default) | the filter's `DRYDOCK_RESULT_PAGE_KIB` |
  | none | `orchestration.listRuns` (integer, 1 to 50; 20 by default) | the filter's `DRYDOCK_LIST_RUNS` |
  | none | `orchestration.maxCalls` (integer, 4 to 400; 48 by default) | the filter's `DRYDOCK_MAX_CALLS` |
  | none | `orchestration.filter.memoryLimitMiB`, `.memoryRequestMiB`, `.cpuRequestMillicores`, `.replicas` ([ranges](deployment.md#calls-at-once-memory-and-replicas)) | the resources, `GOMEMLIMIT` and replicas of the filter's Deployment |
  | none | `orchestration.dns.timeoutSeconds` (integer, 1 to 3; 1 by default), `.attempts` (integer, 2 to 5; 3 by default) | the resolver options `timeout` and `attempts` of the filter's pod |
  | none | `gateways.inference.memoryLimitMiB`, `gateways.orchestration.memoryLimitMiB` (integer, 128 to 16384; 1024 by default), `gateways.inference.ephemeralStorageLimitMiB`, `gateways.orchestration.ephemeralStorageLimitMiB` (integer, 64 to 4096; 256 by default) | `spec.resources` of the `AgentgatewayParameters` `inference-gateway` and `orchestration` |
  | none | every key of `agents`, and `orchestration.allowedAgents` (optional; adds names that `agents` does not declare) | the agents that callers can reach: the HTTPRoute and the filter's `DRYDOCK_ALLOWED_AGENTS` |
  | none | `agents.<n>`, while `orchestration.enabled` is on | the filter's `DRYDOCK_AGENT_DEFINITIONS`: each agent's first model name and that model's provider type |
  | none | `agents.<n>.workspace` (optional boolean; missing is `false`) | the templates on the per-request admission list and the filter's `DRYDOCK_WORKSPACE_AGENTS` |
  | none | `orchestration.decisionModel` (optional, a model with `api: decisions`, or `null`) | the filter's `DRYDOCK_DECISIONS_MODEL`, `DRYDOCK_DECISIONS_URL` and `DRYDOCK_AGENT_DESCRIPTIONS`, and the NetworkPolicy rule for 8081 |
  | none | `inference.timeouts.request`, `.responseIdle`, `inference.retry.attempts`, `.backoff` (at most 60 s), `.codes` (all optional; `inference=null` is off) | the one `AgentgatewayPolicy` `inference-gateway`; nothing by default. See [`resilience.md`](resilience.md) |

- **Always on.** The orchestrator ServiceAccount and Role and five NetworkPolicies render in every
  case. There is no toggle, and the schema rejects one. `kagent-controller-base` is not one of the
  five: it is outside the chart, and `make install` applies it.
- **No credentials.** The chart has no Secret template, no `lookup` and no value that can hold a
  credential, so the Helm release record holds none either.
- **Drift.** `make drift` still audits only third-party install plans. The chart's equivalent is the
  golden files in `charts/testdata/golden`, which `make test` checks. For a live diff, which is not a
  gate, run
  `helm template drydock charts/drydock -n drydock-inference -f charts/drydock/profiles/mock.yaml |
  kubectl diff --server-side -f -`.
- **Rollback.** `helm rollback drydock <revision> -n drydock-inference` re-applies a stored
  revision. No test exercises it.
- **Uninstall.** `helm uninstall drydock` removes the chart's `kagent-controller` NetworkPolicy, and
  with it the callers it admits, while kagent keeps running in `trusted-proxy` mode.
  `kagent-controller-base` stays, so no pod reaches the controller until `make profile` reinstalls
  the chart. It also removes the rules for the database and for agentgateway's controller, which opens
  both ports again, and the admission policies.
- **Cluster without the base policy.** Run `make install` again on the existing cluster: it applies
  the policy and reruns the kagent installer. `kubectl -n kagent get networkpolicy` then lists
  `kagent-controller-base`.
- **Existing M1 cluster.** drydock does not support it in place. Recreate it with
  `make down && make up`. drydock deliberately does not offer adoption with `--take-ownership`.
  Recreating destroys the Secrets `kagent/claude-oauth-token`, `drydock-inference/anthropic-api-key`,
  `drydock-inference/openrouter-api-key` and `drydock-inference/bedrock-credentials`, and the repository
  token Secrets that `orchestration.privateRepositories` names.
  Then re-create what you used:
  - Subscription users re-create the token with the silent command in step 3 of
    `docs/subscription.md` (`IFS= read -rs T && printf
    '%s' "$T" | kubectl -n kagent create secret generic claude-oauth-token --from-file=token=/dev/stdin;
    unset T`, with the repo's `.kube/config` and `.bin/kubectl`). Then they run
    `make subscription-image`.
  - anthropic users run `make profile INFERENCE_PROFILE=anthropic` with `ANTHROPIC_API_KEY` in the
    keyring (`hack/secret.sh set ANTHROPIC_API_KEY`).
  - openrouter users run `make profile INFERENCE_PROFILE=openrouter` with `OPENROUTER_API_KEY` in
    the keyring (`hack/secret.sh set OPENROUTER_API_KEY`).
  - bedrock users run `make profile INFERENCE_PROFILE=bedrock`, which assumes the role again.
  - Users of `anthropic,openrouter` run that selection again with both keys stored.
  - Users of a private repository store its token again with step 2 of
    [`private-repos.md`](private-repos.md#set-up).
- **Subscription mode.** `make subscription-image` runs `helm upgrade drydock charts/drydock` with
  `subscription.enabled=true` and the pushed, digest-pinned image. The planned M2
  `drydock subscription enable|token|status|disable` commands would replace that script. They
  are not built. See `docs/subscription.md`.

## Private orchestration for kind

The opt-in Gateway and its data-plane Service are both named `orchestration` and live in `kagent`.
`AgentgatewayParameters` sets the Service type to ClusterIP, pins the proxy image by digest with pull
policy `IfNotPresent`, and sets security contexts that meet the PSA `restricted` level. The Gateway's
one listener terminates TLS on 443. It uses the exact `orchestration.hostname` and the existing
Secret in `kagent` that `orchestration.tlsSecretRef` names. Agent cards advertise this hostname and
`orchestration.publicPort` (443 by default). When a private tunnel maps the HTTPS port to the
listener, set the advertised port to the port clients use. Private CI and the local gateway that
`make up` installs (`hack/local-gateway.sh`) use `localhost` and port 18443. Install the filter
image that `orchestration.filterImage` names before you expose the route. Set
`orchestration.allowedSubjects` to full `system:serviceaccount:<namespace>:<name>` identities.

Every agent declared under `agents` is callable, so the operator's approval of an agent is the act of putting
its file in `DRYDOCK_VALUES`. `orchestration.allowedAgents` is optional and only adds names in `kagent` that
the values do not declare. The two together name 1 to 31 agents. On kind, `make orchestration` writes its
default list, the two Agents that the end-to-end tests apply by hand, only when the release holds none, and
leaves a list it finds (it logs `the release already holds an allowedAgents list; leaving it as it is`).

The HTTPRoute sends three kinds of request to the ClusterIP Service `orchestration-filter:8080`: MCP
GETs and POSTs at `/mcp`, A2A POSTs at `/agents/kagent/<agent>`, and A2A card GETs. When the snapshot store
is installed it also sends a fourth, a POST at exactly `/snapshots`. The filter itself
checks the bearer, its `kagent-invocation` audience and its exact subject with TokenReview. It
forwards permitted protocol operations with the original caller bearer, so kagent applies session
ownership to both protocols. An authenticated MCP GET returns HTTP 405, which signals that the
endpoint uses POST for MCP. The NetworkPolicies allow ingress to the filter from the orchestration
Gateway pods. Only the filter can reach the controller on behalf of orchestration clients. Substrate
actor callbacks and the controller's existing internal peers keep using their cluster paths.
Subscription inference uses the Substrate egress gateway to reach the provider.

agentgateway sets `X-Drydock-Edge: agentgateway` on routed responses. Private acceptance runs send
synthetic `X-Drydock-Acceptance-ID` values in HTTPS requests and correlate them with JSON access
logs on the Gateway. The logs include the recognized path. They accept the correlation value only in
the format `drydock-acceptance-<32 lowercase hex digits>`. The correlation fields exclude query
strings, credentials and request bodies. Enterprise ingress requires a verified issuer, audience,
tenant admission policy and deployment-specific TLS.

## Swap points

| Swap | How | What stays |
|---|---|---|
| Cluster | add `infra/<cloud>` with the same three outputs and point `make cluster` at it | scripts, profiles, agents |
| Inference profile | Run `INFERENCE_PROFILE=<name> make profile` with a new values overlay `charts/drydock/profiles/<name>.yaml` that declares a provider and points the three models at it. A new provider type also needs a template branch and a schema enum entry. `bedrock` is such a profile. `openrouter` is one that declares the provider only, and takes its models, hosts and levels from a deployment file | ModelConfigs, agents, the gateway URL |
| Bedrock upstream | the provider's private `region` and `modelIds` (the private file); a model name moves between `anthropic` and `bedrock` by changing its provider | ModelConfigs, agents, the gateway URL |
| OpenRouter upstream | the provider's `hosts` and `modelIds` (OpenRouter slugs), in a deployment file named by `DRYDOCK_VALUES` (start from `examples/openrouter-deployment.yaml`, see [`deployment.md`](deployment.md)) | ModelConfigs, agents, the gateway URL, the fixed routing object |
| Decision model | a model with `api: decisions` and a `mock` or `openrouter` provider, named by `orchestration.decisionModel`; `jev-1-14` is the choice of `charts/drydock/profiles/mock.yaml` and of the example deployment file | the decisions listener and its NetworkPolicy rule, the filter's two environment variables, ModelConfigs, agents |
| Secrets provider | a sibling of `profiles/secrets/k8s/put-secret.sh` taking the same four arguments (namespace, name, key, env var) | chart templates, `hack/profile.sh` |

## Known gaps, stated plainly

The [threat model](threat-model.md) is the list of what drydock claims, the test behind each claim and the
limits. This section does not repeat it. It holds the gaps that are not on that page, and the mechanism behind
some that are.

- The sandbox of an agent on the `kagent-default` harness may reach the inference gateway, so such an agent
  can call any model the gateway serves, not only its own. That harness has no shell, and no tool it holds can
  make that request. The opt-in subscription agent, on the Claude Code harness, keeps its own tools, shell
  included. Its list of allowed destinations holds the controller and `https://api.anthropic.com`, and not the
  inference gateway. That is read in kagent's code and not tested. A [build agent](build-agent.md) has a shell
  and may reach the inference gateway, so a program in its sandbox can call every chat model served there.
- The file tools of the `kagent-default` harness accept any path in the sandbox, not only the workspace,
  and follow a link out of it. kagent 1.1.1 has no switch for `write_file` or `edit_file`, for one agent or
  for all, so telling an agent not to write is an instruction to a model and not a control
  (a comment on [kagent issue 4057](https://github.com/kagent-dev/kagent/issues/4057) asks for one). What contains
  this is each session's own sandbox: see R4 and A1 in the threat model for what is tested. For the node's
  disk, see the bullet below on disk quota.
- The orchestration filter makes three kinds of anonymous call, to `github.com`, `api.github.com` and
  `raw.githubusercontent.com`, the only calls it makes out of the cluster. The commit check of a workspace run
  carries the owner, the repository name and the commit, and fails open, so for a `commit` request GitHub's
  reachability from the filter is not a control. The resolution of a `ref` in `prepare_invoke` (one Git
  protocol v2 `ls-refs` request, once) carries the owner, the repository name and the ref name, and fails
  closed (`workspace_unresolved`), so GitHub's reachability decides whether a `ref` request can succeed. The
  size check carries the owner, the repository name and the commit, and the paths of the `.gitattributes` files
  it reads, and fails closed (`workspace_size_unknown`) except at the request limit on the list, so a new run
  also depends on `api.github.com`, and on `raw.githubusercontent.com` where such a file is read. Cloning that
  repository is one more dependency on `github.com`, and it is the preparing worker's. For a listed private
  repository the filter makes none of these calls.
- Cleanup of per-request Agents and their sessions is built (see "Per-request runs through the filter"),
  with these gaps. A token holder who scripts creates can refill the quota as fast as the sweep drains it,
  and others wait meanwhile; a cap for each caller waits for per-caller identity, and until every client has
  its own identity they share these Agents and each other's sessions. Under pressure the sweep can end an
  older run's conversation early (`workspace_gone`; the results stay readable). The sweep runs only while
  the filter does, so turning orchestration off leaves the `dd-run-` Agents until an operator deletes them
  ([`orchestrator.md`](orchestrator.md#cleanup)). The session lifetime is cluster-wide. kagent's own
  rows for a deleted Agent's sessions go only when kagent expires them.
- Uploaded folders ([`local-folders.md`](local-folders.md#where-the-files-are-afterwards)): the store's
  write port has no credential and trusts the fingerprint in the path, so only the NetworkPolicy keeps other
  pods out. While a run is prepared, its preparation can reach the whole store and could fetch a snapshot
  whose full URL it knew. A run whose agent definition changes after its snapshot expired cannot be prepared
  again. The store's image and DNS line are set up by `make orchestration` on kind only.
- A listed private repository ([`private-repos.md`](private-repos.md#limits-and-risks)): its code goes to the
  model provider. A per-request Agent lives up to 24 hours and a session expires 25 hours after its last
  activity, so the results of a session continued late stay about 49 hours, and a session with an unfinished
  task does not expire. Nothing checks the commit or size before the clone, every caller of the one admitted
  identity can run on it, and the egress gateway's log records its owner and name. Removing its entry, revoking
  its token or deleting its Secret does not take back code that was copied
  ([Rotate or revoke](private-repos.md#rotate-or-revoke)).
- On a Bedrock model that goes to Converse, an agent task can end as completed with half a reply and no error,
  because agentgateway drops an error that AWS sends in the middle of the stream
  ([`bedrock.md`](bedrock.md#errors)). An end-to-end test pins this, so an upgrade that fixes it shows.
- The NetworkPolicies are ingress-only, so nothing limits where the inference gateway pod or the
  orchestration filter pod can connect. A compromised gateway could send the Anthropic key, the OpenRouter key or the AWS session
  credentials anywhere. Under a selection with two backends, it holds two of them at once. A
  NetworkPolicy cannot name a DNS host, and the chart forbids `ipBlock` and `0.0.0.0/0`, so the
  chart adds no egress policy to these two. (The snapshot store's policy allows it no egress at all.) The AWS credentials are short-lived and, by the documented policy,
  scoped to named models. A compromised filter could send out the short-lived bearer of each call it
  serves and use its own ServiceAccount, which can create and delete Agents in `kagent` and create
  TokenReviews. It holds no provider key and no repository token. Two of its destinations,
  `api.github.com` and the Kubernetes API server, can only be named by address.
- Controller authentication is `trusted-proxy`, which does not verify JWT signatures. The boundary is the
  NetworkPolicy plus operator-only Kubernetes RBAC
  ([the rights that go around it](threat-model.md#who-can-reach-the-controller)). A Kubernetes operator with
  `pods/portforward` can reach the raw controller through the pod runtime and bypass NetworkPolicy. A token
  adds attribution only. Authorization inside the controller is still the upstream no-op, so any caller that
  gets in is an administrator. The kagent UI is not installed, and the stock kagent CLI cannot send a bearer
  token, so it cannot authenticate. See [Controller authentication](#controller-authentication).
- No quota limits how much of the node's disk a sandbox uses. kagent checks a repository out under `/data` with a
  time limit of three minutes and no size limit, and Substrate limits an actor's CPU and memory only. `/tmp` is
  memory and stops at 192 MiB. What one run took on the node, and what the filter's size limit does not count,
  are in the [threat model](threat-model.md#what-drydock-does-not-defend-against).
- metrics-server runs with `--kubelet-insecure-tls`, so it does not verify the kubelet's certificate. It
  sends its ServiceAccount token to whatever answers at the node's address on port 10250. On
  single-node kind that is the node container. To answer there, an attacker must be in the node's network
  namespace or have root on the node, which already exposes every ServiceAccount token on that node.
  The metrics-server ServiceAccount can read `nodes/metrics`, get, list and watch pods and nodes, create
  TokenReviews and SubjectAccessReviews, and read the `extension-apiserver-authentication` ConfigMap.
  Upstream also creates its APIService with `insecureSkipTLSVerify: true`, so the API server does not verify
  metrics-server's serving certificate either. That is upstream's default and fine for local kind. This
  setting is for kind only. Separately, upstream's
  `system:aggregated-metrics-reader` ClusterRole aggregates into `view`, `edit` and `admin`, so any
  identity bound to one of those can read pod and node metrics. The gateway caller
  `kagent/drydock-orchestrator` has no such Role, and the e2e suite checks that.
- M1 does not change other kagent and Substrate defaults. For the database, the object store and the worker
  pods, see N3 and A4 in the threat model. The installer's certificate authorities expire after a year with
  no renewal.
- The upstream APIs (`api.kagent.dev/v1alpha3`, `agentgateway.dev/v1alpha1`) are alpha. Everything
  is pinned, and `make drift` and the e2e suite catch a bump.
