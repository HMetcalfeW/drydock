# Helm chart plan

Status: ready to build once NH1 is answered; the local e2e gate also needs NH2. Written 2026-12-06
by the architect on branch `feat/helm-chart` (from main `d471900`). Nothing in this plan has been
built.

Read with: the playbook (`~/.claude/skills/playbook/SKILL.md`), `AGENTS.md`,
`docs/architecture.md`. The playbook non-negotiables apply to every package: stage with `git add`,
never commit, push or merge; no AI attribution; no secrets; nothing temporary in the tree.

Decision markers: `Hunter decided` (a stated requirement), `architect decided: <why>`, and
`needs Hunter` (two open, section 9).

Claim status: **Confirmed** means the architect ran it on 2026-12-06 with the pinned
`.bin/helm` v4.3.2, either offline (`helm template`, `helm lint`) or as a server-side dry run
against the running M1 cluster (nothing persisted). **Unverified** claims each have a verification
item in WP2.

## 1. Goal

`Hunter decided:` drydock's own Kubernetes resources are installed by one Helm chart at
`charts/drydock/`. `make up` and `make profile` run `helm upgrade --install drydock charts/drydock`
instead of `kubectl apply` over four manifest directories, and the rendered output for the mock
and anthropic profiles is the same set of objects that main applies today. The values schema uses
the top-level keys of the M2 `drydock.yaml` (`providers`, `models`, `agents`), so the M2 CLI maps
its config onto this chart and installs it, and no second render path is written.

## 2. Non-goals

- Third-party components. kagent and Substrate stay with the pinned kagent CLI, agentgateway with
  `hack/install-gateway.sh`, Gateway API CRDs with kubectl. They are not subcharts.
  `architect decided:` `kagent install` does more than Helm (Substrate init, the bundled database,
  CA Secrets) and `make drift` audits exactly that path.
- Any M2 resource: per-persona model aliases, `AgentTemplate`, the catalog ConfigMap,
  `AgentgatewayParameters`, the claude harness for ordinary personas, footprint profiles.
- Publishing the chart or the mock image. The mock stays `drydock/mock-llm:dev` with
  `imagePullPolicy: Never`, loaded into kind.
- Secrets. The chart never creates, reads or templates a Secret (D5).
- A values key that turns a NetworkPolicy off (D6).
- helm-diff, helm-unittest or any other Helm plugin; CRD JSON schemas for kubeconform (D10).
- Rewriting `docs/m1.md` or `docs/plans/m1-scaffold.md`; they are records.
- Amending the M2 design. Section 10 lists what its architect must change.

## 3. Facts the design rests on

| # | Fact | Status |
|---|---|---|
| F1 | Today's drydock resources: `profiles/inference/base` (Namespace, Gateway), `profiles/inference/mock` (Deployment, Service, three AgentgatewayModel), `profiles/inference/anthropic` (three AgentgatewayModel), `install/security` (four NetworkPolicy, ServiceAccount, Role), `agents/models` (three ModelConfig), `agents/sample` (Agent). Without the Namespace: 16 objects for mock, 14 for anthropic. | Confirmed (read) |
| F2 | They live in two namespaces, `drydock-inference` and `kagent`. Nothing drydock owns is in `agentgateway-system` or `ate-system`; those appear only in selectors. | Confirmed (read) |
| F3 | A throwaway chart with the layout of section 4.1 renders, for the default values and for the anthropic overlay, objects that are deep-equal (parsed YAML, keyed by apiVersion, kind, namespace, name) to F1 minus the Namespace. | Confirmed (`helm template`, compared in Go) |
| F4 | Helm 4.3.2 enforces a `values.schema.json` with top-level `additionalProperties: false`; it injects no `global` key into a chart without subcharts. Draft-07 `if`/`then`/`else`, `propertyNames`, `pattern` and `not` all work. Unknown keys, a provider type outside the enum, an anthropic provider without `secretRef`, an `apiKey` key, `subscription.enabled=true` without an image, and an image without `@sha256:<64 hex>` are each rejected before rendering. | Confirmed |
| F5 | A `fail` in a helper included from a template stops `helm template` with the message; used for the two cross-references JSON Schema cannot express. | Confirmed |
| F6 | `helm lint --strict` passes on that layout (templates in subdirectories, extra values files under `profiles/`); the only message is the INFO about a missing icon. | Confirmed |
| F7 | `-f profiles/anthropic.yaml -f profiles/mock.yaml` renders byte-identical to the defaults, so key-wise overlay merging needs no `null` deletions. | Confirmed |
| F8 | The rendered output for mock, anthropic and mock plus subscription is admitted by the API server: `kubectl apply --server-side --dry-run=server` reports every object, including `Harness` and `EgressPolicy`. | Confirmed (live dry run) |
| F9 | `helm upgrade --install` over the kubectl-applied M1 objects fails: "exists and cannot be imported into the current release: invalid ownership metadata". With `--take-ownership --server-side=true --force-conflicts` the same dry run passes. | Confirmed (live dry run; nothing installed) |
| F10 | Helm 4.3.2 installs with server-side apply under field manager `helm` (seen on `deploy/agentgateway`). The M1 objects are owned by manager `kubectl`. | Confirmed (live read) |
| F11 | `helm upgrade` flags exist in 4.3.2: `--server-side`, `--force-conflicts`, `--take-ownership`, `--reset-then-reuse-values`, `--rollback-on-failure`, `--dry-run=server`. Without `--wait` the default strategy is `hookOnly`. | Confirmed (`--help`) |
| F12 | `helm upgrade --server-side=true --force-conflicts` with an unchanged manifest re-applies every object, so a field changed by another manager is reverted and unchanged objects keep their `metadata.generation`. | Unverified (V1) |
| F13 | `--reset-then-reuse-values` keeps the previous release's user-supplied values and merges new `-f`/`--set` over them, on top of the current chart defaults. | Unverified live (V2); documented behaviour |
| F14 | The worktree's `.bin`, `.cache` and `.kube` are symlinks into the main checkout, the worktree has no Terraform state, and the kubeconfig points at Hunter's running M1 cluster, which holds the Secret `kagent/claude-oauth-token`. | Confirmed (names only; no Secret was read) |
| F15 | PR #3 (`feat/claude-subscription`, open, mergeable) adds `profiles/subscription/{harness,modelconfig,egresspolicy,agent}.yaml`, `hack/subscription-image.sh` (substitutes `SUBSCRIPTION_IMAGE_REF` with `<registry-ip>:5000/drydock/claude-subscription@sha256:<digest>` and applies with `--force-conflicts`), tests, and edits to `Makefile`, `AGENTS.md`, `go.mod`, `profiles/profiles_test.go`. | Confirmed (`git diff main origin/feat/claude-subscription`) |

## 4. Design

### 4.1 Layout

```
charts/
  drydock/
    Chart.yaml
    values.yaml                 defaults = the mock profile, subscription off
    values.schema.json          strict, draft-07
    profiles/
      mock.yaml                 models -> provider mock
      anthropic.yaml            declares provider anthropic; models -> provider anthropic
    templates/
      _helpers.tpl              drydock.validate, drydock.gatewayURL, drydock.usesMock
      inference/gateway.yaml    Gateway
      inference/models.yaml     one AgentgatewayModel per models key
      inference/mock-llm.yaml   Deployment + Service, only when a model uses a mock provider
      security/networkpolicy-inference.yaml
      security/networkpolicy-kagent.yaml
      security/rbac.yaml
      security/serviceaccount.yaml
      kagent/modelconfigs.yaml  one ModelConfig per models key
      kagent/agents.yaml        one Agent per agents key
      subscription/{harness,modelconfig,egresspolicy,agent}.yaml   only when subscription.enabled
  charts_test.go                golden, rejection, invariant and metadata tests
  parity_test.go                migration parity; deleted by WP2 with the old manifests
  testdata/golden/*.yaml        committed `helm template` output, one file per case
```

Tests sit beside the chart, not inside it, so the chart directory holds only what Helm packages
(the repo convention is a `_test.go` at the top of each area: `hack/`, `profiles/`).

### 4.2 Decisions

D1. **One chart, one release, no hooks, no `crds/`, no `Capabilities` gates.**
`architect decided:` every resource is a plain object whose CRD is installed earlier in `make up`.
If a CRD is missing Helm refuses with "no matches for kind" before it applies anything, which is
the fail-closed behaviour wanted; a `Capabilities.APIVersions` guard would silently skip the
object instead and would make `helm template` output depend on `--api-versions`.
`hack/profile.sh` adds a named preflight (`kubectl get crd` for the four CRDs, then "run make
install and make gateway first") so the failure is testable in a unit test.

D2. **Release `drydock` in namespace `drydock-inference`; the chart templates no Namespace.**
`architect decided:` a release needs its namespace before Helm can store its record, and a
Namespace created by `--create-namespace` or by the script cannot then also be a chart object
(F9's ownership error). The inference templates use `.Release.Namespace`; `profile.sh` pins
`--namespace drydock-inference`. `profile.sh` creates the namespace itself first (idempotent
server-side apply), because the anthropic Secret must exist before the models that reference it.
Parity therefore excludes exactly one object, the Namespace, which carried no labels.

D3. **Resources in `kagent` name that namespace literally.**
`architect decided:` kagent's installer hard-codes it and the M2 design keeps every persona there
(M2 section 4, Q5 "Multi-tenancy"). A value for it would be an untested path.

D4. **Values mirror `drydock.yaml`, not a `profile` enum.**
`architect decided:` the brief asks for `profile: mock|anthropic|subscription`. `drydock.yaml` has
no profile; it has `providers`, `models` (each naming a provider) and `agents`, and it allows
models on different providers. An enum could not represent that file, so M2 would have to replace
the schema one wave after it shipped. A "profile" is instead a values overlay
(`charts/drydock/profiles/<name>.yaml`) that repoints the three models. Cost: two `range` loops
and one validation helper. Subscription is not a third profile: it is additive (its own Harness,
ModelConfig, EgressPolicy and Agent, direct to `api.anthropic.com`) and coexists with either
profile, so it is its own block.

| `drydock.yaml` (M2 section 6.1) | Chart value | Rendered today |
|---|---|---|
| `providers.<n>.type` | `providers.<n>.type`, enum `mock`, `anthropic` | selects the AgentgatewayModel body; `mock` also deploys `mock-llm` when a model uses it |
| `providers.<n>.credentials.apiKey: env:X` | `providers.<n>.secretRef.name` | `policies.auth.secretRef.name`; the caller writes the Secret out of band |
| `models.<n>.provider` | `models.<n>.provider` | AgentgatewayModel `<n>` and ModelConfig `<n>` |
| `agents.<n>.harness` | `agents.<n>.harness`, enum `kagent` | `harnessRef.name: kagent-default` |
| `agents.<n>.models[].use` | `agents.<n>.models[].use`, exactly one entry | `template.inline.modelConfig.name` |
| `agents.<n>.prompt.file` | `agents.<n>.prompt.text` (the CLI inlines the file; Helm cannot read outside the chart) | `template.inline.systemPrompt` |
| none (M2 section 6.5 spike) | `subscription.enabled`, `subscription.image` | the four subscription objects |
| `cluster`, `budgets`, `prices`, `secrets`, `github`, `platform` | not chart values in this change | nothing |

Schema rules (all with a negative test, section 7):

- `additionalProperties: false` on every object; map keys (`providers`, `models`, `agents`) are
  DNS labels of at most 63 characters; a `models` key ending in `-` and eight digits is rejected
  (the "no date suffix" convention in `AGENTS.md`).
- `providers.<n>`: `type` required. `anthropic` requires `secretRef.name` (DNS-1123 subdomain);
  `mock` forbids `secretRef`.
- `agents.<n>`: `harness`, `models` (min 1, max 1), `prompt.text` (non-empty) required.
- `subscription`: `enabled` required; `image` must match
  `^[a-z0-9][a-z0-9._:/-]*@sha256:[a-f0-9]{64}$`; `enabled: true` requires `image`. There is no
  default image.
- Template validation (`drydock.validate`, F5): every `models.<n>.provider` is a declared
  provider; every `agents.<n>.models[].use` is a declared model.

A declared provider that no model uses renders nothing. That is what lets the overlays compose
without `null` (F7): after `anthropic` then `mock`, provider `anthropic` is still declared and
inert.

D5. **The chart never touches a Secret.** `Hunter decided` (AGENTS.md "No secrets").
The schema has no key that can hold a credential (strictness is recursive, and a test walks the
schema to prove it); templates contain no `kind: Secret`, no `lookup` and no `.Files`; the only
credential-related values are Secret names. Keys stay with `profiles/secrets/k8s/put-secret.sh`
and the silent prompt in `docs/subscription.md`. Because values hold no secret, the Helm release
record in `drydock-inference` holds none either.

D6. **NetworkPolicies, the ServiceAccount and the Role are unconditional; there is no toggle.**
`architect decided:` the controller runs in `trusted-proxy` mode, so the policies are the
boundary, and `AGENTS.md` forbids widening one without a failing e2e first. A
`networkPolicies.enabled` value would be a one-flag way to remove the boundary, and the strict
schema rejects any attempt to pass one. All four policies render in every case, including the
`mock-llm` policy when no mock is deployed (as today). The files move verbatim, comments
included.

D7. **Subscription image is a value, fail-closed.** `hack/subscription-image.sh` keeps building
and pushing, then passes the digest-pinned reference with `--set-string subscription.image=...`
instead of `sed` on a placeholder. An unpinned or missing reference cannot render (D4 rules), so
the `SUBSCRIPTION_IMAGE_REF` placeholder and the "applying this file directly fails on purpose"
convention go away.

D8. **Install command and state.** The one command, used by `profile.sh`:

```
helm upgrade --install drydock "$ROOT/charts/drydock" --namespace drydock-inference \
  --server-side=true --force-conflicts --reset-then-reuse-values \
  -f "$ROOT/charts/drydock/profiles/$profile.yaml"
```

and by `subscription-image.sh` (no `--install`: the stack must already be up):

```
helm upgrade drydock "$ROOT/charts/drydock" --namespace drydock-inference \
  --server-side=true --force-conflicts --reset-then-reuse-values \
  --set subscription.enabled=true --set-string "subscription.image=$ref"
```

`architect decided:`
- `--server-side=true --force-conflicts`: the chart is the source of truth. Re-running
  `make profile` reverts out-of-band edits, which is what kubectl apply did when both sides were
  manager `kubectl`, and what `TestDeadBackendFailsTask` relies on to get the mock back (F12, V1).
- `--reset-then-reuse-values`: the two scripts each own one knob. A profile switch must not drop
  subscription mode, and enabling subscription must not reset the profile. The M2 CLI will pass
  complete values and will not need it.
- No `--wait`, no `--rollback-on-failure`: Helm's readiness watcher does not understand
  `status.parents[].conditions` on AgentgatewayModel. `profile.sh` keeps its explicit waits
  (gateway Deployment appears, rollouts, Service port 8080, model conditions) and gains the
  `agent/sample` Ready wait that the `agent` target had.
- No `--take-ownership` in scripts: it would adopt any same-named object silently. CI always
  starts from an empty cluster. Migrating an existing cluster is section 8.

D9. **Make targets.** `architect decided:` `profile` keeps its name and interface
(`hack/profile.sh mock|anthropic`) because the README, the unit tests and the e2e call it, and M2
WP11 deletes it. `security` and `agent` are removed, not aliased (no shims); `up` becomes tools,
cluster, install, gateway, image-load, profile. Switching to `anthropic` now removes `mock-llm`
(Helm prunes); M1 left it running.

D10. **Tooling: nothing new.** Helm 4.3.2 is already pinned, checksummed for three platforms and
installed by `hack/tools.sh`; CI runs `make tools` before `make lint` and `make test` and `make up`
runs it first, so `.github/workflows/ci.yml`, `install/versions.env` and `install/checksums.txt`
do not change. `lint-prereqs` gains `helm` ("run make tools"). `architect decided:`
- Golden tests are Go tests that shell out to `helm template` (M2 D6 shells out too; the Helm SDK
  would be a large dependency and helm-unittest an unpinned plugin). The test requires
  `helm version --short` to report `HELM_VERSION` from `install/versions.env` and fails with
  "run make tools; use make test" otherwise, so goldens are always produced by the pinned binary.
- kubeconform keeps `-strict -ignore-missing-schemas`: built-in kinds are checked offline against
  the committed goldens; CRD kinds are checked by the API server in the e2e (F8). Vendoring CRD
  schemas needs a converter and network at lint time and is left out.
- YAML parsing in tests uses `sigs.k8s.io/yaml`, already in `go.sum` and made a direct
  requirement by PR #3. No other dependency.

  Note, 2026-12-06: CRD JSON schemas were adopted after the chart shipped, reversing the exclusion
  above and in the out-of-scope list. `hack/crd-schemas.sh` generates a schema for each custom
  resource kind the chart and `test/e2e/testdata` render, from the pinned kagent, agentgateway and
  Gateway API CRDs, into `install/crd-schemas/`; `make drift` checks them against the pins.
  `hack/lint-chart.sh` runs `helm lint --strict` and strict kubeconform without
  `-ignore-missing-schemas`, with the core schemas taken from a pinned commit
  (`KUBERNETES_JSON_SCHEMA_REF`) at `KUBERNETES_VERSION`, which `hack/check-versions.sh` requires to equal
  the version of `KIND_NODE_IMAGE`. A rendered kind with no schema now fails lint instead of passing
  unchecked. The decision text above is left as written.

D11. **Chart metadata and version.** `Chart.yaml`: `apiVersion: v2`, `name: drydock`,
`type: application`, `version: 0.1.0`, `appVersion: "0.1.0"`, `description`, `home` and `sources`
(`https://github.com/HMetcalfeW/drydock`), `annotations: {artifacthub.io/license: Apache-2.0}`
(chart v2 has no license field; this annotation is the convention). No `dependencies`, so no
`Chart.lock`. `architect decided:` the version is not added to `install/versions.env`: nothing
resolves this chart by version (it is installed from the path), so there is no pin to restate. A
test pins the metadata, so a bump is a reviewed change. It stays `0.1.0` until M2 publishes it.

D12. **Drift.** `make drift` is unchanged: it audits third-party install plans. The chart's
equivalent of `install/kagent-export` is `charts/testdata/golden`, checked by `make test`; a
template or values change without a reviewed golden update fails. Cluster drift is reverted by
`make profile` (D8). A live diff, documented and not a gate:
`helm template drydock charts/drydock -n drydock-inference -f <profile> | kubectl diff --server-side -f -`.

### 4.3 Contract (binding names)

| Name | Value |
|---|---|
| Chart path, release, namespace | `charts/drydock`, `drydock`, `drydock-inference` |
| Profile overlays | `charts/drydock/profiles/mock.yaml`, `charts/drydock/profiles/anthropic.yaml` |
| Anthropic Secret (unchanged) | `drydock-inference/anthropic-api-key`, key `Authorization` |
| Subscription Secret (unchanged) | `kagent/claude-oauth-token`, key `token` |
| Golden cases | `mock` (16 objects), `anthropic` (14), `mixed` (16: opus on anthropic, the rest on mock), `mock-subscription` (20), `anthropic-subscription` (18) |
| Golden update | `go test ./charts -update` |
| Fixed test digest | `sha256:` followed by 64 `a` characters, image `registry.test:5000/drydock/claude-subscription` |

## 5. Work packages

One dependent chain with one side branch. WP1 first; then WP2 and WP3 may run in parallel
(disjoint files, separate worktrees per the global rule) or serially. Builders are Sonnet; the
reviewer is Opus and sees the diff, this plan and the playbook only. Items marked `[PR #3]` apply
only when PR #3 is in the branch (NH1).

### WP1. Chart and offline tests

Files: `charts/drydock/**`, `charts/charts_test.go`, `charts/parity_test.go`,
`charts/testdata/**`; `go.mod` and `go.sum` only if `go mod tidy` moves `sigs.k8s.io/yaml` to a
direct requirement.

Spec: sections 4.1, 4.2 (D1 to D7, D11) and 4.3. Each template is the current manifest with only
the substitutions the design names; comments in the security files are kept. Sources:
`profiles/inference/**`, `install/security/**`, `agents/**` in the tree, and for subscription
`git show origin/feat/claude-subscription:profiles/subscription/<file>`. No labels or annotations
are added to any object (Helm adds its ownership metadata at install, not in the template). The
tests of section 7.1.

Acceptance:
```
PATH="$PWD/.bin:$PATH" go test -race -count=1 ./charts/...
.bin/helm lint --strict charts/drydock
.bin/helm lint --strict charts/drydock -f charts/drydock/profiles/anthropic.yaml
go tool kubeconform -strict -ignore-missing-schemas -kubernetes-version 1.37.0 -summary charts/testdata/golden
go mod tidy -diff && golangci-lint run ./charts/...
```
Depends on: nothing. Hand back with files staged.

### Gate G1 (checker)

`PATH="$PWD/.bin:$PATH" go test -race -count=1 -run 'TestMigrationParity' -v ./charts/...` passes
while the old manifests are still in the tree. Its output goes into the handoff's RAN section:
after WP2 the test and its inputs no longer exist.

### WP2. Switchover: scripts, Makefile, script tests, e2e, removal of the old manifests

Files: `hack/profile.sh`, `hack/security.sh` (delete), `hack/hack_test.go`,
`profiles/profiles_test.go`, `profiles/inference/**` (delete), `install/security/**` (delete),
`agents/**` (delete), `Makefile`, `test/e2e/suite_test.go`, `test/e2e/helpers_test.go`,
`test/e2e/chart_test.go` (new), `charts/parity_test.go` (delete).
`[PR #3]` `hack/subscription-image.sh`, `hack/subscription_test.go`, `profiles/subscription/**`
(delete).
Must not change: `test/e2e/security_test.go`, `test/e2e/gateway_test.go`,
`.github/workflows/ci.yml`, `install/versions.env`, `install/checksums.txt`, `hack/tools.sh`,
`profiles/secrets/k8s/put-secret.sh`, anything under `charts/` except the one deletion.

Spec:
- `hack/profile.sh mock|anthropic`: argument and `ANTHROPIC_API_KEY` checks first, as now (no
  cluster call when they fail); require `kubectl` and `helm`; CRD preflight (D1); create the
  namespace; for anthropic run `put-secret.sh` as now; the D8 command; the existing waits; wait
  for `agent/sample` Ready (10m). Bash 3.2, shellcheck, `shfmt -i 2 -ci`.
- `Makefile`: D9; in `lint`, replace the kubeconform line with `helm lint --strict` for the
  chart and for each overlay, and kubeconform over `charts/testdata/golden test/e2e/testdata`;
  add `helm` to `lint-prereqs`.
- Unit tests, section 7.2. Remove `TestSecuritySh`, `TestSecurityShFailures` and
  `TestSecurityManifests` from `hack/hack_test.go` (the last is replaced by WP1's invariants);
  keep `TestControllerAuthIsConfigured`. `TestModelManifests` keeps only the `dead` case.
- e2e, section 7.3.
- `[PR #3]` `subscription-image.sh` ends with the D8 subscription command and dies with "is the
  stack up? run make up" if it fails; the `sed` and the placeholder go. `TestSubscriptionProfile`
  is removed from `profiles/profiles_test.go` (WP1's pins replace it).
- Verification items, each recorded in the handoff as Confirmed or Refuted with the command:
  - V1 (F12): after `kubectl apply --server-side --force-conflicts -f test/e2e/testdata/dead`,
    `hack/profile.sh mock` restores `spec.baseURL` on all three models and leaves ModelConfig and
    Agent generations unchanged. If Refuted, stop and return to the architect.
  - V2 (F13): `TestProfileKeepsOtherValues` (section 7.3) passes. If Refuted, stop and return to
    the architect (fallback: read the previous values with `helm get values -o json` and the
    pinned `jq`, and pass them back explicitly).

Acceptance: `make lint && make test`; with a cluster (see NH2 before running anything):
`make up && make e2e && make down`.
Depends on: WP1 and G1.

### WP3. Documentation

Files: `AGENTS.md`, `README.md`, `docs/architecture.md`; `[PR #3]` `docs/subscription.md`.

Spec: `docs/architecture.md` install table and extension table (a profile is an overlay under
`charts/drydock/profiles/`), plus a short "drydock chart" section: release name and namespace,
the D8 command, the values-to-`drydock.yaml` table, rollback (`helm rollback drydock <revision>
-n drydock-inference`, stated as not exercised by a test), the live diff of D12, and that
`helm uninstall drydock` removes the controller's NetworkPolicy and so must be followed by a
reinstall or `make down`. `AGENTS.md`: the controller-auth paragraph points at
`charts/drydock/templates/security/` and `make profile`; the `make lint` comment names
`helm lint`; a "Helm chart" rule set: no Secret, no `lookup`, no credential-shaped value key; no
toggle for the security templates; goldens change only through `go test ./charts -update` and are
reviewed; the one-off migration of section 8. `README.md`: the `install/security/` reference.
`[PR #3]` `docs/subscription.md`: step 2 applies all four objects, step 3 is removed, leaving the
mode is the D8 command with `subscription.enabled=false`.

Acceptance:
`! rg -n 'install/security|profiles/inference|agents/models|agents/sample|make security|make agent|security\.sh' AGENTS.md README.md docs/architecture.md`
and `make lint`. Depends on: WP1 (names only).

### Gate G2 (checker), then review

`make tools && make lint && make test && make build && make drift`, with the coverage figure
reported from `make test`. `git diff --exit-code -- charts/drydock charts/testdata` against the
index staged at G1 is clean (WP2 did not alter the chart or the goldens). Then the e2e gate
(NH2), then the independent reviewer.

## 6. Builder notes

- Never run `make up`, `make e2e`, `make down`, `hack/profile.sh` or any non-dry-run `helm` or
  `kubectl` command from this worktree until NH2 is answered (F14).
- `helm` in Go tests runs with `HELM_CACHE_HOME`, `HELM_CONFIG_HOME` and `HELM_DATA_HOME` set to
  `t.TempDir()`.
- Map iteration in templates is key-sorted, so model order in the output is haiku, opus, sonnet;
  parity compares by object identity, not order.
- `systemPrompt` is free text: render it with a quoting function.

## 7. Test plan

### 7.1 Chart, offline (`charts/charts_test.go`, table-driven, in `make test`)

| Test | Positive | Negative |
|---|---|---|
| Golden render | the five cases of 4.3 equal their golden files byte for byte; defaults equal `-f profiles/mock.yaml`; `-f anthropic -f mock` equals defaults | a changed template fails until `-update` |
| Schema and validation rejection (exit non-zero, message asserted, no output) | none | unknown top-level key; `networkPolicies.enabled=false`; `global.x`; provider type `openai`; anthropic without `secretRef`; `providers.anthropic.apiKey=<canary>`; `secretRef` on a mock provider; `secretRef.name` with uppercase or `_`; model key with a date suffix; model key that is not a DNS label; `models` as a list; model naming an undeclared provider; agent naming an undeclared model; harness `claude`; two entries in `agents.<n>.models`; empty `prompt.text`; `subscription.enabled=true` without image; image with a tag only; image `SUBSCRIPTION_IMAGE_REF`; image with a 63-character digest |
| Invariants, run on every golden case | exactly four NetworkPolicies named `kagent-controller`, `kagent-ui`, `inference-gateway`, `mock-llm`; the selectors, ports and `ingress: []` that `TestSecurityManifests` pins today; Role rules, `resourceNames`, no wildcard, no RoleBinding; one ServiceAccount; AgentgatewayModel names equal the `models` keys and equal the ModelConfig names; every ModelConfig points at the gateway URL in the release namespace | no `kind: Secret`; no cluster-scoped object; no namespace other than the release namespace and `kagent`; no `ipBlock`, empty selector or `0.0.0.0/0`; `mock-llm` Deployment and Service absent when no model uses a mock provider |
| Release namespace | rendering with `--namespace other` moves the inference objects and the gateway URL and leaves `kagent` objects in place | none |
| Subscription pins (from PR #3's `TestSubscriptionProfile`) | placeholder env value `kagent-credential-injected`, one env var, one destination, origin, header, prefix, Secret name and key, `actorJwt` and no `apiKeySecret`, image equals the value | no string in the rendered subscription objects matches PR #3's token pattern, except the image reference (its digest is 64 hex characters and would match) |
| Templates and schema, static | `Chart.yaml` fields of D11; every object node in the schema is closed | no `kind: Secret`, `lookup` or `.Files` under `templates/` |
| Migration parity (`charts/parity_test.go`, until WP2) | `mock` golden deep-equals `profiles/inference/base` + `mock` + `install/security` + `agents/**` minus the Namespace; `anthropic` likewise; `[PR #3]` `mock-subscription` minus `mock` equals `profiles/subscription/**` with the placeholder replaced | an object present on one side only fails with its identity |

Output paths covered: both provider types, a mix of the two, subscription on and off with each
profile, and a non-default release namespace.

### 7.2 Scripts, unit (stub `kubectl` and `helm`, recorded argv)

`hack/profile.sh` (`profiles/profiles_test.go`): mock runs the D8 command with the mock overlay,
creates no Secret, waits for `mock-llm` and `agent/sample`; anthropic stores the key before Helm
runs and uses the anthropic overlay; the key is in no argv and no output. Negative: no key or
empty key (no `kubectl` and no `helm` call); unknown or missing profile (exit 2); `helm` missing;
a CRD missing (preflight message, no `helm` call); `helm` fails (non-zero, no "ready" line);
Service without port 8080. No argv contains `--take-ownership` or a `--set` of a provider key.
`[PR #3]` `hack/subscription-image.sh` (`hack/subscription_test.go`): the existing registry cases,
now asserting the D8 subscription argv with the pushed digest and that `kubectl apply` is not
called; negative cases unchanged plus `helm` missing and `helm` failing.

### 7.3 End to end (`make e2e`, kind, `ubuntu-24.04-arm`)

- Existing tests pass unchanged in `security_test.go` and `gateway_test.go`: the policies and
  the Role now come from the chart.
- `applyDir` passes `--force-conflicts`, because Helm owns the fields the dead-backend fixture
  overwrites (F10).
- `TestProfileSwapRestores` also asserts that `spec.baseURL` of a model is the mock URL after
  `profile.sh mock` (drift reverted, V1) and keeps `assertKagentUnchanged` (a re-apply bumps no
  generation).
- `TestChartAdmits` replaces `TestAnthropicProfileAdmits`, table-driven over mock, anthropic and
  mock plus subscription (fixed test digest): `helm template ... | kubectl apply --server-side
  --force-conflicts --dry-run=server -f -` reports every expected object and model generations do
  not change. This is the CRD-schema check kubeconform cannot do.
- `TestReleaseOwnsResources` (new): `helm status drydock -n drydock-inference` is `deployed`; the
  object set of `helm get manifest` equals the `mock` golden's; each object carries
  `meta.helm.sh/release-name: drydock`. Negative: `helm upgrade` with
  `--set networkPolicies.enabled=false` fails and the release revision does not change.
- `TestProfileKeepsOtherValues` (new, V2): a `helm upgrade` with the D8 flags and
  `--set providers.e2e-unused.type=mock` (a declared, unused provider renders nothing, so the
  cluster does not change), then `hack/profile.sh mock`; `helm get values drydock -o json` still
  holds `providers.e2e-unused` and the mock models. Cleanup: one `helm upgrade --reset-values -f
  charts/drydock/profiles/mock.yaml` with the other D8 flags. Negative: after the cleanup the key
  is gone.
- `TestProfileAnthropicNeedsKey` is unchanged.
- Not covered by a test, stated plainly: the live anthropic profile and therefore the pruning of
  `mock-llm` on a real switch (no key in CI, as today), a real subscription run, `helm rollback`.

## 8. Migration, upgrade, rollback

- **Fresh cluster (CI, `make up`):** nothing to migrate.
- **Existing M1 cluster:** `make profile` fails with F9's ownership error and changes nothing.
  Either recreate (`make down && make up`), or adopt in place once, by hand:
  `helm upgrade --install drydock charts/drydock -n drydock-inference --server-side=true
  --force-conflicts --take-ownership -f charts/drydock/profiles/mock.yaml` (dry run Confirmed,
  F9; not executed). Adoption leaves the Namespace and every Secret untouched. With subscription
  mode in use, add the `subscription` values with the image reference currently on the Harness.
- **Upgrade:** `make profile` is `helm upgrade`; objects that leave the render are deleted.
- **Rollback:** `helm rollback drydock <revision> -n drydock-inference`; no hooks and no Secrets
  are involved, so it is a plain re-apply of the stored manifest. Documented, not tested.

## 9. Open decisions

### needs Hunter

- **NH1. Merge order with PR #3.** Recommended: merge PR #3 first, then merge `main` into
  `feat/helm-chart` (Hunter runs both merges), then build; all `[PR #3]` items land in this
  change and the subscription parity case runs. Alternative: this change first without the
  `[PR #3]` items (the chart still ships the subscription templates, pinned by goldens and field
  tests but without a parity run); PR #3 then merges `main`, conflicts in `Makefile`,
  `AGENTS.md` and `profiles/profiles_test.go`, and picks up the `[PR #3]` items itself.
- **NH2. The running M1 cluster.** This worktree shares its kubeconfig with the main checkout
  and has no Terraform state (F14), and that cluster holds `kagent/claude-oauth-token`, a value
  `claude setup-token` shows once. Choose how the e2e gate runs: (a) CI only, after Hunter
  pushes; (b) Hunter recreates the cluster from the main checkout and re-enters the token
  afterwards; (c) adopt in place with the section 8 command, then run `make e2e` from the
  worktree against it. Until answered, no agent runs a cluster-changing command here.

### architect decided (reasons with each decision)

D1 no hooks, CRD preflight. D2 release namespace, no Namespace object. D3 `kagent` literal.
D4 `drydock.yaml`-shaped values, profiles as overlays, subscription as its own block. D6 no
security toggle. D8 server-side apply with force, reuse of values, explicit waits, no
`--take-ownership` in scripts. D9 `profile` kept, `security` and `agent` removed. D10 no new
tool, plugin or CRD schema. D11 version `0.1.0`, not in `versions.env`. D12 `make drift`
unchanged. No `helm.sh/resource-policy: keep` on the policies: `helm uninstall` is an explicit
act, and kept objects would diverge from the parity claim.

## 10. Risks and follow-ups

- R1. F12 or F13 Refuted on the live path (V1, V2). Both stop the package and return here. V2
  has a named fallback in WP2; V1 has none designed yet, and without it the dead-backend e2e
  cannot restore the mock through `profile.sh`.
- R2. `helm uninstall drydock` removes the controller NetworkPolicy while kagent keeps running in
  `trusted-proxy` mode. Documented in WP3; the same exposure exists today between `make install`
  and the policies being applied.
- R3. A profile switch now prunes (D9). Anyone relying on `mock-llm` surviving a switch to
  anthropic loses it; the M1 non-goal "no pruning" is reversed. No test exercises the real switch.
- R4. CRD kinds have no offline schema check; a field typo in a CRD object is caught by the e2e
  dry run, not by `make lint`.
- R5. `go test ./...` outside `make test` fails in `./charts` without the pinned Helm on `PATH`,
  with a message naming `make tools`.
- R6. The chart is installable only on the local kind cluster until the mock image is published
  (image tag and pull policy are literals).
- R7. Follow-up for the M2 architect, not built here: M2 section 12 WP4 becomes a mapping from
  `config.Stack` to chart values plus `helm template`; WP6's apply, prune-by-label and diff
  become `helm upgrade --install` and the D12 diff; the rendered Namespace of section 6.3 becomes
  `--create-namespace`; the `app.kubernetes.io/managed-by: drydock` label is superseded by Helm's
  release ownership; the binary must embed the chart.
