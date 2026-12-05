# M1 scaffold plan

Status: ready to build. Written 2026-12-05 by the architect. Nothing in this repo exists yet except this file.

Read with: the playbook (`~/.claude/skills/playbook/SKILL.md`). Its non-negotiables apply to every
package: stage with `git add`, never commit or push; no AI attribution; no secrets; nothing
temporary in the tree.

Decision markers used below: `needs Hunter` (none open, section 9) and `architect decided: <why>`.
`Hunter decided` marks requirements Hunter stated.

## 1. Goal

One command (`make up`) on an Apple Silicon Mac or a Linux arm64 CI runner creates a kind cluster
with Terraform, runs a pinned `kagent install`, installs agentgateway as the single
OpenAI-compatible inference endpoint, applies an inference profile (`mock` by default, `anthropic`
on request), and creates one sample agent. `make task` sends a task to the sandboxed agent, `make ui`
opens the kagent UI, and `make e2e` proves the path agent -> Substrate egress -> agentgateway ->
backend with a mock backend, at zero cost and with no secrets. Every version is pinned and recorded;
downloaded binaries are verified by sha256; CI runs lint, unit tests, build and the e2e.

## 2. Non-goals (M1)

- OpenBao or any secrets store beyond Kubernetes Secrets (M2/M3).
- Bedrock and local (Ollama) inference profiles (M2).
- Tracing, OTel collector, Jaeger (M2).
- NetworkPolicy restricting the gateway to Substrate egress, user auth, default-key rotation,
  CA rotation (M3). They are listed in section 10 as follow-ups.
- Cloud cluster profiles (M4). Terraform creates only the cluster so this stays swappable; no
  variable or abstraction for other clusters is added now.
- Publishing the mock image to a registry. It is built locally and loaded into kind.
- An end-to-end run on linux/amd64 (see 8.1 for what does cover amd64).
- Pruning resources of the previous profile when switching profiles.

## 3. Facts the design rests on

Checked by the architect on 2026-12-05 against the cloned sources under
`/private/tmp/claude-501/s/770938704302/scratchpad/up/` (paths below are relative to that) or
public endpoints. "Unverified" means a builder must confirm it live; each has an item in section
6, WP-E.

| # | Fact | Source |
|---|---|---|
| F1 | kagent chart version string is `1.0.1` and Substrate's is `1.0.0`, both without `v`; the `v`-prefixed tags do not exist. | `helm show chart oci://ghcr.io/kagent-dev/{kagent/helm/kagent,substrate/helm/substrate} --version <x>` |
| F2 | The released kagent CLI embeds its chart repositories and versions as defaults, so a config with only `install.defaultModelProvider` installs kagent 1.0.1 and Substrate 1.0.0 (this is what M0 ran). | `kagent/go/core/pkg/config/defaults.go:23` |
| F3 | `valuesFiles` paths in the CLI config resolve relative to the config file. | `kagent/go/core/pkg/config/defaults.go:94-95` |
| F4 | `kagent install --dry-run --output-dir DIR` needs Helm and chart access only, no cluster and no API-key value; it writes the key as `${OLLAMA_API_KEY}`. `DIR` must not exist. | `kagent/docs/installation.md`, `kagent/go/core/pkg/install/export.go` |
| F5 | agentgateway creates the data-plane Deployment, Service and ServiceAccount with the **Gateway's own name, in the Gateway's namespace**; Service ports equal the listener ports (15000, 15020, 15021 are reserved). | `agentgateway/controller/pkg/helm/agentgateway/templates/{_helpers.tpl:27,service.yaml}`, `controller/pkg/deployer/agentgateway_parameters.go:541`, `values_helpers.go:35-80` |
| F6 | That Service is type `LoadBalancer` unless `Gateway.spec.addresses[].routability: Cluster` is set, and `routability` is not in the Gateway API v1.7.0 **standard** CRDs. On kind the external IP stays pending; the ClusterIP and DNS name work. | `controller/pkg/deployer/values_helpers.go:150-175`; `grep -c routability standard-install.yaml` = 0 |
| F7 | `spec.policies.auth.secretRef` reads Secret key **`Authorization`** by default (a leading `Bearer ` is stripped); for the Anthropic provider the gateway moves the key to `x-api-key`. | `controller/api/v1alpha1/agentgateway/agentgateway_policy_types.go:1755-1760`, `controller/pkg/utils/kubeutils/secrets.go:117-128`, `crates/agentgateway/src/llm/mod.rs:1639-1647` |
| F8 | The `openai` and `anthropic` providers default to TLS with system trust; an `AgentgatewayModel` with an `http://` `baseURL` is served over plain HTTP (upstream e2e does exactly this). | `crates/agentgateway/src/llm/mod.rs:1211-1252`; `controller/test/e2e/testdata/modelrouting/setup.yaml:52-64` |
| F9 | The kagent Go runtime streams by default (`ModelConfig.spec.stream` defaults to true) and sets `stream_options.include_usage: true`. | `kagent/go/api/v1alpha3/modelconfig_types.go:601-605`, `kagent/go/adk/pkg/models/openai_adk.go:381-385` |
| F10 | Standard GitHub-hosted runners for private repos: `ubuntu-24.04` and `ubuntu-24.04-arm` are both 2 vCPU, 8 GB RAM, 14 GB SSD. The scout's "arm64 4 vCPU / 16 GB" is the public-repo size and does not apply. Rates: arm64 2-core $0.005/min, x64 2-core $0.006/min. | docs.github.com: `actions/reference/runners/github-hosted-runners`, `billing/reference/actions-runner-pricing` |
| F11 | Known CPU requests: Substrate, atelet and podcert charts about 480m, kagent chart 250m, agentgateway controller 100m plus 100m per Gateway. A kind control plane requests about 950m. The total is near or over a 2-vCPU node. Unverified total; see WP-E item V6. | chart `values.yaml` files; `controller/pkg/deployer/agentgateway_parameters.go:34-37` |
| F12 | Release assets exist with published checksums: kind `kind-<os>-<arch>` + `.sha256sum`; kagent `kagent-<os>-<arch>` + `.sha256`; helm `get.helm.sh/helm-v4.3.2-<os>-<arch>.tar.gz` + `.sha256sum`; kubectl `dl.k8s.io/release/v1.37.3/bin/<os>/<arch>/kubectl` + `.sha256`; jq `jq-{macos,linux}-{arm64,amd64}` + `sha256sum.txt`; gitleaks `gitleaks_8.30.1_{darwin,linux}_{arm64,x64}.tar.gz` + `gitleaks_8.30.1_checksums.txt`. | `gh release view`, HTTP HEAD |
| F13 | The kagent CLI's own port-forward is hard-wired to local port 8083. | `kagent/go/core/cli/internal/connection/connection.go:146` |

| F14 | `AgentgatewayModel` (`agentgateway.dev/v1alpha1`) is agentgateway's per-model resource: it attaches to a Gateway listener by `parentRefs` with no HTTPRoute, carries the provider, `baseURL` and `policies` (`auth.secretRef`, `headers.request`), and with `match` omitted matches requests whose model equals `metadata.name` exactly. | `controller/api/v1alpha1/agentgateway/agentgateway_model_types.go` (`AgentgatewayModelSpec`, `ModelPolicies`, `ModelMatch`); `controller/test/e2e/modelrouting_test.go:101-102` |
| F15 | A request for a model that no public `AgentgatewayModel` matches is rejected by the gateway with 404 and `model_not_found`. This is the allow-list. `GET /v1/models` on the gateway lists the public models. | `crates/agentgateway/src/llm/model_router.rs:489,832-836`; `controller/test/e2e/modelrouting_test.go:75-97` |
| F16 | No chart flag gates `AgentgatewayModel` in v1.8.1: the CRD ships in the `agentgateway-crds` chart and the controller's informer is unconditional. The upstream test Gateway lists the kind under `allowedRoutes.kinds`. Unverified live; WP-E item V9. | `controller/install/helm/agentgateway-crds/files/crds/agentgateway.dev_agentgatewaymodels.yaml`; `controller/pkg/agentgateway/plugins/collection.go:253`; `controller/test/e2e/testdata/modelrouting/setup.yaml:21-31` |
| F17 | Without a `model` transformation the model name is taken from the request (stated for `AgentgatewayBackend` providers; the upstream model test only changes the name through an explicit transformation). Unverified for `AgentgatewayModel`; WP-E item V10 proves it against the mock. | `controller/api/v1alpha1/agentgateway/agentgateway_backend_types.go:563-567`; `controller/test/e2e/testdata/modelrouting/setup.yaml:65-68` |

Superseded handoff claims: `agentgatewayModels.enabled` is not needed (F16); the Substrate
`v1beta1` preflight does not affect `kagent install`; arm64 and gVisor work (M0).

## 4. Design

### 4.1 Shape

```
make up
  tools     hack/tools.sh             sha256-verified kubectl, helm, kind, kagent, jq, gitleaks -> .bin/
  cluster   terraform/kind            kind cluster "drydock", kubeconfig -> .kube/config (repo-local)
  install   hack/install-kagent.sh    kagent install with install/kagent-config.yaml
  gateway   hack/install-gateway.sh   Gateway API CRDs v1.7.0 + agentgateway v1.8.1 charts
  image     Dockerfile                drydock/mock-llm:dev, loaded into kind
  profile   hack/profile.sh           profiles/inference/base + profiles/inference/$INFERENCE_PROFILE
  agent     agents/models, sample     three ModelConfigs (one per Claude model) + Agent sample
```

Request path under test:

```
kagent CLI -> kagent-controller -> actor (gVisor) -> atunnel -> atenet-egress
  -> http://inference-gateway.drydock-inference.svc.cluster.local:8080/v1/chat/completions
  -> AgentgatewayModel <requested model> (404 model_not_found if not one of the three)
  -> mock-llm:8080 | api.anthropic.com
```

### 4.2 Decisions

D1. **Terraform owns only the cluster.** Hunter decided. One root module at `terraform/kind`
(`tehcyx/kind` 0.13.0). architect decided: no child module and no cluster-profile variable; M4 adds
`terraform/<cloud>` exposing the same outputs (`kubeconfig_path`, `context_name`, `endpoint`).
State is local and gitignored (it contains the local cluster's client key).

D2. **Repo-local kubeconfig.** Hunter decided. `kubeconfig_path = <repo>/.kube/config`. Every
script gets `KUBECONFIG` from `hack/lib.sh`; nothing reads or writes `~/.kube/config`. The e2e
asserts the host file has no `kind-drydock` context.

D3. **Kubelet parallel image pulls** (`serializeImagePulls: false`, `maxParallelImagePulls: 4`)
via `kubeadm_config_patches`. architect decided: copied from Substrate's kind script; the install
pulls about 570 MB of images onto one node and serialized pulls can miss readiness deadlines. No
feature gates and no `runtimeConfig` (M0 proved they are not needed on 1.37).

D4. **kagent is installed by the pinned CLI with a three-line config.** architect decided: the
config sets only `install.defaultModelProvider: Ollama` and does not restate chart repositories or
versions. Reason: that exact config is what M0 proved; the sha256-pinned CLI binary determines the
chart versions (F2); and the committed dry-run export (D5) records them, so a restated version adds
a second place to get the string format wrong (F1). `OLLAMA_API_KEY=not-a-secret` is exported by
the install script because the CLI demands the variable even for Ollama; it is a placeholder, not
a credential. The resulting `default-model-config` (Ollama) is left in place and unused.

D5. **Drift check.** `install/kagent-export/` is the committed output of
`kagent install --dry-run`. `make drift` regenerates it into a temp directory and diffs. It fails
when a CLI bump or a config change alters the Helm commands, chart versions or merged values.

D6. **One gateway, one stable URL.** A `Gateway` named `inference-gateway` in namespace
`drydock-inference` with one HTTP listener `http` on 8080. By F5 the data-plane Service is
`inference-gateway.drydock-inference.svc.cluster.local:8080`. architect decided: port 8080 rather
than 80 so the proxy needs no privileged port; a dedicated namespace so profile Secrets live apart
from the agentgateway control plane (`agentgateway-system`).

D7. **Three models, named by their Anthropic IDs.** Hunter decided: drydock supports
`claude-opus-5-5`, `claude-sonnet-5-5` and `claude-haiku-5-5`, written exactly so and never with a
date suffix. There are three kagent `ModelConfig`s in `agents/models/`, each named after its model,
each with provider `OpenAI`, `model` equal to the ID, the same gateway `baseUrl`, and no
`apiKeySecret`. The sample agent uses `claude-opus-5-5`. An agent picks a model by naming a
ModelConfig; nothing else on the kagent side knows about profiles.

D8. **A profile is three `AgentgatewayModel` resources, one per allowed ID, attached to the
Gateway listener** (F14). architect decided: this replaces the `HTTPRoute` plus
`AgentgatewayBackend` pair of the first draft, and there is no `AgentgatewayBackend` in M1.
Reason: it is the only allow-list mechanism whose rejection behaviour is shown by upstream tests
(F15); the resource name is the model ID, so the request's model passes through unpinned and
anything else gets 404 `model_not_found` at the gateway. Every profile uses the same three
resource names, so switching profile is a server-side apply that replaces their provider, and
agents and ModelConfigs never change. The Gateway's `allowedRoutes` lists the `AgentgatewayModel`
and `HTTPRoute` kinds, `from: Same`, copied from the upstream test (F16). Fallback if
`AgentgatewayModel` does not work live (V9): one `AgentgatewayBackend` with `anthropic: {}` and no
model (passthrough is supported there, F17), an `HTTPRoute` for `/v1/chat/completions`, and a
backend `policies.authorization` rule on `llm.requestModel`
(`agentgateway_policy_types.go:396-398`, `crates/agentgateway/src/cel/types.rs:1535`); that rule's
evaluation phase is not proven from source, so the fallback returns to the architect before use.

D9. **Proof that a request went through agentgateway, with the right model.** Each mock-profile
`AgentgatewayModel` sets the request header `x-drydock-via: agentgateway` through
`policies.headers.request.set` (F14). The mock counts chat-completion requests in total, those
carrying the header, and per requested model, serves the counts at `GET /stats`, and echoes the
requested model in its reply. The e2e reads `/stats` through the API server's Service proxy before
and after each task and requires the task's own model counter and `via_gateway` to rise and
`chat_completions - via_gateway` to stay 0. architect decided: a header set by the gateway is
deterministic and readable by the backend, unlike the access log whose format is not a contract.
The header exists only in the mock profile, so nothing extra is sent to Anthropic.

D10. **Mock and Anthropic profiles.** Mock models: `provider: OpenAI`,
`baseURL: http://mock-llm.drydock-inference.svc.cluster.local:8080/v1` (F8), the via header, no
credentials. Anthropic models: `provider: Anthropic`,
`policies.auth.secretRef.name: anthropic-api-key` (key `Authorization`, F7), no `match` and no
transformation, so the model is not pinned. The Secret is created by
`profiles/secrets/k8s/put-secret.sh`, which pipes the value from the environment through
`kubectl create secret generic ... --from-file=Authorization=/dev/stdin --dry-run=client -o yaml |
kubectl apply --server-side -f -`. The value is written by the shell builtin `printf`, so it is
never on disk and never in any process's argv; server-side apply avoids the
`last-applied-configuration` annotation. This script is the M1 secrets seam: M2 adds a sibling with
the same four arguments. Hunter decided: the live Anthropic call is manual and never runs in CI.

D11. **Mock LLM is our own stdlib-only Go program.** architect decided: about 200 lines, no
dependency, and it needs the header counter; upstream's `github.com/kagent-dev/mockllm` would be a
dependency we do not otherwise need. It implements the streaming shape the runtime uses (F9).

D12. **Tools.** `hack/tools.sh` downloads kubectl, helm, kind, kagent, jq and gitleaks into
`.bin/` and verifies each against `install/checksums.txt` (committed, three platforms). Scripts
put `.bin` first on `PATH`, which also fixes the M0 finding that host kubectl 1.32 is too old and
makes `kagent install` use the pinned helm and kubectl. architect decided: Docker, Go, Terraform,
tflint, golangci-lint and shellcheck are host prerequisites checked with a clear install hint
(playbook "missing tool" rule); CI installs them with the pinned setup actions. jq is added
because the session id must be read from JSON and `.session.id` is not safely extractable with
sed. hadolint and yamllint are dropped: one 15-line Dockerfile, and kubeconform plus server-side
admission cover the YAML.

D13. **`install/versions.env` is the single source of pins**, in plain `KEY=value` form so both
Make (`include`) and shell (`.`) read it. Three files must restate a version (`go.mod`,
`terraform/kind/versions.tf`, `Dockerfile`); `hack/check-versions.sh` fails `make lint` when they
disagree.

D14. **Charts and third-party images are pinned by version tag; the kind node image and the
Dockerfile base images by digest; the Gateway API manifest by sha256.** architect decided: the
kagent CLI pulls its charts by version and cannot be given digests, so digest-pinning only
agentgateway would be inconsistent; full digest pinning is an M3 hardening follow-up.

D15. **CI.** Hunter decided: the e2e job runs on `ubuntu-24.04-arm` and the Actions cost on the
private repo is accepted. architect decided: the lint/unit/build job also runs on
`ubuntu-24.04-arm`, because it is the cheapest standard runner that can build images (F10;
`ubuntu-slim` is 1 vCPU and documented as unsuitable for builds), and it is the architecture of
both the e2e and Hunter's Mac. architect decided: both jobs run on every pull request and on push
to `main`, the e2e `needs` the check job so a lint failure costs no e2e minutes, and a concurrency
group cancels superseded runs.

D16. **One configuration everywhere.** architect decided: there is no CI-only values overlay. If
the stack's resource requests do not fit a 2-vCPU node (F11), WP-E lowers requests in values files
referenced from the single `install/kagent-config.yaml`, used locally and in CI alike. A CI-only
overlay would mean CI tests a configuration nobody runs.

D17. **The e2e is Go** (`test/e2e`, build tag `e2e`) and drives the same scripts users run
(`hack/task.sh`, `hack/profile.sh`), so `make task` and profile switching are what is tested.

D18. **No per-file license headers.** architect decided: Apache-2.0 does not require them; the
verbatim `LICENSE` file is enough.

### 4.3 Contract (names every package relies on)

| Thing | Value |
|---|---|
| Go module | `github.com/HMetcalfeW/drydock` |
| kind cluster / context | `drydock` / `kind-drydock` |
| Kubeconfig | `<repo>/.kube/config` |
| Tool directory / download cache | `<repo>/.bin/` / `<repo>/.cache/` (both gitignored) |
| Namespaces | `kagent`, `ate-system`, `podcertificate-controller-system` (kagent install); `agentgateway-system`; `drydock-inference` |
| Gateway | `inference-gateway` in `drydock-inference`, class `agentgateway`, listener `http` 8080, `allowedRoutes`: `namespaces.from: Same`, kinds `AgentgatewayModel` and `HTTPRoute` |
| Gateway URL | `http://inference-gateway.drydock-inference.svc.cluster.local:8080/v1` |
| Model IDs (the allow-list) | `claude-opus-5-5`, `claude-sonnet-5-5`, `claude-haiku-5-5`; exact, no date suffixes |
| Gateway models | three `AgentgatewayModel` (`agentgateway.dev/v1alpha1`) in `drydock-inference`, each named after its model ID, `parentRefs` Gateway `inference-gateway` section `http` |
| Mock | Deployment and Service `mock-llm`, port 8080, image `drydock/mock-llm:dev`, `imagePullPolicy: Never` |
| Mock marker | reply content is exactly `DRYDOCK-MOCK-OK model=<requested model>` |
| Via header | `x-drydock-via: agentgateway` |
| Mock stats | `GET /stats` -> `{"chat_completions":N,"via_gateway":N,"streamed":N,"models":{"<model>":N}}` |
| Anthropic Secret | `anthropic-api-key` in `drydock-inference`, key `Authorization`, from env `ANTHROPIC_API_KEY` |
| ModelConfigs | `claude-opus-5-5`, `claude-sonnet-5-5`, `claude-haiku-5-5` in `kagent`; `model` equals the name |
| Agent | `sample` in `kagent`, `harnessRef: kagent-default`, ModelConfig `claude-opus-5-5` |
| e2e-only agents | `e2e-claude-sonnet-5-5`, `e2e-claude-haiku-5-5` in `kagent` (`test/e2e/testdata/agents/`) |
| Profile selector | env `INFERENCE_PROFILE`, `mock` (default) or `anthropic` |
| kagent API port-forward | `svc/kagent-controller` 8083 -> localhost 8083 |

`hack/lib.sh` interface (sourced by every script; written in WP0):

| Symbol | Behaviour |
|---|---|
| shell options | `set -euo pipefail` |
| `ROOT` | absolute repo root |
| `PATH`, `KUBECONFIG` | exported: `$ROOT/.bin` first; `$ROOT/.kube/config` |
| versions | every key of `install/versions.env` exported |
| `log MSG` / `die MSG` | stderr with script name; `die` exits 1 |
| `require_cmd NAME HINT` | `die` with the install hint when `NAME` is not on `PATH` |
| `require_env VAR` | `die` naming the variable when unset or empty; never prints the value |
| `platform` | prints `darwin-arm64`, `linux-amd64` or `linux-arm64`; `die` otherwise |
| `sha256_of FILE` | hex digest (`shasum -a 256` or `sha256sum`) |
| `verify_sha256 FILE HEX` | `die` with both digests on mismatch |
| `fetch_verified URL DEST HEX` | `curl -fsSL` to a temp file in `.cache/`, verify, then move; a failed verify leaves no `DEST` |

## 5. Pinned versions

`install/versions.env` holds exactly these keys (WP0 writes them verbatim):

| Key | Value | Used by |
|---|---|---|
| `GO_VERSION` | `1.27.4` | `go.mod`, Dockerfile builder tag |
| `TERRAFORM_VERSION` | `1.14.7` | CI setup, `versions.tf` constraint `~> 1.14.7` |
| `TFLINT_VERSION` | `0.61.0` | CI setup |
| `GOLANGCI_LINT_VERSION` | `2.15.0` | CI setup |
| `KIND_VERSION` | `0.33.0` | `.bin/kind` (for `kind load docker-image`) |
| `KIND_NODE_IMAGE` | `kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5` | Terraform `-var node_image` |
| `KUBECTL_VERSION` | `1.37.3` | `.bin/kubectl` |
| `HELM_VERSION` | `4.3.2` | `.bin/helm` |
| `KAGENT_VERSION` | `1.0.1` | `.bin/kagent`; installs kagent chart `1.0.1` and Substrate chart `1.0.0` (recorded in `install/kagent-export/`) |
| `JQ_VERSION` | `1.8.2` | `.bin/jq` |
| `GITLEAKS_VERSION` | `8.30.1` | `.bin/gitleaks` |
| `GATEWAY_API_VERSION` | `1.7.0` | standard CRDs |
| `GATEWAY_API_SHA256` | `4e2602c4cbe1afbc394d86f4ac6522e1a5263b01133bba1e40a6d1a549e753a1` | sha256 of `standard-install.yaml` (computed by the architect; WP-C re-checks) |
| `AGENTGATEWAY_VERSION` | `1.8.1` | charts `agentgateway-crds` and `agentgateway` at `v1.8.1` |

Pinned elsewhere, because the format requires it:

| Item | Version | Where |
|---|---|---|
| Terraform provider `tehcyx/kind` | `0.13.0` | `terraform/kind/versions.tf` and `.terraform.lock.hcl` (hashes for `darwin_arm64`, `linux_amd64`, `linux_arm64`) |
| Go tools (`tool` directives) | actionlint `v1.7.12`; shfmt `mvdan.cc/sh/v3` `v3.15.0`; goimports `golang.org/x/tools` `v0.53.0`; kubeconform `v0.8.0` | `go.mod` |
| testify | `v1.12.1` | `go.mod` |
| Dockerfile bases | `golang:1.27.4` and distroless static nonroot, each `@sha256:<index digest>` resolved by WP-A | `Dockerfile` |
| `actions/checkout` | v7.0.1 `3d3c42e5aac5ba805825da76410c181273ba90b1` | workflow |
| `actions/setup-go` | v7.1.0 `d8cbb8045d7f43706b9177cceb36c1f91a6644d5` | workflow |
| `hashicorp/setup-terraform` | v4.0.1 `dfe3c3f87815947d99a8997f908cb6525fc44e9e` | workflow |
| `golangci/golangci-lint-action` | v9.3.0 `ba0d7d2ec06a0ea1cb5fa41b2e4a3ab91d21278a` | workflow |
| `terraform-linters/setup-tflint` | v6.3.2 `6ffdbaa3be476b3431f7275c26966ef32ff60337` | workflow |
| kagent darwin-arm64 binary | sha256 `3df94240b78feac0af6ae1b8fe5c452a68daa72ed41ef0c500015ed03ca9e375` (M0) | `install/checksums.txt` |

Not pinned: shellcheck (host and runner package) and Docker. architect decided: shellcheck is a
lint aid whose version does not affect what ships.

## 6. Work packages

Waves: **WP0** alone, then **WP-A, WP-B, WP-C, WP-D in parallel** (four builders, disjoint files),
then the wave-1 gate, then **WP-E** alone. Builders: Sonnet. No package may edit a file it does
not own. In wave 1 nobody runs `go get`; only WP-A runs `go mod tidy`.

Builders may run `terraform init/validate/plan`, `helm show`, downloads of release assets, and
`docker build`. Only WP-E creates a cluster. Only one kind cluster fits in Hunter's Docker Desktop
(8 GiB / 6 CPU), which is why cluster work is a single serial package.

### WP0 Foundations (serial, small)

Files: `go.mod`, `go.sum`, `.gitignore`, `install/versions.env`, `hack/lib.sh`.

Spec:
- `go.mod`: module `github.com/HMetcalfeW/drydock`, `go 1.27.4`; `tool` directives for
  `github.com/rhysd/actionlint/cmd/actionlint@v1.7.12`, `mvdan.cc/sh/v3/cmd/shfmt@v3.15.0`,
  `golang.org/x/tools/cmd/goimports` (x/tools `v0.53.0`),
  `github.com/yannh/kubeconform/cmd/kubeconform@v0.8.0`, added with `go get -tool`; plus
  `go get github.com/stretchr/testify@v1.12.1`. Do not add golangci-lint as a tool.
- `.gitignore`: `/.bin/`, `/.cache/`, `/.kube/`, `**/.terraform/`, `*.tfstate`, `*.tfstate.*`,
  `crash.log`, `/coverage.out`, `/kagent-install/`, `.env`, `.env.*`, `.DS_Store`. It must not
  ignore `.terraform.lock.hcl`.
- `install/versions.env`: the table in section 5, `KEY=value`, no quotes, no spaces, one comment
  line per key naming its upstream.
- `hack/lib.sh`: the interface in 4.3. Bash, works on macOS bash 3.2 (no associative arrays, no
  `mapfile`).

Acceptance:
```
go mod verify && go tool actionlint -version && go tool shfmt --version && go tool kubeconform -v
shellcheck hack/lib.sh && go tool shfmt -d -i 2 -ci hack
bash -c '. hack/lib.sh; [ "$KAGENT_VERSION" = 1.0.1 ] && platform && f=$(mktemp) && printf x >"$f" && verify_sha256 "$f" 2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881'
bash -c '. hack/lib.sh; f=$(mktemp); printf x >"$f"; verify_sha256 "$f" 0000' ; test $? -ne 0
```
Dependencies: none.

### WP-A Mock LLM and image

Files: `cmd/mock-llm/main.go`, `cmd/mock-llm/main_test.go`, `internal/mockllm/*.go` (with
`_test.go`), `Dockerfile`, `.dockerignore`, `.golangci.yml`; `go.mod` and `go.sum` for
`go mod tidy` only.

Spec:
- `internal/mockllm`: stdlib only. `New(logger *slog.Logger) *Server`, `(*Server).Handler() http.Handler`.
  - `POST /v1/chat/completions`: body limited to 1 MiB; requires a non-empty `messages` array;
    ignores `tools` and every other field. Non-stream: OpenAI `chat.completion` JSON with one
    choice, `role: assistant`, content `DRYDOCK-MOCK-OK model=<requested model>`,
    `finish_reason: "stop"`, `model` echoed from the request (any model name is accepted), a fixed `id` and `created`, and a non-zero `usage`. Stream (`"stream": true`):
    `Content-Type: text/event-stream`, `chat.completion.chunk` events in this order: role delta,
    content delta, a chunk with empty delta and `finish_reason: "stop"`, then, only when
    `stream_options.include_usage` is true, a chunk with `choices: []` and `usage`, then
    `data: [DONE]`. Flush after each event.
  - `GET /v1/models`: a list with one model `mock` (the gateway serves the real list, F15).
  - `GET /healthz`: 200 `ok`.
  - `GET /stats`: the JSON in 4.3. `chat_completions` counts accepted chat requests;
    `via_gateway` those whose `X-Drydock-Via` header equals `agentgateway`; `streamed` those with
    `stream: true`; `models` counts per requested model name. A model name longer than 128 bytes,
    or a new name once 64 distinct names are tracked, is counted under `other`, so the map cannot
    grow without bound. Counters are safe for concurrent use.
  - Errors use the OpenAI error envelope `{"error":{"message":...,"type":"invalid_request_error"}}`:
    wrong method 405, bad JSON or missing `messages` 400, oversized body 413, unknown path 404.
  - Logging: `slog` JSON to stdout with a `"func"` field; log method, path, status, and whether
    the via header was present. Never log request bodies.
- `cmd/mock-llm`: `run(ctx, args, stdout) error` with one flag `-addr` (default `:8080`),
  `ReadHeaderTimeout` set, graceful shutdown on SIGINT/SIGTERM. `main` only calls `run`.
- `Dockerfile`: stage 1 `FROM --platform=$BUILDPLATFORM golang:1.27.4@sha256:...`, builds with
  `CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w"`; stage 2
  distroless static `nonroot` by digest, `USER 65532:65532`, `ENTRYPOINT ["/mock-llm"]`. No `RUN`
  in stage 2, so a cross-platform build needs no emulation. Resolve both digests with
  `docker buildx imagetools inspect` and use the multi-arch index digest.
- `.golangci.yml`: v2 format; default linters plus `errcheck`, `govet`, `staticcheck`, `gosec`,
  `misspell`, `revive`; formatters `gofmt` and `goimports`; `run.build-tags: [e2e]`.
- Tests: table-driven with `t.Run`, `httptest`; `require` for preconditions, `assert` for claims.
  Positive: non-stream body and marker; a table with one case per model ID
  (`claude-opus-5-5`, `claude-sonnet-5-5`, `claude-haiku-5-5`) and one arbitrary name, each
  asserting the echoed `model`, the `model=` suffix and its own `/stats` counter; stream event
  order with and without `include_usage`;
  models; healthz; stats with and without the header; `run` starts and stops on context cancel.
  Negative: each error status above; header with a wrong value is not counted as via-gateway;
  an over-long model name and the 65th distinct name land in `other`;
  `run` with a bad flag and with an unusable address returns an error.

Acceptance:
```
go mod tidy -diff
go build ./... && go vet ./...
go test -race -coverprofile=coverage.out ./cmd/... ./internal/... && go tool cover -func=coverage.out | tail -1   # total >= 85.0%
golangci-lint run
docker build --platform linux/arm64 -t drydock/mock-llm:dev-arm64 . && docker build --platform linux/amd64 -t drydock/mock-llm:dev-amd64 .
docker run --rm -d -p 18080:8080 --name mock-llm-check drydock/mock-llm:dev-arm64 && sleep 1 && curl -fsS localhost:18080/healthz; docker rm -f mock-llm-check
```
Dependencies: WP0.

### WP-B Tools, kagent install, task

Files: `install/checksums.txt`, `install/kagent-config.yaml`, `install/kagent-export/**`,
`hack/tools.sh`, `hack/install-kagent.sh`, `hack/drift.sh`, `hack/check-versions.sh`,
`hack/task.sh`, `hack/diag.sh`, `hack/hack_test.go`.

Spec:
- `install/checksums.txt`: `<sha256>  <asset>` lines for the six tools (F12) on `darwin-arm64`,
  `linux-amd64`, `linux-arm64` (18 lines; for helm and gitleaks the digest is of the archive).
  Obtain each digest from the upstream checksum asset and confirm it by hashing the downloaded
  file. The kagent darwin-arm64 line must equal the M0 value in section 5.
- `hack/tools.sh`: checks host prerequisites with `require_cmd` (docker, go, terraform, each with
  a brew/apt hint); for the current `platform`, skips a tool whose `.bin/<tool>` already reports
  the pinned version, otherwise `fetch_verified` into `.cache/` and installs to `.bin/` mode 0755
  (extracting the single binary for helm and gitleaks). `hack/tools.sh --verify-all` downloads all
  18 assets and verifies them without installing; it is for authoring and version bumps, not CI.
- `install/kagent-config.yaml`: `install: {defaultModelProvider: Ollama}` with a comment giving
  the reason from D4.
- `hack/install-kagent.sh`: requires `$KUBECONFIG` to exist; runs
  `OLLAMA_API_KEY="${OLLAMA_API_KEY:-not-a-secret}" kagent --config install/kagent-config.yaml --timeout 20m install`.
- `hack/drift.sh`: runs the dry-run export into `"$(mktemp -d)/out"` and `diff -ru` against
  `install/kagent-export`; exit 1 with the diff on drift. `hack/drift.sh --update` replaces the
  committed export. Run it twice before committing the export; if the output is not byte-stable,
  normalise only the unstable lines and say so in DEVIATIONS. Confirm the export contains
  `--version 1.0.1` and `--version 1.0.0` (F1) and no key value.
- `hack/check-versions.sh`: fails unless `go.mod`'s `go` line equals `GO_VERSION`, the Dockerfile
  builder tag equals `golang:$GO_VERSION`, and `terraform/kind/versions.tf` contains
  `~> $TERRAFORM_VERSION` and kind provider `0.13.0`.
- `hack/task.sh [--agent NAME] "TASK"`: default agent `sample`. If nothing listens on
  127.0.0.1:8083, start `kubectl -n kagent port-forward svc/kagent-controller 8083:8083` in the
  background with its output in a temp file, kill it on `EXIT`, and wait up to 30 s for the port;
  if the port is already open, reuse it and say so. Then
  `kagent agent session create --agent NAME -o json | jq -er '.session.id'`, then
  `kagent agent invoke --session ID --task "TASK"`; exit with invoke's status. No task text means
  usage and exit 2.
- `hack/diag.sh`: prints pods and events in all namespaces, the node's "Allocated resources",
  Gateway, AgentgatewayModel, Agent and ModelConfig as YAML, and the last 200 log
  lines of `inference-gateway`, `mock-llm`, `kagent-controller` and `atenet-egress`. It never
  reads Secrets and never fails the job (`|| true` per command).
- `hack/hack_test.go` (package `hack_test`, no build tag): runs the scripts with `os/exec` and a
  temp directory of stub executables first on `PATH` (stubs record argv and stdin to files).
  Positive: `verify_sha256` accepts a matching file; `fetch_verified` from a `file://` URL
  installs the file; `task.sh` with stub `kubectl`, `kagent`, `jq` passes the session id from
  create to invoke and returns 0. Negative: `verify_sha256` and `fetch_verified` reject a wrong
  digest and leave no destination file; `task.sh` returns invoke's non-zero status; `task.sh`
  with no text exits 2; `install-kagent.sh` without a kubeconfig fails before calling `kagent`.

Acceptance:
```
hack/tools.sh && .bin/kubectl version --client && .bin/helm version --short && .bin/kind version && .bin/kagent version && .bin/jq --version && .bin/gitleaks version
hack/tools.sh --verify-all
hack/drift.sh
go test -race ./hack/...
shellcheck hack/*.sh && go tool shfmt -d -i 2 -ci hack
```
`hack/check-versions.sh` is exercised at the wave-1 gate, because it reads WP-A and WP-C files.
Dependencies: WP0.

### WP-C Cluster, gateway, profiles, agent

Files: `terraform/kind/{versions.tf,variables.tf,main.tf,outputs.tf,.terraform.lock.hcl}`,
`.tflint.hcl`, `hack/install-gateway.sh`, `hack/profile.sh`,
`profiles/inference/base/{namespace.yaml,gateway.yaml}`,
`profiles/inference/mock/{mock-llm.yaml,models.yaml}`,
`profiles/inference/anthropic/models.yaml`,
`profiles/secrets/k8s/put-secret.sh`,
`agents/models/{claude-opus-5-5.yaml,claude-sonnet-5-5.yaml,claude-haiku-5-5.yaml}`,
`agents/sample/agent.yaml`, `test/e2e/testdata/dead/{dead-llm.yaml,models.yaml}`,
`test/e2e/testdata/agents/{claude-sonnet-5-5.yaml,claude-haiku-5-5.yaml}`,
`profiles/profiles_test.go`.

Spec:
- Terraform: `required_version = "~> 1.14.7"`; provider `tehcyx/kind` `0.13.0`. Variables
  `cluster_name` (default `drydock`), `node_image` and `kubeconfig_path` (no defaults, both with
  validation that they are non-empty). One `kind_cluster` with `wait_for_ready = true` and a
  `kind_config` of one `control-plane` node whose `kubeadm_config_patches` carries the
  `KubeletConfiguration` from D3. Outputs `kubeconfig_path`, `context_name`, `endpoint`; do not
  output the kubeconfig body or client key. Lock file from
  `terraform providers lock -platform=darwin_arm64 -platform=linux_amd64 -platform=linux_arm64`.
  A comment states that the provider cannot modify a cluster in place, so any change replaces it.
  `.tflint.hcl`: the bundled `terraform` plugin with preset `recommended`.
- `hack/install-gateway.sh`: `fetch_verified` the Gateway API
  `v$GATEWAY_API_VERSION/standard-install.yaml` against `GATEWAY_API_SHA256` and
  `kubectl apply --server-side -f` it; `helm upgrade --install` `agentgateway-crds` then
  `agentgateway` from `oci://cr.agentgateway.dev/charts/` at `--version v$AGENTGATEWAY_VERSION`
  into `agentgateway-system` (`--create-namespace --wait --timeout 5m`); wait for
  `gatewayclass/agentgateway` to be `Accepted`.
- Manifests follow 4.3 and D6 to D10. `gateway.yaml`: the Gateway with `allowedRoutes` as in
  4.3. `mock-llm.yaml`: Deployment (1 replica, `runAsNonRoot`, `readOnlyRootFilesystem`, all
  capabilities dropped, `seccompProfile: RuntimeDefault`, `allowPrivilegeEscalation: false`,
  requests 10m / 16Mi, memory limit 64Mi, readiness probe `/healthz`) and Service.
  Each `models.yaml` holds exactly three `AgentgatewayModel` documents named
  `claude-opus-5-5`, `claude-sonnet-5-5`, `claude-haiku-5-5`, with `parentRefs` to Gateway
  `inference-gateway` section `http`, no `match`, no transformation and no `visibility`. Mock:
  `provider: OpenAI`, the mock `baseURL`, and the via header under `policies.headers.request.set`.
  Anthropic: `provider: Anthropic` and `policies.auth.secretRef.name: anthropic-api-key`; no model
  field of any kind. Dead: `provider: OpenAI` with
  `baseURL: http://dead-llm.drydock-inference.svc.cluster.local:8080/v1`, where `dead-llm.yaml` is
  a Service `dead-llm:8080` whose selector matches no pod. Never write a model ID with a date
  suffix. Field shapes: `controller/test/e2e/testdata/modelrouting/setup.yaml:52-68`.
- `agents/models/*.yaml`: three `ModelConfig`s (`apiVersion: api.kagent.dev/v1alpha3`, namespace
  `kagent`), each named after its model, `provider: OpenAI`, `model` equal to the name,
  `openAI.baseUrl` the Gateway URL from 4.3, no `apiKeySecret`. `agents/sample/agent.yaml`: the M0
  Agent manifest renamed `sample`, ModelConfig `claude-opus-5-5`.
  `test/e2e/testdata/agents/*.yaml`: the same Agent manifest as `e2e-claude-sonnet-5-5` and
  `e2e-claude-haiku-5-5`, each pointing at its ModelConfig.
- `profiles/secrets/k8s/put-secret.sh NAMESPACE NAME KEY ENVVAR`: `require_env "$ENVVAR"`, then
  the pipeline in D10 using `printf '%s' "${!ENVVAR}"`. No `set -x`; no value in any argument.
- `hack/profile.sh PROFILE`: accepts only `mock` or `anthropic` (anything else: usage, exit 2).
  For `anthropic`, `require_env ANTHROPIC_API_KEY` before any cluster call, then `put-secret.sh
  drydock-inference anthropic-api-key Authorization ANTHROPIC_API_KEY`. Then
  `kubectl apply --server-side -f profiles/inference/base -f profiles/inference/$PROFILE`, wait
  for `deployment/inference-gateway` (and `deployment/mock-llm` for mock) to roll out, and poll
  until each of the three `AgentgatewayModel`s reports `Accepted` and `ResolvedRefs` true in
  `status.parents` (`controller/test/e2e/modelrouting_test.go:68-69`). Check the Service with
  `kubectl -n drydock-inference get svc inference-gateway` and `die` with the observed Services
  if it is absent or does not expose 8080 (F5 is source-derived; fail loudly if wrong).
- `profiles/profiles_test.go` (package `profiles_test`, stub executables as in WP-B). Positive:
  `put-secret.sh` with the variable set calls `kubectl` such that the value appears in the stub's
  recorded stdin and in no recorded argv; `profile.sh mock` applies `base` and `mock`. Negative:
  `put-secret.sh` and `profile.sh anthropic` without the variable exit non-zero, name the
  variable, and call `kubectl` zero times; `profile.sh bogus` exits 2; the error output never
  contains the value.

Acceptance:
```
terraform fmt -check -recursive terraform
terraform -chdir=terraform/kind init -input=false -backend=false -lockfile=readonly && terraform -chdir=terraform/kind validate
grep -c 'h1:' terraform/kind/.terraform.lock.hcl    # 3
tflint --config="$PWD/.tflint.hcl" --chdir=terraform/kind
go tool kubeconform -strict -ignore-missing-schemas -kubernetes-version 1.37.0 -summary profiles agents test/e2e/testdata
go test -race ./profiles/...
shellcheck hack/install-gateway.sh hack/profile.sh profiles/secrets/k8s/put-secret.sh && go tool shfmt -d -i 2 -ci hack/install-gateway.sh hack/profile.sh profiles
```
kubeconform validates only the core kinds here; the custom resources are validated by server-side
admission in WP-E. Add to the acceptance:
`grep -h '^kind: AgentgatewayModel' profiles/inference/mock/models.yaml profiles/inference/anthropic/models.yaml test/e2e/testdata/dead/models.yaml | wc -l` (must print 9)
and `! grep -rnE 'claude-(opus|sonnet|haiku)-5-5-[0-9]' profiles agents test/e2e/testdata`.
Dependencies: WP0.

### WP-D Makefile, CI, docs, repo hygiene

Files: `Makefile`, `.github/workflows/ci.yml`, `.github/dependabot.yml`, `.editorconfig`,
`.gitleaks.toml`, `LICENSE`, `README.md`, `AGENTS.md`, `docs/m0.md`, `docs/architecture.md`.

Spec:
- `Makefile`: `include install/versions.env`; `SHELL := bash`; `.DEFAULT_GOAL := help`; exports
  `PATH := $(CURDIR)/.bin:$(PATH)` and `KUBECONFIG := $(CURDIR)/.kube/config`;
  `INFERENCE_PROFILE ?= mock`. Targets, each with a `##` help comment:

  | Target | Recipe |
  |---|---|
  | `help` | list targets from the `##` comments |
  | `tools` | `hack/tools.sh` |
  | `cluster` | `mkdir -p .kube`; `terraform -chdir=terraform/kind init -input=false -lockfile=readonly`; `apply -input=false -auto-approve -var node_image=$(KIND_NODE_IMAGE) -var kubeconfig_path=$(CURDIR)/.kube/config` |
  | `install` | `hack/install-kagent.sh` |
  | `gateway` | `hack/install-gateway.sh` |
  | `build` | `go build ./...` and `GOOS=linux GOARCH={amd64,arm64} go build -o /dev/null ./cmd/mock-llm` |
  | `image` | `docker build --platform linux/<arch>` for amd64 and arm64, tagged `drydock/mock-llm:dev-<arch>`; tag the Docker server's architecture as `drydock/mock-llm:dev` |
  | `image-load` | depends on `image`; `kind load docker-image drydock/mock-llm:dev --name drydock` |
  | `profile` | `hack/profile.sh $(INFERENCE_PROFILE)` |
  | `agent` | `kubectl apply --server-side -f agents/models -f agents/sample`; `kubectl -n kagent wait --for=condition=Ready agent/sample --timeout=10m` |
  | `up` | runs `tools cluster install gateway image-load profile agent` in that order with `$(MAKE)` |
  | `down` | `terraform -chdir=terraform/kind destroy` with the same variables |
  | `task` | `hack/task.sh "$(TASK)"` (`TASK` required) |
  | `ui` | `kagent dashboard` |
  | `lint` | `hack/check-versions.sh`; `go mod tidy -diff`; `golangci-lint run`; `shellcheck` and `go tool shfmt -d -i 2 -ci` over `hack` and `profiles`; `go tool actionlint`; `terraform fmt -check -recursive terraform`; `terraform init -backend=false -lockfile=readonly` and `validate`; `tflint`; kubeconform as in WP-C; `gitleaks dir --redact --no-banner .` |
  | `test` | `go test -race -coverprofile=coverage.out ./...`; print the total; fail under 85.0% |
  | `drift` | `hack/drift.sh` |
  | `e2e` | `go test -tags e2e -count=1 -timeout 25m -v ./test/e2e/...` |

  `lint` checks tflint, golangci-lint and shellcheck are present and names the install command
  when one is missing.
- `ci.yml`: `on: push (branches: main)` and `pull_request`; top-level `permissions: contents: read`;
  `concurrency: {group: ci-${{ github.ref }}, cancel-in-progress: true}`; every `uses:` is
  `owner/repo@<sha> # vX` from section 5; `actions/checkout` with `persist-credentials: false`.
  - Job `check` (`ubuntu-24.04-arm`, `timeout-minutes: 15`): checkout; export `versions.env` to
    `$GITHUB_ENV`; setup-go (`go-version-file: go.mod`); setup-terraform
    (`terraform_version`, `terraform_wrapper: false`); setup-tflint; golangci-lint-action used to
    install the pinned binary only (`install-only: true`; confirm that input exists in the
    action's `action.yml` at the pinned SHA, otherwise let the action run the linter and note it);
    install shellcheck with apt if `command -v shellcheck` fails; then `make tools`, `make lint`,
    `make test`, `make build`, `make image`, `make drift`.
  - Job `e2e` (`needs: check`, `ubuntu-24.04-arm`, `timeout-minutes: 40`): checkout; versions;
    setup-go; setup-terraform; print `df -h /` and `nproc`/`free -m`; remove
    `/usr/share/dotnet /opt/ghc /usr/local/lib/android /opt/hostedtoolcache/CodeQL` if present and
    print `df -h /` again (the runner guarantees only 14 GB); 
    `sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0 || true` (as kagent's CI does);
    `make up`; `make e2e`; `hack/diag.sh` with `if: failure()`; `make down` with `if: always()`.
  - No secrets are referenced anywhere in the workflow.
- `dependabot.yml`: `gomod`, `github-actions`, `terraform` (directory `/terraform/kind`) and
  `docker`, weekly, one grouped PR per ecosystem, to keep CI minutes low.
- `.gitleaks.toml`: extend the default rules; allowlist paths `.bin/`, `.cache/`, `.kube/`,
  `.terraform/` and `*.tfstate` (all gitignored). Check the subcommand and config syntax against
  gitleaks 8.30.1 (`gitleaks dir --help`). If checksum or lock-file digests are flagged, allowlist
  those two paths and say so.
- `.editorconfig`: LF, final newline, tabs for Go and Makefile, two spaces for YAML, HCL, shell
  and Markdown.
- `LICENSE`: the Apache-2.0 text fetched from `https://www.apache.org/licenses/LICENSE-2.0.txt`,
  not typed from memory.
- `README.md`: what drydock is; prerequisites (Docker Desktop at 8 GiB / 6 CPU or more, Go,
  Terraform); quickstart (`make up`, `make task TASK="..."`, `make ui`, `make down`); profiles and
  the anthropic steps (`ANTHROPIC_API_KEY` from the environment only; a manual step, never CI);
  the three supported models and how an agent picks one (its ModelConfig); the versions table; what
  M0 proved; known gaps from handoff section 7 stated plainly. No employer names or designs.
- `AGENTS.md`: the gates in order: `make tools`, `make lint`, `make test`, `make build`,
  `make image`, `make drift`, then with a cluster `make up`, `make e2e`, `make down`; the rule
  that `install/versions.env` is the only place to bump a version and the bump procedure
  (`hack/tools.sh --verify-all`, `hack/drift.sh --update`, `terraform providers lock`); the
  no-secrets rule and how the Anthropic key flows.
- `docs/m0.md`: reproducible M0 from `m0-findings.md`: host, exact versions and digests, the
  command and config that worked, the failure without `OLLAMA_API_KEY`, the resources created,
  the Agent manifest, the task flow, the gVisor evidence, and the `kubectl ate install` caveat.
- `docs/architecture.md`: one page: the diagram in 4.1, the contract table in 4.3, decisions D1,
  D6, D7, D9, D10, and the swap points (cluster, inference profile, secrets provider).

Acceptance:
```
make help
make -n tools cluster install gateway build image image-load profile agent up down lint test drift e2e ui >/dev/null
make -n task TASK=x >/dev/null
shasum -a 256 LICENSE   # equals the digest of the fetched upstream text
```
`go tool actionlint`, gitleaks and the full `make lint` run at the wave-1 gate.
Dependencies: WP0.

### Wave-1 gate (checker, after WP-A to WP-D)

```
make tools && make lint && make test && make build && make image && make drift
```
A failure inside one package's files goes back to that package's builder; a failure spanning
packages comes back to the architect.

### WP-E Integration and e2e (serial, needs Docker)

Files: `test/e2e/*.go`, `docs/m1.md`. In addition WP-E may edit any wave-1 file **only** to make a
verification item below pass, and lists every such edit under DEVIATIONS with the evidence.

Spec:
1. `make up` on the Mac. Work through the verification items and fix what they show:

   | # | Check | If it fails |
   |---|---|---|
   | V1 | `kubectl -n drydock-inference get svc inference-gateway` exists with port 8080 (F5). | Correct the name everywhere in 4.3; report. |
   | V2 | `hack/profile.sh mock` returns once the gateway is usable, with the Service's external IP pending (F6). | Wait on the conditions that do become true; never wait on an address. |
   | V3 | The mock receives `x-drydock-via: agentgateway` from `policies.headers.request.set` (D9). | Report to the architect with the observed headers. |
   | V4 | An `AgentgatewayModel` with `provider: OpenAI` and an `http://` `baseURL` proxies non-stream and stream chat completions (F8). | Try `provider: Custom` with `custom.backendRef` and `formats`; report what worked. |
   | V5 | Agent `sample` becomes Ready with a ModelConfig that has no `apiKeySecret` and an in-cluster `http://` base URL, and a streamed task completes through Substrate egress (handoff section 10, item 3). | Stop and report to the architect; this invalidates D6. |
   | V9 | The three `AgentgatewayModel`s are admitted and reach `Accepted`/`ResolvedRefs` on chart v1.8.1 with no extra chart value, and the gateway's `GET /v1/models` lists exactly the three IDs (F15, F16). | Stop and report to the architect; D8 names the fallback. |
   | V10 | A request for each of the three IDs reaches the mock with that exact model name, and a request for any other model gets 404 `model_not_found` without reaching the mock (F15, F17). | Stop and report to the architect. |
   | V6 | `kubectl describe node` "Allocated resources": CPU requests <= 1800m and memory requests <= 6 GiB with the full stack and one task run (F11, D16). | Add `install/values/{kagent,substrate}.yaml` lowering requests, reference them via `valuesFiles`, run `hack/drift.sh --update`, re-measure. Lower agentgateway's with `--set resources.requests.cpu` in `hack/install-gateway.sh` if still over. |
   | V7 | A second `make up` exits 0; `make down` leaves `kind get clusters` empty; `~/.kube/config` is byte-identical before and after (compare `shasum`). | Fix the script that is not idempotent. |
   | V8 | With the dead profile applied, `hack/task.sh` exits non-zero and prints `TASK_STATE_FAILED` within 5 minutes. | Report the actual failure text and assert on that. |

2. `test/e2e` (`//go:build e2e`, package `e2e`, sequential, no `t.Parallel`). Helpers run commands
   with the repo's `.bin` on `PATH` and the repo kubeconfig, with `t.Helper()`, context timeouts,
   and `t.Cleanup` restoring the mock profile. Gateway and mock are reached through the API
   server's Service proxy (`kubectl get --raw` / `kubectl create --raw ... -f body.json` on
   `/api/v1/namespaces/drydock-inference/services/http:<svc>:8080/proxy/...`), so no extra
   port-forward is needed.

   | Test | Kind | Asserts |
   |---|---|---|
   | `TestGatewayServesEachModel` | positive, table: one case per model ID | POST to the gateway with that model returns `DRYDOCK-MOCK-OK model=<id>` for `stream` false and true; the mock's counter for that model and `via_gateway` rise by the number of calls; no other model counter moves |
   | `TestGatewayListsModels` | positive | `GET /v1/models` on the gateway returns exactly the three IDs |
   | `TestGatewayRejectsUnknownModel` | negative, table: `claude-opus-4`, `claude-opus-5-5-20261101`, `gpt-4o`, empty | 404 with `model_not_found`; mock counters do not change |
   | `TestAgentTaskPerModelConfig` | positive, table: `sample` -> `claude-opus-5-5`, `e2e-claude-sonnet-5-5` -> `claude-sonnet-5-5`, `e2e-claude-haiku-5-5` -> `claude-haiku-5-5` | the test applies `test/e2e/testdata/agents` and waits for Ready; `hack/task.sh --agent NAME` exits 0; output contains `DRYDOCK-MOCK-OK model=<id>`; that model's counter and `via_gateway` rose by at least 1 during the task; the other two model counters did not move; `chat_completions - via_gateway == 0` |
   | `TestDeadBackendFailsTask` | negative | after applying `test/e2e/testdata/dead`, `hack/task.sh` exits non-zero with `TASK_STATE_FAILED`; mock counters unchanged; Agent and ModelConfig `metadata.generation` unchanged |
   | `TestProfileSwapRestores` | positive | `hack/profile.sh mock` then a task succeeds again; Agent and ModelConfig generations still unchanged since the start (the "agents never change" claim) |
   | `TestAnthropicProfileAdmits` | positive | `kubectl apply --server-side --dry-run=server -f profiles/inference/anthropic` is accepted (CRD schema and CEL), with no key and no change |
   | `TestProfileAnthropicNeedsKey` | negative | `hack/profile.sh anthropic` with `ANTHROPIC_API_KEY` unset exits non-zero and the three live `AgentgatewayModel` generations are unchanged |
   | `TestHostKubeconfigUntouched` | negative | `~/.kube/config`, if it exists, has no `kind-drydock` context |

   Cases run one after another; the two e2e-only agents are deleted in `t.Cleanup`. On failure a
   test logs `hack/diag.sh` output once.
3. `docs/m1.md`: what M1 proved, in the style of `docs/m0.md`: the V1 to V10 outcomes, the measured
   node requests, wall-clock for `make up` and `make e2e`, and the manual anthropic procedure.

Acceptance:
```
make up && make e2e && make up && make e2e && make down
make lint && make test && make drift
```
Dependencies: wave-1 gate green.

## 7. Builder handoff notes

- New dependency justification for the handoff: testify (playbook test standard); the four Go
  tools (lint gates). The mock itself imports only the standard library.
- COULD NOT RUN, expected: the GitHub Actions workflow (Hunter pushes), so `linux-arm64` is first
  exercised on Hunter's push; the live Anthropic call (needs his key and spends his credits).

## 8. Test plan

### 8.1 Output paths

| Path | Covered by | Gap |
|---|---|---|
| darwin-arm64 host, linux/arm64 node (Hunter's Mac) | every WP acceptance; wave-1 gate; WP-E `make up`, `make e2e` twice, `make down` | none |
| linux-arm64 host (CI `ubuntu-24.04-arm`) | job `check` (tools, lint, unit, build, image, drift) and job `e2e` (up, e2e, down) | first run happens after Hunter pushes; builders cannot run it |
| linux-amd64 | cross-compile in `make build`; `docker build --platform linux/amd64` in `make image`; `hack/tools.sh --verify-all` for the amd64 checksums; lock-file hash for `linux_amd64` | no test executes on amd64 and no e2e runs there. This follows the decision to run CI on arm64; an amd64 e2e is a follow-up |
| profile `mock` | unit tests of the mock; all e2e tests | none |
| profile `anthropic` | `profiles_test.go` (key never in argv, missing key fails closed); `TestAnthropicProfileAdmits`; `TestProfileAnthropicNeedsKey` | the live call to Anthropic, for each of the three models: manual, by Hunter, never in CI, documented in README and `docs/m1.md` |
| each model ID (`claude-opus-5-5`, `claude-sonnet-5-5`, `claude-haiku-5-5`) | mock unit table; `TestGatewayServesEachModel`; `TestAgentTaskPerModelConfig` (one agent per ModelConfig) | against the mock only; whether Anthropic accepts each ID is part of the manual check |
| model allow-list | `TestGatewayRejectsUnknownModel`; `TestGatewayListsModels` | none |
| dead backend (test only) | `TestDeadBackendFailsTask` | none |
| mock: non-stream and stream responses | unit tests; `TestGatewayServesEachModel` (both through the gateway); the agent tasks (stream, per F9) | none |

### 8.2 Positive and negative by layer

| Layer | Positive | Negative |
|---|---|---|
| Mock LLM (unit) | marker reply, SSE order, usage chunk, models, healthz, stats | 400, 404, 405, 413; wrong via value not counted; bad flag; unusable address |
| Tool download | `hack/tools.sh` installs six verified tools; `--verify-all` passes for 18 assets | wrong digest rejected and no file left |
| Version pins | `check-versions.sh` passes | gate: temporarily edit a restated version, expect failure (WP-B does this once by hand and reports it) |
| kagent install | `make up` installs; `make drift` clean | `install-kagent.sh` without a kubeconfig fails before calling kagent; a changed config makes `make drift` fail (WP-B shows this once) |
| Terraform | fmt, validate, tflint, apply, second apply is a no-op, destroy | empty `node_image` or `kubeconfig_path` rejected by variable validation (`terraform plan -var node_image=` in WP-C) |
| Profiles and secrets | mock applies; anthropic admits (server dry-run) | missing key; unknown profile; value never in argv or error text |
| Task flow | `hack/task.sh` returns the reply | invoke failure propagates; no task text exits 2 |
| End to end | each of the three ModelConfigs reaches the mock with its own model ID; swap back restores | dead backend gives `TASK_STATE_FAILED`; a model outside the allow-list gets `model_not_found`; host kubeconfig untouched |
| Secrets hygiene | `gitleaks dir` clean in `make lint` | WP-D shows once that a planted fake key in a scratch copy is detected |

Coverage: `make test` prints the total and fails under 85%; no exported function under 80%
(check `go tool cover -func` for `internal/mockllm`).

## 9. Open decisions

No `needs Hunter` items are open.

- Hunter decided: support all three current Claude models, `claude-opus-5-5`,
  `claude-sonnet-5-5` and `claude-haiku-5-5` (exact IDs, never with date suffixes), as three
  ModelConfigs named after their model; the gateway does not pin a model and forwards only those
  three; the mock accepts any model and echoes it; the sample agent defaults to
  `claude-opus-5-5`; the live Anthropic call is manual and never in CI.
- architect decided: the allow-list and passthrough are done with three `AgentgatewayModel`
  resources per profile instead of an `AgentgatewayBackend` plus a policy, because that is the
  mechanism upstream tests show rejecting unlisted models (D8, F14, F15). Live confirmation is
  WP-E items V9 and V10.
- architect decided: the per-ModelConfig e2e uses two extra test-only agents rather than
  re-pointing `sample`, so the sample agent is never mutated by a test.

Everything else is decided above. For reference, the decisions made without asking:

- architect decided: lint/unit/build job on `ubuntu-24.04-arm` (cheapest standard runner that
  builds images, F10; same architecture as the e2e and the Mac).
- architect decided: both CI jobs on every PR and on push to `main`; e2e gated on `check`.
- architect decided: no CI-only values overlay; one config, lowered only if V6 requires (D16).
- architect decided: CLI config does not restate chart versions; the export records them (D4).
- architect decided: own stdlib mock rather than upstream `mockllm` (D11).
- architect decided: header-based proof of the gateway hop, mock profile only (D9).
- architect decided: jq and gitleaks added as sha256-pinned tools; hadolint and yamllint dropped (D12).
- architect decided: charts and third-party images by version tag in M1 (D14).
- architect decided: Terraform constraint `~> 1.14.7` rather than an exact pin, since CI installs
  exactly `TERRAFORM_VERSION` and an exact pin only breaks a local patch upgrade.
- architect decided: e2e in Go driving the user-facing scripts (D17); no license headers (D18).
- Hunter decided: e2e on `ubuntu-24.04-arm`; Actions cost on the private repo accepted.

## 10. Risks and follow-ups

| Risk | Likelihood | Mitigation |
|---|---|---|
| The stack does not fit a 2 vCPU / 8 GB / 14 GB runner (F10, F11): pods Pending, or slow enough to time out. | medium | V6 budget measured before the first push; disk cleanup step; 40-minute job timeout; 20-minute install timeout. If it still fails in CI the options are a 4-core arm runner ($0.008/min) or a nightly e2e, which is Hunter's call at that point. |
| gVisor under kind on GitHub's arm64 runners is untested (kagent's own CI uses amd64 Blacksmith runners). | medium | The AppArmor sysctl step; `hack/diag.sh` on failure prints worker logs. |
| The agent path through Substrate egress to an in-cluster HTTP endpoint has never been run end to end (handoff section 10, item 3). | medium | V5 is the first thing WP-E checks; failure returns to the architect. |
| The per-model header policy may not reach the provider request. | low | V3. |
| The first CI run cannot be tested by builders. | certain | `make` targets are identical locally and in CI; actionlint in `make lint`; setup actions' arm64 support and `install-only` are the two things to watch in the first run. |
| Dry-run export may not be byte-stable. | low | WP-B runs it twice before committing. |
| `AgentgatewayModel` is a newer API than `AgentgatewayBackend` and has not been run by us (F16, F17). | medium | V9 and V10 run first in WP-E; D8 names a fallback that returns to the architect. |
| Three agents (three golden snapshots, three actors) add load on the 2-vCPU runner. | medium | Cases run one at a time and idle actors suspend; V6 is measured after all three have run; the e2e-only agents are deleted at the end. |
| The three model IDs cannot be checked against Anthropic without a key. | accepted | Hunter's manual check covers each ID; a wrong ID fails only that model's call. |
| `shellcheck` may be missing on the arm runner image. | low | apt fallback step. |
| The gateway Service is type LoadBalancer (F6). Harmless on kind; on a cloud cluster it would expose an unauthenticated inference endpoint. | certain for M4 | Must be fixed before any cloud profile: ClusterIP via `AgentgatewayParameters` or the experimental channel, plus NetworkPolicy. Recorded in `docs/architecture.md`. |
| The gateway is unauthenticated inside the cluster; any pod can use the Anthropic key through it. | accepted for local M1 | M3: NetworkPolicy limiting ingress to `atenet-egress`. |
| Upstream alpha APIs change (`v1alpha3`, `v1alpha1`). | medium over time | Everything pinned; `make drift` and the e2e catch a bump. |
| Terraform state and `.kube/config` hold the local cluster's client key. | certain | Both gitignored; gitleaks allowlists only gitignored paths. |

Follow-ups, not in M1: amd64 e2e; digest-pinned charts and images; Renovate or a script to bump
`versions.env`; pruning on profile switch; NetworkPolicy and auth hardening; OpenBao, Bedrock and
local profiles; tracing; cloud cluster profile.
