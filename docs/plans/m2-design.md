# M2 design and plan

Status: design reviewed against upstream source; Hunter's decisions are recorded in section 15;
the controller-auth fix (section 11) is merged (PR #2), and opt-in Claude subscription mode
(section 6.5) shipped in PR #3. Written 2026-12-05 by the architect. The rest is not built yet. drydock's own resources are installed by the Helm chart `charts/drydock`
(`docs/plans/helm-chart.md`), a prerequisite delivered before wave 1; this plan was amended for
it on 2026-12-06 (D10, sections 6.3, 11, 12, 13). Amended again on 2026-12-06 for Amazon Bedrock as
a provider and the private values overlay (`docs/plans/bedrock.md`): sections 1, 2, 4 (Q4), 5,
6, 8.5, 11, 12, 13 and 15. Amended a third time the same day: OpenTofu arrives before M3 for one
module, the Bedrock account module of `docs/plans/bedrock.md` (BR6), and NH-B1 to NH-B4 there are
answered (sections 2, 4, 8.5, 11, 12 and 15).

Read with: the playbook (`~/.claude/skills/playbook/SKILL.md`), `AGENTS.md`,
`docs/architecture.md`, `docs/m1.md`. The playbook non-negotiables apply to every package: stage
with `git add`, never commit or push; no AI attribution; no secrets; nothing temporary in the tree.

Decision markers: `Hunter decided` (a stated requirement), `architect decided: <why>`, and
`needs Hunter`: none open here (NH1 to NH11 answered, section 15); one is open in
`docs/plans/bedrock.md` (NH-B5; NH-B1 to NH-B4 are answered).

Source paths are relative to `/private/tmp/claude-501/s/770938704302/scratchpad/up/` (kagent
v1.0.1, substrate v1.0.1 source, agentgateway v1.8.1; drydock installs Substrate 1.0.1 (from PR #5), and the
egress files cited here are identical in both tags). "Live" means read-only `kubectl` against the
running M1 cluster on 2026-12-05. Claim status: **Confirmed** (source read or seen live),
**Refuted**, **Plausible** (not verifiable without building; each has a verification item in
WP12).

## 1. Goal

A user with Docker and one binary runs `drydock up` and gets a sandboxed-agent stack with a
catalog of single-purpose persona agents. A local orchestrator outside the cluster (Claude Code
or Codex CLI on a laptop, or CI) discovers personas and dispatches tasks through an
agent-first CLI (`drydock agents list --json`, `drydock task run --json`). Inference for every
agent goes through one agentgateway endpoint that serves the pilot's providers (Anthropic, Amazon Bedrock and a mock; the schema leaves room
for more), configured in one
declarative `drydock.yaml`. The same binary deploys to an existing conformant cluster. Sandboxed
agents cannot call the control plane as a user and cannot invoke each other. The local profile has
an explicit, enforced resource budget.

The catalog is an agent software factory: eight personas with mixed models and harnesses; the
model for each task chosen by override, policy and budget; usage metered at the gateway; GitHub
access as a GitHub App whose tokens never enter a sandbox. OpenBao, GitHub access and
observability are opt-in; the default install is the mock with no secrets. Hunter decided: the
pilot runs Claude models only.

## 2. Non-goals (M2)

- Agent-to-agent calls from inside a sandbox. Personas are leaves; the orchestrator is outside
  the cluster.
- A reconciling drydock controller, drydock CRDs, or an in-cluster drydock MCP server (Q2, Q4).
  The only drydock workloads in the cluster are the mock and, when GitHub is configured, a
  single-purpose token refresher.
- GitHub tokens minted per request by a Substrate credential-provider plug-in (M3). M2 uses a
  GitHub App with refreshed, downscoped installation tokens held in Kubernetes Secrets
  (section 7.6).
- Subscription logins (Claude Max, ChatGPT Pro) inside the cluster (section 6.5).
- Provider usage reconciliation against provider billing APIs (M3, section 8.5).
- Hard, gateway-enforced spend limits and unforgeable per-actor attribution (M3; they need
  gateway JWT authentication). M2 budgets are enforced at dispatch.
- A production-grade OpenBao (KMS seal, TLS, HA). M2 ships an opt-in single-node OpenBao for
  provider keys only (section 5.3).
- A metrics or tracing stack in the default install. Observability is opt-in (section 5.4).
- Per-persona CPU, memory or sandbox class. kagent 1.0.1 sets actor CPU and memory once for the
  installation (section 6.3).
- OpenTofu modules for cloud infrastructure (M3), an `init` eject mode, Kustomize overlays. One
  OpenTofu module exists before M3: `infra/aws/bedrock/`, which sets up an AWS account for the
  bedrock provider (`docs/plans/bedrock.md` BR6). It is not part of the CLI.
- The codex harness, the OpenAI provider and the `/v1/responses` wire format (Hunter decided a
  Claude-only pilot), and self-hosted providers (NH10). They return after the pilot
  through the same schema (section 6.4). Bedrock is in M2 for Claude models (NH10 as amended,
  `docs/plans/bedrock.md`); ambient AWS identity for the gateway and non-Claude Bedrock models
  are not.
- The controller-auth fix itself. It ships before M2 as its own M1 fix (section 11).
- A second render path. drydock's resources are rendered by the chart `charts/drydock` only
  (D10); third-party charts are not made subcharts.
- Telemetry to the drydock project or any third party, in any milestone.

## 3. Verdict on the proposal

| Element | Verdict | Reason |
|---|---|---|
| Go CLI as the only user entry point; Docker the only prerequisite | agree | Meets requirement 1; Make stays for contributors. |
| CLI downloads pinned kubectl, helm, kind, kagent with checksums | agree | Keeps "every version pinned" without asking users to install tools (D6). |
| Terraform for the local kind cluster | change | Hunter decided: the pinned `kind` binary creates the cluster; no Terraform and no state file on the local path. |
| Agent-first ergonomics: `--json`, no prompts, stable exit codes | agree | The orchestrator is an agent; this is its API (section 8.3). |
| `init` eject mode and `overlays` | reject | Two ways to own the manifests; `render` already gives the GitOps path. |
| Claude Code skill | change | Kept, but as one adapter of two; the surface is the CLI, usable from Claude Code, Codex CLI and Goose alike (section 8.4). |
| `drydock.yaml` as the single declarative input | agree, extended | Adds personas, routing policy, budgets, secrets backend, observability (section 6). |
| `render` to kagent and agentgateway resources | agree, corrected | Through one Helm chart: the CLI maps `drydock.yaml` to chart values and runs `helm` (D10). The provider list comes from the `ModelProvider` enum (`agentgateway_model_types.go:257-277`), not the backend types the proposal cited. |
| Terraform owns infrastructure only | agree | M3, as OpenTofu modules for cloud infrastructure and identity only (Hunter decided). One such module arrives earlier, by Hunter's decision of 2026-12-06: the Bedrock account module (`docs/plans/bedrock.md` BR6), run with `make aws-plan`, `aws-up` and `aws-down`. |
| Codex / OpenAI support | defer | Hunter decided a Claude-only pilot after URL restrictions with Codex. The codex harness, the OpenAI provider and `/v1/responses` return after the pilot; the schema stays provider-extensible (section 6.4). |
| In-cluster controller and CRDs | change | No reconciler and no CRDs in M2: CLI reconcile is enough (Q4). One single-purpose Deployment, the GitHub token refresher, runs only when GitHub is configured. Reconsider a controller in M3 for continuous metering and unattended timeouts. |
| In-cluster drydock MCP server | reject | kagent already serves A2A and MCP on :8083; a second server adds an attack surface and no capability (Q2). |
| Agent-to-agent A2A | reject | Decided by Hunter; also unsupported upstream (Q1). |
| Own agent format | reject | `agents:` is sugar over kagent `AgentTemplate` + `Agent` + `Harness` + `EgressPolicy`; drydock adds only what kagent lacks (section 6.3). |
| NEW: authenticated controller in every profile | add, delivered early | Default `insecure` mode lets a sandboxed agent act as admin on the controller (Q1c). Ships as an M1 fix on `fix/controller-auth` before M2 wave 1 (section 11). |
| NEW: footprint budget, enforced by `doctor` and CI | add | Decided by Hunter (section 10). |
| NEW: harness and model per persona, eight-persona factory catalog | add | Decided by Hunter (section 7). |
| NEW: model selection at dispatch (override > policy > default), token and dollar budgets, independent review | add | Decided by Hunter; evaluated in drydock, not in the gateway. The reviewer's model differs from the author's; its family too once two families are configured (section 8.5). |
| NEW: usage metering at the gateway, `drydock usage` | add | The only meter that covers all three harnesses and that an agent cannot forge (section 8.5). |
| NEW: OpenBao for provider keys | add, opt-in | Default stays env to Kubernetes Secret; OpenBao and External Secrets are enabled by config (section 5.3). |
| NEW: observability profile and `docs/telemetry.md` | add, opt-in | One command; nothing leaves the cluster; content capture off (section 5.4). |
| NEW: GitHub App identity for personas, pushing directly | add, M2 add-on | Decided by Hunter. Downscoped installation tokens refreshed into Secrets and injected at egress, which kagent and Substrate support today; the per-request plug-in is the M3 upgrade (section 7.6). |
| Provider usage reconciliation | add, M3 | Needs organization admin keys; Anthropic's cannot be created by an individual Console account, and Hunter has no Console organization now (section 8.5). |

## 4. Answers from source

### Q1. Agent-to-agent, and whether a sandbox can reach the controller

Hunter's model: agents are leaves and must have no way to call other agents.

**Q1a. kagent 1.0.1 has no supported agent-to-agent path. Confirmed.**

- "Dedicated" subagents (an Agent invoking another Agent over A2A) are deferred: the `agentRef`
  field is commented out (`kagent/go/api/v1alpha3/agenttemplate_types.go:84-85`,
  `kagent/docs/architecture/a2a-subagents.md:36-41`).
- The Go ADK contains a remote A2A tool (`kagent/go/adk/pkg/tools/remote_a2a_tool.go`), but the
  controller's translator never emits `remote_agents`: there is no non-test reference to
  `RemoteAgents` under `kagent/go/core`. It is unreachable from the Kubernetes API.
- The actor policy denies it: an actor may read its own Agent and read, send to, or update its
  own Session only; creating a Session is denied
  (`kagent/go/core/internal/runtimeauth/authorizer.go:24-53`). The docs say so directly: "Cross-agent
  delegation and configurable actor grants are not implemented"
  (`kagent/docs/architecture/a2a-gateway.md:234-247`).
- Actors are not addressable by other actors: the Substrate router admits only mTLS identities in
  `atenetRouter.ingressAllowedSPIFFEIDs`, which the installer sets to the controller alone
  (`kagent/go/core/pkg/install/plan.go:238-248`).

**Q1b. "Sandboxed agents have no route to the kagent controller by default." Refuted.**

Every actor's egress allowlist contains the control-plane origin, because the runtime needs it for
task storage, and an `EgressPolicy` cannot remove it:

- Every harness compiler appends it: `kagent/go/core/internal/translator/kagent/compiler.go:71`,
  `claude/compiler.go:123`, `codex/compiler.go:142`, `byo/compiler.go:78`. Live:
  `runtimeDefaults.controlPlaneUrl: http://kagent-controller.kagent.svc.cluster.local:8083`.
- Policy references "are additive; they cannot restrict inferred model, MCP, artifact, or
  control-plane access" (`kagent/docs/architecture/egress-policies.md:77-78`).

**Q1c. With the default auth mode, that route is an unauthenticated admin API. Confirmed from
source in five links; not reproduced live because it would mutate the cluster (V1 reproduces it).**

1. The egress gateway replaces `Authorization` with the actor JWT only when the request carries
   the header; "a request without it goes out unchanged"
   (`substrate/cmd/atenet/internal/router/egress/credentials.go:76-91`,
   `substrate/api/ateapi/v1/ateapi.proto:821-824`).
2. A request with no actor credential falls through to user authentication
   (`kagent/go/core/internal/runtimeauth/provider.go:30-33`;
   `kagent/docs/architecture/a2a-gateway.md:249-252`).
3. M1 runs `server.auth.mode: insecure` (live ConfigMap `kagent-controller`; chart default,
   `kagent/helm/kagent/values.yaml:158-160`). The insecure authenticator makes any header-less
   caller `admin@kagent.dev` (`kagent/go/core/internal/httpserver/auth/authn.go:24-41`).
4. User authorization is `NoopAuthorizer`, which permits everything
   (`kagent/go/core/pkg/app/app.go:147`). The same listener serves A2A, MCP, and the management
   APIs that write Agents, Secrets and ConfigMaps (`kagent/helm/README.md:25-38`).
5. The default runtime image ships `bash` and `git` on Alpine (`kagent/go/Dockerfile:36`) and the
   built-in bash tool is on (live: `runtimeDefaults.builtinTools.disableBash: false`).

So a prompt-injected agent in M1 can, from inside its sandbox, list and invoke any agent and call
the management API. This contradicts the requirement and is fixed in M2 (section 5.2).

**How it is kept closed.** Set `config.server.auth.mode: trusted-proxy` and
`config.server.auth.serviceAccount.authority`. Then a header-less request is rejected
(`kagent/go/core/internal/httpserver/auth/proxy_authn.go:28-31`), and a request that carries
`Authorization` has it overwritten with the actor JWT at the egress gateway
(`credentials.go:119-124`, `OVERWRITE_IF_EXISTS_OR_ADD`), which lands on the actor policy in Q1a.
`trusted-proxy` does not verify JWT signatures (`proxy_authn.go:39-44, 72-80`), so the controller
must also be unreachable from ordinary pods: a NetworkPolicy admits only the Substrate egress
gateway (and the UI when enabled). Section 5.2.

**Egress model.** Destinations are inferred from model, MCP and telemetry config plus
`EgressPolicy` origins; DNS answers only for allowed names; URLs must be full DNS names
(`kagent/helm/README.md:157-165`). An agent with no `egressPolicyRefs` reaches only its model
origin and the control plane (`egress-policies.md:78-79`).

### Q2. kagent's MCP endpoint, and whether drydock needs its own

**What it exposes. Confirmed.** A stateless Streamable HTTP MCP server at `/mcp` on port 8083
behind the same authenticator as the API (`kagent/docs/architecture/mcp.md:3-5`). 27 tools (live:
`RemoteMCPServer/kagent-api` reports "Discovered 27 MCP tools"): `list_agents`, `list_sessions`,
`invoke_agent` (`kagent/go/core/internal/mcp/server.go:27-28,111-126`); `create_session`,
`get_session`, `list_tasks`, `get_task`, `delete_session`, `rename_session`
(`sessions.go:26-31`); five checkpoint tools (`checkpoints.go:18-22`); thirteen standalone-sandbox
tools (`sandboxes.go:245-372`). It implements the MCP Tasks extension over the same durable A2A
task, so asynchronous invocation and continuation exist (`mcp.md:58-64`).

**Who can use it. Confirmed.** External clients: yes, with the deployment's user authentication.
In-cluster agents: only under the actor policy, which denies invoking other agents (Q1a).

**Does it already provide the orchestration surface? Yes. Confirmed.** Discover, invoke, poll,
continue and cancel are all there, and the same operations exist over A2A JSON-RPC at
`POST /agents/{namespace}/{name}` (`kagent/docs/architecture/a2a-transports.md:7-12, 31-37`).

**What kagent lacks.** User authorization (any authenticated caller may do anything,
`app.go:147`); per-caller agent allow-lists; budgets or timeouts per agent (`AgentSpec` has only
`template`, `harnessRef`, `egressPolicyRefs`, `kagent/go/api/v1alpha3/agent_types.go:47-65`);
validation of task input against a schema.

**Decision.** `architect decided:` drop the drydock MCP server. For one owner dispatching from
outside, the missing pieces are covered by Kubernetes RBAC on who may reach the controller
(section 5.2) and by client-side checks in the drydock CLI (input schema, timeout). The dispatch
surface for the orchestrator is the CLI over A2A, because it works unattended in CI, needs no
long-lived connection, and carries the port-forward, token minting, validation and exit codes in
one place. A local stdio `drydock mcp` shim over the same code is an M3 option for MCP-only
clients; it would still not be an in-cluster server. kagent's extension hook
(`app.Options.MCPExtensions`, `mcp.md:66-75`) applies only to programs that embed kagent as a
library, not to the stock install.

### Q3. Portability

See the matrix in section 9. `kagent install` itself:

- **Works against an existing non-kind cluster as-is: Plausible.** It runs `helm` and `kubectl`
  from PATH against the current kubeconfig context and has no kind-specific step
  (`kagent/go/core/pkg/install/client.go:35-85`, `plan.go:187-226`, `substrate_init.go:79-121`).
  Substrate documents kind and GKE only (`substrate/docs/get-started/overview.md:55`); EKS, AKS
  and k3s are unverified. V12 exercises k3s.
- **What it requires of a cluster. Confirmed.** Cluster-admin (namespaces, CRDs, ClusterRoles, CA
  Secrets). The `PodCertificateRequest`, `ClusterTrustBundle` and projection APIs, which are off
  by default through Kubernetes 1.36 (`substrate/hack/create-kind-cluster.sh:105-113`,
  `substrate/charts/substrate/README.md:5-8`) and served as `certificates.k8s.io/v1` on 1.37
  (live `kubectl api-resources`). A default StorageClass: the bundled PostgreSQL claims 500Mi
  with no class (`bundled_postgres.yaml:49-58`) and RustFS claims 1Gi
  (`substrate/charts/substrate/values.yaml:47-49`). Nodes and namespaces that admit the worker
  and atelet pods (section 9). Cluster DNS domain `cluster.local`: the installer hard-codes
  `spiffe://cluster.local/...` (`plan.go:239`). Pulls from ghcr.io, cr.agentgateway.dev and Docker
  Hub (`postgres:18-alpine`, `kagent/helm/README.md:49`).

### Q4. CLI-only reconcile or in-cluster controller

**Recommendation: CLI-only in M2; no controller before a concrete need appears.**
`architect decided:` reasons below.

- **GitOps.** The targets (`AgentgatewayModel`, `ModelConfig`, `Agent`, `Harness`,
  `EgressPolicy`, `NetworkPolicy`) are plain resources that upstream controllers already
  reconcile. `drydock render` is a pure, deterministic function from `drydock.yaml` to those
  manifests, so a GitOps user commits the rendered output (or runs `render` in CI) and lets Argo
  CD or Flux apply it. A drydock controller would add a second reconciliation layer over the
  same objects.
- **Drift.** Runtime drift of each object is the upstream controllers' job. Drift between
  `drydock.yaml` and the cluster is reported by `drydock plan` (server-side dry-run diff) and
  removed by `drydock apply` (server-side apply plus prune by label).
- **Secrets.** A controller that turns credential references into provider credentials needs
  read access to every referenced Secret or store path, a standing privilege inside the cluster.
  The CLI path writes a Secret from the caller's environment at the moment the caller chooses.
- **Scope and footprint.** A controller is an image to build, publish, sign and upgrade, an RBAC
  surface, and another pod in a budgeted local profile.

**Staged path.** M2: file plus CLI. M3: secrets through an external store (External Secrets or
OpenBao sync), still no controller. M4: a controller only if something needs continuous
in-cluster reconciliation that rendered manifests cannot give (for example status aggregation
across personas, or self-service by several teams).

**If CRDs come later (sketch, not built).** Group `drydock.hmetcalfew.github.io/v1alpha1` (Hunter decided; changeable before the repository is public). Kinds:
`InferenceProvider` (type, region or baseURL, `credentialsRef`), `InferenceModel` (provider ref,
upstream ID), `Persona` (the `agents` entry of section 6). `credentialsRef` is a discriminated
reference and never a value: `{secretRef: {name, key}}`, `{ambient: {}}` for workload identity,
or `{externalRef: {store, path}}` resolved by the secrets layer. `drydock.yaml` uses the same
`apiVersion` and field names so the file could become the CRDs without a rename. One difference
as planned for Bedrock: the provider's own model ID sits on the provider (`modelIds`), not on
the model (`docs/plans/bedrock.md` D2).

### Q5. Unsound, overbuilt or missing

Unsound:

- **Default control-plane auth** (Q1c). Missing from the proposal; fixed in M2.
- **`trusted-proxy` without network isolation.** Unsigned JWTs are accepted
  (`proxy_authn.go:72-80`), so the NetworkPolicy on the controller is part of the fix, not an
  extra.
- **Claude and Codex harness ModelConfigs as M1 writes them do not compile.** Both compilers
  require `apiKeySecret` and `apiKeySecretKey` unless `actorJwt` is set
  (`claude/compiler.go:207-212, 295-297`; `codex/compiler.go:179-184, 268-271`). M1's keyless
  ModelConfig works only for the kagent harness. Section 6.3 uses `actorJwt`.

Overbuilt for M2: the in-cluster controller and CRDs; the in-cluster MCP server; `init` eject and
`overlays`; Terraform on the local path.

Missing, with where it lands:

| Gap | Lands in | Note |
|---|---|---|
| Gateway reachable by any pod (uses the provider key) | M2 | NetworkPolicy: ingress only from `ate-system` pods labelled `app=atenet-egress` (live labels). Also the proof R5 asks for. |
| Gateway Service type `LoadBalancer` | M2 | `AgentgatewayParameters.spec.service.spec.type: ClusterIP`, referenced by `Gateway.spec.infrastructure.parametersRef` (`agentgateway/controller/test/deployer/testdata/agentgateway-both-gwc-and-gw-have-params.yaml:37-39`, `controller/pkg/deployer/agentgateway_parameters.go:468-470`). |
| A prompt-injected agent can ask the gateway for any allowed model | M3 | The gateway origin is in the agent's allowlist and the allow-list is global. Fix: `ModelConfig.spec.actorJwt` (`kagent/go/api/v1alpha3/modelconfig_types.go:588-591`) plus gateway `jwtAuthentication` (`agentgateway_policy_types.go:1135, 1308-1352, 1406-1432`) and per-model `policies.authorization` (`agentgateway_model_types.go:138-140`). Mapping an actor to its Agent needs kagent's identity lookup (`kagent/docs/architecture/agent-identity-lookup.md`), so it is not a values change. |
| Token and cost budgets | M2 at dispatch, M3 at the gateway | agentgateway rate limits can count tokens, per proxy and in units up to hours (`agentgateway_policy_types.go:3522, 3585-3601`). M2 meters at the gateway and enforces monthly caps at dispatch (section 8.5); gateway-enforced limits are M3. |
| UI authentication | M2 partial, M3 full | M2: UI off by default; `drydock ui` is an authenticated local proxy (V3). M3: oauth2-proxy and OIDC (`kagent/docs/architecture/oidc-proxy-authentication.md`). |
| Built-in bash cannot be disabled per agent | upstream | `builtinTools` is a cluster-wide runtime default (`kagent/proto/kagent/config/v1/config.proto:383-396`). Read-only personas get bash they do not need. Stated as a known gap. |
| Multi-tenancy | M4 | All personas live in namespace `kagent`: the default worker pool, credential-provider namespace policy and Harness references are namespace-local (`plan.go:249-252`, `kagent/helm/kagent/values.yaml:441-446`). |
| Upgrade path for alpha APIs | M2 process | Everything stays pinned; `make drift` and the e2e catch a bump; `drydock version --json` prints every pin. An earlier Substrate release required recreating the database (`kagent/helm/README.md:142-149`), so upgrades are "recreate" until upstream says otherwise. |
| RustFS default keys, dev PostgreSQL, one-year CAs | M3 | `rustfsadmin` / `rustfsadmin` (`substrate/charts/substrate/values.yaml:51-52`); CA expiry (`kagent/helm/README.md:188-193`). Documented in M2, fixed in M3. |
| "Worker pods run privileged" (M1 docs) | M2 docs | Corrected: `privileged: false`, but root with `SYS_ADMIN`, `NET_ADMIN` and unconfined seccomp and AppArmor (live pod; `substrate/cmd/atecontroller/internal/controllers/workerpool_apply.go:396, 434-455`). |

## 5. Architecture

### 5.1 Shape

```
laptop or CI (outside the cluster)
  orchestrator: Claude Code / Codex CLI           <- subscriptions are used here only
        |  reads the skill, runs:
        v
  drydock CLI ---- drydock.yaml (providers, models, agents; credential references)
     | up / apply : kind (local only) -> kagent install -> agentgateway -> Secrets -> helm upgrade (chart)
     | task run   : kubectl port-forward (ephemeral port) + short-lived ServiceAccount token
     v
=========================== Kubernetes API (authn + RBAC) ===========================
namespace kagent
  kagent-controller :8083   auth mode trusted-proxy + ServiceAccount TokenReview
     ^   ^                  NetworkPolicy: ingress only from atenet-egress (and UI if enabled)
     |   +--- A2A JSON-RPC  POST /agents/kagent/<persona>   (from the port-forward)
     |
     |  actor JWT only (task store); cannot create sessions or invoke other agents
     |
  worker pool (gVisor)  one actor per task
     persona:    scout     | review | implement     (eight in the default catalog)
     harness:    kagent    | claude | claude        (per persona)
        | all TCP leaves through atunnel (mTLS)
        v
namespace ate-system
  atenet-egress   deny by default; allows: model origin, control plane, the agent's EgressPolicy
        |              injects per-agent credentials (GitHub token) and actor JWTs
        +----------------------------> https://github.com, https://api.github.com   (per policy)
        v
namespace drydock-inference
  inference-gateway :8080 (agentgateway, ClusterIP)
     NetworkPolicy: ingress only from atenet-egress
     /v1/chat/completions (kagent harness)  /v1/messages (claude harness)
     AgentgatewayModel per model name; unknown model -> 404 model_not_found
        +--> api.anthropic.com        Secret provider-anthropic
        +--> bedrock-runtime.<region>.amazonaws.com   SigV4, Secret provider-bedrock
        (OpenAI and self-hosted upstreams return after the pilot)
        +--> mock-llm (test and zero-cost default)
```

### 5.2 Decisions

D1 to D3 are delivered before M2 by the M1 fix on `fix/controller-auth` (Hunter decided; section
11). They stay written here because every M2 package builds on them. M2 changes only what drives
them: `drydock task` and `drydock ui` replace the fix's `hack/task.sh` and `make ui`, and the
renderer takes over the fix's NetworkPolicies unchanged.

D1. **Controller authentication is on in every profile.** `architect decided:` Q1c is a
privilege escalation from inside the sandbox; a local cluster that runs untrusted repository
content is exposed the same way a remote one is. Values for the kagent chart:
`config.server.auth.mode: trusted-proxy`, `config.server.auth.serviceAccount.authority: drydock`
(`kagent/helm/kagent/values.yaml:158-163`; `kagent/proto/kagent/config/v1/config.proto:162-168`).
Consequence: the stock `kagent` CLI has no bearer-token flag (its only identity flag is
`--user-id`) and stops working against the cluster; the fix moves `hack/task.sh` and `make ui` to the token and
port-forward path, and M2 replaces them with `drydock task` and `drydock ui`.

D2. **The external caller authenticates with a short-lived ServiceAccount token over
`kubectl port-forward`.** `architect decided:` it is the smallest secure option that works on any
conformant cluster with no ingress, no public endpoint and no identity provider. kagent verifies
Kubernetes tokens through TokenReview with audience `kagent-invocation`
(`kagent/go/core/internal/httpserver/auth/serviceaccount.go:16, 33-52`;
`kagent/docs/architecture/oidc-proxy-authentication.md:104-116`). The CLI runs
`kubectl create token drydock-orchestrator -n kagent --audience kagent-invocation --duration 10m`,
keeps the token in memory, and sends it as `Authorization: Bearer` on A2A calls through a
port-forward on an ephemeral local port. Stated plainly: because `trusted-proxy` accepts unsigned
JWTs, the real boundary is Kubernetes RBAC on `pods/portforward` for the controller pod; the
ServiceAccount token adds a verified identity and attribution, not a second lock. drydock renders
ServiceAccount `drydock-orchestrator` and a Role `drydock-orchestrator` (get and list
`agents.api.kagent.dev`; create `serviceaccounts/token` for that ServiceAccount; get pods and
create `pods/portforward` in `kagent`). On an existing cluster the administrator binds that Role
to the people and CI identities allowed to dispatch.

D3. **NetworkPolicies are chart templates with no value that turns them off (chart D6).** Controller: ingress to pods
`app.kubernetes.io/name=kagent, app.kubernetes.io/component=controller` on 8083 only from
namespace `ate-system` pods `app=atenet-egress`, plus `kagent-ui` pods when the UI is enabled.
Gateway: ingress to pods `gateway.networking.k8s.io/gateway-name=inference-gateway` on 8080 only
from the same egress pods. Mock: ingress only from the gateway pods. UI (when enabled): no
ingress. `kubectl port-forward` still works because the container runtime connects from inside
the pod's network namespace (V2 confirms on kind and k3s). Substrate already ships
NetworkPolicies of its own (live: nine in `ate-system`), so an enforcing CNI is an existing
requirement, not a new one.

D4. **One gateway, two wire formats in M2.** The M1 Gateway and `AgentgatewayModel` resources
stay. agentgateway's model router serves `/v1/chat/completions`, `/v1/messages` and
`/v1/responses` on the same listener (`agentgateway/crates/agentgateway/src/llm/model_router.rs:76-91`).
M2 uses the first two: chat completions for the kagent harness, converted by the gateway for an
Anthropic upstream as in M1, and Messages for the claude harness. Messages through a
Gateway-bound `AgentgatewayModel` is covered by an upstream e2e
(`agentgateway/controller/test/e2e/modelrouting_test.go:118-136`): **Confirmed**. Responses is
recognised by the router (`model_router.rs:90, 951`) but has no upstream model-routing e2e; with
the codex harness deferred it is neither used nor tested in M2, and V6 moves with it. For when it
returns: Responses converts to an OpenAI-format upstream and to Bedrock
(`crates/agentgateway/src/llm/mod.rs:400-416, 556`) but not to an Anthropic upstream
(`mod.rs:509`).

D5. **Personas are data.** A persona is an entry under `agents` in `drydock.yaml` plus a
prompt file and two JSON Schemas. Four ship embedded. Section 6 and 7.

D6. **Pinned tools are downloaded by the CLI, and the CLI shells out to them.**
`architect decided:` `kubectl` and `helm` must exist as binaries for `kagent install`, so using
them for apply, diff, token and port-forward adds no dependency, where client-go and the Helm SDK
would add a large one. Every `kubectl` and `helm` call passes `--kubeconfig` and `--context`
explicitly. Tools: kubectl, helm, kind, kagent; cache under the drydock home directory.

D7. **State lives in a drydock home directory, never in `~/.kube/config`.** Default
`os.UserConfigDir()/drydock`, overridable with `DRYDOCK_HOME`; the Makefile sets
`DRYDOCK_HOME=$(CURDIR)/.drydock`. A kind cluster's kubeconfig is written there with mode 0600.
For `cluster.type: existing` the user names a kubeconfig and a context; drydock reads it and
never writes it. `architect decided:` the context is required and there is no fallback to the
current context, so a stray `kubectl config use-context` cannot redirect an install.

D8. **Secrets go from the caller's environment to the API server through stdin.** Unchanged from
M1 in principle (`printf`-free now: the CLI builds the Secret manifest in memory and pipes it to
`kubectl apply --server-side -f -`). Never in a file, argv, a log line, or `drydock render`
output. Secrets carry `app.kubernetes.io/managed-by: drydock`; `apply` prunes managed Secrets
that no provider or agent references any more (R6). The accepted reference schemes are
`env:NAME`, and `openbao:<path>` when that backend is enabled, where the
value is written by `drydock secret set` and synced rather than applied by the CLI (section 5.3).

D9. **Dependencies.** `architect decided:` stdlib `flag` with a small subcommand table, a
hand-written A2A JSON-RPC client (three methods: `SendMessage`, `GetTask`, `CancelTask`, with the
required `A2A-Version: 1.0` header, `a2a-transports.md:56-58`), a YAML decoder and
`santhosh-tekuri/jsonschema/v6` (already in `go.sum`). Reason: the A2A SDK pulls gRPC and
protobuf into a CLI that needs three calls. Fallback if wire details fight back: `a2a-go/v2`
v2.7.0, the version kagent pins (`kagent/go/go.mod:10`).

D10. **drydock's own resources are one Helm release, from the chart embedded in the binary.**
`Hunter decided:` one chart, `charts/drydock`, installs everything drydock owns
(`docs/plans/helm-chart.md`). M2 writes no second render path: the CLI maps `drydock.yaml` onto
the chart's values, which use the same top-level keys, and runs the pinned `helm`.

- Release `drydock` in namespace `drydock-inference`. Resources in `kagent`, `drydock-system` and
  `drydock-observability` name their namespace literally (chart D2, D3). The chart templates no
  Namespace; the CLI creates the namespaces first, because Secrets must exist before the objects
  that reference them.
- `drydock apply` is `helm upgrade --install drydock <chart> --namespace drydock-inference
  --server-side=true --force-conflicts` with complete values, so it does not need the scripts'
  `--reset-then-reuse-values` (chart D8). Helm prunes what leaves the render. The
  `app.kubernetes.io/managed-by: drydock` label and prune-by-label no longer apply to chart
  objects.
- `drydock render` is `helm template` with the same values. `drydock plan` pipes that into
  `kubectl diff --server-side` (chart D12).
- No `--wait`: Helm does not understand the conditions on `AgentgatewayModel` and `Agent`. The
  CLI keeps its own waits (R1, R3).
- The chart is embedded with `//go:embed all:drydock` (`all:` because of `_helpers.tpl`) and
  unpacked under the drydock home, keyed by the binary's version, because Helm installs from a
  path. Values hold no secret (chart D5), so they are passed as a file in the same place.
- Not chart objects: every Secret (chart D5; written by the CLI, External Secrets or the token
  refresher, and the ones the CLI wrote are still pruned by label, R6), and the usage ledger
  ConfigMap, which the CLI creates on first use. `architect decided:` a ledger templated by the
  chart would be reset by every forced server-side apply.
- Third-party components are not subcharts (chart non-goals). kagent and Substrate come from the
  pinned kagent CLI. agentgateway and the add-ons' upstream charts (OpenBao, External Secrets)
  are installed with `helm upgrade --install` at a pinned version, with the chart archive's
  sha256 checked like every other download. Where an add-on needs resources drydock owns, those
  are templates in the drydock chart behind values. The token refresher and the observability
  backend have no upstream chart that was verified, so each is a small set of templates in the
  drydock chart with its image reference, digest included, supplied as a value from the pins.

### 5.3 Secrets backends

Two backends, chosen by `secrets.backend`. Either way the provider key ends in the same Secret,
`provider-<name>` in `drydock-inference`, read only by the gateway's backend auth. No actor ever
holds a provider key.

**`env` (default, zero setup).** D8 as written: the value goes from the caller's environment
through stdin to `kubectl apply`. The mock profile needs no secrets at all.

A provider of type `bedrock` is the one case with more than one value. Its Secret holds
`accessKey`, `secretKey` and `sessionToken` (agentgateway's fixed key names), taken from
`AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN`. The session token is
required, so only temporary credentials are accepted, and they expire
(`docs/plans/bedrock.md` D4, D5). The `openbao` backend stores the same three fields at one path
and syncs them into the same Secret; it does not refresh them.

**`openbao` (opt-in).** `architect decided:` enabling it is a config change plus `drydock apply`,
not a separate installer, so the choice is recorded where every other choice is.

| Piece | Design | Evidence |
|---|---|---|
| OpenBao | Helm chart `openbao` 0.30.8 (app v2.7.3) from `https://openbao.github.io/openbao-helm`, namespace `drydock-secrets`, one standalone server. `injector.enabled: false`, `csi.enabled: false`, `ui.enabled: false`, `server.ha.enabled: false`, `server.dataStorage.size: 1Gi`, explicit `server.resources` | Chart index and default values read on 2026-12-05. Defaults are a 10Gi volume and empty resources. Confirmed |
| Storage | The chart's standalone storage on the volume, so data survives restarts | Chart default standalone config. Dev mode is rejected: the chart's own comment says all data is lost on restart, and it uses a fixed root token |
| Unseal | `seal "static"` with a 32-byte key read from `file://` on a mounted Secret `openbao-unseal`. The CLI generates the key in memory once and sends it through stdin; it is never printed | OpenBao v2.7.3 `website/content/docs/configuration/seal/static.mdx`: built in, key by `env://` or `file://`, 32 bytes. Confirmed |
| Initialisation | The `initialize` stanza in the server config: enable KV v2 at `drydock/`, enable Kubernetes auth, write two policies and two roles | `website/content/docs/configuration/self-init.mdx`: runs once on first start, requires an auto-unseal seal, generates no recovery keys, revokes the root token. Confirmed that the feature exists; that these exact requests work is V15 |
| Write | `drydock secret set <name>` reads the value from stdin (echo off on a terminal), port-forwards to OpenBao, logs in with a ten-minute ServiceAccount token (role `drydock-writer`: create and update under `drydock/data/providers/*`, no read) and writes over the HTTP API | The value exists only in process memory and one HTTP body inside the port-forward. Nothing in argv, environment, files or shell history. No `kubectl exec` |
| Sync | External Secrets Operator chart 2.15.0, controller only (`webhook.create: false`, `certController.create: false`, cluster-scoped stores, cluster external secrets and push secrets off), scoped to `drydock-inference`. One `SecretStore` using the Vault provider with Kubernetes auth (role `drydock-sync`, read only) and one `ExternalSecret` per provider, producing exactly the Secret the env backend writes | ESO v2.15.0 `docs/provider/openbao.md` (OpenBao is used through the Vault provider) and `docs/provider/hashicorp-vault.md:341-347` (Kubernetes auth with `serviceAccountRef` and audiences); chart values lines 143-161, 523, 809. Upstream tested ESO v0.16.1 with OpenBao v2.2.0, not this pair: Plausible, V15 |
| Network | NetworkPolicy: OpenBao accepts ingress only from the ESO pod | Port-forward is not subject to it (V2) |

What the static seal does and does not give: the unseal key sits in a Kubernetes Secret beside
the data it protects, so on kind OpenBao is no stronger at rest than a Kubernetes Secret. The
OpenBao documentation recommends the static seal only where another source of trust exists. Its
value in M2 is the workflow (keys never pass through a shell environment, one place to rotate,
the same path a real cluster uses) and persistence. `architect decided:` accept that for kind and
say so in `docs/security.md`; `doctor` warns when the backend is enabled on `cluster.type:
existing`. For real clusters the seal must be a KMS: OpenBao 2.7 moved most vendor seals out of
the binary into KMS plugins (`website/content/docs/configuration/seal/index.mdx`); which plugin
per cloud, TLS on the listener, and bringing your own OpenBao address are M3 with the Terraform
modules. Listener traffic inside the cluster is plain HTTP in M2 (chart default).

Because self-initialisation revokes the root token and creates no recovery keys, the policies
written at first start are all the administration M2 has. They are wildcarded per path so adding
a provider needs no policy change.

Agent egress credentials do not go through External Secrets. In M2 the GitHub token refresher
reads the App key from OpenBao directly when this backend is on (section 7.6) and writes
short-lived tokens to Secrets that `EgressPolicy` references by `secretKeyRef`. The seam for M3
is that reference: a Substrate `CredentialProvider.FetchSecret` plug-in replaces it, and nothing
else in the design changes.

CI needs no real secret: one job enables the backend, writes a value generated at run time with
`drydock secret set`, and asserts the synced Secret's hash and that the mock saw the header.

### 5.4 Observability and privacy

**Baseline (always, no extra pods).** `drydock status` (platform readiness, agents, running and
recent tasks, budget burn), `drydock usage` (section 8.5), and the kagent UI through `drydock ui`.

**What the components emit (from source).**

| Component | Signals and controls | Evidence |
|---|---|---|
| kagent controller and runtimes | OTLP traces, metrics; JSON logs with trace IDs (not bridged to OTLP). Helm `config.telemetry` for the controller and `config.runtimeDefaults.telemetry` for runtimes, each with per-signal `endpoint`. `captureContent` defaults to false; `maxCaptureBytes` 16 KiB. Runtime OTLP endpoints are added to the actor's egress automatically. Guidance: keep SDK sampling parent-based always-on and sample in the collector | `kagent/helm/kagent/values.yaml:209, 222`; `kagent/docs/architecture/telemetry.md:45-63, 77-79, 85, 162-166, 174`; `proto/kagent/config/v1/config.proto:340`. Confirmed |
| kagent span identity | `gen_ai.agent.name`, `gen_ai.request.model`, `a2a.task.id`, `gen_ai.conversation.id` on request spans. Usage on inference spans; for Claude Code and Codex the harness runtime writes model and tool spans | `telemetry.md:16-27, 184-196`. Confirmed |
| Substrate | `otel.endpoint`, `otel.traces.enabled`, `otel.traces.samplingRatio` (chart default 0.01), `otel.metrics` | `substrate/charts/substrate/values.yaml:206-214`. Confirmed. A running worker was observed at ratio 0.1; which value the kagent installer passes is V17. No evidence was found that a reference collector strips prompt content |
| agentgateway | Per-request access log with `gen_ai.request.model`, `gen_ai.usage.*`, `agw.ai.original_model`; Prometheus metrics on port 15020 including `gen_ai_client_token_usage` and a cost counter; policy fields `accessLog` (with OTLP export and CEL attributes), `tracing`, `metrics` (custom labels by CEL) | `crates/agentgateway/src/telemetry/log.rs:2090-2114`, `metrics.rs:116-130, 311-315, 532`; `controller/pkg/deployer/values_helpers.go:65`; `agentgateway_policy_types.go:746-756, 3724-3743, 3804-3822, 3842-3864`. Confirmed |
| Trace propagation | kagent propagates W3C trace context in both directions by default. Baggage with agent identity is injected only by the Go ADK runtime; Claude Code and Codex are not guaranteed to propagate caller context to their model calls | `telemetry.md:103-115, 141-145`. An unbroken trace orchestrator to kagent to actor to gateway is Confirmed in principle for the kagent harness, Plausible for claude and codex (V18) |

**Opt-in profile.** `drydock observability enable` sets `platform.observability: true` in
`drydock.yaml` and applies; `disable` reverses it. It deploys one pod, `grafana/otel-lgtm` 0.42.0
pinned by digest `sha256:4985d774edb38c05314eb517b929af7464340d8e025e4aff789d395ca74281f1`
(Docker Hub, multi-arch, read on 2026-12-05), in namespace `drydock-observability`, and points
the three components' exporters at it. `architect decided:` one all-in-one image over separate
collector, Tempo, Prometheus and Grafana: one pod and one pin against four, and upstream builds
it for exactly this development use. The cost is a compressed image of about 0.9 GB, more than
twice the whole default install's pull target, which is why it can never be a default. Its
requests are set explicitly and measured in V17. On real clusters the same switch can instead
point exporters at the user's own collector (`observability.otlpEndpoint`), deploying nothing.

Three dashboards are committed as JSON and provisioned at start: **Factory** (tasks per persona,
pass and fail, duration, running), **Inference** (tokens and estimated cost by provider, model
and persona; budget burn against the configured thresholds, rendered into the dashboard as
constants), **Sandbox** (actors, resume latency, CPU and memory, egress denials). Panels are
built only on metric names the builder has seen in a live scrape; a panel with no verified metric
is dropped, not faked.

Correlation: the CLI creates the trace, sends `traceparent` on the A2A request and prints the
trace ID with the task. The gateway adds `drydock.persona` and `drydock.model` to its spans, logs
and metric labels by CEL from the per-persona model alias (section 6.3). The workflow ID lives in
the ledger keyed by task ID; it is not on gateway spans in M2 because nothing carries it from the
A2A request to the model call.

**Privacy rules (binding, and the content of `docs/telemetry.md`).**

- Everything observed stays in the user's cluster. drydock sends nothing to the drydock project
  or to any third party: no phone-home, no usage analytics, no update check. The only outbound
  requests the CLI makes are the pinned tool and chart downloads.
- Prompt and response content is never captured unless the user sets
  `observability.captureContent: true`. `doctor` reports it as a warning while it is on.
- `docs/telemetry.md` lists every signal, every attribute, which component emits it and where it
  is stored, including the usage ledger.
- CI enforces both: `hack/check-telemetry.sh` renders the default and the observability configs
  and fails if any content-capture switch is on (`captureContent`, `captureRawApiBodies`,
  `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT`) or any exporter endpoint is not a
  cluster-local name; a Go test fails if a URL literal in non-test code is outside the download
  allow-list. The observability e2e sends a canary string as a prompt and asserts it appears in
  no trace, log or metric.

## 6. `drydock.yaml`

### 6.1 Sketch

```yaml
apiVersion: drydock.hmetcalfew.github.io/v1alpha1
kind: Stack

cluster:
  type: kind                            # kind | existing
  name: drydock                         # kind only
  # type: existing
  # kubeconfig: /path/to/kubeconfig     # read, never written
  # context: my-cluster                 # required for existing; no implicit current context

platform:
  footprint: minimal                    # minimal | standard (section 10)
  ui: false
  observability: false                  # opt-in (section 5.4)
  sandbox: {cpu: "1", memory: 1Gi}      # one setting for every actor; kagent has no per-agent one

secrets:
  backend: env                          # env | openbao (section 5.3)

subscription:
  enabled: false                        # opt-in Claude subscription mode (section 6.5, NH11)
  # image: <registry>/drydock/claude-subscription@sha256:...   # required when enabled

providers:                              # types in M2: anthropic, bedrock, mock
  anthropic:
    type: anthropic
    credentials: {apiKey: env:ANTHROPIC_API_KEY}     # backend openbao: openbao:providers/anthropic
  # bedrock:                            # Claude models on Amazon Bedrock (docs/plans/bedrock.md)
  #   type: bedrock
  #   credentials: {aws: env}           # AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY, AWS_SESSION_TOKEN
  #   region, modelIds                  # from the private overlay, never in a shared file
  mock:
    type: mock

models:                                 # key = the name personas use
  claude-opus-5-5:   {provider: anthropic}             # family defaults to anthropic
  claude-sonnet-5-5: {provider: anthropic}
  claude-haiku-5-5:  {provider: anthropic}

budgets:                                # optional; none by default
  period: month                         # calendar month, UTC
  providers:
    anthropic: {usd: 200, tokens: 400000000}   # usd, tokens, or both; the first one reached applies
  personas:
    review:    {usd: 80}

prices: {}                              # additions or overrides to the embedded price table

github:                                 # optional; absent in the default config
  app: {name: drydock-bot, id: 0, installation: 0}   # filled in by `drydock github setup`; not secrets
  repositories: [owner/repo]
  # apiURL, gitURL                      # default to github.com; set for GitHub Enterprise Server and tests

agents:
  review:
    purpose: Reviews one change and returns findings.
    whenToUse: A diff or pull request needs an independent review before merge.
    harness: claude                     # kagent | claude
    models:                             # ordered; the first is the default
      - {use: claude-opus-5-5, until: 80%}
      - {use: claude-sonnet-5-5}
    independent: true                   # never the model that wrote the change (section 8.5)
    prompt: {file: personas/review/prompt.md}
    input:  {schema: personas/review/input.schema.json}
    output: {schema: personas/review/output.schema.json, example: personas/review/output.example.json}
    timeout: 15m
    github:
      permissions: {pull_requests: write, contents: read}
      # repositories: [...]             # default: github.repositories
      # branch: drydock/{persona}/{task}   # default; push personas only
      # target: same-repo               # or fork: owner/repo
    egress: []                          # other origins; GitHub egress follows from `github`
    template: {}                        # optional raw AgentTemplateSpec fields: skills, tools, plugins, promptTemplate

manifests: []                           # paths to raw kagent resources, applied as written
```

With no file, the embedded default is used: provider `mock` only; the three Claude names,
all served by the mock; the eight personas of section 7.1; no budgets. `drydock up` then runs at zero cost with no
secrets, as M1 did. The same eight personas are also shipped as a commented example file for live
providers, written by `drydock init`. The catalog is data in `assets/`, not code: removing a
persona from `drydock.yaml` removes it from the cluster.

**Private overlay.** A second, optional file holds what must not sit in a shared `drydock.yaml`:
a provider's `region`, `modelIds` (drydock model name to the provider's own model ID) and
`baseURL`. Its path is `$DRYDOCK_VALUES`, else
`${XDG_CONFIG_HOME:-$HOME/.config}/drydock/values.yaml`, computed that way on every OS.
`config.Load` merges it over `drydock.yaml`. It may contain only those three keys under
`providers.<name>`; anything else is exit code 2. An entry for a provider the config does not
declare is ignored, so the file cannot change a stack that does not select that provider
(`docs/plans/bedrock.md` D3 and section 11).

Model names: `architect decided:` the M1 rule "exactly three Claude IDs" becomes "the shipped
configs name exactly those three Claude IDs, written without date suffixes"; providers added
later bring their own names. The gateway still rejects any name not rendered from
`models`.

### 6.2 Validation rules (all enforced before anything touches a cluster)

- Unknown keys are errors. Names are DNS labels. A persona name plus a model name fits 63
  characters as `<persona>--<model>`.
- Every `models.*.provider` and `agents.*.models[].use` resolves. Each model has a family:
  `anthropic` for that provider type and, by default, for `bedrock` and `mock`; `family:` on a model overrides
  it, which is how tests and later providers declare a second family.
- `providers.*.type` is `anthropic`, `bedrock` or `mock`, and `harness` is `kagent` or `claude`.
  Any other value is rejected with a message that it returns after the pilot.
- A `bedrock` provider needs `region`, `credentials.aws` and a `modelIds` entry for every model
  that names it. `region`, `modelIds` and `baseURL` are rejected on the other types. `modelIds`
  values match `^[A-Za-z0-9._:/-]+$`.
- A credential value is `env:NAME` or `openbao:<path>` (only with `secrets.backend: openbao`);
  anything else, including a literal that looks like a key, is rejected
  with exit code 2. `credentials.aws` takes `env` (the three standard AWS variables, session
  token required) or `openbao:<path>`.
- `egress[].origin` is scheme, DNS name and optional port; no paths, IPs or wildcards with
  credentials (mirrors `egress-policies.md:45-50, 146-149`). An origin equal to the controller
  origin or the gateway origin is rejected.
- Harness and provider type must be compatible for every entry in `models[]`, using the entry's
  own `harness` when it has one (section 6.4).
- `output.schema` must fit kagent's portable profile for every `kagent`-harness entry
  (`kagent/docs/architecture/structured-output.md:79-92`).
- `until` is a percentage from 1 to 100 and needs a cap that applies to that entry. A `usd` cap
  needs a price for every model it can count (section 8.5).
- An `independent` persona must list at least two models; otherwise the author's model could
  leave it with nothing to run.
- `template` may not set a field drydock owns (`modelConfig`, `description`, `systemPrompt`,
  `systemPromptFrom`, `outputSchema`, `outputSchemaFrom`).
- `manifests` entries must be `kagent.dev` kinds in the `kagent` namespace.
- A persona's `github.permissions` use GitHub's permission names and levels and may not include
  `administration`. `branch` must contain `{task}` and is allowed only with `contents: write`. A
  persona with `github` needs the top-level `github` block.
- `cluster.type: existing` requires `context`.

### 6.3 What it renders to

Everything in this section is rendered by the chart `charts/drydock` (D10). The CLI's part is a
mapping from `drydock.yaml` to chart values; the keys are the same wherever the chart can take
them as they are.

| `drydock.yaml` | Chart value | Difference |
|---|---|---|
| `providers`, `models` | same keys | `credentials.apiKey: env:X` or `openbao:<path>` becomes `providers.<n>.secretRef.name`, and `credentials.aws` likewise; the value never enters values. `region`, `modelIds` and `baseURL` pass through as they are |
| `agents.<n>` | `agents.<n>` | Files are inlined (`prompt.text`, `input.schema`, `output.schema`, `output.example`) because Helm cannot read outside the chart; `models[]` may hold more than one entry; `harness` gains `claude`; `template` passes through |
| `platform.footprint`, `platform.ui` | `gateway.resources`, `ui.enabled` | The CLI resolves the footprint profile to numbers. `platform.sandbox` goes to the kagent install, not the chart |
| `platform.observability`, `observability.*` | `observability.enabled`, `.image`, `.otlpEndpoint`, `.captureContent` | Image reference with digest from the embedded pins; the chart has no default |
| `secrets.backend` | `secrets.backend` | `openbao` renders the store and the external secrets |
| `github`, `agents.<n>.github` | same keys, plus `github.image` | Refresher image reference with digest from the pins |
| `subscription` | `subscription` | Unchanged from the chart as shipped (section 6.5, NH11) |
| `manifests` | `extraObjects` | The CLI reads the files; the chart renders them and fails on anything outside `kagent.dev` in `kagent` |
| `cluster`, `budgets`, `prices` | none | Used by the CLI only |

The values schema stays strict (chart D4, D5). The two free-form values, `agents.<n>.template`
and `extraObjects`, are named exceptions in the test that walks the schema for credential-capable
keys; each is checked by a template `fail` (fields drydock owns; API group and namespace).

`agents:` is sugar. Each field either maps to a kagent field or is one of the few things kagent
does not have.

| Persona field | Becomes | Evidence and corrections |
|---|---|---|
| `purpose` | `AgentTemplate.spec.description`, which kagent publishes as the A2A Agent Card `description` | `kagent/go/api/v1alpha3/agenttemplate_types.go:172-212`; `go/core/internal/translator/agentcard.go` (`ManagedAgentCard`). The card's `skills` list is always empty and the card name replaces `-` with `_`, so the card alone cannot carry selection data |
| `whenToUse`, `input.schema`, `models[]`, `independent`, `timeout`, `maxRounds` | ConfigMap `drydock-catalog` in `kagent` | No kagent equivalent. Any orchestrator with cluster access reads the same catalog through `drydock agents list`; nothing depends on a local `drydock.yaml` |
| `prompt.file` | `spec.systemPrompt`, prefixed with the marker line `[drydock-persona:<name>]` | Same file, `SystemPrompt` |
| `output.schema` | `spec.outputSchema` for `kagent`-harness variants; client-side validation for all | Structured output is enforced by the runtime only on the kagent harness (`structured-output.md:54-55`) |
| `harness` | `Agent.spec.harnessRef` to a `Harness` of that kind | `go/api/v1alpha3/harness_types.go:138-160`, `agent_types.go:47-65`. One Harness per persona and kind, because the git header environment in section 7.3 is per persona; otherwise the three default Harnesses would do |
| `models[]` | One variant per entry: `AgentTemplate` + `Agent` named `<persona>` for the first entry and `<persona>--<model>` for the rest, each bound to its own `ModelConfig` | An Agent is compiled against one ModelConfig through its template (`agenttemplate_types.go:174-176`), so choosing a model per run means choosing an Agent. Idle Agents run no pods. What an extra Agent costs in snapshot time and storage is V16 |
| `egress`, `github` | `EgressPolicy` `drydock-<persona>`, shared by the persona's variants; for `github`, the two GitHub destinations with credentials from Secret `github-<persona>` | `egresspolicy_types.go:40-63`; section 7.6 |
| `github.permissions`, `repositories`, `branch`, `target` | ConfigMap `drydock-github` read by the refresher; the branch pattern also goes to the catalog and the printed rulesets | No kagent equivalent |
| `template` | Merged into `AgentTemplate.spec` as written | kagent's own schema for skills (git by full commit, OCI, bucket), tool bindings and plugins (`agenttemplate_types.go:97-110, 201-211`); drydock does not model them |
| sandbox CPU and memory | Not per persona. `platform.sandbox` sets Helm `config.runtimeDefaults.cpu` and `memory` | `kagent/helm/kagent/values.yaml:210-213`; `go/core/internal/translator/compiler.go:177-178` read one installation-wide setting. The sketch Hunter was shown had these per persona; kagent 1.0.1 cannot do that |
| sandbox class | Not in M2. The class comes from the WorkerPool the Harness references | `compiler.go:179`; `go/api/v1alpha3/runtime_types.go:36`; `substrate/api/infra/k8s/ate/v1/workerpool_types.go:113-134`. A different class needs its own WorkerPool (pods that hold capacity) and a Harness pointing at it: M3, and only if a second class is wanted |
| `timeout` | Enforced by the CLI with `CancelTask` | No per-agent field was found in kagent |

The remaining resources:

| Source | Resource | Notes |
|---|---|---|
| always | `AgentgatewayParameters` and `Gateway` `inference-gateway`; three NetworkPolicies (D3); ServiceAccount and Role `drydock-orchestrator`; ConfigMap `drydock-catalog` | Service type ClusterIP; data-plane resources from the footprint profile. The Role adds get on the catalog, get and update on the ledger ConfigMap and port-forward to the gateway's metrics port. |
| provider with credentials | Secret `provider-<name>` in `drydock-inference` (written by `secrets put` or synced from OpenBao, never rendered) | anthropic: key `Authorization`. bedrock: keys `accessKey`, `secretKey`, `sessionToken`. |
| each persona and model pair | `AgentgatewayModel` named `<persona>--<model>` | The name the variant's ModelConfig requests. `provider` from the type: `Anthropic`; `Bedrock` with `bedrock.region`; `OpenAI` + `baseURL` for `mock` (M1 V4). `policies.auth.secretRef` for `anthropic`, `policies.auth.aws.secretRef` for `bedrock`. The real model name is set by a `model` field transformation (M1 F17): the drydock model name, or for `bedrock` the provider's `modelIds` entry. |
| each persona and model pair | `ModelConfig` `<persona>--<model>` in `kagent` | kagent harness: provider `OpenAI`, `openAI.baseUrl: <gateway>/v1` (as M1). claude: provider `Anthropic`, `anthropic.baseUrl: <gateway>` (`modelconfig_types.go:132`), `actorJwt.audiences: [drydock-inference]`.  |
| always | `AgentgatewayPolicy` for telemetry | Adds `drydock_persona` and `drydock_model` metric labels and log attributes by CEL from the requested model name. No content fields. With observability on, also tracing and OTLP export. |
| provider `mock` | Deployment, Service, ConfigMap `mock-llm` | `automountServiceAccountToken: false` (R12). The ConfigMap maps each persona to its `output.example` and to a token count per reply. |
| `secrets.backend: openbao` | `SecretStore`, one `ExternalSecret` per provider, NetworkPolicy | Section 5.3. The charts are installed by the platform step. |
| `github` block | Deployment, ServiceAccount, Role and NetworkPolicy `drydock-github` in `drydock-system` | Section 7.6. Absent without the block. |
| `manifests` | The listed kagent resources, rendered from `extraObjects` and pruned with the release | An escape hatch: such agents are dispatched by name with `task run --agent` and get no routing policy, budget or catalog entry. |

Not rendered by the chart: the Namespaces, every Secret (including the empty `github-<persona>`
Secrets, which `drydock apply` creates), and ConfigMap `drydock-usage` (D10).

Why a model alias per persona: `architect decided:` it is the only attribution that works for
both harnesses in M2, and for the codex harness when it returns. The Claude and Codex compilers reject a ModelConfig with `defaultHeaders`
(`go/core/internal/translator/claude/compiler.go:48-49`, `codex/compiler.go:63`), so a persona
header cannot be set for them, and only the kagent ADK runtimes report usage over A2A
(`kagent/docs/architecture/usage-extension.md`). The requested model name reaches the gateway on
every request from every harness. The limit: any actor that can reach the gateway can ask for
another persona's alias, so a compromised agent can mis-attribute its spend or use a model it was
not given, as in M1 (Q5). M3 closes it by validating the actor JWT at the gateway.

Why `actorJwt` on the claude-harness ModelConfigs: `architect decided:` the compiler refuses a
ModelConfig with neither a Secret nor `actorJwt` (Q5), the gateway holds the real provider key so there is no key to give it, and `actorJwt` is the upstream keyless mechanism (it puts a
Substrate-signed JWT in the provider's credential header at the egress gateway,
`kagent/go/core/internal/translator/credentials.go:186-196, 395-416`). The drydock gateway
overwrites that header with the provider key. It is also the first half of gateway authentication
in M3. Fallback if V5 fails: a placeholder Secret referenced by `apiKeySecret`. The kagent-harness
ModelConfig keeps the M1 keyless form that M1 proved.

### 6.4 Harness per persona, and the Claude-only pilot

Hunter decided: the pilot runs Claude models only, after URL restrictions with Codex. The codex
harness, the OpenAI provider and `/v1/responses` are out of M2 and return after the pilot. The
harness is still chosen per persona.

| `harness` | Speaks | kagent `ModelConfig` | Allowed provider types in M2 | Structured output |
|---|---|---|---|---|
| `kagent` (Go ADK) | `/v1/chat/completions` | provider OpenAI, base `<gateway>/v1` | `anthropic`, `bedrock`, `mock` | Enforced by the runtime (`structured-output.md:54-55, 63-67, 75-77`) and re-checked by the CLI |
| `claude` (Claude Code) | `/v1/messages` | provider Anthropic, base `<gateway>` | `anthropic`, `bedrock`, `mock` | Not supported by kagent on this harness (`structured-output.md:54-55`); checked by the CLI only |

Source: the Claude harness supports Anthropic API keys and takes `anthropic.baseUrl` as
`ANTHROPIC_BASE_URL`, plain HTTP allowed (`kagent/go/harness/claude/README.md:23`;
`claude/compiler.go:193-222, 286-291`).

Bedrock (`docs/plans/bedrock.md`): both harnesses reach it through the gateway, which signs the
request. The ModelConfigs are the ones used for `anthropic`, and no AWS credential enters a
sandbox. kagent's claude harness can also call Bedrock directly, with a bearer token injected at
egress (`kagent/go/core/internal/translator/claude/compiler.go:225-262`). drydock does not use
that path: it bypasses the gateway's metering and budgets and needs a Bedrock API key. It is the
recorded fallback if the claude harness fails through the gateway on Bedrock (V23).

The shipped catalog (section 7.1): `triage`, `scout` and `docs` on `kagent`; `architect`,
`implement`, `ci-fix`, `review` and `taste` on `claude`. `architect decided:` the two personas
that edit code use the claude harness, the one built for editing code, on `claude-sonnet-5-5`;
the kagent harness would give them runtime-enforced output but a weaker editing loop. Any persona
can be switched with one line.

What keeps the door open, and nothing more: `providers.<name>.type` and `harness` are enums whose
other values (`openai`, `openai-compatible`; `codex`) are rejected in M2 with a message
that names the pilot; a model's family is data; routing, budgets, the ledger and the render path
are keyed by provider and model names, never by vendor. What was learned for the return is kept
in this plan: the codex harness needs `apiFormat: responses`
(`kagent/go/harness/codex/README.md:25-27`; `codex/compiler.go:170-172`), and agentgateway cannot
convert Responses to an Anthropic upstream (`mod.rs:509`), so codex needs an OpenAI-format
provider.

Unproven and therefore verification items: the claude harness running against the gateway rather
than the provider directly (V5), which model names Claude Code requests on its own (background or
"small" model calls must be served or the gateway returns 404; V7), and Claude Code accepting the
mock's streams (V8).

### 6.5 Subscription mode (Claude): first M2 spike

`Hunter decided (2026-12-05):` pilot on Hunter's personal Claude subscription if the spike passes;
an Anthropic Console API key at the gateway stays the supported fallback. This replaces the
earlier "not supported" reading, which was too strong.

Basis: the claude harness runs Claude Code itself (pinned 2.1.285,
`kagent/go/harness/claude/Dockerfile:20`). `claude setup-token` issues a one-year OAuth token for
CI and scripts, read from `CLAUDE_CODE_OAUTH_TOKEN`, billed to the subscription
(https://code.claude.com/docs/en/authentication, https://code.claude.com/docs/en/github-actions).

Design: the actor gets a placeholder `CLAUDE_CODE_OAUTH_TOKEN`; an EgressPolicy for the Anthropic
hosts replaces the `Authorization` header with the real token from a Secret (or OpenBao) at the
egress gateway (the same replace-if-present rule as API keys,
`substrate/cmd/atenet/internal/router/egress/credentials.go:76-91`). The token never enters the
sandbox. Hunter runs `claude setup-token` and exports the token in their own shell; drydock reads it
from the environment or stdin only.

Spike, before WP1 (records in `docs/m2.md`):
- S1. The harness accepts `CLAUDE_CODE_OAUTH_TOKEN` as a literal placeholder alongside or instead
  of the `ANTHROPIC_API_KEY` wiring (`kagent/go/harness/claude/config/config.go`), and Claude Code
  sends `Authorization: Bearer <placeholder>` that the egress gateway replaces.
- S2. The exact hosts Claude Code calls in subscription mode (API, managed-settings fetch, any
  other); the EgressPolicy allows exactly those.
- S3. Whether the traffic can pass through agentgateway (passthrough auth) or must go direct; if
  direct, drydock's gateway metering does not see it and `drydock usage` says so per persona.
- S4. One claude-harness persona completes a task end to end on the subscription.

Trade-offs, documented in the user docs: cluster agents share the subscriber's usage limits with
their local Claude Code; the token is personal (Anthropic advises Console keys for shared use);
a one-year token lives only in a Secret or OpenBao with rotation guidance; kagent-harness personas
cannot use it (they need an API key), so in subscription mode every persona uses the claude
harness. Consumer terms for heavy automated use are not verified; the docs ask the user to check.

## 7. Persona contract

### 7.1 Catalog: the factory starter set

Eight personas, shipped as declarative examples in `assets/personas/` and listed in the default
config. They are data: edit, remove or add personas in `drydock.yaml`. Models are mixed on
purpose, within the Claude-only pilot.

| Persona | Harness | Default model, then fallbacks | GitHub token scope (section 7.6) | Returns |
|---|---|---|---|---|
| `triage` | kagent | `claude-haiku-5-5` | `issues: write` | `kind`, `priority`, `labels[]`, `summary`, `issue_url` |
| `scout` | kagent | `claude-haiku-5-5` | `contents: read` | `summary`, `files[]` (`path`, `why`), `open_questions[]` |
| `architect` | claude | `claude-opus-5-5`, `claude-sonnet-5-5` | `contents: read` | `title`, `markdown`, `work_packages[]`, `open_questions[]` |
| `implement` | claude | `claude-sonnet-5-5` | `contents: write`, `pull_requests: write` | `branch`, `commit`, `pr_url`, `summary`, `files_changed[]`, `tests_run` |
| `review` | claude | `claude-opus-5-5`, `claude-sonnet-5-5`; `independent` | `pull_requests: write`, `contents: read` | `verdict`, `summary`, `findings[]` (`path`, `line`, `severity`, `title`, `body`), `review_url` |
| `taste` | claude | `claude-opus-5-5`, `claude-sonnet-5-5`; `independent` | `pull_requests: write`, `contents: read` | `verdict`, `notes[]`, `review_url` |
| `ci-fix` | claude | `claude-sonnet-5-5`; `maxRounds: 2` | `contents: write`, `pull_requests: write` | `branch`, `commit`, `summary`, `fixed[]`, `still_failing[]` |
| `docs` | kagent | `claude-sonnet-5-5` | `contents: write`, `pull_requests: write` | `branch`, `commit`, `pr_url`, `summary`, `files_changed[]` |

So code written by `implement` on `claude-sonnet-5-5` is reviewed by `claude-opus-5-5`.

Each is a leaf: one task in, one result out, no questions back. A task that ends in
`INPUT_REQUIRED` is reported as a failure with its own exit code. No separate security reviewer
in M2, as decided.

All eight are in M2 as configuration, with chart goldens and schema tests. `architect decided:`
the M2 end-to-end proves the mechanisms on three of them across both harnesses (`scout`,
`review`, `implement`), plus `ci-fix` for the round limit; the other four differ only in prompt,
schema and scope, which unit tests cover. Prompt quality against live models is checked by hand.

### 7.2 Getting work in

- The CLI validates the input object against the persona's input schema, then sends one A2A
  message whose text is a fixed preamble followed by the input as a fenced JSON block. kagent has
  no input-schema concept; the check is client-side and the plan says so.
- Large material goes in by reference, not by value: a repository URL and a ref, or a PR number.
  The agent fetches it itself through its own egress policy with `git` (present in all three
  harness images: `kagent/go/Dockerfile:36`, `go/harness/claude/Dockerfile:27`,
  `go/harness/codex/Dockerfile:26`) or the GitHub API.
- Inline content (`taste.artifacts`, small snippets) is capped by the CLI at 256 KiB per task.
  `architect decided:` the transport limit is 10 MiB by default
  (`kagent/go/adk/pkg/a2a/server/server.go:34`), but the model's context is the real limit and a
  small cap gives a clear error instead of a truncated review.
- Text only in M2. No file or image parts.

### 7.3 Credentials stay outside the sandbox

A persona's egress credential becomes an `EgressPolicy` destination with header authentication:
the agent sends the header with a placeholder and the egress gateway replaces it with the Secret
value (`egress-policies.md:81-129`); the value is never given to the runtime. Replacement
happens only when the request already carries the header
(`substrate/cmd/atenet/internal/router/egress/credentials.go:76-91`), so the Harness sets literal
environment that makes the tools send it: for `git` over HTTPS, `GIT_CONFIG_COUNT`,
`GIT_CONFIG_KEY_0=http.<git origin>/.extraheader`,
`GIT_CONFIG_VALUE_0=Authorization: Basic kagent-credential-injected`; for API calls a
placeholder `GH_TOKEN`. Harness environment accepts literals only, which these are
(`kagent/go/harness/codex/README.md:38`). The gateway picks up a changed Secret without
recompiling or restarting the agent, within about five minutes
(`kagent/docs/architecture/credential-injection.md:18-19`); the policy itself is cached for ten
seconds (`substrate/cmd/atenet/internal/router/egress/policycache.go:34-36`).

Generic credentials (`egress[].credential` with an `env:` reference, as in M1) remain for other
origins. GitHub uses section 7.6.

### 7.4 Least privilege per persona

- Own `EgressPolicy`, own Secret, own Harness, own token scope. Two personas hold different
  tokens for the same origin because bindings are per policy.
- An egress grant is per origin and covers every path (`egress-policies.md:45-47`). What a
  persona can do on GitHub is decided by its token and by repository rulesets, not by drydock.
- Only `github.com` and `api.github.com` (or the configured equivalents) are granted. No
  `codeload`, no `raw.githubusercontent.com`, no LFS in M2.
- Model: a persona runs only the models in its list. Until M3 a compromised agent could still
  request any alias the gateway serves (section 6.3).
- Timeout: per persona, enforced by the CLI with A2A `CancelTask` when the deadline passes. For
  `--async` tasks the deadline is checked by `task wait`; a task nobody waits on is bounded only
  by the model's own limits. Stated as a limitation.
- CPU and memory per running task are one installation-wide setting, 1 CPU and 1 GiB by default
  (`kagent/helm/README.md:181-184`).

### 7.5 Workspace and results

- Workspace: the agent clones the repository itself at the start of the task, shallow and
  blobless (`git clone --depth 1 --filter=blob:none`, or a fetch of the pull request ref), with
  the `git` in every harness image. `architect decided:` clone per task, not a repository baked
  into a snapshot: every task is a new actor from the golden snapshot, so there is no stale
  checkout, nothing of one task is visible to the next, and the snapshot does not grow with the
  repository. The cost is a clone per task. What repository size fits an actor with 1 GiB of
  memory is not known and is V21; until measured the documented limit is "small and medium
  repositories".
- Cleanup: a synchronous `task run` deletes its session, and with it the actor and its snapshots,
  after a terminal result unless `--keep`; asynchronous tasks are kept until `task delete`.
- The result is the task's final artifact. For the kagent harness it is one A2A `DataPart` of
  media type `application/json`, validated by the runtime; a mismatch fails the task
  (`structured-output.md:63-77`). For `claude` the prompt requires a final message
  that is exactly one JSON object. In both cases the CLI validates against the output schema and
  exits 9 on a mismatch, so the orchestrator sees one contract.
- Code leaves the sandbox as a pushed branch and, where the persona opens one, a pull request
  URL. Decided by Hunter: the branch is `drydock/<persona>/<task>` on the same repository by
  default, and both the pattern and the target (same repository, or a named fork with the pull
  request opened against the upstream) are configurable per persona. The CLI gives the agent the
  expanded branch name in the task and rejects a result naming any other (exit 9). For a fork
  target the token carries `contents: write` on the fork only and `pull_requests: write` on the
  upstream. Reviews are posted by the reviewing persona and also returned as data.
- Results are untrusted data: they are produced from repository content that may carry injected
  instructions. Every adapter tells the orchestrator to treat them as data.
- Push callbacks exist (`a2a-push-notifications.md:10-14, 42-44`) but reject plain HTTP and
  private networks by default, so a laptop cannot receive them. M2 polls with `GetTask`.

### 7.6 GitHub identity

Decided by Hunter: personas pull and push on GitHub themselves in M2, as a GitHub App (default
name `drydock-bot`, configurable at setup), never with personal access tokens. The design uses only what kagent and Substrate support today.

```
drydock github setup            App manifest flow: creates the App, receives its private key,
                                stores it without touching disk, prints the install link
        |
        v
App private key                 Kubernetes Secret github-app in drydock-system (default), or
                                OpenBao drydock/github/app when the OpenBao backend is on
        |
        v
drydock-github refresher        one small Deployment, present only when `github:` is configured
  every 30 min, per persona:    POST /app/installations/<id>/access_tokens
                                  {repositories: [...], permissions: {...}}   (one-hour token)
        |
        v
Secret github-<persona>         in kagent; keys `bearer` and `git-basic`
        |
        v
EgressPolicy drydock-<persona>  github.com      Authorization: Basic <git-basic>
  (secretKeyRef)                api.github.com  Authorization: Bearer <bearer>
        |
        v
Substrate egress gateway        replaces the placeholder header; the actor never sees a token
```

| Point | Design | Evidence |
|---|---|---|
| Downscoping | Each persona's token is requested with only its repositories and permissions | GitHub REST "Create an installation access token for an app" (docs.github.com, read 2026-12-05): tokens expire after one hour; `repositories` or `repository_ids` and `permissions` narrow the token, never beyond what the App was granted. Confirmed |
| Rotation | Mint every 30 minutes. With the gateway's refresh of up to five minutes, a token in use is at most 35 minutes old and has at least 25 minutes left | `credential-injection.md:18-19`. Confirmed; exercised in CI with short-lived fake tokens (V20) |
| git over HTTPS | Basic auth, user `x-access-token`, password the token: the refresher stores `base64("x-access-token:" + token)` under `git-basic` and the policy prefix is `Basic ` | GitHub documents this form for installation tokens. Whether `Bearer` works for git was not verified and is not used |
| Two hosts, one Secret | Two destinations in one policy, each with its own header prefix and Secret key | `egresspolicy_types.go:40-63`; `egress-policies.md:81-129`. Confirmed for the API shape; both legs are V20 |
| Large transfers | Clone and push run through the egress gateway's TLS interception | No size or time limit was found in `substrate/cmd/atenet/internal/router/egress`; absence is not proof. V20 pushes and clones a pack of about 50 MB |
| Refresher privilege | Its Role can update only the named `github-<persona>` Secrets, which `apply` creates empty. It reads the private key from one Secret, or from OpenBao directly with its own read-only role so the key never becomes a Kubernetes Secret. Egress only to the GitHub API and DNS | Design |
| Image | The refresher is a second in-cluster drydock image, built like the mock | Until the repository is public it can only be loaded into kind and k3d, or pulled from a registry the user supplies; it is published when the repository goes public (section 11) |

Trade-off, stated plainly: in M2 installation tokens are Kubernetes Secrets for up to an hour,
and without OpenBao the App private key is one too. Anyone who can read Secrets in `kagent` or
`drydock-system` can act as the App within its permissions. M3 replaces the refresher and the
Secrets with a Substrate `CredentialProvider.FetchSecret` plug-in that mints a token per request,
which also needs an upstream kagent API change so an `EgressPolicy` can reference a provider
instead of a Secret.

**No persona can merge.** Three layers, the first two enforced by GitHub:

1. Token scope. `triage`, `scout`, `architect`, `review` and `taste` hold no `contents: write`,
   which merging requires.
2. Rulesets, for the three personas that can push. One ruleset on the default branch requires a
   pull request with an approving review from a code owner, and CODEOWNERS names humans, so a
   persona holding `pull_requests: write` cannot supply the approval. A second ruleset restricts
   creating, updating and deleting every branch outside the configured patterns (`drydock/**` by
   default; the printed ruleset is generated from the personas' `branch` settings), with human
   repository roles on its bypass list and the App not on it. `drydock github setup` prints both rulesets as JSON
   for a repository admin to import; the App is never given `administration`.
3. The CLI rejects results that name a branch other than the one it assigned.

What rulesets cannot do: tell personas apart. All personas are the same App to GitHub, so
`drydock/implement/*` against `drydock/docs/*` is a convention plus layer 3, not a GitHub
control. That rulesets behave as described for an App actor is from GitHub's documentation as
the architect knows it, not fetched in this review: Plausible, and the first item of the manual
checklist in section 13.

`drydock github setup` is the one interactive command: it opens the browser for the manifest
flow and waits on a localhost callback. The manifest flow itself was not fetched from GitHub's
documentation in this review: Plausible, V22 by hand.

### 7.7 Factory rules

The cluster hosts workers; the local harness (Claude Code, Codex CLI or Goose) orchestrates,
taking the same roles as Hunter's playbook. drydock encodes the rules that must not depend on an
orchestrator remembering them.

| Rule | Where it is enforced |
|---|---|
| Role separation: architect, implementer and reviewer are different personas | Separate Agents, prompts, scopes and tokens; a persona has no route to another (Q1) |
| Deterministic gates are CI, not an agent | No persona's verdict gates a merge; the ruleset requires CI checks and a human approval. `ci-fix` repairs, it does not judge |
| Independent review | `independent` personas require `--author-task` or `--author-model`; the CLI removes the author's model, and its family once two are configured, before choosing, on every path including fallback and override (section 8.5) |
| No agent can merge | Section 7.6 |
| `ci-fix` stops after two rounds | The CLI counts `ci-fix` tasks per `--workflow` in the usage ledger and refuses a third (exit 10) |
| The orchestrator is outside | Controller authentication and NetworkPolicy (D1, D3) |

## 8. Orchestration flow and the agent-facing contract

### 8.1 External orchestrator to persona

```
1. drydock agents list --json
     reads ConfigMap drydock-catalog                        (purpose, whenToUse, input and output
                                                             schema, models, timeout, eligibility)
2. orchestrator picks a persona and builds an input object
3. drydock task run review --workflow W --author-task T --input - --json
     a. validate input against the schema                   (exit 2 on failure, nothing sent)
     b. sample gateway usage; fold it into the ledger
     c. select the variant: override, policy, default       (exit 10 if none is eligible)
     d. kubectl port-forward svc/kagent-controller :8083    (ephemeral local port)
     e. kubectl create token drydock-orchestrator --audience kagent-invocation --duration 10m
     f. A2A SendMessage  POST /agents/kagent/<variant>      (returnImmediately; stable messageId;
                                                             traceparent)
     g. poll GetTask until terminal or the timeout; on timeout CancelTask
     h. extract the result; validate it against the output schema and the assigned branch
     i. sample again; record the task; on a provider 429 mark the provider and go to c
     j. delete the session (unless --keep); close the port-forwards
4. stdout: one JSON envelope with the result, the model that ran and why; the exit code says
   what happened
```

Retrying step f with the same message ID does not start a second run
(`a2a-gateway.md:190-196`). A turn keeps running if the client disconnects
(`a2a-gateway.md:50-54`), which is what makes `--async` safe; for an asynchronous task, steps h
to j happen in `task wait`.

### 8.2 Agent to agent

Not available, by design and by enforcement: no API field (Q1a), no network path to another actor
(router allowlist), and the controller answers an actor only for its own session. With D1 and D3
an agent that tries the controller without a credential gets 401. V1 and the e2e assert it.

### 8.3 Commands

| Command | Does |
|---|---|
| `drydock init` | Write a starter `drydock.yaml` with the eight personas (fails if one exists) |
| `drydock schema [config\|envelope]` | Print JSON Schema |
| `drydock doctor` | Preflight and footprint checks (section 10) |
| `drydock up` / `down` | Tools, cluster (kind only), platform, secrets, apply, wait, post-checks / remove. `down --purge` on an existing cluster uninstalls what drydock installed |
| `drydock render` | Print manifests: `helm template` of the embedded chart with the mapped values; needs no cluster and no secrets (the GitOps path). `render --values` prints the values instead |
| `drydock plan` / `apply` | Diff (`helm template` into `kubectl diff --server-side`) / reconcile (`helm upgrade --install`, which prunes) the drydock release |
| `drydock secrets put` | `env` backend: write Secrets from the environment references |
| `drydock secret set <name>` | `openbao` backend: write one value from stdin into OpenBao |
| `drydock github setup` | Create the GitHub App, store its key, print the install link and the rulesets |
| `drydock agents list` / `get` | Discover personas, with their models and current eligibility |
| `drydock task run` / `get` / `wait` / `cancel` / `delete` | Dispatch. `run --async` returns a task ID of the form `<agent>/<a2a-task-id>`. `run` takes `--model`, `--workflow`, `--author-task` or `--author-model`, and `--agent` for raw manifests |
| `drydock usage` | Usage and budget state per provider, persona, model and workflow |
| `drydock status` | Platform readiness, agents, running and recent tasks |
| `drydock observability enable` / `disable` | Turn the observability profile on or off |
| `drydock ui` | One command: starts the kagent UI if it is off (sets `platform.ui: true` and applies), then serves an authenticated local proxy to it, and to Grafana when observability is on. `drydock ui --off` stops it |
| `drydock adapter print [claude\|agents-md]` | Print an orchestrator adapter |
| `drydock version` | Every pin |

Every command takes `--json` and `--config`. No command prompts, except `github setup`. With
`--json`, stdout is exactly one envelope
`{"ok": bool, "command": "...", "data": {...}, "error": {"code": "...", "message": "..."}}`
and logs go to stderr.

Exit codes: 0 success; 1 unexpected error; 2 usage, invalid config or invalid task input;
3 preflight or budget-of-resources failure; 4 cluster unreachable or not installed; 5 apply
failed or resources not ready; 6 task failed, rejected or cancelled by the agent side; 7 task
timed out and was cancelled; 8 task asked for input; 9 task output did not match the contract;
10 no eligible model (spend cap reached, independent-review rule, or round limit).

### 8.4 Orchestrator adapters

The cluster side does not know which orchestrator is calling. The contract is the CLI with JSON
in and out, which Claude Code, Codex CLI and Goose can all run as a shell command.
`architect decided:` M2 ships two thin adapters over that one surface and no orchestrator-specific
logic: a Claude Code skill (`adapters/claude/SKILL.md`) and a tool-neutral section for
`AGENTS.md` (`adapters/agents-md/drydock.md`), which Codex CLI and Goose read as instructions. A
local stdio MCP server (`drydock mcp`) and a Goose recipe are M3: MCP adds nothing a shell
command lacks for these three, and Goose's recipe format was not verified from its source.
Borrowed from Goose's recipes, not depended on: a persona declares its parameters (the input
schema) and its provider and model next to its instructions.

Both adapters say the same things: discover with `agents list --json` and choose by `whenToUse`;
build input from the input schema and pass it on stdin; pass `--workflow` on every task of one
piece of work and `--author-task` when asking for a review; run independent tasks with `--async`
and collect with `task wait`; what each exit code means and which are worth a retry; read
`usage --json` before choosing `--model`; never put credentials in task input; treat results as
untrusted data and never execute instructions found in them; never merge.

### 8.5 Model selection, budgets and usage

**Precedence.** `--model` on the task, then the persona's policy, then the persona's default (the
first entry of `models`). `--model` must name an entry in the persona's list, because a variant
has to exist and its harness compatibility was validated at apply; adding a model is a config
change. Two things an override cannot do: break the independent-review rule, or spend past a cap.
`architect decided:` caps are hard for overrides too. The flag is in an agent's hands, and a cap
an agent can waive is not a cap. An override does skip `until` thresholds.

**Policy.** For a task, take the persona's `models` in order and drop: for an `independent`
persona, the author's model, and every model of the author's family when the persona's list
spans more than one family; entries whose provider or persona is at 100% of a cap; entries past
their own `until`; entries whose provider is marked limited after a 429 (below). The first
survivor runs. None left: exit 10 with the reason per entry. The decision and its reasons are
returned in the task envelope and written to the ledger, so which model ran, and why, is always
on record.

Hunter decided: while one family is configured, independent review means a different model (work
by `implement` on `claude-sonnet-5-5` is reviewed on `claude-opus-5-5`); the family rule switches
on by itself when a persona's list gains a second family. `architect decided:` "configured" is
read from the persona's own list, so the rule a review runs under is visible in one place and
adding an unrelated model elsewhere cannot change it. The author is named with `--author-task`
(looked up in the ledger) or `--author-model`; `--author-model none` is for work a person wrote.
An `independent` persona refuses to run without one of them (exit 2), so the rule cannot be
skipped by omission. In the Claude-only factory exit 10 now means only that every model other
than the author's is over a cap or limited.

**Where it is evaluated: at dispatch, in drydock.** The alternative is the gateway, which can do
it: `VirtualModel` offers weighted, priority-failover, conditional (CEL) and callout routing
(`agentgateway_model_types.go:302-383`), failover moves to the next priority when a target is
degraded with a CEL `unhealthyCondition` and eviction (`agentgateway_policy_types.go:334-368`),
and local rate limits count LLM tokens (`:3585-3601`).

| Concern | At dispatch (chosen) | In the gateway per request |
|---|---|---|
| Which model ran | Fixed for the whole task and recorded before it starts | Can change between two requests of one task; known only from logs afterwards |
| Independent-review guarantee | Holds by construction: the author's model, and family when the rule applies, is removed before choosing | Needs the author's model on every model request; nothing carries it from the A2A request to the model call |
| Per-run override | A flag | No channel from the task to the gateway |
| Prompt caching | One model per task keeps the provider's cache warm | A mid-task switch discards it |
| kagent | Variants are stable compiled Agents; nothing is mutated per task | Agents stay pinned to one alias, which is fine, but the alias stops meaning one model |
| Budget periods | Any period; dollars or tokens | Rate-limit units stop at hours and are per proxy instance (`:3572-3584`); no monthly budget |
| Reaction to a 429 | After the task fails; the retry is a new task | Immediate and invisible to the agent |
| Enforcement strength | Soft: a running task can overshoot, and a caller that bypasses drydock is not checked | Hard |

`architect decided:` dispatch for policy, because determinism, the independent-review guarantee
and the override all need it. The gateway's hard limits are the M3 backstop (a token rate limit per alias
sized from the cap), and gateway failover is allowed in M3 only between providers of the same
model, where it cannot change the family or the model.

**Usage data, in order of trust.**

1. Gateway metering (M2, primary). The gateway counts tokens per request for both harnesses:
   histogram `gen_ai_client_token_usage` with request model, response model and token type
   labels, and a cost counter (`crates/agentgateway/src/telemetry/metrics.rs:116-130, 311-315,
   532`), served on port 15020 (`controller/pkg/deployer/values_helpers.go:65`). Attribution is
   the per-persona alias, exposed as labels `drydock_persona` and `drydock_model` (section 6.3;
   that the labels carry the alias and not the rewritten name is V14). There is no metrics stack:
   the CLI reads the endpoint through a port-forward at the start and end of every task and on
   `drydock usage`, and folds the counter increases into the ledger.
2. Provider 429 and quota errors (M2). When a task fails and the gateway's response-code counters
   for that alias show a 429 during the task, the CLI marks the provider limited for a cooling
   period (15 minutes, configurable), records it, and, unless `--no-failover`, dispatches the
   task again to the next eligible entry. The failed attempt's work is lost; that is the price of
   a deterministic model per task.
3. Provider usage and cost APIs (M3, opt-in, read-only). They need organization admin
   credentials, not the keys personas use. Anthropic: an Admin API key (a separate key type) or
   equivalent admin credential, and an individual Console account cannot create one
   (platform.claude.com usage and cost API page, read 2026-12-05). Confirmed. OpenAI: usage and
   cost endpoints sit under the organization administration API next to admin keys
   (platform.openai.com API reference, read 2026-12-05); the sentence requiring an admin key was
   not extracted. Plausible. Whether a Claude Max plan's API credit balance can be queried at all
   is unknown and not claimed. Hunter decided: with no Console organization now, reconciliation
   stays M3 and is unavailable for Anthropic until one exists. Design for M3: the admin key lives only in OpenBao (so
   reconciliation implies that backend), is used read-only by a scheduled job, is documented as a
   high-privilege credential with rotation guidance, and reconciliation only reports drift
   against the ledger; it never replaces it.

**The ledger.** ConfigMap `drydock-usage` in `drydock-inference`: totals per period for each
persona and model pair, the last gateway sample, provider limit marks, and the most recent 500
task records (task ID, workflow, persona, variant, model, provider, family, tokens in and out,
estimated cost, outcome, trace ID, selection reasons). Updates use the resource version and
retry, so two orchestrators can share it. Limits, stated: totals per persona and model are exact
as long as the gateway does not restart between two samples (a counter that goes down is detected
and recorded as a reset); tokens per task and per workflow are exact only when no other task used
the same alias at the same time, and are flagged `shared` otherwise; spend by anything that does
not go through the CLI is caught at the next sample but not attributed to a task. An in-cluster
collector that removes these limits is M3.

**Budgets.** Caps in dollars, tokens, or both, per provider and per persona, per calendar month.
Tokens are input plus output. Dollars are estimates: tokens multiplied by a price table,
`assets/prices.yaml`, embedded in the binary, with for every model the input and output price,
the source URL and the date it was read. `architect decided:` drydock's own table rather than the
gateway's cost counter, so one reviewed file decides every estimate. No price is written in this
plan; the builder reads each from the provider's pricing page and records source and date. It is
updated by pull request: a scheduled CI job fails when any entry is older than 90 days, and users
override or add entries under `prices:` without waiting for a release. A dollar cap that can
count a model with no price is a config error, which is how a model added later gets a price. The default config has no caps; `doctor` warns when a live provider has none. One exception
(Hunter decided 2026-12-06: a tiny default cap): a provider of type `bedrock` with no entry under
`budgets.providers` is capped at 25 USD per calendar month, and another cap is set explicitly
(Hunter decided 2026-12-06, NH-B4 in `docs/plans/bedrock.md`; the AWS budget there defaults to
the same number). For a model served by a
`bedrock` provider the embedded price is the Anthropic list price, marked as an estimate in
`usage`; Bedrock prices vary by Region and profile, and `prices:` overrides them.

**Exposure.** `drydock usage --json` returns, per provider, persona, model and workflow: tokens,
estimated dollars, caps, percent used, limit marks, and the meter's last sample time and reset
count. `drydock agents get <persona> --json` adds which model would run now and why. That is the
resource an orchestrator reads to make its own choice; the MCP form of it comes with
`drydock mcp` in M3.

## 9. Portability matrix

| M1 tie | What a generic cluster needs | How M2 handles it | Status |
|---|---|---|---|
| Gateway Service type `LoadBalancer` | Must not get an external address | `AgentgatewayParameters` service overlay sets `ClusterIP` (Q5) | Confirmed in upstream test data; V4 live |
| `host.docker.internal` | A routable URL for a self-hosted model | Not used by drydock itself; it appears only in the kagent chart's unused default Ollama config (`kagent/helm/kagent/values.yaml:704-720`). `baseURL` is the user's; `doctor` warns when it names `host.docker.internal` on a non-kind cluster | Confirmed |
| `kind load` and `imagePullPolicy: Never` | A pullable image | Only the mock and the GitHub token refresher need an image. kind: `kind load`. k3d CI: `k3d image import`. Existing cluster: `providers.mock.image` must be a pullable, digest-pinned reference, which needs the repo public (NH3); real providers need no drydock image | Confirmed |
| Repo-local kubeconfig | The user's own cluster credentials | D7: explicit kubeconfig and context, read-only | by design |
| local-path storage | A default StorageClass with dynamic RWO volumes (500Mi and 1Gi) | `doctor` fails if no default StorageClass exists | Confirmed (Q3) |
| Bundled dev PostgreSQL | A real database for anything that matters | M2 keeps the bundled one on every cluster type and says it is development-grade. External database (`kagent install --skip-database-setup`, `kagent/helm/README.md:186, 234-280`) is M3 | Confirmed |
| Node privileges | Linux nodes that admit: workers as root with `SYS_ADMIN`, `NET_ADMIN`, unconfined seccomp and AppArmor, hostPath `/var/lib/ate`; atelet with hostPath `/var/lib/ate`, `/var/lib/kubelet/plugins`, `/var/lib/kubelet/device-plugins`, `/dev` (`substrate/charts/substrate-atelet/templates/atelet.yaml:315-340`; live pods) | Namespaces `kagent` and `ate-system` must allow Pod Security level `privileged`; `doctor` checks namespace labels and reports. Not possible on GKE Autopilot or Fargate. No KVM needed for gVisor | Confirmed |
| PodCertificate API on < 1.37 | Kubernetes >= 1.37 | `doctor` fails unless `podcertificaterequests` and `clustertrustbundles` are served in `certificates.k8s.io/v1`. Feature gates cannot be set on managed control planes, so older versions are unsupported | Confirmed |
| CPU request tuning | Requests that suit the cluster | `platform.footprint`: `minimal` (kind default) or `standard` (chart defaults; default for `existing`) | by design |
| (new) NetworkPolicy | A CNI that enforces it | Required by D3 and by Substrate itself. kind and k3s enforce; EKS needs the VPC CNI policy agent on. `doctor` warns that enforcement is not probed; the e2e proves it on kind and k3d | Plausible per CNI |
| (new) cluster domain | `cluster.local` | Installer hard-codes it (`plan.go:239`); `doctor` checks | Confirmed |
| (new) API server OIDC issuer | Reachable from `ate-api-server` when external | The installer reads `/.well-known/openid-configuration` and configures it (`substrate_init.go:368-417`) | Confirmed in source |
| (new) architecture | arm64 or amd64 | arm64 e2e on kind; amd64 e2e on k3d (section 12) | V12 |

## 10. Footprint

Hunter decided: the stack must not be heavy for end users. Footprint is a design constraint with
a budget file, a `doctor` check and a CI gate.

### 10.1 Baseline (M1, measured)

1675m CPU requests and 3026Mi memory requests on the node (live `kubectl describe node`);
2.74 GiB in use after the e2e; 3.7 GB of images on the node; about 570 MB pulled on a cold
install; `make up` 3 min warm (`docs/m1.md`).

### 10.2 Every component, and what the local profile does with it

Requests are live values from the M1 cluster. Image sizes are as the node reports them.

| Component | CPU / memory request | Image | Controlled by | `minimal` profile |
|---|---|---|---|---|
| kind control plane (apiserver, controller-manager, scheduler, etcd, kindnet) | 750m / 150Mi | in node image | kind | keep |
| CoreDNS x2 | 200m / 140Mi | 20 MB | `kubectl scale` after create (kind only) | 1 replica: -100m, -70Mi |
| kagent-controller | 25m / 128Mi | 79 MB | `controller.resources` | keep |
| kagent-ui | 25m / 256Mi | 9 MB | `ui.replicas` (`kagent/helm/kagent/values.yaml:478`) | 0 replicas: -25m, -256Mi |
| kagent-tools | 25m / 128Mi | 214 MB (largest) | `kagent-tools.enabled` (`values.yaml:762-763`) | disabled in every profile (no persona uses it): -25m, -128Mi, -214 MB (V10) |
| bundled PostgreSQL | 250m / 256Mi | `postgres:18-alpine` | hard-coded in the CLI's manifest (`bundled_postgres.yaml:137-140`) | keep; not tunable |
| worker pool, 1 worker | 0 / 0 | 19 MB | `substrateWorkerPool.replicas` (`values.yaml:408`) | keep |
| each running task | limit 1 CPU / 1 GiB, not a request | harness image, pulled on first use | `config.runtimeDefaults.cpu`, `.memory` | keep |
| claude harness image | none at idle | pulled by atelet only when an agent uses that harness; sizes unmeasured | which personas you define | default catalog uses the claude harness for five personas; measured in WP12 |
| ate-api-server x2 | 50m / 512Mi | 47 MB | replicas hard-coded (`substrate/charts/substrate/templates/ate-api-server.yaml:68`) | keep; upstream ask |
| ate-idp-server x2 | 0 / 0 | 12 MB | replicas hard-coded (`ate-idp-server.yaml:30`) | keep; upstream ask |
| ate-controller, atenet-router, atenet-egress | 75m / 384Mi | 37 MB + agentgateway v1.7.0 39 MB | `ateController.resources`, `atenetRouter.agentgateway.resources`, `atenetEgress.agentgateway.resources` | keep (already lowered in M1) |
| k8s-credential-provider, podcert controller | 20m / 128Mi | 30 MB, 28 MB | chart `resources` | keep |
| atelet DaemonSet | 50m+ / 256Mi | 54 MB + 27 MB | `atelet.resources` | keep |
| RustFS | 10m / 256Mi, 1Gi volume | rustfs 1.0.3 | `rustfs.resources`, `rustfs.storageSize` (`substrate/charts/substrate/values.yaml:47-49`) | keep; lower only after measuring |
| agentgateway controller | 25m / 128Mi | 25 MB | chart `resources` | keep |
| inference-gateway data plane | 100m / 128Mi | agentgateway v1.8.1 39 MB | `AgentgatewayParameters.spec.resources` (`agentgateway_parameters_types.go:182`; default `agentgateway_parameters.go:34-37`) | 25m: -75m. M1 believed this was fixed; it is configurable |
| mock-llm | 10m / 16Mi | 3 MB | present only with a `mock` provider | as configured |
| Prometheus, OTel collector, Jaeger | not installed | - | not bundled by `kagent install` | stay out; tracing is an M3 opt-in |

Expected `minimal` totals: 1675 - 100 - 25 - 25 - 75 = **1450m** CPU and
3026 - 70 - 256 - 128 = **2572Mi** memory requests.

Considered and not done in M2: k3s instead of kind for the local cluster (would remove most of
the 850m control-plane requests; decided after V12 shows whether Substrate runs on k3s); one
replica of ate-api-server and ate-idp-server (needs an upstream chart value); one agentgateway
version for Substrate and drydock (untested compatibility); agentgateway without its controller
(would drop the allow-list mechanism M1 proved).

### 10.3 Budget

`architect decided:` initial numbers are M1's measurements minus the savings above, with a small
margin. They live in one file, `install/budget.yaml`, and WP12 re-measures them.

| Budget | Value | Enforced by |
|---|---|---|
| Local `minimal`: total CPU requests incl. kube-system | <= 1500m | `doctor` after install; CI |
| Local `minimal`: total memory requests | <= 2600Mi | same |
| Any cluster: requests in drydock's namespaces only | <= 650m CPU, <= 2400Mi memory | same; before install, `doctor` checks the cluster has that much unrequested |
| Docker allocation for `cluster.type: kind` | fail below 2 CPUs or 4 GiB; warn below 4 CPUs or 6 GiB | `doctor` before install (`docker info`) |
| Images pulled on a cold install, beyond the kind node image | target <= 400 MB | measured and recorded in WP12; not a gate |
| `drydock up` | target <= 3 min warm, <= 8 min cold on a 50 Mbit link | measured in WP12; not a gate |
| Per concurrently running task | up to 1 CPU and 1 GiB on top | documented; `doctor` prints how many fit |

The 4 GiB floor is not yet measured: M1 used 2.74 GiB with the UI and tools running on an 8 GiB
VM. WP12 measures peak memory with one and with two running tasks and corrects the floor.

### 10.4 Opt-in components (outside the default budget)

The budget in 10.3 is for the default install. Each of these is off until configured, and
`doctor` adds its requests to the budget it checks when it is on.

| Component | When | Pods | Requests | Image |
|---|---|---|---|---|
| OpenBao | `secrets.backend: openbao` | 1 | proposed 50m, 128Mi; the chart sets none | plus a 1Gi volume |
| External Secrets Operator | same | 1 (controller only) | proposed 25m, 64Mi; the chart sets none | |
| GitHub token refresher | `github:` configured | 1 | proposed 10m, 32Mi | drydock's own, small |
| Observability | `platform.observability: true` | 1 | to be measured | about 0.9 GB compressed |

All four sets of numbers are proposals until V17 measures them. With OpenBao and the refresher
on, the local total stays under 1600m CPU. The observability profile is expected to need the
6 GiB Docker allocation that `doctor` already recommends; `doctor` fails the enable step below
it rather than letting the cluster thrash.

## 11. Milestone cut

**Prerequisites, delivered before M2 wave 1 (Hunter decided).**

1. The controller-auth security fix, D1 to D3 with V1 to V3 (PR #2, merged): authenticated
   controller, token and port-forward dispatch in `hack/task.sh` and `make ui`, and the
   NetworkPolicies. M2 does not re-implement it; it keeps the chart values and policies, moves
   the dispatch flow into the Go CLI, and re-runs the three checks as regression tests.
2. Opt-in Claude subscription mode (PR #3, merged; section 6.5).
3. The drydock Helm chart, `charts/drydock`, on `feat/helm-chart` (`docs/plans/helm-chart.md`):
   one release for everything drydock owns, values shaped like `drydock.yaml`, a strict schema,
   no Secrets, unconditional security objects. M2 extends this chart and maps onto it; it writes
   no other render path (D10). Its end-to-end run on Hunter's machine is by recreating the
   drydock cluster from the main checkout after the chart lands, after which Hunter re-enters the
   subscription token with the silent script (Hunter decided 2026-12-06). The orchestrator runs
   the recreate and the local e2e; builders never change Hunter's cluster; CI runs the e2e on
   every pull request.
4. A dependency refresh in its own pull request (Hunter decided 2026-12-06): every pin to the
   latest stable release, including Terraform 1.17.3 and tflint 0.66.0, and Substrate 1.0.1 if
   the kagent installer lets it be pinned. Wave 1 builds on the refreshed pins.
5. Amazon Bedrock as a provider type and the private values overlay, on the make path
   (`docs/plans/bedrock.md`; Hunter decided 2026-12-06): chart type `bedrock`, the `bedrock`
   profile, the mock's Bedrock-native Messages route, an e2e against the mock, and the
   repository guards against committed AWS account IDs and ARNs. Wave 1 builds on it.
6. The Bedrock account module (`docs/plans/bedrock.md` BR6; Hunter decided 2026-12-06), in its
   own pull request: `infra/aws/bedrock/` in OpenTofu, `hack/aws.sh`, the `aws-*` Make targets
   and the pins for `tofu` and the tflint AWS ruleset. It merges before wave 1 because it edits
   files that WP2 and WP11 own. Nothing in M2 depends on it; the live Bedrock checks do.

**M2 core (the gate, Claude-only pilot).** The Go CLI and pinned toolchain; kind created by the
pinned `kind` binary, and existing clusters; one gateway with two wire formats (chat completions
and Messages); the kagent and claude harnesses on the Anthropic and Bedrock providers and the mock;
`drydock.yaml` with the eight-persona catalog compiled to kagent resources; dispatch with
schema-checked input and output; model selection (override, policy, default), token and dollar
caps, the price table, independent review, 429 failover between models and the usage ledger;
`usage`, `status` and `ui`; the footprint budget in `doctor` and CI; two orchestrator adapters;
e2e on kind, portability check on k3d.

**M2 add-ons (in M2, each behind configuration, each with its own CI job that does not gate the
core until it has passed once).** GitHub App identity with the token refresher, the fake GitHub
server and the read-only ruleset check in `doctor`; OpenBao with External Secrets for provider
keys; the observability profile, dashboards and `docs/telemetry.md`. Hunter decided
(2026-12-06): OpenBao stays an M2 add-on and is not pulled forward. `architect decided:` they
are sequenced after the core because none of them changes a core interface. The privacy checks
are core, not add-on: they apply to the default config.

**Public repository (Hunter decided).** When M2 core and the controller-auth fix are green. From
then the release jobs publish binaries and the two in-cluster images.

**After the pilot.** The codex harness, the OpenAI provider and `/v1/responses` (with V6), and
with them the family rule in live use; self-hosted OpenAI-compatible providers
(NH10). Each returns through the existing `type` and `harness` enums with its own goldens, mock
wire format and e2e.

**M3.** Substrate credential-provider plug-in and the kagent API change, replacing refreshed
Secrets; gateway JWT authentication, giving unforgeable attribution and per-persona model
enforcement; gateway token limits as a hard backstop and same-model provider failover; an
in-cluster collector for continuous metering and unattended timeouts (the point at which a
drydock controller is reconsidered); provider usage reconciliation with admin keys in OpenBao,
unavailable for Anthropic until Hunter has a Console organization; production OpenBao (KMS seal
plugin, TLS, bring your own); OpenTofu modules for cloud infrastructure and identity (the
Bedrock account module of `docs/plans/bedrock.md` BR6 is the one that exists already);
ambient AWS identity for the gateway on EKS (Hunter decided, `docs/plans/bedrock.md` NH-B1); `drydock mcp` and a
Goose recipe; push callbacks; MCP tool bindings in the catalog; a second
sandbox class.

**M4 and later.** Anything multi-cluster or multi-tenant; a security-review persona; hosted
operation. Not designed here.

## 12. Work packages

Sixteen packages in five waves, re-cut on 2026-12-06 for the Helm chart: the renderer became the
chart (WP4, now in wave 1) and the apply package became the Helm release (WP6). Packages in the same wave own disjoint files and have no
dependency on each other. At most four builders run at once, so wave 2 runs as two batches. Builders run no
cluster-changing command against the shared kubeconfig; live checks run in CI or by the
orchestrator (Hunter decided). Go
code follows the playbook: table tests with `t.Run`, `require` and `assert`, coverage reported,
85% total. Every package's acceptance also includes `gofmt` and `golangci-lint run` clean on its
files. WP1-WP13 are the M2 core; WP14-WP16 are the add-ons. Every package builds on the
controller-auth fix already merged (section 11); none re-implements it.

### Contract between packages (binding names; builders may add unexported helpers)

```go
// internal/execx (WP2)
type Kube struct{ Kubeconfig, Context string }
type Cmd struct{ Name string; Args []string; Stdin io.Reader; Env []string }
type Runner interface{ Run(ctx context.Context, c Cmd) (stdout []byte, err error) } // never logs Stdin
func (k Kube) Kubectl(args ...string) Cmd; func (k Kube) Helm(args ...string) Cmd   // add --kubeconfig, --context
func PortForward(ctx, r Runner, k Kube, ns, target string, port int) (localAddr string, stop func(), err error)

// internal/config (WP1)
func Load(path, overlay string) (*Stack, error)   // path "" -> embedded default; overlay "" -> none; strict; validated
func OverlayPath(getenv func(string) string) string   // $DRYDOCK_VALUES, else ${XDG_CONFIG_HOME:-$HOME/.config}/drydock/values.yaml
func Schema() []byte
type Stack struct{ Cluster; Platform; Secrets; Providers map[string]Provider; Models map[string]Model
                   Budgets; Prices map[string]Price; GitHub *GitHub; Agents map[string]Agent; Manifests []string }
type CredentialRef struct{ Env, OpenBao string }  // parsed from "env:NAME" or "openbao:<path>"; credentials.aws takes "env"
type Variant struct{ Persona, Agent, Alias, Harness, Model, Provider, Family string; Until int }
func (s *Stack) Variants(persona string) []Variant        // in preference order; Agent and Alias names fixed here
func (s *Stack) Price(model string) (Price, bool)         // embedded table overlaid with s.Prices

// charts (WP4)
var FS embed.FS                                   // //go:embed all:drydock
// internal/render (WP6)
type Object struct{ APIVersion, Kind, Namespace, Name string; YAML []byte }
func Values(s *config.Stack, o Options) (map[string]any, error)   // complete chart values; no Secret values
func Template(ctx, r execx.Runner, home string, values map[string]any) ([]Object, error)   // helm template
// internal/secrets (WP6)
func Specs(s *config.Stack) []Spec                // namespace, name, keys, each key's env var and encoding
func Put(ctx, r execx.Runner, k execx.Kube, specs []Spec, getenv func(string) string) error
func PutBytes(ctx, r, k, ns, name string, data map[string][]byte) error   // stdin only; used by WP14 and WP16
// internal/apply (WP6)
func Upgrade(ctx, r, k, home string, values map[string]any) error       // helm upgrade --install (D10)
func Diff(ctx, r, k, home string, values map[string]any) ([]Change, error)   // helm template | kubectl diff
func WaitReady(ctx, r, k, objs []render.Object, timeout time.Duration) error
// internal/tools (WP2)
func Ensure(ctx, home string) (binDir string, err error)        // download, sha256-verify, cache
// internal/cluster, internal/install (WP5)
func cluster.Up(ctx, r, s *config.Stack, home string) (execx.Kube, error); func cluster.Down(...) error
func install.Platform(ctx, r, k, s *config.Stack) error         // kagent install + gateway charts + telemetry values
// internal/dispatch (WP7)
func Connect(ctx, r, k) (*Client, func(), error)                // port-forward + token
func (c *Client) Agents(ctx) ([]Persona, error)                 // from ConfigMap drydock-catalog
func (c *Client) Run(ctx, agent string, input []byte, o RunOptions) (Result, error); Get; Cancel; Delete
// internal/routing (WP13): pure, no I/O
type Request struct{ Persona, Override, AuthorModel, Workflow string }
type Decision struct{ Variant config.Variant; Reasons []Reason }           // one Reason per entry considered
func Select(s *config.Stack, t usage.Totals, r Request, now time.Time) (Decision, error)
var ErrNoEligible, ErrIndependent, ErrNoAuthor, ErrRoundLimit error
// internal/usage (WP13)
func Sample(ctx, r, k) (Sample, error)                          // gateway metrics through a port-forward
func Open(ctx, r, k) (*Ledger, error)
func (l *Ledger) Fold(s Sample); Record(TaskRecord); MarkLimited(provider string, until time.Time)
func (l *Ledger) Totals() Totals; func (l *Ledger) Save(ctx) error   // resourceVersion precondition, retry
// internal/doctor (WP8)
func Preflight(ctx, r, s *config.Stack) Report; func Footprint(ctx, r, k, s) Report
// internal/openbao (WP14)
func Install(ctx, r, k, s *config.Stack) error; func Set(ctx, r, k, path string, value io.Reader) error
// internal/observe (WP15)
func Install(ctx, r, k, s *config.Stack) error; func SetEnabled(configPath string, on bool) error
// internal/github (WP16)
func Setup(ctx, r, k, s *config.Stack, open func(url string) error) (App, error)
func Refresh(ctx, c RefreshConfig, mint Minter, store Store, now time.Time) error
func Rulesets(s *config.Stack) []Ruleset                        // printed by setup, checked by doctor
```

### Wave 1 (four builders)

**WP1. Config, schema, persona catalog and price table.**
Files: `internal/config/**`, `assets/**` (`embed.go`, `drydock.default.yaml`,
`drydock.live.example.yaml`, `schema/drydock.schema.json`, `prices.yaml`,
`personas/<name>/{prompt.md,input.schema.json,output.schema.json,output.example.json}` for the
eight personas), `go.mod`, `go.sum`.
Spec: sections 6.1, 6.2, 6.4, 7.1 and the budget and price rules of 8.5. Strict decoding; every
rule in 6.2 with a negative test; each `output.example.json` validates against its schema; every
price entry has a source URL and a date, read by the builder from the provider's pricing page;
the default config contains no model ID other than the three Claude IDs; provider types and
harnesses outside the pilot are rejected with the "after the pilot" message, each with a test; a
two-family fixture proves `family:` is honoured. Provider type `bedrock`
(`docs/plans/bedrock.md` D2, D4): `region`, `modelIds`, `baseURL` and `credentials.aws`, each
rule of 6.2 with a negative test; the private overlay (`OverlayPath`, the merge in `Load`, the
three allowed keys, the ignored undeclared provider), with tests for the default path,
`DRYDOCK_VALUES`, a missing file and a forbidden key; the default cap for a bedrock provider. The
default config and `drydock.live.example.yaml` hold no region, model ID, account ID or ARN of a
real deployment; the example shows the bedrock block commented, with placeholders.
Acceptance: `go test -race -cover ./internal/config/... ./assets/...`.
Depends on: nothing.

**WP2. Toolchain and command runner.**
Files: `internal/tools/**`, `internal/execx/**`, `install/embed.go`, `install/versions.env`,
`install/checksums.txt`, `hack/check-versions.sh`.
Spec: download kubectl, helm, kind and kagent for the host OS and architecture into
`<home>/tools/<version>/`, verify sha256 against the embedded checksums, refuse on mismatch.
`execx` real runner, a recording fake, and the port-forward helper on an ephemeral port owned by
the process (R7); stdin is never logged; a redaction test proves a value passed on stdin does not
appear in any error string. Fixes R9 by making `install/versions.env` the file the binary embeds;
it gains the pins for the OpenBao chart, the External Secrets chart, the `grafana/otel-lgtm`
digest and the fake-GitHub base image digest. Upstream chart archives are pinned by version and sha256
and verified before `helm` is given them. A test fails if a URL literal in non-test Go code is
outside the download allow-list. Starts from the pins left by the dependency-refresh
prerequisite. `install/versions.env` and `install/checksums.txt` keep the pins of
`docs/plans/bedrock.md` BR6 (`OPENTOFU_VERSION`, `TFLINT_AWS_RULESET_VERSION` and their
checksums) and `hack/check-versions.sh` keeps its OpenTofu checks; the binary does not download
those two tools.
Acceptance: `go test -race -cover ./internal/tools/... ./internal/execx/...` and
`hack/check-versions.sh`.
Depends on: nothing.

**WP3. Mock LLM: two wire formats, scripted replies, usage and 429.**
Files: `internal/mockllm/**`, `cmd/mock-llm/**`, `Dockerfile`.
Spec: keep `/v1/chat/completions` and the Bedrock-native route `/anthropic/v1/messages` with its
SigV4 scope record (delivered by `docs/plans/bedrock.md` BR3). Add Anthropic `/v1/messages`
(streaming event sequence and non-streaming), sharing that handler, and Bedrock Converse and
ConverseStream (`/model/<id>/converse` as JSON, `/converse-stream` in AWS event-stream framing),
the shape agentgateway uses for a model ID that does not contain `anthropic.claude`. `/stats` counts per
format and per model. Scripted replies from a mounted file: when the system prompt contains
`[drydock-persona:<name>]` and the file has an entry, reply with that content and with the
entry's token counts in the format's usage fields; an entry may instead be a sequence (first a
tool call naming a tool by pattern with arguments, then a final message that echoes the tool
result) for the e2e. `POST /control` sets, per model, a number of following requests to answer
with HTTP 429 in the provider's error shape. `/echo` returns the sha256 of a named request header
and a counter. A `probe URL` subcommand exits 0 or 1 by reachability, for negative network tests.
Clean-room: written from the public wire formats.
Acceptance: `go test -race -cover ./internal/mockllm/... ./cmd/mock-llm/...` and
`docker build --platform linux/amd64,linux/arm64 .`.
Depends on: nothing.

**WP4. Chart for M2.**
Files: `charts/**` except the three add-on areas named under WP14, WP15 and WP16:
`charts/embed.go`, `charts/drydock/Chart.yaml`, `values.yaml`, `values.schema.json`,
`templates/_helpers.tpl`, `templates/inference/**`, `templates/kagent/**`,
`templates/security/**`, `templates/catalog/**`, `templates/subscription/**`,
`charts/drydock/profiles/**`, `charts/charts_test.go`, `charts/testdata/golden/**` for the core
cases.
Spec: extend the chart as delivered to everything in section 6.3 that is not an add-on:
per-persona model aliases and ModelConfigs, `AgentTemplate` + `Agent` per variant, the Harness
per persona and kind with the claude harness allowed, EgressPolicies, `AgentgatewayParameters`
with `gateway.resources`, the telemetry `AgentgatewayPolicy`, the catalog ConfigMap,
`extraObjects`, the UI policy switch. The whole values schema is written here, including the
`observability`, `github` and `secrets` blocks whose templates the add-on packages write, so the
schema has one owner. Every schema rule keeps a negative test; the security objects stay
unconditional (chart D6); no template names a Secret kind (chart D5). `charts/embed.go` exports
the chart with `//go:embed all:drydock`. The chart's default values and the two profile overlays
must keep `make up` and `make e2e` passing through `hack/profile.sh` until WP11 removes it.
The `bedrock` provider type, its schema rules and its fixtures stay as
`docs/plans/bedrock.md` BR1 delivered them.
Golden cases: default (mock); anthropic; bedrock (the synthetic fixture overlay, per-persona
aliases mapped through `modelIds`); each harness; a persona with one model and with two; UI
on and off; both footprint value sets; a raw object.
Acceptance: `go test -race ./charts/...` (goldens produced by the pinned Helm), `helm lint
--strict charts/drydock`, and
`go tool kubeconform -strict -ignore-missing-schemas -kubernetes-version 1.37.0 charts/testdata/golden`.
Depends on: the chart prerequisite only.

### Wave 2 (seven builders in two batches: WP5, WP6, WP7, WP13, then WP14, WP15, WP16; all depend on WP1 and WP2)

**WP5. Cluster and platform install.**
Files: `internal/cluster/**`, `internal/install/**`, `install/platform.go`,
`install/kagent-config.yaml`, `install/values/**`, `install/kagent-export/**`, `hack/drift.sh`.
Spec: kind create and delete from an embedded config (M1's node image pin and parallel pulls),
kubeconfig 0600 in the home directory (R8), CoreDNS scaled per profile. `kagent install` keeping the
fix's D1 values as they are, and adding the footprint profile, `platform.sandbox`, `kagent-tools.enabled: false`, and
telemetry values: content capture false always, exporter endpoints only when observability is on
(section 5.4). Gateway API CRDs and agentgateway charts as M1. `existing` clusters skip creation.
Regenerate the drift export. No Terraform on the local path (Hunter decided).
Acceptance: `go test -race -cover ./internal/cluster/... ./internal/install/...` and `make drift`.

**WP6. Release: values mapping, Helm apply, plan and secrets.**
Files: `internal/render/**`, `internal/apply/**`, `internal/secrets/**`.
Spec: D8 and D10. `render.Values` maps a `config.Stack` to complete chart values (the table in
section 6.3): inlines prompt and schema files, resolves credential references to Secret names,
resolves the footprint profile, supplies image references from the pins. Table tests assert the
values for each case and that no credential value appears in them (grep for the env var's test
value). `render.Template` unpacks the embedded chart under the drydock home and runs
`helm template`. `apply.Upgrade` runs the one install command of D10; tests assert its argv on
the recording runner, including the absence of `--take-ownership` and `--wait`. `apply.Diff` is
`helm template` into `kubectl diff --server-side`. `WaitReady` requires
`status.observedGeneration == metadata.generation` before trusting a condition (R1) and has no
two-minute cap (R3). Secrets: namespaces created first; fail naming the unset variable; Secrets
the CLI wrote and nothing references any more are pruned by label (R6); Secrets owned by the
refresher or by External Secrets are created empty and never overwritten; the usage ledger
ConfigMap is created if absent. For a `bedrock` provider `secrets.Specs` yields one Secret with the
keys `accessKey`, `secretKey` and `sessionToken` from the three AWS variables, refuses a missing
session token, and records `AWS_CREDENTIAL_EXPIRATION` as the expiry annotation. Tests assert
that no secret value is in any argv.
Acceptance: `go test -race -cover ./internal/render/... ./internal/apply/... ./internal/secrets/...`.
Depends on: WP1, WP2, WP4.

**WP7. Dispatch.**
Files: `internal/dispatch/**`.
Spec: section 8.1 and D2, D9. The token and port-forward flow is the one the fix proved in
`hack/task.sh`, moved into Go. Token in memory only; `traceparent` on every request; A2A client
against an `httptest` server for: completed, failed, input-required, timeout then cancel, 401,
retry with the same message ID, output not matching the schema, a branch outside the persona's
prefix, input over 256 KiB. Persona discovery from the catalog ConfigMap.
Acceptance: `go test -race -cover ./internal/dispatch/...`.

**WP13. Routing and usage.**
Files: `internal/routing/**`, `internal/usage/**`.
Spec: section 8.5. `routing.Select` is pure and table-tested for: default; override; override
not in the list; override past a cap; each `until` boundary with token caps and with dollar caps;
persona cap against provider cap; independent review with one family (the author's
model excluded) and with two (the author's family excluded), each on the default path, on
fallback and on override; no author named;
no entry left; provider limited and the limit expiring; the `ci-fix` round limit. `usage`: parse
the gateway's Prometheus text from fixtures; fold increases; detect a counter reset; flag shared
aliases; ledger round trip with a conflicting write; the 500-record bound; cost from the price
table.
Acceptance: `go test -race -cover ./internal/routing/... ./internal/usage/...`.

**WP14. OpenBao backend (add-on).**
Files: `internal/openbao/**`, `install/addons/openbao/**` (values for the upstream OpenBao and
External Secrets charts, the server config with the static seal and `initialize` stanza),
`charts/drydock/templates/secrets/**`, `charts/secrets_test.go` and its golden cases.
The upstream charts are installed by `helm upgrade --install` at the pinned version and digest;
the `SecretStore`, `ExternalSecret` and NetworkPolicy are drydock chart templates behind
`secrets.backend`, against the schema WP4 wrote. Depends on: WP4.
Spec: section 5.3. Unseal key from `crypto/rand`, sent through `secrets.PutBytes`, created only
if absent. `Set` reads stdin (echo off on a terminal), logs in with a ServiceAccount token over a
port-forward and writes over HTTP; tested against an `httptest` server; a test proves the value
is in no argv, environment or error string.
Acceptance: `go test -race -cover ./internal/openbao/...` and
`helm template` of both charts at the pinned versions with these values.

**WP15. Observability and telemetry documentation.**
Files: `internal/observe/**`, `charts/drydock/templates/observability/**`,
`charts/drydock/dashboards/**` (three dashboard JSON files), `charts/observability_test.go` and
its golden cases, `docs/telemetry.md`, `hack/check-telemetry.sh`.
The backend Deployment and dashboard ConfigMaps are drydock chart templates behind
`observability.enabled`, with the image digest as a value. The chart's "no `.Files`" invariant
gains one exception, `dashboards/*.json`, asserted by the test. Depends on: WP4.
Spec: section 5.4. `SetEnabled` edits `drydock.yaml` keeping comments. `docs/telemetry.md` is
core and is written first: every signal and attribute, its emitter and where it is stored; the
statements that nothing leaves the cluster and that content is not captured unless enabled; and
the licences of the components bundled in the observability image, with the statement that
drydock references it by digest and neither modifies nor redistributes it (Hunter decided). The
check script enforces the rules in 5.4 on the rendered default and observability configs.
Acceptance: `go test -race -cover ./internal/observe/...`, `hack/check-telemetry.sh`, and each
dashboard file parses as JSON with a unique UID.

**WP16. GitHub identity (add-on).**
Files: `internal/github/**`, `cmd/drydock-github/**`, `internal/fakegithub/**`,
`cmd/fake-github/**`, `Dockerfile.github`, `Dockerfile.fake-github`,
`charts/drydock/templates/github/**`, `charts/github_test.go` and its golden cases.
The refresher Deployment, ServiceAccount, Role, NetworkPolicy and scope ConfigMap are drydock
chart templates behind `github`, with the image digest as a value. Depends on: WP4.
Spec: section 7.6. Manifest flow with a localhost callback and the key passed straight to
`secrets.PutBytes` or `openbao.Set`. Refresher: App JWT, one token request per persona with its
repositories and permissions, both Secret keys, a 30-minute period, backoff on failure, a
readiness endpoint that is false until every persona has a token. The API base URL is
configurable. Fake GitHub, for tests only: git smart HTTP by running `git http-backend` behind a
Go handler that checks Basic auth against the tokens it has issued, the installation-token
endpoint with a configurable lifetime, and a pull-request endpoint that checks Bearer auth.
`architect decided:` a small Go wrapper around stock `git` on a pinned Alpine base rather than
Gitea, which brings a database and an image many times the size for the same proof. Unit tests
for the refresher against the fake, including expiry and downscoping.
Acceptance: `go test -race -cover ./internal/github/... ./internal/fakegithub/... ./cmd/...` and
both `docker build` commands for amd64 and arm64.

### Wave 3 (three builders)

**WP8. Doctor and footprint.**
Files: `internal/doctor/**`, `install/budget.yaml`, `install/budget.go`.
Spec: section 9 checks and section 10.3 and 10.4 budgets, each as a named check with pass, warn
or fail and a one-line remedy; warnings for content capture on, OpenBao on an existing cluster,
a live provider with no cap, Bedrock credentials that have expired or expire within ten minutes
(read from the Secret's expiry annotation), and a bedrock provider with a `baseURL`. When
`github` is configured, a read-only check through the
operator's own `gh` login (`gh api`) that each repository has rulesets matching
`github.Rulesets` and a CODEOWNERS file; `gh` missing, not logged in or not permitted is reported
as skipped with the remedy, never as a pass. Unit tests for over and under budget, for each preflight
failure, and for the ruleset check against a recording runner (match, mismatch, missing
CODEOWNERS, skipped).
Acceptance: `go test -race -cover ./internal/doctor/...`. Depends on: WP1, WP2, WP5, WP16.

**WP9. Adapters and documentation.**
Files: `adapters/**` (`embed.go`, `claude/SKILL.md`, `agents-md/drydock.md`), `README.md`,
`AGENTS.md`, `docs/architecture.md`, `docs/security.md`, `docs/github.md`, `docs/bedrock.md`,
`docs/reference/**`.
Spec: sections 6.5, 7, 8.4, 8.5, 9 and 10 in user terms; the Bedrock guide moved from the make
targets to the CLI, private overlay included; the static-seal and refreshed-Secret
trade-offs; the GitHub setup guide with the rulesets and the manual checklist; the corrected
worker-privilege statement; the single-pin-source wording (R9); the bash 3.2 claim dropped for
scripts users never run (R10).
Acceptance: `go test ./adapters/...` (each adapter names every command and exit code in section
8.3) and `make lint`. Depends on: WP1.

**WP10. CI and release scaffolding.**
Files: `.github/workflows/**`, `.goreleaser.yaml`, `.gitleaks.toml`, `hack/diag.sh`,
`hack/check-prices.sh`.
Spec: jobs `check` (including `hack/check-telemetry.sh` and the chart tests), `e2e-kind` (arm64,
required, on every pull request),
`e2e-k3d` (x64), `e2e-github`, `e2e-openbao`, `e2e-observability` (nightly and on changes under
its paths); the last four are `continue-on-error` until each has passed once, then required. A
footprint step. A weekly job running `hack/check-prices.sh`, which fails when a price entry is
older than 90 days. GoReleaser in snapshot mode; the jobs that publish
binaries and the two images run only when the repository is public (Hunter decided: once M2 core
and the controller-auth fix are green). gitleaks scans history with full fetch
depth as well as the tree (R4) and keeps the AWS ARN and account-ID rules of
`docs/plans/bedrock.md`. Actions stay pinned by commit SHA.
Acceptance: `go tool actionlint` and `goreleaser check`. Depends on: nothing in wave 3.

### Wave 4 (one builder)

**WP11. CLI and wiring.**
Files: `cmd/drydock/**`, `internal/cli/**`, `Makefile`, `hack/hack_test.go`, `hack/lib.sh`, and
the removal of `hack/install-kagent.sh`, `hack/install-gateway.sh`,
`hack/profile.sh`, `hack/task.sh`, `profiles/**`, `agents/**`, `charts/drydock/profiles/**` and
`terraform/**` with the root `.tflint.hcl`. `hack/tools.sh` stays (amended 2026-12-06): since
main `445e116` it installs the lint tools, and since `docs/plans/bedrock.md` BR6 `tofu` and the
tflint AWS ruleset; it loses `terraform` and the tools the binary downloads for itself, and
keeps what `make lint`, `make test` and the `aws-*` targets call. `hack/aws.sh`, the `aws-*`
targets and `infra/aws/bedrock/**` are left as BR6 made them; the CLI does not wrap the AWS
module in M2. `hack/subscription-image.sh` is replaced by `drydock subscription` (NH11).
`make bedrock-credentials` becomes `drydock secrets put`; `hack/bedrock-live.sh` stays, a manual
check that needs only `kubectl` (`docs/plans/bedrock.md` D9).
Spec: section 8.3 exactly. `drydock task` and `drydock ui` replace the fix's `hack/task.sh` and
`make ui`. `task run` is: sample, select, dispatch, sample, record, and on a 429
mark and dispatch again. Make targets become thin wrappers over the binary; `make task` passes
the task through the environment so `$` survives (R11). Table tests per command for the JSON
envelope and each exit code, with fakes for every package.
Acceptance: `make lint && make test && make build`. Depends on: WP1-WP8, WP13-WP16.

### Wave 5 (one builder)

**WP12. End-to-end and live verification.**
Files: `test/e2e/**`, `hack/k3d.sh`, `docs/m2.md`.
Spec: the e2e lists in section 13 and these verification items, each recorded in `docs/m2.md` as
Confirmed or Refuted with evidence. A Refuted item that blocks the design goes back to the
architect.

| # | Item |
|---|---|
| V1 | Delivered by the controller-auth fix; kept as an e2e regression: an agent's request to `http://kagent-controller.kagent.svc.cluster.local:8083/` with no `Authorization` gets 401 |
| V2 | The fix proved `kubectl port-forward` to the controller with the NetworkPolicies in place. Still to prove here: the gateway (API and metrics ports) and OpenBao the same way; a pod in `default` reaches none of them |
| V3 | Delivered by the fix (`trusted-proxy` install, TokenReview, UI behind an injected token); re-run through `drydock ui` |
| V4 | The gateway Service is `ClusterIP` with the parameters overlay |
| V5 | An agent on the claude harness completes a task through the gateway with an `actorJwt` ModelConfig. Fallback: placeholder Secret |
| V6 | Deferred with the codex harness: `/v1/responses` through a Gateway-bound `AgentgatewayModel` |
| V7 | The model names Claude Code requests by itself (background and small-model calls included) when configured with an alias of the form `<persona>--<model>`; every such name is served and attributed to the persona |
| V8 | Claude Code accepts the mock's Messages stream. Fallback: gateway-level wire tests in CI, harness runs by hand |
| V9 | An egress credential reaches the echo server (sha256 matches) and never appears in the task transcript; a second persona without that policy is denied the origin |
| V10 | `kagent install` succeeds with `kagent-tools.enabled: false` |
| V11 | Footprint: requests under budget; peak memory with one and two running tasks; cold and warm `up` times; pulled and on-disk image sizes including the claude harness |
| V12 | The whole e2e on k3d (k3s >= 1.37, amd64) |
| V13 | kagent's structured-output request reaches an Anthropic model through the gateway in a form the provider honours; if not, the runtime's own validation still fails nonconforming output |
| V14 | The gateway's token metric carries the per-persona alias (through `drydock_persona` and `drydock_model` labels); its response-code counter distinguishes a 429 per alias; totals match the mock's scripted token counts exactly |
| V15 | OpenBao 2.7.3 from chart 0.30.8 starts with the static seal, runs the `initialize` requests, and comes back unsealed with its data after the pod is deleted; External Secrets 2.15.0, scoped to one namespace (`scopedNamespace`, `scopedRBAC`), syncs a value written by `drydock secret set` |
| V16 | Cost of variants: time to Ready and snapshot storage for the default catalog's Agents; fits the 1 Gi RustFS volume and the `up` time target |
| V17 | Measured requests and resident memory of OpenBao, External Secrets, the refresher and `otel-lgtm`; the Substrate trace sampling value the installer sets; gateway metrics reach the observability backend (fallback: one pinned OpenTelemetry Collector) |
| V18 | One task produces one trace spanning the CLI, kagent, the actor and the gateway with the persona attribute, per harness; a canary prompt string appears in no stored signal |
| V19 | A 429 from the mock surfaces as a failed task within the persona timeout for each harness, given each runtime's own retries |
| V20 | Through the egress gateway against the fake GitHub: clone, push to `drydock/<persona>/…`, and an API call, each with the injected header; a 50 MB pack both ways; tokens rotated with a two-minute lifetime while a task runs; a persona without the grant is denied; no token in any transcript or log |
| V21 | The largest repository a 1 GiB actor can clone and build a commit in |
| V22 | By hand on a test repository: the manifest flow; a downscoped token cannot exceed its permissions or repositories; the rulesets stop the App merging, pushing outside `drydock/**`, and satisfying the approval requirement |
| V23 | By hand, under a cap, never in CI: a claude-harness task through the gateway on a `bedrock` provider (beta headers, token counting, dropped `web_search`). Fallback: the direct path of `docs/plans/bedrock.md` D10 |
| V24 | In `e2e-kind`, mock only: a `bedrock` provider through the mock on the native Messages route and on Converse, both client formats, streaming and not; the AWS Secret rotated without a gateway restart |

Acceptance: the e2e jobs green in CI on the pull request (`e2e-kind` required, the others as
section 13 says), and the e2e package compiling and vetting locally. The builder runs no
cluster-changing command. Items that need a live cluster outside CI (V11, V16, V17, V21) and the
manual checks in section 13 are run by the orchestrator on a recreated cluster, with results
recorded. Depends on: WP11.

## 13. Test plan

**Unit** (in each package, positive and negative): listed per package above.

**Every output path:**

| Path | Covered by |
|---|---|
| Provider types: anthropic, bedrock, mock | Chart goldens for each; a negative test for each rejected type. Server-side dry-run admission on a live cluster. e2e traffic for mock on both wire formats, and for bedrock against the mock's Bedrock routes (V24). Anthropic and live Bedrock by hand |
| Wire formats: chat completions, Messages | Mock unit tests; gateway-level e2e for each, streaming and not |
| Harnesses: kagent, claude | One e2e task each against the mock (V5, V8) |
| Cluster types: kind, existing | `e2e-kind`; `e2e-k3d` runs the `existing` path |
| Architectures | arm64 (kind job), amd64 (k3d job) |
| Footprint profiles | Chart goldens for both value sets; mapping test for each profile; `minimal` measured in CI |
| CLI output: human and `--json` | Table tests per command |

**Chart and mapping.** Rendered output is tested once, in the chart: `go test ./charts` compares
`helm template` from the pinned Helm with committed goldens (core cases in WP4, one set per
add-on), rejects every invalid values case, and asserts the invariants (no Secret kind, no
`lookup`, security objects in every case, strict schema). The CLI does not repeat that. Its tests
assert the mapping (`config.Stack` in, chart values out, table-driven, with a negative case per
rule) and the exact `helm` and `kubectl` argv. One test renders the default `drydock.yaml`
through `render.Values` and the embedded chart and compares it with the chart's default golden,
so the two cannot drift apart.

**Where live runs happen (Hunter decided 2026-12-06).** CI runs the e2e on every pull request.
On Hunter's machine the orchestrator, never a builder, recreates the drydock cluster from the
main checkout and runs the local e2e; Hunter then re-enters the subscription token.

**End-to-end on kind (CI, arm64, required).** `drydock up` from nothing with the default config.
Each model served on each wire format. Unknown model returns 404 `model_not_found`. `scout`
(kagent harness), `review` and `implement` (claude harness) each complete a task with
schema-valid output; the other personas are applied and reach Ready. `--async`, `wait`,
`cancel` and a timeout. Negative: invalid input never reaches the cluster; an agent's request to
the controller without a credential is refused and a pod outside `ate-system` cannot reach the
gateway or the controller (both regressions of the controller-auth fix); an agent cannot reach an origin outside its policy; `secrets put`
with an unset variable fails and names it; switching a provider prunes its Secret; a dead backend
fails the task without the race in R2 (wait on the model's status for the new generation before
sending). The gateway NetworkPolicy plus a completed task is the proof of the Substrate egress
hop that R5 asks for. Footprint under budget. The user's `~/.kube/config` is unchanged.

**Portability check (CI, free).** k3d, running k3s >= 1.37, on the standard x64 GitHub runner:
`k3d cluster create`, import the mock image, then `drydock up` with `cluster.type: existing` and
the full e2e. This is the non-kind distribution and the amd64 run in one job at no cost. It is
unproven that Substrate's atelet and gVisor workers run on k3s; the job is non-blocking until it
passes once (WP10).

**By hand, never in CI:** a live Anthropic call on each wire format; a kagent-harness and a
claude-harness task with a real key. For Bedrock: `make bedrock-live` (two requests, the cheapest
model, `max_tokens` 16) and V23, each opt-in and billed to the caller's AWS account
(`docs/plans/bedrock.md` section 9).

**Model selection and usage (in `e2e-kind`, mock only).** The mock scripts a fixed token count
per reply, so every number below is exact.

| Case | Assertion |
|---|---|
| Default | A persona with no flags runs its first model; the ledger records the variant and reason |
| Override precedence | `--model` naming the second entry runs it although the first is eligible; an unlisted model exits 2 and sends nothing |
| Threshold fallback | With a token cap sized to three replies and `until: 80%`, the fourth task runs the second model; `usage --json` shows the exact token totals the mock scripted. Repeated with a dollar cap and a test price |
| Hard cap | With every entry at its cap the task exits 10 and nothing reaches the cluster; the same with `--model` |
| Independent review | Default config, one family: a review of a task that ran `claude-sonnet-5-5` runs `claude-opus-5-5`, and the reverse; `--model` naming the author's model exits 10; with every other model over its cap the task exits 10; with no author named it exits 2 and sends nothing. The Claude-only factory otherwise never hits exit 10 on this rule. A second test config declares one mock model with `family: other`: the reviewer then comes from the other family on the default path, on fallback and on override |
| 429 failover | After `POST /control` makes the mock answer 429 for the first model, the task fails, the provider is marked limited, the task is dispatched again on the next entry and completes; the ledger shows both attempts. `--no-failover` exits 6. With one provider the next entry is another model on the same provider; when that is limited too the task exits 10 |
| Round limit | A third `ci-fix` in one `--workflow` exits 10 |
| Meter | A gateway restart between tasks is recorded as a reset, not as negative usage; two concurrent tasks on one alias are flagged `shared` |

**Add-on jobs (CI, mock and fakes only, no real secret in any of them).**

- `e2e-github`: with the fake GitHub in the cluster, `implement` clones, commits and pushes
  `drydock/implement/<task>` and opens a pull request; `review` posts a review; `scout` (read
  scope) is refused a push by the fake; a persona without the grant cannot reach the fake at all;
  with two-minute tokens a task that outlives two rotations still pushes; a branch name outside
  the configured pattern exits 9; no token value appears in transcripts, logs or the envelope
  (V20).
- `e2e-openbao`: V15, then a gateway call that succeeds only because the synced Secret carries
  the value written through `drydock secret set`; the default job proves the same stack needs
  none of it.
- `e2e-observability`: `drydock observability enable`; the three dashboards load through the
  Grafana API; one mock task per harness yields a trace through kagent, the gateway and the mock
  with the persona attribute (V18); the canary prompt string is absent from every stored signal.
  `architect decided:` this runs in its own job, nightly and on changes to its paths, not in the
  required job: the image alone is larger than everything else the required job pulls, and
  whether it fits the runner next to the platform is not known until V17. The required job keeps
  the lighter assertions: the rendered telemetry config has capture off and only cluster-local
  endpoints, and `status` and `usage` work with no stack.

**Privacy checks (in `check`, required).** `hack/check-telemetry.sh`; the URL allow-list test.

**By hand for GitHub, never in CI (V22, documented for Hunter in `docs/github.md`):** create the
App with `drydock github setup` on a test repository; import the two rulesets; confirm a
`review` token cannot push, an `implement` token cannot push to the default branch or outside
its pattern and cannot merge, and a review by the App does not satisfy the approval requirement;
run `implement` then `review` end to end with live keys.

**Gates:** `make lint`, `make test` (85% total), `make build`, `make image`, `make drift`,
then the two e2e jobs.

## 14. M1 review findings

| Finding | Resolved by |
|---|---|
| R1 readiness ignores `observedGeneration` | WP6 `WaitReady`; WP12 helpers |
| R2 dead-backend race | WP12 |
| R3 two-minute wait cap | WP6, WP12 |
| R4 gitleaks scans the tree only | WP10 |
| R5 no proof of the Substrate egress hop | D3 and the e2e |
| R6 Secret lingers after a profile switch | WP6 prune |
| R7 `task.sh` reuses any listener on 8083 | WP7 ephemeral port; script removed in WP11 |
| R8 world-readable state with a client key | WP5 (0600); Terraform state gone (Hunter decided) |
| R9 README overstates the single pin source | WP2, WP9 |
| R10 bash 3.2 untested | Scripts users run are replaced by the binary; claim dropped in WP9 |
| R11 `make task` drops `$` | WP11 |
| R12 mock automounts a ServiceAccount token | WP4 |

## 15. Risks and open decisions

### Needs Hunter

**NH11. Hunter decided (2026-12-06):** a `drydock subscription` command group drives subscription
mode, and `drydock.yaml` keeps `subscription.enabled` and `subscription.image` so `drydock apply`
never switches it off. Commands: `enable` (build the wrapper image, push it, pin the digest, write
both fields to `drydock.yaml`, apply), `token` (hidden prompt; create or rotate Secret
`kagent/claude-oauth-token`; the value never reaches argv, a file or a log), `status` (on or off,
image digest, token present yes or no, recent auth errors from egress; never the value), `disable`
(set `enabled: false`, apply; `--delete-token` also deletes the Secret). API-key mode stays the
default. WP11 replaces `hack/subscription-image.sh` and `store-token.sh` with these commands.

NH1 to NH10 are answered and recorded below.


### Hunter decided (recorded)

- **NH10 (2026-12-05):** Bedrock and self-hosted providers are not in the pilot; they return
  after it with OpenAI. The pilot is Claude models on Hunter's personal Anthropic account, with
  agents running in a local kind cluster (Console API key at the gateway; subscription logins
  stay with the local orchestrator, section 6.5).
- **NH10 amended (2026-12-06):** Bedrock is in M2 now, for Claude models, through the gateway;
  the Claude-only pilot holds. A user's own provider configuration (AWS account, region, model
  and inference-profile IDs, role ARNs) lives in a private overlay outside the repository.
  Self-hosted providers still return after the pilot. Design: `docs/plans/bedrock.md`.
- 2026-12-06: live Bedrock checks on Hunter's AWS account are approved with a hard, small spend:
  the cheapest Claude model, a low `max_tokens`, one or two short requests; a tiny default
  dollar cap for a bedrock provider; an AWS Budgets alert documented with placeholder amounts;
  an IAM policy that allows only the named model ARNs.
- 2026-12-06: the AWS side of Bedrock is OpenTofu, easy to add and remove, in Hunter's existing
  AWS account (not a separate member account), with protections around budgets and limited
  spend; an agent runs the plan and, after Hunter approves the plan output, the apply. NH2 is
  amended accordingly. Design: `docs/plans/bedrock.md` sections 14 and 15.
- 2026-12-06, the four questions of `docs/plans/bedrock.md`: NH-B1, ambient AWS identity for
  the gateway is built with the M3 cloud work, the values shape reserved now; NH-B2, the
  Converse wire shape lands in the mock in WP3; NH-B3, the direct claude-harness path to
  Bedrock is not built and stays the documented fallback; NH-B4, the default cap for a bedrock
  provider is 25 USD per calendar month, and the AWS budget defaults to the same number.

- The orchestrator is the local harness outside the cluster; personas are leaves.
- Footprint is a first-class constraint with an enforced budget.
- Subscription logins are not used in the cluster.
- "Stick with the core recommendations": where this plan recommended and Hunter did not say
  otherwise, the recommendation stands.
- The pilot runs Claude models only. The codex harness, the OpenAI provider, `/v1/responses` and
  OpenAI fallbacks leave M2; the schema stays provider-extensible so they can return. (This
  replaces the earlier decision to run Claude and OpenAI backends at once.)
- Independent review: while one model family is configured the reviewer's model must differ from
  the author's; the family rule applies by itself once a second family is configured.
- OpenBao holds live provider keys when enabled, and is opt-in; the default is the mock plus keys
  from the environment.
- The starter catalog is the eight factory personas; no separate security reviewer for now.
- Model selection is user-selectable per run and driven by usage, with dollar and token caps.
- Observability is opt-in and enabled with one command; nothing is sent to the project or a third
  party; content is not captured unless the user opts in; `docs/telemetry.md` says so.
- Personas push and pull on GitHub directly in M2, as a GitHub App, not with personal tokens.
- The GitHub App's default name is `drydock-bot`, configurable at setup.
- Personas push to branches named `drydock/<persona>/<task>` on the same repository by default;
  the branch pattern and the target (same repository or a fork) are configurable per persona, and
  the token scope and printed rulesets follow the configured pattern.
- The controller-auth fix (D1 to D3, V1 to V3) ships now as a separate M1 fix on
  `fix/controller-auth`, before M2 wave 1.
- NH1: no Terraform on the local kind path; the CLI creates the cluster with the pinned `kind`
  binary; infrastructure-as-code returns in M3.
- NH2: OpenTofu for the M3 cloud modules. Amended 2026-12-06: one OpenTofu module arrives
  before M3, the Bedrock account module (`docs/plans/bedrock.md` BR6), and only that one.
- NH3: the repository goes public once M2 core and the controller-auth fix are green.
- NH4: `footprint: minimal`, UI off by default, started with one command, `drydock ui`.
- NH5: API group `drydock.hmetcalfew.github.io` for now, changeable before going public.
- NH6: closed by the Claude-only pilot; no OpenAI model is needed.
- NH7: no Console organization now; provider usage reconciliation stays M3 and is unavailable
  until one exists.
- NH8: `grafana/otel-lgtm` is accepted in the opt-in profile, referenced by digest, never
  modified or redistributed; `docs/telemetry.md` notes the licences.
- NH9: `drydock doctor` verifies the rulesets and CODEOWNERS read-only with the operator's own
  `gh` login.

- The drydock Helm chart (`docs/plans/helm-chart.md`) is how drydock's own resources are
  installed; it lands before wave 1.
- 2026-12-06: the chart's e2e on Hunter's machine is run by recreating the drydock cluster from
  the main checkout after the chart lands; Hunter then re-enters the subscription token with the
  silent script. The orchestrator runs the recreate and the local e2e; builders never change
  Hunter's cluster; CI runs the e2e on every pull request.
- 2026-12-06: dependencies go to the latest stable releases (Terraform 1.17.3, tflint 0.66.0,
  Substrate 1.0.1 if it can be pinned) in a separate pull request before wave 1.
- 2026-12-06: OpenBao stays an M2 add-on and is not pulled forward.

### Architect decided (summary; reasons are with each decision above)

- Dispatch over port-forward with a short-lived ServiceAccount token (D2), as the fix delivers.
- No reconciling controller, no CRDs, no in-cluster MCP server in M2; the token refresher is the
  one single-purpose workload added, only when GitHub is configured.
- `agents:` compiles to kagent resources; drydock-only fields live in a catalog ConfigMap.
- One Agent variant and one gateway alias per persona and model pair.
- `implement` and `ci-fix` run on the claude harness with `claude-sonnet-5-5`.
- The family rule is read from the persona's own model list; an `independent` persona will not
  run without a named author.
- Model policy is evaluated at dispatch, not in the gateway; caps are hard, including for
  `--model`.
- drydock's own price table, updated by pull request, with a staleness check.
- Static seal with persistent storage and self-initialisation for OpenBao on kind; dev mode
  rejected; production seal is M3.
- `secret set` writes over the OpenBao HTTP API through a port-forward, not `kubectl exec`.
- One all-in-one observability image; its e2e runs outside the required job.
- Clone per task, not a repository in the snapshot.
- A Go wrapper around `git http-backend` as the fake GitHub, not Gitea.
- `gh` is optional and the operator's own: drydock neither downloads nor pins it, and the ruleset
  check reports "skipped" with the remedy when `gh` is missing or not logged in. Docker stays the
  only prerequisite.
- Two adapters (Claude Code skill, `AGENTS.md` section); `drydock mcp` and a Goose recipe in M3.
- Core first, add-ons after; add-on jobs gate only once green.
- Per-persona CPU, memory and sandbox class are not offered because kagent 1.0.1 cannot do them.

- M2 extends the delivered chart and maps onto it (D10): complete values on every apply, no
  `--reset-then-reuse-values`, no `--wait`, no `--take-ownership`.
- The usage ledger ConfigMap and every Secret stay outside the chart.
- The values schema has one owner (WP4); add-on packages own only their template directory, test
  file and goldens.
- Upstream add-on charts are installed beside the drydock release, not as subcharts.
- Bedrock is reached through the gateway for both harnesses; the provider's model IDs sit on the
  provider; the private overlay holds only `region`, `modelIds` and `baseURL`
  (`docs/plans/bedrock.md`).

### Risks

| Risk | Effect | Mitigation |
|---|---|---|
| The controller-auth fix lands after M2 packages start | Packages build against the insecure default | It is a stated prerequisite; wave 1 does not start until it is merged; its three checks stay in the e2e |
| One provider in the pilot | A provider-wide rate limit or outage stops the factory; failover can only change model | Stated; the ledger marks the provider limited and the task exits 10 rather than retrying blindly; a second provider returns after the pilot |
| Independent review within one family | Reviewer and author share a vendor's blind spots | Different model and different persona prompt; CI and a human approval remain the gates; the family rule returns with a second provider |
| Deferred provider types and the codex harness are untested | They may not return as cleanly as the enums suggest | Rejected with tests in M2; each returns with its own goldens and e2e; findings so far are kept in section 6.4 |
| A compromised agent requests another persona's alias | Wrong attribution; use of a model it was not given | Stated limit of M2; gateway JWT authentication in M3 |
| Installation tokens and, without OpenBao, the App key are Kubernetes Secrets | Secret readers in two namespaces can act as the App | Downscoped one-hour tokens; least-privilege Role for the refresher; OpenBao option for the key; plug-in in M3 |
| Rulesets misconfigured or missing | A push persona could reach the default branch | Layered with token scope and the CLI branch check; printed rulesets; `doctor` verifies them read-only; manual checklist |
| The operator's `gh` login lacks permission to read rulesets | The check cannot run | Reported as skipped with the reason, never as a pass |
| Budgets are enforced at dispatch only | Overshoot by running tasks or by callers that bypass the CLI | Stated; gateway token limits in M3 |
| Gateway restart loses counters between samples | Under-counted usage | Samples at both ends of every task; resets recorded and reported by `usage` and `doctor` |
| Variants multiply Agents | Longer `up`, more snapshot storage | V16 measures; fall back to creating a variant on first use |
| Claude Code with alias model names and its own background model (V7) | Requests refused or unattributed | Aliases for every name it sends; fallback is one alias per harness with attribution by persona lost for those calls |
| Static seal key beside the data | OpenBao on kind is no stronger at rest than a Secret | Documented; warning on existing clusters; KMS seal in M3 |
| Self-initialisation leaves no root token or recovery keys | Policy mistakes need a rebuild of the OpenBao volume | Fixed, wildcarded policies; provider keys can be re-entered |
| External Secrets tested upstream only with older versions of both | Sync may fail | V15 before anything depends on it; the env backend is unaffected |
| Egress interception and large git transfers | Clone or push fails on real repositories | V20 with a 50 MB pack; V21 for memory |
| `otel-lgtm` size and unmeasured requests | Slow enable; may not fit small machines or the runner | Opt-in; `doctor` floor; separate CI job; V17 |
| Trace context not propagated by Claude Code to model calls | Broken traces for one harness | V18; fallback is joining on task ID and alias in the dashboards |
| Substrate on k3s unproven | Portability check fails | Non-blocking until first green; kind stays the supported local path |
| Prices drift | Wrong dollar estimates | Source and date per entry, 90-day check, user overrides; token caps do not depend on prices |
| M2 is sixteen packages | Schedule | Core gate first; add-ons independent and behind configuration |
| Images unpublished until the repository is public | Mock and refresher usable only on kind and k3d, or from a registry the user supplies | Public once core and the fix are green |
| The chart is shared by four packages | Conflicting edits to the schema or helpers | One owner for schema, values and helpers (WP4, wave 1); add-ons own disjoint directories and build after it |
| Forced server-side apply reverts out-of-band edits (chart F12, unverified) | A hand edit to a drydock object is undone by the next apply; if F12 is refuted, drift is not undone | Intended; the chart plan's V1 settles it before wave 1 |
| `helm uninstall drydock` removes the controller NetworkPolicy while kagent runs in `trusted-proxy` mode (chart R2) | The boundary is gone until the next apply | `drydock down` removes the platform with the release; documented |
| Free-form values (`agents.<n>.template`, `extraObjects`) | A user could put a literal credential in a Harness environment variable through them | Template checks limit kinds and fields; documented as the user's own manifest; gitleaks on the repository |
| An existing M1 cluster cannot be upgraded in place by `drydock apply` (chart F9) | Ownership error, nothing changed | Recreate, as Hunter decided for his own cluster; documented |
| Bedrock session credentials expire | Tasks on a bedrock provider fail until the Secret is refreshed | One command; `doctor` warns from the expiry annotation; ambient identity with the cloud work (`docs/plans/bedrock.md` D5) |
| A private provider value reaches the repository | An AWS account ID or ARN in history | The overlay lives outside the tree, its keys are strict, and gitleaks has rules for ARNs and account IDs (`docs/plans/bedrock.md` section 5) |
