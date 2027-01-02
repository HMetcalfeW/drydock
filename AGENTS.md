# AGENTS.md

Rules for anyone, human or agent, changing this repo. Read `docs/architecture.md` first.

## Where the project is

M1 is built and on `main`: the kagent and Agent Substrate stack on kind, agentgateway, the mock,
controller authentication, the `anthropic`, `bedrock` and `openrouter` profiles (and `openrouter` beside one Claude backend, as `anthropic,openrouter`) and the opt-in subscription mode. M2 (a Go CLI
`drydock`, `drydock.yaml`, a catalog of persona agents, agents that users define and run with a
plain request) is planned, not built. Do not document or reference M2 features as if they exist.
The orchestration filter does create thin per-request Agents for the release's own agents: over MCP only,
one `github.com` repository at a full commit SHA, public or a private one the operator lists
([`docs/private-repos.md`](docs/private-repos.md)), or one snapshot of a folder that a caller uploaded to the
release's snapshot store ([`docs/local-folders.md`](docs/local-folders.md)), harness `kagent-default`
or, while `build.enabled` is on, `drydock-build` for a build agent
([`docs/build-agent.md`](docs/build-agent.md)). The
filter's sweep removes
those Agents and kagent expires their sessions after 25 hours idle. A cap for each caller waits for
per-caller identity. The CLI and agents that users define are planned, not built.
drydock's own Kubernetes resources are a Helm chart, `charts/drydock`, installed as release
`drydock` by `make profile` (see "Helm chart" below).

## Workflow

- Work on a `feat/`, `fix/`, `docs/`, `test/` or `chore/` (dependency and tooling changes) branch,
  never directly on `main`.
- Conventional commits with a scope (`fix(security): ...`), first line under 72 characters, the body
  explaining why. Commits are GPG-signed and signed off: `git commit -S --signoff`.
- No AI attribution anywhere: no `Co-Authored-By` trailer, no "Generated with" line, in commits, PR
  bodies or files.
- Every change goes through a pull request. Both required CI checks on arm64,
  `lint, unit tests, build, image, drift` and `end-to-end on kind`, must be green before merge. Merge on
  GitHub with a squash commit. Tags and releases stay with the maintainer.
- Agents merge here. This is the opt-in that the merging rule in the `HMetcalfeW/agentic-workflows`
  playbook asks for. The main session, never a subagent, merges its own PR with
  `gh pr merge <n> --squash --match-head-commit <scored sha>` once every merge condition in section 6 of
  that playbook holds. The score comes from an independent reviewer in a fresh context, covers the complete
  diff, and must be above 85 out of 100 with no finding open.
- Parallel work uses separate `git worktree`s, never a shared working tree.
- Internal plans, designs, milestone records and reviews are kept outside the repository; only
  documents for users and contributors are committed.
- A behaviour change ships with tests, positive and negative.
- Checks that need a live credential (the `anthropic` profile, the `openrouter` profile, the `bedrock`
  profile and `make bedrock-live`, subscription mode) are manual and never run in CI. The `bedrock`
  profile reads a private values file outside the repository and is documented in
  [`docs/bedrock.md`](docs/bedrock.md); CI exercises it only against the mock, with synthetic values, and
  on a workstation it assumes the invoke role from your AWS sign-in. The `openrouter` profile is documented in
  [`docs/openrouter.md`](docs/openrouter.md); CI exercises it only against the mock, with a placeholder
  key, and never calls OpenRouter. A selection that names two live backends, `anthropic,openrouter`, is a
  live check too, and a manual one: it reads both keys, so it needs a person at the keychain for two
  prompts (Allow each, never Always Allow). CI runs a combination only as `bedrock,openrouter`, against the
  mock with synthetic values, and never one that installs an Anthropic model. On a workstation
  `bedrock,openrouter` is a live check of both backends. `make e2e` refuses to start while a live model is
  installed, so apply `mock` first.

## Gates

CI runs jobs `static`, `unit`, `hack` and `e2e` in parallel (the two required checks must be green before
merge; a pull request that changes only files the cluster tests do not use, such as documentation, Go unit tests
or `infra/aws`, skips `e2e` ([`test/README.md`](test/README.md) has the exact set), and a push to `main` skips a
shard only when GitHub's records show that its `E2E` step passed on the same tree in the merged pull request's CI
run, so never on the strength of a pull request that skipped it). `static` runs `make tools`, `lint`, `build`,
`image` and `drift`; `unit` runs `make tools` and `test-unit`; `hack` runs `make tools` and `test-hack`. The
required check `lint, unit tests, build, image, drift` is job `check`, which runs whatever
they did and passes only when all three succeeded. Each of the three has a Go cache of its own, keyed by
`go.mod` and `go.sum`, and `unit` and `hack` expire its cached test results before they test. Only `main`
saves caches, except the tool archives, which `static` saves in any run that misses them. In CI `go test`
stops a hung test after 10 minutes, before the job's limit of 15 (`TEST_TIMEOUT`, 40 minutes by default). Job
`e2e` is ten shards,
each on its own runner and cluster. `hack/orchestration-kind.sh` lists each shard's tests: `main` (the gateway
acceptance runs and every e2e test no other shard lists, a new one included), `sweep` (the failed-Agent sweep,
which waits out a three-minute grace, with the hostile repository test beside it), `cluster`
(`TestCrashedRunEndsFailed`, which kills the worker that runs every sandbox, then
`TestSandboxNetworkFromInside`, which turns the sandbox shell on until it ends, one at a time, and then, once
both passed, `TestControllerPolicySurvivesChartUninstall`), `profiles`, `failures`, `runs`, `tasks`, `build`,
`limits` and `pool`. The last three install the chart with `build.enabled` and the image that each of them builds
first, and each runs its tests one at a time: `build` runs `TestBuildHarnessProof`,
`TestBuildSandboxHoldsNoCredential`, `TestBuildAgentEgress`, `TestReviewAgentsHaveNoShellBesideBuild`,
`TestOnlyBuildAgentsUseTheBuildHarness`, `TestBuildAgentRunsThroughGateway`, `TestBuildAgentAdmission` and, last,
`TestCrashedBuildRunEndsFailed`, which kills the worker; `limits` runs `TestBuildShellLimits`; `pool` runs
`TestBuildFilesAndMemory` and then `TestBuildFullWorkerPool`.
Every shard but `main` fails unless each of its tests passed. The uninstall test uninstalls the chart, so it
runs in a run of its own, and only where `DRYDOCK_E2E_UNINSTALL=true`. The required check `end-to-end on kind`
is job `e2e-result`, which passes only when every shard succeeds. Anyone who runs the
checks by hand should follow the same order; locally
you normally run targeted tests instead (see below). For the gates below, CI only sets up Go, expires cached
test results and calls these `make` targets, and every tool they need is the pinned binary in `.bin/`, so a
local run and a CI run use the same tools.

```sh
make tools    # sha256-verified binaries into .bin/: kubectl, helm, kind, kagent, jq, gitleaks, tflint, golangci-lint, shellcheck, tofu, tflint-ruleset-aws, grype (twelve tools); a tool already in `.bin/` is kept when its sha256 is the one tracked in `install/binaries.sha256`; a bump changes `install/versions.env`, `install/checksums.txt` and then `install/binaries.sha256` (`hack/tools.sh --verify-all`, then `--update-binaries`) before `make tools` installs the new version; `make tools` stops when `install/checksums.txt` names an asset digest the tracked line was not made from
make lint     # versions, `hack/tools.sh --check-binaries` (install/binaries.sha256 is complete and matches checksums.txt), go mod tidy, `hack/golangci-lint.sh` (custom golangci-lint with nilguard; also fails on unformatted Go: make fmt rewrites it), shellcheck, shfmt, actionlint, tofu, tflint, `hack/aws.sh lint` (`tofu fmt`, `validate` and tflint on `infra/aws/bedrock` and `infra/aws/eks`), hack/lint-chart.sh (`helm lint --strict` and strict kubeconform against `install/crd-schemas` for the custom resources and `install/core-schemas` for the core kinds, with no network), gitleaks (working tree and commit history); its parts lint-{pins,go,shell,tofu,cloud,chart,secrets} each run alone too, and make lint runs LINT_JOBS (default 4) of them at once, lets all finish and names the failed ones
make test     # the mocked `tofu test` of `infra/aws/bedrock` and `infra/aws/eks` (`hack/aws.sh test`), run beside go test -race on every package except ./hack (its tests run in parallel without the race detector), including the chart golden tests (need the pinned helm from make tools); fails under 85.0% total coverage
make test-unit # `make test` without ./hack: the tofu and Python tests beside the race run, then the 85.0% coverage gate
make test-hack # the ./hack tests of `make test`, without the race detector
make build    # go build, plus linux/amd64 and linux/arm64 cross-compiles of the mock
make image    # docker build for amd64 and arm64; it and `make image-load` stop before docker when the mock image's sources hold a file git does not track, ignored or not; `make image` then builds the snapshot store image for both and checks that it holds only its listed files and package records, that git, its libraries, os-release and the package records are byte for byte those of the image its `kagent` stage names, that its programs are built for each platform and that the store and git run in it (hack/check-snapshot-image.sh)
make drift    # install/kagent-export matches what the pinned CLI would install; every tag of install/oci-digests.txt and of the agentgateway images still has its recorded digest; install/crd-schemas matches the pinned CRDs and install/core-schemas the pinned schema commit (hack/crd-schemas.sh); images/claude-subscription and images/build-agent are based on kagent's Claude harness image; the `kagent` stage of images/snapshot-store is its golang-adk image and its final stage is `FROM scratch` (hack/check-images.sh); `hack/tools.sh --verify-binaries` (install/binaries.sha256 matches the binaries inside the pinned archives of every platform) (needs network)
```

The scheduled nightly (cron) runs `static`, `unit`, `hack`, `check` and `image-scan`: never `e2e`, never a live
profile. When `static`, `unit`, `hack` or `image-scan` fails (a run in which one was cancelled and none failed
leaves the issue alone), job `nightly-report` opens or updates one issue titled `Nightly CI failed on main`, and
the next green nightly comments on it and closes it. The nightly also scans the published images (job `image-scan`,
`make scan-published`, over `install/published-images.txt`): a Critical or High finding that
`install/accepted-vulnerabilities.json` does not accept, an expired acceptance or a list with no image fails it
into the same issue. The same job then runs `make scan-built` (`hack/image-scan.sh --built`), which builds the
snapshot store image as `main` has it, for both platforms, and fails by the same rules, with the acceptances of
`snapshot-store`: the published scan covers the released images on that list, this one tells whether a release would fix it. Then it
runs `make scan-platform` (`hack/image-scan.sh --platform`). Each of the two runs also when a scan before it
failed. `make scan-platform` covers the upstream images of the platform: the image lines of
`install/oci-digests.txt`, the agentgateway, metrics-server, registry and PostgreSQL pins of
`install/versions.env`, and the images that the charts of the install pin by digest. Those charts are `kagent`,
`substrate`, `substrate-atelet` and `substrate-podcert`, the ones `hack/install-kagent.sh` installs and checks. Today
`kagent` pins its harness images (claude-harness, codex-harness and golang-adk) and `substrate` its own agentgateway
build, RustFS and the AWS CLI.
The pinned `helm` renders each chart by its digest of `install/oci-digests.txt` with
`install/kagent-export/values/<chart>.yaml`. A line that holds `@sha256:` must be
`key: repository[:tag]@sha256:<64 lowercase hex>`, quoted or not, and its image is added whatever the key is. An
`image`, `workerImage` or `guestImage` line without a digest must name a kagent or Substrate image of that record
at its tag; an empty `workerImage` or `guestImage` is skipped. Any other line without a digest that holds
`ghcr.io/kagent-dev/` must be `key: reference`, quoted or not, whatever the key, with a reference of that record at
its tag. An image of another registry named only by tag under another key is not recognised. The images that only
build or create something (the kind node, BuildKit, the SBOM scanner, the Go builder) are left out. The job
summary gets the counts of Critical and High findings for each image and platform. A Critical finding that
`install/accepted-vulnerabilities.json` does not accept for that image fails it, after every image is scanned, and
the log names each one; a High finding fails nothing. The `image` of such an entry is the repository with the
registry and without a tag or digest, such as `docker.io/library/postgres`; the other rules are those of drydock's
images, and an expired entry fails every scan, of drydock's images and of the platform's. It also fails when a scan
did not complete, when the summary cannot be written, when the list is malformed or has no image, when a chart
lacks its values file or its line in the record or cannot be rendered, when a line of a chart breaks the rules
above, when a chart renders no image, or when `kagent` or `substrate` pins none by digest. After
`make drift`, `static` runs `make vulncheck` on the nightly (`go tool govulncheck ./...`, a `tool` directive of
`go.mod`), which fails when the Go code reaches a vulnerability that the Go vulnerability database lists (needs
network). Pull requests, pushes and manual runs run neither this check nor any of the three scans.
The last step of `static` on the nightly, `make check-latest-pins` (`hack/check-latest-pins.sh`),
fails when one of ten pins in `install/versions.env` is behind the highest stable `vX.Y.Z` tag of its upstream
repository: `KAGENT_VERSION`, `SUBSTRATE_VERSION` (checked against `kagent-dev/substrate`, the fork whose charts and
images kagent installs), `AGENTGATEWAY_VERSION`, `GATEWAY_API_VERSION`, `HELM_VERSION`, `KIND_VERSION`,
`OPENTOFU_VERSION`, `METRICS_SERVER_VERSION`, `GRYPE_VERSION` and `KUBECTL_VERSION` (compared only with the releases
of its own major.minor, so a newer Kubernetes minor does not count). The node's `KUBERNETES_VERSION` is not watched,
because no `kindest/node` image of a newer patch exists yet. The check needs network and no credential (git runs
with only `PATH` of your environment, outside any repository), so a new upstream release shows up in that same
issue; a prerelease does not count. Its exit status is 0 when every pin is current, 1 when a pin is behind, 2 when
one could not be checked (a remote that does not answer within a minute, a remote that lists no release to compare
with, or a pin that is missing or not a release version: never reported as up to date) and 3 when the script could
not start (a bad `DRYDOCK_PIN_FETCH_TIMEOUT`, a line of `versions.env` that `hack/lib.sh` refuses, or a pin list in
the script that asks for something it does not know). A stale pin keeps the nightly issue open, with a new comment
each night, until the bump lands; each comment names the failing job and step, so a new lint, test, drift or
vulnerability failure stays visible there (and a failure earlier in `static` skips the pin step that night). Pull
requests, pushes and manual runs never run it, so a stale pin cannot put a failing check on a pull request; run
`make check-latest-pins` yourself whenever you want the answer. A manual `workflow_dispatch` run executes every job
but `image-scan`, `e2e` included, and never touches the issue. The schedule lives in `ci.yml`, the workflow that
gates pull requests: after 60 days without repository activity GitHub disables a public repository's scheduled
workflow, and a disabled workflow runs on no event. A later commit does not restart it. Re-enable it with
`gh workflow enable ci.yml` (or from the Actions tab) before relying on the required checks of the first pull
request after a long idle spell.

Locally, run the tests for what you changed, not the whole suite: `go test ./hack -run '<Name>'` for a
script or its test, or `go test ./<package>` for the Go package you touched. CI runs the full suite on every
pull request, so opening a pull request is how you get it. Use `make test` locally
only when you really need the whole suite (a change to shared helpers such as `hack/lib.sh`, or the coverage
gate). The Go test runs of `make test`, `make test-unit` and `make test-hack` (not the `tofu` and python steps
beside them) take one of four slots (`DRYDOCK_TEST_SLOTS` changes the number) under
`${XDG_CACHE_HOME:-$HOME/.cache}/drydock/test-slots`, shared by every worktree, and print a line and wait while
all are taken; the kernel frees a slot when its run and everything it started have exited, even after a SIGKILL
(`hack/test-slots.py`). CI takes no slot. The ./hack tests run in parallel: a new test calls `t.Parallel()`
first, unless it uses `t.Setenv`, changes the working directory, counts real clock time (a timeout measured in
seconds) or touches state shared between tests.

With a cluster (Docker running):

```sh
make up
make e2e
make down
```

The host needs only Go, Docker and make (plus `curl`, `tar`, `unzip`, `openssl` and, for `make lint` and
`make test`, the system's `/usr/bin/python3`). `make lint` checks that
`make tools` has put its tools in `.bin/`, which the Makefile and every script put first on `PATH`.
The AWS module for Bedrock (`infra/aws/bedrock`, setup in [`docs/aws-bootstrap.md`](docs/aws-bootstrap.md))
has four more targets, never run by CI: `make aws-plan`, `make aws-plan-destroy`, `make aws-up` and
`make aws-down`. They need `AWS_PROFILE`. `aws-up` applies only the plan `aws-plan` saved, and
`aws-down` only the destroy plan `aws-plan-destroy` saved. Each asks for that plan's sha256, which the planning step
printed, on the terminal (`/dev/tty`) and compares it with the saved file's: consent is typed by a person, never read
from the environment (`DRYDOCK_AWS_APPLY` and `DRYDOCK_AWS_DESTROY` no longer exist), a pipe or a file, and with no
terminal the step refuses. State, tfvars and plans live in
`<your home directory>/.config/drydock` (the home of the password database; `XDG_CONFIG_HOME` is ignored, and the
directory and the files read from it must be yours, not links, not writable by others), never in the repo. They run OpenTofu under `env -i` with a fixed allow-list, in a copy of the module
made from the files git tracks at HEAD (a module with uncommitted, untracked or ignored files is
refused), so commit module changes before `make aws-plan`.
The AWS module for the EKS cluster (`infra/aws/eks`) has four targets of its own under the same guards, never run by
CI either: `make eks-plan`, `make eks-plan-destroy`, `make eks-up` and `make eks-down`. In the same private directory it
keeps `eks.tfvars`, the state directory `eks/` and the saved plans `eks/eks-plan.tfplan` and `eks/eks-destroy.tfplan`,
apart from Bedrock's `aws.tfvars`, `aws/`, `aws/plan.tfplan` and `aws/destroy.tfplan`. `hack/aws.sh eks output trust`
and `hack/aws.sh eks output caller_trust` print those outputs of its state on standard output. Two more targets,
never run by CI either, go with them ([`docs/eks.md`](docs/eks.md)): `make eks-setup` applies the default
StorageClass of `install/eks/` under `DRYDOCK_PLATFORM=existing` or `disposable`, and `make eks-scan` lists what a
cluster left behind in any enabled region and deletes nothing.

After a failed `make e2e`, `make diag` prints bounded, redacted cluster diagnostics (never failing on `kind` when `.bin` tools or the cluster are absent, and failing closed on `existing`/`disposable` trust errors or tampered `.bin` binaries). `make cluster-check` runs a read-only preflight check (reachability, Kubernetes version, node readiness, required API groups, namespace status and, where the snapshot store is installed, its CoreDNS line; it also reports the default StorageClass, the network policy setting, the nodes labelled for worker pods and, off kind, a Kubernetes version below `KUBERNETES_PATCHED_VERSION`, which never change the exit status) against the selected platform (`DRYDOCK_PLATFORM=kind|existing|disposable`, default `kind`). `make ci-prep` frees runner disk for the e2e job when it is short and refuses to run unless `CI=true`.

Use the HTTPS gateway and a caller-specific credential to connect Claude Code, Codex or other
clients. See [`docs/orchestrator.md`](docs/orchestrator.md).

## Controller authentication

The kagent controller runs in `trusted-proxy` mode (`install/values/kagent.yaml`). The drydock chart
enforces ingress NetworkPolicies and grants legacy `drydock-orchestrator` Role bindings read-only
access to agent metadata. `trusted-proxy` relies on verified callers at the edge, enforced pod
ingress policies and operator-only `pods/portforward` access. Rules for changes:

- Never revert the controller to `mode: insecure`, widen a NetworkPolicy, or add a route from the
  sandbox to the controller without a test in `test/e2e/security_test.go` that fails first.
- Orchestration clients use the exact HTTPS hostname and scoped caller identity. Keep `pods/portforward`,
  token minting and pod creation privileges with operators. On local kind the operator is the owner of the
  cluster, whose kind credentials mint each client's short-lived `drydock-orchestrator` token per call.
  Local kind acceptance may tunnel to the private gateway using its bootstrap identity. Keep bearer
  values out of arguments, environments, configuration, files and logs.
- The chart's private HTTPRoute reaches the token-reviewing filter on its bounded MCP and A2A paths.
  Keep the filter as the only orchestration peer permitted to reach the controller. The filter
  ServiceAccount has a dedicated grant to create TokenReviews.
- The stock `kagent` CLI and `kagent dashboard` cannot authenticate; do not call them against the cluster.
  kagent's UI is not installed.
- Never widen `global.watchNamespaces`, set `rbac.namespaces`, set `config.kubernetes.watchNamespaces` to
  anything but `[kagent]` (an empty list means every namespace), set `namespaceOverride` or the kagent
  config's `connection.namespace` to another namespace, or turn kagent's UI on without a test that fails
  first. An object kagent must see goes in `kagent`: one anywhere else is ignored without an error.
- `make drift` covers the auth values: after editing `install/values/kagent.yaml` run
  `hack/drift.sh --update`.
- `helm uninstall drydock` deletes the chart's `kagent-controller` policy and the peers it admits.
  `kagent-controller-base`, which `make install` applies before kagent starts, stays and admits no pod,
  so no pod reaches the controller until `make profile` reinstalls the chart.
- Never add a peer to `kagent-controller-base`, and never delete it while kagent runs; peers belong in
  the chart's policy. `hack/install-kagent.sh` applies it before `kagent install` and stops if the apply
  fails.

## Uploaded folders (the snapshot store)

With `orchestration.snapshotImage` set, the release runs `drydock-snapshots` in `kagent`, which holds users'
source code ([`docs/local-folders.md`](docs/local-folders.md)). Rules for changing it:

- It has two ports and one peer on each: the filter writes on 8080, the Substrate egress gateway reads on 8443,
  and the store connects nowhere (`egress: []`). Neither port asks for a credential, and the write port trusts
  the caller's fingerprint in the path, which only the filter sets, so the NetworkPolicy is the protection.
  Never add a peer, port, route, listener or credential without a test that fails first.
- Never log a file's name or content, in the store or in the filter.
- `make orchestration` writes one line into `kube-system/coredns` (`hack/local-gateway.sh`, kind only), so that
  the store's short name resolves. It refuses a Corefile it does not expect, never restarts CoreDNS and never
  removes the line. On another cluster the operator adds it; `make cluster-check` only reports it.

## Helm chart

`charts/drydock` holds drydock's own resources: the gateway (a second listener, `decisions` on 8081,
renders only while a model has `api: decisions`), the `AgentgatewayModel`s (three by default; a
deployment file adds more, such as the eight OpenRouter chat models of `examples/openrouter-deployment.yaml`,
and a decision model, which has no ModelConfig: the `mock` profile declares `jev-1-14`, and the example
declares it on OpenRouter), the mock, the ModelConfigs, the `sample` agent, the security objects,
the opt-in inference policy and the opt-in subscription and private orchestration objects (the snapshot
store among them, only while `orchestration.snapshotImage` is set). Its
values are shaped like the planned `drydock.yaml` (`providers`, `models`, `agents`) and
`values.schema.json` is strict. Rules for changing it:

- Never add a Secret, a `lookup` or a `.Files` read, and never a value key that can hold a
  credential. A provider names a Secret that the caller creates out of band; the chart does not.
- Never add a toggle for the security templates (`templates/security/`). They render in every case.
  The schema rejects an unknown key, so a toggle needs a schema change that a reviewer will see. The
  conditional parts are four, and `TestTemplatesStatic` pins the exact text of each. One is a rule,
  not a policy: the `inference-gateway` policy gains an ingress rule for the orchestration filter on
  8081 while `orchestration.enabled` is on and `orchestration.decisionModel` is set. Another is the
  `drydock-per-request-creator` RoleBinding, rendered only while `orchestration.enabled` is on. The
  third is the orchestration-filter peer in the `kagent-controller` NetworkPolicy
  (`networkpolicy-kagent.yaml`, port 8083), also rendered only while `orchestration.enabled` is on.
  The fourth is the build exception in `drydock-per-request-agents` (`admission.yaml`): the `drydock-build`
  Harness, the build templates, the one `egressPolicyRefs` entry and the public-repository rule, rendered only
  while `build.enabled` is on. With it off the policy's text is unchanged. A
  decision model is reachable only through the 8081 rule; never widen it, and never let a sandbox or
  an agent reach 8081.
- The two cluster policies in `templates/security/admission-cluster.yaml` are static, act on the whole cluster
  and fail closed. If one refuses what it should not, delete its binding:
  `kubectl delete validatingadmissionpolicybinding drydock-ownerreference-names` or
  `kubectl delete validatingadmissionpolicybinding drydock-garbage-collector-no-proxy`.
- The chart writes NetworkPolicies into `agentgateway-system` and `kagent`, so both namespaces must exist
  before the release installs.
- `hack/install-gateway.sh` and `hack/profile.sh` both apply the Namespace `drydock-inference` and must carry
  the same manifest: an apply without its Pod Security label would remove it.
- Keep the schema closed: `additionalProperties: false` on every object, and a negative test for each
  new rule.
- A limit we pick (a size, a time, a count or a threshold) is a chart value with a default, a closed
  schema range and a negative test, so an operator can override it. Limits that protect security or
  correctness, such as message ID lifetime and session expiry, stay fixed.
- Keep the layers apart. The chart ships mechanism and product defaults: `values.yaml` holds the mock,
  the three Claude names, `sample` and no reasoning-effort level. A profile file
  (`charts/drydock/profiles/<name>.yaml`) is provider wiring: a provider's type and Secret name, the three
  Claude names on a Claude backend, and the mock's decision model. It holds no host, slug, model list,
  level or agent binding, and the profile files' keys are disjoint, so their order does not matter. One
  operator's choices belong in a deployment file (`DRYDOCK_VALUES`), and
  `examples/openrouter-deployment.yaml` is the maintainers' own, which nothing reads unless you pass it:
  no script, make target or chart path reads it or falls back to it. The exit-2 message of `hack/profile.sh`
  names it, and `hack/lint-chart.sh` lints a profile with its example. [`docs/deployment.md`](docs/deployment.md) describes the layers for users.
- Goldens in `charts/testdata/golden` change only through `go test ./charts -update` (with the pinned
  helm on `PATH`, as `make test` does). Review the golden diff line by line as part of the change.
- Add no labels or annotations to templated objects; Helm records ownership at install.
- A change to a template or to values needs the golden diff, the schema tests and `make lint` green.
- A new rendered resource kind needs its JSON schema: in `hack/crd-schemas.sh` add a custom resource's
  `group/Kind` to `KINDS`, or a core kind's file name (such as `job-batch-v1`) to `CORE_KINDS` and to
  `coreKinds` in `hack/crd_schemas_test.go`, and run `hack/crd-schemas.sh --update`. Without it
  `hack/lint-chart.sh` fails with "could not find schema".
- Adding a `Gateway` in a new namespace requires adding that namespace to `gateway_namespaces` in
  `hack/install-gateway.sh`, which pre-creates the namespace and scopes the agentgateway controller's
  write `RoleBinding` there. It also needs a peer in the agentgateway controller's NetworkPolicy
  (`charts/drydock/templates/security/networkpolicy-agentgateway.yaml`, port 9978), or its proxy cannot
  fetch its configuration. `TestGatewayNamespacesMatchControllerPolicy`
  (`charts/platform_network_policies_test.go`) fails when the two lists of namespaces differ.
- Every Deployment the chart renders meets the restricted Pod Security Standard, turns service links off, sets
  a memory limit and an ephemeral-storage limit, and mounts no ServiceAccount token unless it calls the
  Kubernetes API (the filter does). `TestPodsMeetRestricted` checks every rendered Deployment, a new one
  included.
- Off kind (`existing`, `disposable`) `hack/profile.sh` refuses an image that is not pinned by digest:
  `mock.image`, `orchestration.filterImage` and `orchestration.snapshotImage`. `mock.image` accepts only the
  kind default or a digest.

An existing M1 cluster, installed before the chart, is not supported: recreate it with
`make down && make up`. In-place adoption (`--take-ownership`) is deliberately unsupported. Recreating
destroys the Secrets `kagent/claude-oauth-token`, `drydock-inference/anthropic-api-key` and
`drydock-inference/openrouter-api-key`, and the repository token Secrets in `kagent` that
`orchestration.privateRepositories` names (store those again with step 2 of
[`docs/private-repos.md`](docs/private-repos.md#set-up)): re-create
the token with the silent command in step 3 of [`docs/subscription.md`](docs/subscription.md) and run
`make subscription-image` again, run `make profile INFERENCE_PROFILE=anthropic` with
`ANTHROPIC_API_KEY` in the keyring (`hack/secret.sh set ANTHROPIC_API_KEY`) to store the key again, and run
`make profile INFERENCE_PROFILE=openrouter` with `OPENROUTER_API_KEY` in the keyring
(`hack/secret.sh set OPENROUTER_API_KEY`) to store that key again (for `anthropic,openrouter`, run that
selection with both keys stored). The Bedrock
credentials in `drydock-inference/bedrock-credentials` go too: run `make profile INFERENCE_PROFILE=bedrock` to assume the role again.

## Declarative-first

drydock prefers pinned Kubernetes CRDs and `charts/drydock` (see "Helm chart" above) over custom
orchestration code or per-persona runners. Planned M2 features mentioned below (the `drydock` CLI,
`drydock.yaml`, the persona catalog and user-defined agents) are not built yet; these constraints
apply to chart changes now and to that work when built. Rules for declarative work:

- Prefer native kagent and agentgateway CRD fields over custom orchestration code, but treat
  `install/crd-schemas/` as proving shape only (`hack/crdschemas/main.go` strips descriptions and
  CEL rules). Verify any new CRD field end-to-end on a disposable `kind` cluster (admission and
  runtime behavior) before exposing it in `charts/drydock` or planned M2 schemas.
- Keep `charts/drydock/values.schema.json` as the single schema source for the resolved chart
  values produced from the planned `drydock.yaml` operator config (see
  [`docs/architecture.md`](docs/architecture.md)) and any persona catalog or overlay inputs.
  Restrict non-operator persona inputs to a closed allow-list under `agents.<name>` (`harness`,
  `models[].use` naming an operator-declared `models` key, `models[].reasoningEffort` and
  `models[].allowedEfforts` from the schema's closed list, `prompt.text` or a CLI-resolved
  `prompt.file`, the boolean `workspace`, which says the agent takes a repository and which
  `allowedEfforts` needs, and any future chart-supported `agents.<name>` fields). The list grows only
  deliberately, one key per change with a schema change and a negative test: planned changes are
  a `skills` key, each entry naming an operator-declared skill by key as `models[].use` does, and
  the `harness` key, `kagent` or `build`; `build` renders only while the operator has set `build.enabled`.
  kagent loads skill and plugin content from outside the release, so
  the release holds each skill and plugin reference, from operator-approved sources only: an `oci`
  source pinned by digest or a `git` source over `https` pinned to a full commit SHA, with a
  `path` inside that pinned artifact if needed. `bucket` sources are not used: S3-compatible
  endpoints may not keep versions immutable, and the CRD allows an `http://` endpoint. Always reject
  chart-reserved names such as `subscription-probe`; require explicit operator approval before
  overriding an existing persona name, declared under `agents` or named in `orchestration.allowedAgents`
  (such as `sample`, `triage`, `review`, `security-review`, `security-verify` and `e2e-*`).
- Everything that defines an agent's behaviour (its prompt, model, tools and the MCP servers they
  reference, skill and plugin references, pinned as above, and any inline structured output schema:
  kagent's `spec.template.inline.outputSchema`) stays inline in the single Helm release, never in
  out-of-release objects such as CLI-created ConfigMaps or any ConfigMap a template reads
  (`systemPromptFrom`, `outputSchemaFrom`, `promptTemplate.dataSources`), so plain
  `helm template` and GitOps tools (Argo, Flux) render identical manifests. Any Go schema
  compilation using `santhosh-tekuri/jsonschema/v6` must disable filesystem loading
  (`Compiler.UseLoader(nil)`) and use synthetic in-memory URIs only; any future CLI resolution of
  persona prompt or schema file references must read only bounded regular git-tracked blobs from
  approved subdirectories, rejecting gitignored, untracked or symlinked paths.
- Planned (M2, not built): users define their own agents (name, model, prompt, skills) and run
  one with a plain request such as "perform a security review of repo xyz", writing no manifest.
  Built so far: the filter creates per-request Agents that reference a release agent (rules 2 and 3
  below, with a constant harness and host), and rule 4 is met for them (the filter's sweep and kagent's
  session expiry). Not built: a per-caller cap on per-request Agents (it waits for per-caller identity),
  the CLI (WS6) and user-defined agents.
  The field-by-field admission checklist is verified on `kind` when the policy is built; these
  rules hold whatever its shape:
  1. A definition is a kagent `AgentTemplate` in the release, the only kind `spec.template.ref` can
     name. Verify `spec.template.ref` on a disposable `kind` cluster before the chart exposes it.
     `TestKagentInstallsNoExampleAgents` then narrows to AgentTemplates the release owns; it is
     never removed.
  2. The CLI or a broker may create only thin per-request Agents that reference a release
     definition and add request-scoped fields: at most one repository from an operator-approved
     host, pinned to a full commit SHA, and a Harness from a closed operator list. Besides `github.com`,
     the one address admitted is a snapshot's in the release's store,
     `^https://drydock-snapshots\.kagent\.svc/[0-9a-f]{16}/[0-9a-f]{40}$`, whose last segment is the `ref`, with
     no `credentialRef`. The repository
     entry carries no credential value, and no caller chooses a credential. The one credential field
     allowed is `credentialRef`, only for a repository the operator lists in
     `orchestration.privateRepositories` and only to that entry's Secret, key `authorization`: kagent
     grants it to golden preparation alone and the Substrate egress gateway injects it, so no sandbox
     holds it. Never `credentialProvider`, never `egressPolicyRefs` but for the build exception below, never a
     credential for a repository that is not listed. Nothing that defines behaviour, no credential value,
     no egress override and no shell but for the build exception below, no kagent memory. The list holds only
     Harnesses that the release or the pinned kagent install creates,
     with the `kagent` adapter, no `spec.kagent.memory` and no `workload` override, each shown by a
     test like `TestPersonaModelRequestHasNoShell` to offer no `bash` (`disableBash` covers
     `kagent-default` and no other): never one with a `claude`, `codex` or `byo` adapter (such as
     `claude-subscription`, `claude-default` and `codex-default`), which run their own tools, shell
     included.

     **The build exception.** While `build.enabled` is true (it is off by default) the list also holds
     `drydock-build`, the release's own Harness for build agents: the `claude` adapter, an image pinned by digest,
     and a shell. The policy admits it only with the template of an agent declared with `harness: build`, and
     admits such a template with no other Harness. A per-request Agent on it carries exactly one
     `egressPolicyRefs` entry, `drydock-build`, the release's EgressPolicy of dependency origins, which holds no
     credential; no other per-request Agent carries `egressPolicyRefs`. Its one repository is a public
     `github.com` repository at a full commit SHA: no `credentialRef` and no snapshot address. It holds no
     credential and cannot push; its result is a patch in the task's record, which a person applies.
     `disableBash` stays on, and every other `claude`, `codex` or `byo` Harness stays refused. The release
     creates no standing Agent on `drydock-build`. A change to this exception ships with fails-first tests:
     `TestBuildAdmission` in `charts/build_test.go`, and `TestBuildAgentAdmission` and
     `TestReviewAgentsHaveNoShellBesideBuild` in `test/e2e`.
  3. Creating Agents is a new privilege. It goes to a dedicated identity, never the shared
     `drydock-orchestrator`, limited to Agents in one namespace with no update or patch, never
     writes or deletes an Agent the release owns, and ships with a fails-first test in
     `test/e2e/security_test.go` that other identities cannot create one. An admission policy in the
     release enforces rule 2 as an allow-list (it rejects any field it does not name), matches that
     identity, fails closed, and lives under `templates/security/` with no toggle. It ships with
     negative tests, and any new route or filter operation it needs (generated names, session
     deletion) needs a fails-first test there too, per "Controller authentication". Generated names
     are matched by a closed, anchored pattern, never a path prefix, and only the creating caller
     may invoke a per-request Agent. A change to the `credentialRef` rule ships with fails-first
     tests: `TestPrivateRepository` (the listed pair is admitted; a `credentialRef` on an unlisted URL,
     and the listed URL with another Secret name, another key, `optional` or no `credentialRef`, are
     refused; through the gateway, a listed URL gives exactly the thin shape and its `credentialRef`, and
     a caller cannot pass one), and chart mutations that drop the name binding, the key binding or the
     listed-URL condition, or admit `credentialProvider`. An admitted `credentialProvider` is caught by
     `TestPerRequestAgentAdmission` in `test/e2e/security_test.go`, on a public URL, and by that chart
     mutation: on a listed URL a provider alone is refused anyway, for the missing `credentialRef`. A change to
     the snapshot address ships with fails-first tests: `TestSnapshotURLAdmission` in
     `charts/snapshots_test.go` and `TestSnapshotAgentAdmission` in `test/e2e/security_test.go`.
  4. Per-request Agents and their sessions are cleaned up even if the creator dies, and cleanup
     never re-runs a request (zero automatic resubmit, see
     [`docs/resilience.md`](docs/resilience.md)).
- Never expose as chart value keys: inline `policies.auth.key` secrets, `virtualModel.callout`
  (arbitrary outbound HTTP egress), raw user-supplied CEL expressions or user-controlled `rawConfig`
  passthroughs (the chart uses `rawConfig` internally only for access-log formatting with
  schema-constrained values interpolated; any value placed into CEL must have a closed pattern in
  `values.schema.json`).
- Do not add new per-persona Go or Python runners or Bash wrappers (for example, a new
  `hack/<persona>.sh`). Freeze vertical feature growth in `cmd/pr-review` and `internal/prreview`,
  and extract reusable snapshot, receipt and recovery code when building the planned generic M2
  `drydock` CLI.
- Keep credentials out of every orchestration client's configuration (settings, environment and
  arguments) for Claude Code, Codex and the other clients in
  [`docs/orchestrator.md`](docs/orchestrator.md). Any future invocation or MCP transport work must
  preserve crash-safe, zero-automatic-resubmit recovery semantics (never automatically starting a
  new run or message ID; see [`docs/resilience.md`](docs/resilience.md)) and per-call invocation
  approval ([`docs/orchestrator.md`](docs/orchestrator.md#require-approval-for-invocation)).

## Versions

`install/versions.env` is the only place to bump a version. Several files restate some pins (`go.mod`,
`.custom-gcl.yml` for `GOLANGCI_LINT_VERSION` and `NILGUARD_VERSION`, `infra/kind/versions.tf`, `infra/aws/bedrock/versions.tf` and `infra/aws/eks/versions.tf` for `OPENTOFU_VERSION`
and their providers (`KIND_PROVIDER_VERSION` and `AWS_PROVIDER_VERSION`, constants in `hack/check-versions.sh`),
the `kubernetes_version` default in `infra/aws/eks/variables.tf` for the minor of `KUBERNETES_VERSION`, every Dockerfile
that builds with golang, `install/kagent-config.yaml` and `install/kagent-config-eks.yaml` for
`install.substrate.version` and `POSTGRES_IMAGE`, `install/values/substrate.yaml` for `RUSTFS_IMAGE` and
`AWSCLI_IMAGE`, and
`charts/drydock/templates/inference/gateway.yaml` and `charts/drydock/templates/orchestration/gateway.yaml`
for `AGENTGATEWAY_VERSION` and `AGENTGATEWAY_PROXY_DIGEST`); `hack/check-versions.sh` fails `make lint` when
they disagree. It also
fails when an installed `.bin/tofu`, `tflint`, `golangci-lint` or `shellcheck` is not at its pin
(run `make tools`; when that keeps the tool, finish the bump with step 2 below), when
`KUBERNETES_VERSION` is not the version in the `KIND_NODE_IMAGE` tag, when `KUBERNETES_PATCHED_VERSION` is not of
the same minor as `KUBERNETES_VERSION` or is lower, when
`AGENTGATEWAY_CONTROLLER_DIGEST` or `AGENTGATEWAY_PROXY_DIGEST` is not a `sha256:` digest, when
`METRICS_SERVER_IMAGE_DIGEST` is not `sha256:` and 64 lowercase hex characters, or when `METRICS_SERVER_SHA256` is not
64 lowercase hex characters.

The nightly watches ten of these pins (see "Gates"). `KUBERNETES_PATCHED_VERSION` (the patch release below which
`make cluster-check` reports a cluster off kind), `POSTGRES_IMAGE`, `RUSTFS_IMAGE`, `AWSCLI_IMAGE` and
`REGISTRY_IMAGE` are not among them: bump them by hand (`make scan-platform` tells when one of the four images has a
Critical finding). Each of the four takes a new tag and that tag's multi-arch index digest together.
`POSTGRES_IMAGE` is restated in `install/kagent-config.yaml` and `install/kagent-config-eks.yaml`, which
`hack/check-versions.sh` compares. `RUSTFS_IMAGE` and `AWSCLI_IMAGE` replace the Substrate chart's own defaults
as `images.rustfs` and `images.awsCli` of `install/values/substrate.yaml`, which the same script compares; after a
change run `hack/drift.sh --update`. Remove both pins, the two values and the comparison once the pinned chart's
defaults are at least as new and have no Critical finding, so check them on a Substrate bump. `REGISTRY_IMAGE` is
restated nowhere. A `drydock-registry` container that already exists keeps the image it was made from until
`make down`, or `docker rm -f drydock-registry` and the next `make subscription-image` or `make build-image`.

Substrate's chart 1.1.0 names its one-time Job `rustfs-bucket-init`, and a Job's template cannot be changed, so
`replace_bucket_init_job` of `hack/install-kagent.sh` deletes the cluster's Job before `kagent install` when its
image is not the rendered chart's. On a Substrate bump, check whether the chart names the Job by a hash of its spec.
When it does, remove that function and `hack/install_kagent_job_test.go`, with the Job cases of the kubectl stub in
`installKagentFixture`.

To bump:

1. Edit `install/versions.env` (and the files that restate it). `BUILDKIT_IMAGE` and `SBOM_SCANNER_IMAGE`
   each take a new tag and that tag's multi-arch index digest together. If `KAGENT_VERSION`,
   `SUBSTRATE_VERSION` or `AGENTGATEWAY_VERSION` changed, run `hack/drift.sh --update-digests`, which rewrites
   `install/oci-digests.txt` (the digests that drydock pulls the upstream charts and images by), and review its
   diff. A digest that changes under the same tag means upstream moved the tag: find out why before you commit it.
   A chart or image that a release adds goes into `oci_references` in `hack/check-versions.sh`; `make install`
   stops on a Substrate image line that `pin_substrate_images` in `hack/install-kagent.sh` cannot pin, and on
   any image it would install by tag.
2. If a downloaded tool changed, the bump changes `install/versions.env`, `install/checksums.txt` and then
   `install/binaries.sha256`: update `install/checksums.txt` and run
   `hack/tools.sh --verify-all`, then `hack/tools.sh --update-binaries` (it rewrites
   `install/binaries.sha256`, the tracked sha256 of every tool's binary on every platform; `make lint`
   fails when it is stale), then `make tools` to install the new version into `.bin/`. A tool already in
   `.bin/` is kept when its sha256 is the tracked one, and `make tools` stops when `install/checksums.txt`
   names an asset digest the tracked line was not made from.
3. If kagent or its config changed, run `hack/drift.sh --update`, review the diff of
   `install/kagent-export/`, then `make drift`. After a kagent or Substrate bump, also repeat by hand
   the checks of a private repository's token
   ([`docs/private-repos.md`](docs/private-repos.md#what-was-verified-and-what-was-not)): CI has no
   such token. A kagent bump also moves the golang-adk digest in `images/snapshot-store/Dockerfile`
   (`make drift` checks it). The store's image copies git and its libraries from that image, so a new path or
   library there fails its build or `make image`. `make lint` checks its Go builder tag against `GO_VERSION`, as in
   every Dockerfile that builds with golang. `POSTGRES_IMAGE` replaces the PostgreSQL image that the CLI has built
   in, and no gate compares the two: check that the new CLI still uses the same PostgreSQL major, and move the pin if
   it does not.
4. If a CRD-bearing pin changed (`KAGENT_VERSION`, `AGENTGATEWAY_VERSION`, `GATEWAY_API_VERSION`), run
   `hack/crd-schemas.sh --update` and review the diff of `install/crd-schemas/`, then `make drift`.
   Bumping `AGENTGATEWAY_VERSION` also requires re-resolving the multi-arch OCI index digests for
   `cr.agentgateway.dev/controller:v$AGENTGATEWAY_VERSION` and
   `cr.agentgateway.dev/agentgateway:v$AGENTGATEWAY_VERSION` and updating
   `AGENTGATEWAY_CONTROLLER_DIGEST`, `AGENTGATEWAY_PROXY_DIGEST`, and both gateway templates. A
   Kubernetes bump moves `KUBERNETES_VERSION` and `KIND_NODE_IMAGE` together (on a new minor,
   `KUBERNETES_PATCHED_VERSION` and the `kubernetes_version` default in `infra/aws/eks/variables.tf` too), and
   `KUBERNETES_JSON_SCHEMA_REF` to a `yannh/kubernetes-json-schema` commit that has the new
   `v$KUBERNETES_VERSION` directory; then run `hack/crd-schemas.sh --update`, review the diff of
   `install/core-schemas/`, then `make lint` and `make drift`. A change of the ref alone needs the same. On an
   `AGENTGATEWAY_VERSION` bump, also check whether the pinned catalog now has a name in `$untagged` of
   `drydock.modelCatalog` (`charts/drydock/templates/_helpers.tpl`), and drop it there, and whether the thinking
   tags in its `$shipped` are still the ones that catalog gives each name.
5. If `OPENTOFU_VERSION` or an OpenTofu provider changed, update `KIND_PROVIDER_VERSION` or
   `AWS_PROVIDER_VERSION` in `hack/check-versions.sh` as needed and refresh the affected module's lock
   file with
   `tofu -chdir=infra/kind providers lock -platform=darwin_arm64 -platform=linux_amd64 -platform=linux_arm64`
   or
   `tofu -chdir=infra/aws/bedrock providers lock -platform=darwin_arm64 -platform=linux_amd64 -platform=linux_arm64`
   or
   `tofu -chdir=infra/aws/eks providers lock -platform=darwin_arm64 -platform=linux_amd64 -platform=linux_arm64`
   (all three when `OPENTOFU_VERSION` changes, both AWS modules when `AWS_PROVIDER_VERSION` does).
6. If `METRICS_SERVER_VERSION` changed, set `METRICS_SERVER_SHA256` to the sha256 of that release's
   `components.yaml`, re-resolve the multi-arch OCI index digest of
   `registry.k8s.io/metrics-server/metrics-server:v$METRICS_SERVER_VERSION` into `METRICS_SERVER_IMAGE_DIGEST`, and
   run `make metrics-server` against a cluster. The script stops with "unexpected shape" if the manifest changed
   where it is edited.
7. Run the gates. GitHub Actions in `.github/workflows/ci.yml` and `release-images.yml` stay pinned by full commit
   SHA with a version comment. `hack/release_images_test.go` repeats the pins of `release-images.yml`, whose actions
   run with the right to publish and sign: check that the new SHA is the tag's, then change it there too.

## No secrets

**Threat model.** A script that handles a secret or a credential defends against four things:

- files in the repository that git does not track, ignored or not, including `.bin/` (the tools) and
  `.kube/` (the kubeconfig);
- the caller's environment variables;
- your own configuration files that a child process would read: git, curl, kubectl, docker, AWS,
  OpenTofu and everything under `XDG_*`;
- stale files in a private temporary directory.

It trusts two things: the tracked files of the commit you checked out, which is what you reviewed,
and the settings of the AWS profile you name.

It does not defend against code already running as your user. That includes an agent on the host
that edits a tracked script. The limit on that case is the keychain: every read of a stored secret
shows a prompt, so deny a prompt that appears when you did not just apply a profile, and never click
Always Allow. Also outside: a root certificate your system trusts, and a SIGKILL between the creation
of a private directory and the next sweep. `make` reads `MAKEFLAGS` and `MAKEFILES` before any script
starts; the scripts clean what they receive from their own start.

On these paths a tool from `.bin` runs only after its sha256 matches `install/binaries.sha256`
(`trusted_tool`). Recipes that hold no secret (`make cluster`, `lint`, `e2e`) run
the `.bin` tools by name, as `make tools` installed them; `hack/make-shell.sh` removes the secret
variables from their environment (and strips `DRYDOCK_KUBECONFIG` and `DRYDOCK_KAGENT_CONFIG` on
non-admin recipes).

Nothing secret enters the tree, the tests, the logs or the workflow. `make lint` runs gitleaks twice: `gitleaks dir` over the working tree and
`gitleaks git` over every commit in history, so a secret committed and later deleted still fails. The working
tree scan uses `.gitleaks-dir.toml`, which extends `.gitleaks.toml` and skips the local state git ignores
(`.bin/`, `.cache/`, `.kube/`, `.terraform/`, `*.tfstate`); the history scan uses `.gitleaks.toml`, so it scans
such a path once git has committed it. An allowlist for one rule goes under that rule (`[[rules.allowlists]]`):
gitleaks drops one that names `targetRules` when another file extends the config.
The history scan is skipped with a log line in a repo with no commits yet. CI checks out with
`fetch-depth: 0` in job `static` so the scan sees the whole history.

Secret paths use only hash-verified tools and a clean environment. `.bin/` is ignored by git, so anything
can be put in it, and every script puts it first on `PATH` (`hack/tools.sh`, which fills it, then replaces `PATH` with the system directories); the caller's environment can hold
`CDPATH`, `DEVELOPER_DIR`, `SDKROOT`, `BASH_ENV` or an exported function. So a script that hands a
secret or a credential to a tool (`profiles/secrets/k8s/put-secret.sh`, `put-aws-secret.sh`,
`hack/profile.sh`, `hack/install-kagent.sh`, `hack/install-gateway.sh`, `hack/install-metrics-server.sh`, `hack/cluster-check.sh`,
`hack/diag.sh`, `hack/verify-mock-models.sh`, `hack/task.sh`, `hack/orchestrator.sh`, `hack/pr-review.sh`, `hack/orchestration-kind.sh`,
`hack/bedrock-live.sh`, `hack/subscription-image.sh`, `hack/local-gateway.sh` for helm, `hack/host-kubeconfig.sh`,
`hack/eks-setup.sh`, `hack/eks-scan.sh`, and `hack/aws.sh`), and also `hack/build-image.sh` and
`hack/check-snapshot-image.sh`, which handle no secret, starts as `#!/bin/bash -p` (no `BASH_ENV`, no imported
functions) and calls
`clean_env` from `hack/lib.sh` right after sourcing it. `clean_env` re-executes the script once under
`/usr/bin/env -i` with an explicit list: `PATH=/usr/bin:/bin:/usr/sbin:/sbin`, `LANG=C`, `LC_ALL=C`,
`TERM`, an absolute `TMPDIR`, and only the variables that script documents (a script's header names
them; a `!` in front of a name marks a secret). The re-executed process checks that nothing else is
exported, so a marker set by the caller cannot skip it. A project tool runs only through
`trusted_tool NAME`, which returns `.bin/NAME` only when its sha256 is the one in
`install/binaries.sha256`. A secret goes to a tool on stdin, never in its environment
(`withhold_from_children`, which `clean_env` calls for the `!` names as the first thing the re-executed
script does, before it starts any process, git included: a global git config with `trace2.envVars`
would write an exported secret to a file; the home directory is read from the password database with
bash's own `~` expansion, not with `id`). After that every child of the script runs with `HOME` set to a
fresh empty 0700 directory that is removed on exit, `XDG_*` and `CURL_HOME` unset, `GIT_CONFIG_GLOBAL=/dev/null`,
`GIT_CONFIG_NOSYSTEM=1` and `KUBERC=off`, so no file under the user's home (`~/.gitconfig`, `~/.curlrc`,
`~/.kube/kuberc`, `~/.docker/config.json`, `~/.jq`, `~/.config/...`) steers one. The user's own home
is a shell variable (`REAL_HOME`) read only for the inputs that need it: the default path of the bedrock private values file,
`aws.tfvars` (`bedrock_account`), `eks.tfvars` (`eks_tfvars`), Docker Desktop's socket and the host kubeconfig digest check. docker and kind are pointed at the daemon through `DOCKER_HOST`, taken from a fixed
list of sockets (`~/.docker/run/docker.sock`, `/var/run/docker.sock`) that must be owned by the user or
root (`use_docker_host`); a Docker context is not read. `curl` is always called with `-q` first.
`hack/aws.sh`, the aws child of `put-aws-secret.sh` (`assume_invoke_role`), the aws of `hack/eks-scan.sh` and the aws
of the EKS sign-in are the exceptions: tofu and aws keep the user's real `HOME` (the profile's config and SSO cache;
aws's CLI history file is in the scratch home), the other children get the scratch one. The EKS sign-in is the `exec`
entry that `hack/existing-admin.sh` writes (below), so there kubectl and helm start aws; it refuses an alias that
replaces the CLI's `eks` command. `hack/eks-scan.sh` takes the account, region and cluster that it checks from
`eks.tfvars` (`eks_tfvars`) and refuses an alias that replaces a command it runs: `sts`, `ec2`, `eks`, `logs`, `iam`,
`resourcegroupstaggingapi` or `autoscaling` (`refuse_aws_alias`). `TestEKSScanRunsOnlyTheSystemAWS`,
`TestEKSScanRefuses` and `TestEKSScanReadsTheClusterName` (`hack/eks_scan_test.go`) and `TestExistingAdminEKS`
(`hack/existing_admin_eks_test.go`) cover this. `hack/aws.sh` also checks its providers against the tracked lock file
(a provider planted in an implied local mirror is rejected). The Makefile's `SHELL` is
`hack/make-shell.sh` by absolute path (it starts `/bin/bash -p`, so `BASH_ENV` and `SHELLOPTS` are not read),
not a `bash` that make looks up on the `.bin`-first `PATH`, and not `/bin/bash`, with which GNU make 3.81
runs simple recipe lines with its own `PATH` and the host's tools win over `.bin`. make's own environment
(`MAKEFLAGS`, `MAKEFILES`, `MAKEOVERRIDES`) is outside this guarantee: a caller who sets those controls make, and
the scripts clean what they receive only from their own start. Run `hack/profile.sh` directly
(`hack/profile.sh anthropic`, `hack/profile.sh openrouter` or `hack/profile.sh anthropic,openrouter`) to keep make out of the path altogether.
`DRYDOCK_PLATFORM` selects the admin target (`kind` by default, or `existing` / `disposable`). Local lifecycle targets (`up`, `down`, `cluster`, `metrics-server`, `image-load`, `subscription-image`, `build-image`, `orchestration`, `orchestrator`, `e2e`, `bedrock-live`, `bedrock-credentials`) and `kind`-only scripts refuse non-`kind` platforms at parse time / entry, `disposable` is mock-only (refusing paid profiles and `put-secret.sh` before consulting the keyring), and `hack/lib.sh` sets `KUBECONFIG=/dev/null/drydock-disabled` (`ENOTDIR` fail-closed) under `existing`/`disposable` until `use_cluster_kubeconfig` runs.
Under `kind`, `kubectl` and `helm` reach the cluster through a kubeconfig the script writes
from the verified `kind get kubeconfig` into a private temp directory (`use_cluster_kubeconfig`), which
is refused when it names an `exec` or `auth-provider` plugin, a proxy, a credential file or any server
but `https://127.0.0.1:PORT`; under `existing` (`REAL_HOME/.config/drydock/cluster-trust.json` + `DRYDOCK_KUBECONFIG`) or `disposable` (`DRYDOCK_DISPOSABLE_TRUST_FILE` + full-file `DRYDOCK_DISPOSABLE_TRUST_SHA256`), `hack/existing-admin.sh` validates trust, rejects `~/.kube/config` and forbidden kubeconfig fields (`exec`, `auth-provider`, `tokenFile`, external cert/key/CA paths, `insecure-skip-tls-verify`, `proxy-url`, `tls-server-name`), projects only the validated scalar fields into `$SCRATCH_HOME/kube/config`, and verifies the `kube-system/drydock-e2e-disposable` cluster marker before any keyring read or mutation; `.kube/config` is never used on these paths.
A kubeconfig that a person supplies is refused when it names `exec`, `auth-provider`, a token or a
token file. The one `exec` entry drydock accepts is the one it writes itself for a trust file with an
`eks` object: the system `aws` that `use_aws` accepts (from a fixed directory, outside the repository, owned by
you or root; it is not hash-checked) by absolute path, fixed arguments, fixed variables added to the script's
cleaned environment, no shell. The token that command prints goes from its standard output into the memory of the
tool that asked. drydock never reads it, stores it or passes it on. That `eks` object, with exactly the five keys
`cluster_name`, `region`, `role_arn`, `aws_profile` and `certificate_authority_data`, takes the place of the
supplied kubeconfig under `existing` and `disposable`, and nothing else is asked of the cluster until
`kubectl auth whoami` has named that role. `profile.sh`,
`subscription-image.sh`, `local-gateway.sh` and `hack/local-review-kind.py` refuse a `charts/drydock` that holds a file git does not track, ignored or not
(`check_chart_files`; tracked edits are allowed), or a `charts` or `charts/drydock` that is a link. `hack/aws.sh` runs tofu from the release archive
checked against the checksum tracked in git. `plan`, `up` and `down` run the committed module only;
`lint` and `test` run the working tree's module (so they gate uncommitted edits), with no credential
reachable (empty `HOME`, `/dev/null` AWS files). New code on such a path does the same, with a test
that a planted `.bin/<tool>`, a `CDPATH` and the like have no effect.

The gateway clients (`hack/task.sh`, `hack/orchestrator.sh header`, `hack/pr-review.sh`) take no token from
the environment, a file or the keyring. Each mints a short-lived TokenRequest token for
`kagent/drydock-orchestrator` with audience `kagent-invocation` per call (`mint_gateway_token` in
`hack/gateway-client.sh`) through the verified kubectl and the generated kubeconfig. The orchestration
filter checks it with a TokenReview. The token is kept in a shell variable and handed over only on a
standard stream: curl gets it in a config on stdin, the review client on stdin, the harness on the helper's
stdout. TLS trust is an explicit `DRYDOCK_GATEWAY_CA` path (`curl --cacert`, a Go root pool), never
`SSL_CERT_FILE` or `CURL_CA_BUNDLE`, which `clean_env` drops. With no `DRYDOCK_GATEWAY_URL`, `hack/task.sh`
and the e2e suite use the local gateway `make up` installs (`hack/local-gateway.sh`): a port-forward of
their own to its Service, and as the CA the last certificate of its TLS Secret's chain, in a private
temporary file (`use_local_gateway`). That CA is taken only when `check_local_chain` (system openssl; the
e2e suite does the same with crypto/x509) finds exactly a localhost/127.0.0.1 server certificate and the CA
that signed it, a CA with pathlen 0 and a critical name constraint to `localhost` and `127.0.0.1`: harnesses
trust it for every connection (`NODE_EXTRA_CA_CERTS`), so one put in the Secret by anyone else is refused.
The check compares each certificate's extensions in DER (`cert_extensions` walks it with `od` and awk), never
`openssl -text`, whose rendering a comment extension can forge. It requires exactly the extensions
`local-gateway.sh` issues, plus key identifiers, each once. The chain must be plain PEM (exact
`CERTIFICATE` markers, base64 lines, nothing else), and the CA file is the CA as openssl re-emits it: one
certificate, whatever the Secret held.
The Secret's key never leaves the cluster. The filter image builds only from tracked files in `go.mod`,
`go.sum`, `cmd/orchestration-filter` and `internal/orchestration` (`check_filter_files`), and the snapshot store
image only from tracked files in `go.mod`, `go.sum`, `cmd/snapshot-store` and `internal/snapshotstore`
(`check_snapshot_files`). The build agent image builds only from tracked files in `images/build-agent`
(`check_image_sources` in `hack/build-image.sh`). A script that
builds Go code (`hack/pr-review.sh`, `hack/orchestration-kind.sh`) takes go from fixed system directories
(`use_go`). In CI only, it also trusts the job's go on `PATH` and `$GOROOT/bin`, tried first and
version-checked like the rest. It never takes go from `.bin` or from anywhere under the repository, and it
checks that after resolving each directory with `cd -P`, so neither a link nor `..` reaches into it. A recipe
that runs `go` by name (`make e2e` in CI) gets that go's directory first on `PATH`. It runs go under `env -i` with `GOFLAGS` empty, `GOWORK=off`, `GOENV=off` and `GOTOOLCHAIN=local`. It first refuses a
file git does not track in a package directory go would compile, or in `go.mod` and `go.sum`
(`check_build_files`). `hack/local-review-kind.py` applies the same rules in Python: `/usr/bin/python3 -I`, an
environment built from nothing, sha256-verified `.bin` tools, a rebuilt kubeconfig, and the bearer on the
client's stdin. CI's `hack/orchestration-kind.sh` mints the two acceptance bearers and passes them only to
`go test ./test/gatewayreview`. `hack/make-shell.sh` removes `DRYDOCK_GATEWAY_TOKEN` and
`DRYDOCK_GATEWAY_OTHER_TOKEN` from every recipe.

`lib.sh` reads `install/versions.env` as data (an anchored `KEY=VALUE` per line), never as shell. `umask 077` and
`ulimit -c 0` apply to everything these scripts start. Private directories are made in `<TMPDIR>/dd.<uid>`
(a real directory of yours, never a link); stale `drydock-home.*` ones in it that are over an hour old (a SIGKILL
runs no trap) are removed at the next start, and `TMPDIR` itself is never scanned. The kubeconfig is still a
file in the private directory because kubectl and helm read it again by path. No workstation script opens a
port-forward to the controller any more: `hack/task.sh` and the MCP helper reach the controller only
through the HTTPS orchestration gateway. `hack/task.sh`, the e2e suite, `make orchestrator`
(`hack/orchestrator.sh forward`, on 127.0.0.1:18443), CI's `hack/orchestration-kind.sh` and the owner-run
`hack/local-review-kind.py` forward a loopback port to a private gateway Service, whose every request
still needs a minted bearer (`hack/bedrock-live.sh` needs no
token and uses a Unix socket).

The OS keyring holds two secrets: `ANTHROPIC_API_KEY`, used only by a selection that names `anthropic`, and
`OPENROUTER_API_KEY`, used only by a selection that names `openrouter`. The AWS session variables below,
used only by a selection that names `bedrock`, are read only in CI; on a workstation `aws sts assume-role` makes the
credentials. The Anthropic key:

- It is read from the OS keyring by `hack/profile.sh anthropic` (`read_secret` in `hack/lib.sh`, after the
  environment is cleaned), which exits 2 with the store command if there is no entry. Store it with
  `hack/secret.sh set ANTHROPIC_API_KEY`, which accepts those two names and no other (macOS: `security add-generic-password -s drydock -a NAME -T ""` on the
  login keychain file, with the value hex-encoded on the standard input of `security -i`, because security's own
  prompt cannot be combined with a keychain operand; Linux: `secret-tool store`, value on stdin); `check` and
  `delete` do the rest. On macOS the item is stored with an empty trusted-application list (`-T ""`) and every
  `security` call names `<home>/Library/Keychains/login.keychain-db`, which must be a regular file of yours that is
  not a link and not writable by the group or others (the search list and default keychain are preferences anything
  running as you can change): so every read of the key shows a keychain prompt, and you must click Allow, never
  Always Allow, which would trust `/usr/bin/security` and let any process of yours read it silently. A key exported in your
  shell is ignored, with a warning that names the variable. CI (`GITHUB_ACTIONS=true` on Linux) is the one place the
  environment is read; nothing a pre-start hook of your shell (`MAKEFLAGS`, `LD_PRELOAD`, `BASH_ENV`) can see holds a secret.
- `profiles/secrets/k8s/put-secret.sh` pipes it through stdin into the Secret `anthropic-api-key`
  with a server-side apply. It is never in a file, an argument or a log line.
- The agentgateway reads that Secret and sends the key to Anthropic.
- CI never has the key and never runs the anthropic profile or a selection that names it; the live call
  is a manual check.

The `openrouter` profile ([`docs/openrouter.md`](docs/openrouter.md)) adds `OPENROUTER_API_KEY`, handled
like the Anthropic key:

- It is read from the OS keyring by `hack/profile.sh openrouter` (`read_secret`, after the environment is
  cleaned), or from the environment in CI only (`GITHUB_ACTIONS=true` on Linux). With no entry the script
  exits 2 before it changes anything (by then it has verified the tools, checked the chart files and written
  the cluster's kubeconfig, which under `existing` reads the cluster); on a workstation the message carries
  `hack/secret.sh set OPENROUTER_API_KEY`. A key exported in your shell is ignored, with a warning that
  names the variable.
- `profiles/secrets/k8s/put-secret.sh` pipes it through stdin into the Secret `openrouter-api-key`, key
  `Authorization`, with a server-side apply. The value is the raw key with no `Bearer ` prefix, which the
  gateway adds. It is never in a file, an argument or a log line.
- The agentgateway reads that Secret and sends the key to OpenRouter. No sandbox holds it.
- `DRYDOCK_VALUES` names the operator's deployment file or files, and every selection reads it (`mock`,
  `anthropic`, `bedrock`, `openrouter` and the combinations), not only this profile. It holds 1 to 16
  absolute paths separated by `:`. Unset or empty means no file, except under `bedrock`, which keeps its
  default path; the script prints the files it applies, or `no deployment file (DRYDOCK_VALUES is not
  set)`. A selection that names `openrouter` and has no file exits 2 before the keyring and before any
  cluster call, because the profile declares no host and no model; the message names `DRYDOCK_VALUES`,
  `docs/openrouter.md` and the example. Under `bedrock,openrouter` the bedrock private file counts as the
  deployment file. The files go to Helm after the profile files, in the order written, and the last wins. Every file
  must be an absolute path, a regular file that is yours, not a link, and not writable by its group or by
  others, and no path may hold a comma, which Helm's `-f` would split (the messages cite `docs/bedrock.md`
  under `bedrock` and `docs/openrouter.md` under every other selection). Outside `bedrock`, every file
  check runs right after the list is split, before any tool, cluster call or keyring read. Where it may
  live depends on the selection. Under any selection that names `bedrock`, every file must also be outside
  the repository and every git work tree. Under the others, a file outside every work tree is accepted,
  and one inside a work tree, this repository included, only when git tracks it there as a regular file
  (modified is fine); an untracked or ignored file inside a work tree is refused. A work-tree root that is
  itself a symlink is accepted, and so is a linked worktree of the same repository nested in the checkout. A
  `.` or `..` component in a path is refused (exit 2). A work tree that git places somewhere other than
  where the nearest `.git` above the file is, as a configured `core.worktree` or a planted repository can do,
  is refused, so a nested repository's config cannot steer the check. A tracked file reached through a
  symlinked directory into another work tree (a dotfiles `~/.config`) is still refused: name the physical
  path. The
  threat model trusts the tracked files of the commit you checked out and distrusts the repository's
  untracked files. The file holds model slugs and host slugs, which are public, and no chart value key can
  hold a credential. With no `DRYDOCK_VALUES` there is no default path, so a bedrock file in
  `~/.config/drydock` is never merged into another selection. `examples/openrouter-deployment.yaml` is a
  tracked example of the maintainers' own choices (13 hosts, 9 slugs, 8 chat models, four `xhigh` levels,
  Opus `high`, the decision model and `sample` on DeepSeek); nothing reads it unless you pass it
  ([`docs/deployment.md`](docs/deployment.md), [`docs/openrouter.md`](docs/openrouter.md#use-your-own-deployment-file)).
  A deployment file has full chart authority (it can set `orchestration.filterImage` and
  `allowedSubjects`), so read a file from anyone else, a persona file included, before you list it.
- `make profile` applies what the run declares: the chart defaults, the profile files and the
  deployment files (`helm upgrade --reset-values`), plus the two carried keys below. The order is the key presence check (which never
  prompts), the CRD check, the read of the release's values for the carry, an offline Helm dry run of the
  values, a lookup by name of the key Secrets that `selfhosted` providers name (a missing one exits 2), then
  the Namespace and the key stores, then the upgrade. Nothing is read from the keyring before
  the dry run, so a file Helm refuses ends the run with exit 1 and "nothing was changed". It carries
  forward only `orchestration`, without its `decisionModel` and `privateRepositories` (the deployment
  files hold the whole list of repositories), and `subscription`, which belong to
  `make orchestration` (`hack/local-gateway.sh`) and `make subscription-image`. A persona, an inference
  or resilience setting or any other value added by a hand-run `helm upgrade` lasts only until the next
  `make profile` unless a deployment file holds it. The script logs, one line each and only when something
  left, the models and the agents that the last apply declared and this run no longer does, and
  `helm rollback drydock <revision> -n drydock-inference` restores the previous release. A
  deployment file that serves a model through a provider type the selection does not name (for example an
  OpenRouter model under `mock` or `anthropic`; `selfhosted` apart) is refused before any change and before the
  keyring: by the chart's schema (exit 1) when the file leaves the provider's `type` to the profile, as the
  example does, and by the script (exit 2) when it declares the type. So a selection without `openrouter` leaves
  nothing that bills that key. After the upgrade, a model object in the namespace that the values do not declare
  is an error (exit 1, the release has been upgraded by then) that names the `kubectl delete` command. A
  deployment file holds the choices: the OpenRouter hosts, slugs and models, reasoning levels, the
  decision model, agents and a rebinding of a shipped persona
  (a later file's `agents.<name>.models` list replaces the persona's, because Helm replaces lists; for
  example `security-review`, which runs on `claude-opus-5-6` by default, onto `deepseek-v4-pro`), and
  inference settings. List a shipped persona's file before your own file in `DRYDOCK_VALUES`.
  `make orchestration` writes its default `orchestration.allowedAgents` list, the two Agents that the e2e
  suite applies by hand, only when the release holds none and leaves a list it finds. The list only adds
  names that the values do not declare: every declared agent is callable once applied, so putting a file in
  `DRYDOCK_VALUES` is the operator's approval of its agents. The two carried keys belong to those targets
  and are copied from the
  release, `orchestration` without the two keys above: any other value written there, by a target or by a
  deployment file, is kept until something overwrites it, so shortening the list in the file works but
  deleting the key does not, and rerunning `make orchestration` rewrites only the gateway's own keys and
  leaves the list. To drop a carried key, overwrite it in the deployment file.
- CI never has an OpenRouter key and never calls OpenRouter: it stores a placeholder against the mock.
  The live call is a manual check.

A selection that names two backends, `INFERENCE_PROFILE=anthropic,openrouter` or `hack/profile.sh
anthropic,openrouter`, handles each key exactly as above and adds only this:

- The script checks that every key it needs is present before it changes anything in the cluster (a presence
  check, which never prompts), then runs `put-secret.sh` once per key, the Claude backend first, all before
  Helm. `profile.sh` still never holds a value. A missing key exits 2 naming it and its store command, and a
  combination reports every missing key, one line each, the Claude backend's first. If a store fails, for
  example a denied prompt, the script stops before Helm and says that Secret was not changed and the release
  was not changed; when it was the second store, it also names the first Secret as rewritten earlier in the
  run with the keyring's current value.
- Each key is read once per apply, so `anthropic,openrouter` shows two macOS keychain prompts. Off CI the
  script prints one line before the first read that names the keys in read order and the number of
  prompts to expect; deny a prompt beyond it. Click Allow, never Always Allow.
- The profile files go to Helm in one rule: the profile files of the selection, then the deployment
  files in the order written. The profile files hold disjoint keys (the provider and its Secret, and for a
  Claude backend the three Claude names), so their order does not matter, and a chart test renders both
  orders to one release. Script tests pin the argument list; keep them in step with any change to it.
- A switch away leaves no OpenRouter model, because the new run's files declare none, and never deletes a
  Secret.
- `bedrock,openrouter` runs in CI against the mock, with the AWS variables, a placeholder OpenRouter
  key and private values files, which are its deployment files and carry the `providers.openrouter` keys
  (`hosts`, `modelIds`), the models and any agents. On a workstation it checks what `bedrock` checks before the
  keyring is looked at, assumes the invoke role, and then reads the OpenRouter key: one keychain prompt.

A `selfhosted` provider ([`docs/selfhosted.md`](docs/selfhosted.md)) is a model server the operator runs, declared in
a deployment file. Its key is optional and lives only in a Secret in `drydock-inference`, key `Authorization`, that
the operator creates out of band: no script, chart or workflow takes, stores or prints it. `hack/profile.sh` accepts
the type under every selection, named or not, and refuses it with exit 2 on `DRYDOCK_PLATFORM=disposable`.

The `bedrock` profile ([`docs/bedrock.md`](docs/bedrock.md)) adds `AWS_ACCESS_KEY_ID`,
`AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN` (CI only; all required; `AWS_CREDENTIAL_EXPIRATION` is optional
and is not a credential), `AWS_PROFILE` (the profile you signed in with, default `drydock`; a name, not a
credential), and `DRYDOCK_LIVE=bedrock` (a switch for the live check, not a secret):

- `hack/profile.sh bedrock` and `profiles/secrets/k8s/put-aws-secret.sh` write the Secret `bedrock-credentials`
  with a server-side apply. In CI (`GITHUB_ACTIONS=true` on Linux) they read the three AWS values from the
  environment, and never call `aws`. The session token is required so a long-lived IAM key is refused.
- On a workstation drydock stores no AWS keys. `put-aws-secret.sh` runs `aws sts assume-role` into
  `drydock-bedrock-invoke` (`use_aws`, `bedrock_account` and `assume_invoke_role` in `hack/lib.sh`), session name
  `drydock-bedrock`, 3600 seconds, with the AWS profile `AWS_PROFILE` names, else `drydock`. The account comes from
  `aws_account_id` in `<your home directory>/.config/drydock/aws.tfvars` (yours, not a link, not writable by others,
  outside the repository) and never enters the tree.
- It uses the answer only when `AssumedRoleUser.Arn` is exactly that role with that session name and the three
  credentials are non-empty strings. Every refusal (no usable aws, no sign-in, a mismatching or malformed answer, an
  empty field) exits before the Secret is written and before Helm. `profile.sh` checks aws, the profile name and the
  account (`bedrock_workstation_preflight`) before the keyring and the cluster, so a refusal under
  `bedrock,openrouter` shows no keychain prompt.
- `aws` comes from `/opt/homebrew/bin`, `/usr/local/bin` or `/usr/bin` (`AWS_DIRS`; version 2.9.0 or newer, resolved
  with `cd -P` outside the repository, owned by you or root), never `.bin` or the caller's `PATH`. It runs under
  `env -i` with its own directory and the system's as `PATH`, the user's real `HOME`, no credentials file, no pager
  and no CLI history (it would hold the answer). An alias file that replaces the CLI's `sts` command is refused
  (`refuse_sts_alias`). An agent never opens the user's AWS configuration or SSO cache.
- The answer stays in a shell variable and goes through the printf builtin to the verified `jq` and on to `kubectl`
  on stdin: never an environment variable, an argument, a file or a log line. An AWS key exported in the shell is
  ignored, with a warning.
- The agentgateway reads that Secret and signs requests to Bedrock. No sandbox holds an AWS credential.
- CI never has an AWS credential and never calls AWS. `make bedrock-live` is manual and sends two requests.
- **An AWS account ID, an ARN, a region choice or a Bedrock model ID of a real deployment never enters
  the tree**: not in a value file, a test, a doc, a golden or a comment. They live in the private
  values file (`$DRYDOCK_VALUES`, else `<your home directory>/.config/drydock/values.yaml`, the home of
  the password database, with `XDG_CONFIG_HOME` ignored), which under any selection that names `bedrock` must stay outside the repository and every git work tree, even
  though other selections may name a tracked file (see the `openrouter` bullets above); the profile script
  refuses a path inside it, or in any directory
  with a `.git` in it or above it (a bare dotfiles repository used through `--git-dir` and
  `--work-tree` leaves none and is a known miss). Fixtures and docs use
  synthetic values or the AWS documentation accounts only. `make lint` fails on an ARN that carries an
  account and on an account ID assigned to an `aws_account`-shaped key or written after "AWS account"
  in prose, on an `Account` key with a 12-digit value (JSON or YAML, as `aws sts get-caller-identity` prints it)
  and in an ECR registry host (classic or dual-stack), in the tree and in history. Known misses: a bare `account_id = ...`, a number with no
  AWS context, and an account split across lines or encoded; no pattern can tell those from other
  twelve-digit values.
  Do not commit the output of `drydock render`, `helm template` or `helm get values` for a bedrock
  release.

The opt-in subscription mode ([`docs/subscription.md`](docs/subscription.md)) adds one more credential
path: the user's own Claude Code token (`claude setup-token`). It lives only in the Secret
`kagent/claude-oauth-token`, which the user creates with the silent command in that document (read
from the terminal, piped through stdin; never a file, argument or log line). The sandbox sees only the
placeholder `kagent-credential-injected`; the Substrate egress gateway injects the token. No script,
test, manifest or workflow in this repo takes, stores or prints it.

A listed private repository ([`docs/private-repos.md`](docs/private-repos.md)) adds one more: a GitHub
fine-grained token, read-only, for the listed repositories. It lives only in the Secrets in `kagent` that
`orchestration.privateRepositories` names, key `authorization`, which the operator creates with the command
block in that document (read from the terminal, piped through stdin; never a file, argument, exported
variable or log line). The sandbox sees only the placeholder `kagent-credential-injected`; the Substrate
egress gateway injects the token. The chart and the filter hold only the Secret's name. No script, test,
manifest or workflow in this repo takes, stores or prints the token, and CI never has one.

`OLLAMA_API_KEY=not-a-secret` in `hack/install-kagent.sh` is a placeholder the kagent CLI demands, not
a credential.

## Conventions

- Model IDs are exactly `claude-opus-5-6`, `claude-sonnet-5-5` and `claude-haiku-5-5`, never with a
  date suffix. The names of the OpenRouter models are deployment data, not part of this rule: they live
  in a deployment file, and the tracked example `examples/openrouter-deployment.yaml` holds the
  maintainers' choices. The three Claude IDs stay as they are. So is the decision model name `jev-1-14`
  (OpenRouter slug `typesafe/jev-1.14`), in `charts/drydock/profiles/mock.yaml` and in the example.
- Every script sources `hack/lib.sh`; nothing writes `~/.kube/config` or uses it to reach a cluster
  (only `hack/host-kubeconfig.sh` and `internal/e2eguard` read it, to compare SHA-256 fingerprints
  and verify the drydock context is absent without echoing contents).
- Shell: bash 3.2 compatible, `shellcheck` clean, `shfmt -i 2 -ci`. Makefile: GNU Make 3.81 compatible.
- Go: tests are table-driven with `t.Run`; `require` for preconditions, `assert` for claims.
- Do not commit generated state (`.bin`, `.cache`, `.kube`, `*.tfstate`).
