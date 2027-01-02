# test

Two Go test suites. `e2e/` exercises a running kind cluster. `gatewayreview/` exercises the
orchestration gateway, and part of it needs no cluster. The unit tests sit beside the code in `cmd/`,
`internal/`, `charts/` and `hack/`. Contributors and CI run these suites.

| Suite | Proves | Runs |
|---|---|---|
| [`e2e/`](e2e) | The installed stack on a kind cluster behaves as documented. | `make e2e`, against a cluster that `make up` created. CI job `e2e`. |
| [`gatewayreview/`](gatewayreview/README.md) | Over MCP and A2A, the orchestration filter routes requests, enforces task ownership and validates review output. | The in-memory fixtures run with `go test ./test/gatewayreview`, and in `make test` and `make test-unit` (CI job `unit`). The acceptance test against an installed gateway runs only when `DRYDOCK_GATEWAY_REVIEW` is set, which `hack/orchestration-kind.sh test main` does in CI job `e2e`. |

## e2e

The tests carry the build tag `e2e`, so a plain `go test ./...` skips them. They need Docker and a
running kind cluster. Each test uses the `.bin` tools and `.kube/config` of the checkout, never your
`~/.kube/config`.

- Models and agents: the gateway serves each of the three models, lists them and rejects an unknown
  one. An agent on each model name answers a task. A dead backend fails a task, and a profile swap
  restores the mock.
- Chart: the API server admits the rendered objects in a server-side dry run, and the `drydock`
  release owns them.
- Security: the controller refuses callers without credentials, and the NetworkPolicies isolate the
  stack.
- Gateway hardening: `e2e/gateway_hardening_test.go` (`TestAgentgatewayHardening`) checks that the
  agentgateway controller and the gateway proxies run the pinned images by digest in pods that meet the
  restricted Pod Security standard, and that the controller's deployer role is bound only in the gateway
  namespaces.
- Cluster protections: `e2e/security_test.go` checks what the two cluster-wide admission policies refuse and
  admit, and `TestMain` (`e2e/main_test.go`) fails the run unless they refused exactly what the tests observed.
  The database and agentgateway's controller refuse other pods and still admit their clients
  (`e2e/admitted_clients_test.go`). `e2e/gateway_hardening_test.go` also checks the limits of the gateway
  proxies and that `drydock-inference` refuses a privileged pod.
- Orchestration: the HTTPS gateway serves MCP and A2A, rejects bad callers, keeps a reference after a
  failed call and recovers a lost acknowledgement without a second run.
- Crashed runs: `e2e/crash_recovery_test.go` (`TestCrashedRunEndsFailed`) force-deletes the worker pod in the
  middle of a turn. It checks that the turn ends failed, that the model is not called again and that the
  session takes a new message. It runs only in CI.
- Parallel runs: `e2e/parallel_runs_test.go` (`TestParallelRunsOverlap`) starts three runs at once with
  `hack/task.sh`. It checks that their model calls are in flight together, that each run is answered and
  that each run calls the model once.
- Per-request workspaces: `e2e/per_request_test.go` and the `TestPerRequest*` tests in `e2e/security_test.go`
  run a request on a per-request Agent through the gateway's MCP tools (`prepare_invoke` with a
  `workspace`, then an asynchronous `invoke_agent`). The Agent is Ready, which proves the checkout, and the
  task completes on the mock. They also check reuse, the refusals, a session whose Agent was deleted, and
  that a per-request Agent is reachable through `/mcp` only and cannot be named by a caller. With `sample`
  allowed a level, they check that a run at it reaches the mock with that level on a per-request Agent of
  `sample.<level>`, and that the admission policy takes that template and no unlisted level. They clone a
  public repository from `github.com`, so they need internet access from the sandbox and the filter; a
  prepare that must end in a receipt is asked again, at most twice, after `workspace_size_unknown` or
  `workspace_unresolved` (here and in `gatewayreview`), and `invoke_agent` is never repeated. The
  refusals prepare, and never invoke, `torvalds/linux`, which is over the size limit; that row is skipped
  when `api.github.com`'s request limit is used up.
  Every Agent a test makes is deleted at the end of it.
- Private repositories: `e2e/private_repository_test.go` lists a repository that does not exist, for one caller,
  and puts the release's values back at the end. It checks the admission rule, the receipt and the exact Agent.
  The Secret is never created, so nothing is cloned. No test uses a real token
  ([`docs/private-repos.md`](../docs/private-repos.md#what-was-verified-and-what-was-not)).
- Metrics: metrics-server serves node and pod metrics from the pinned image, and the gateway's caller
  identity cannot read them.
- Profiles: `bedrock`, `openrouter` and the combined selections work against the in-cluster mock. The mock
  verifies the gateway's AWS signature, so `TestBedrockProfileThroughMock` also checks what a client sees when
  the credential is wrong, expired or not allowed to use the model. It serves models on Bedrock's Messages
  route and on Converse. On each, an agent task calls tools, is throttled with and without the gateway's retry,
  and has its stream broken off
  ([`docs/bedrock.md`](../docs/bedrock.md#what-is-proved-where)).
- Self-hosted models: `e2e/selfhosted_test.go` (`TestSelfHostedModelThroughMock`, CI only) applies the mock
  profile with a deployment file whose `selfhosted` providers point at the in-cluster mock. It checks that the
  models answer under the server's model names, streamed or not; that a tool call and `reasoning_effort` pass;
  that the server gets the Secret's value as `Authorization`, and no header for a provider with no `secretRef`;
  that other model paths are refused; that the server's 400, 429 and 503 reach the caller; that a `sample` task
  completes and `prepare_invoke` names the provider; that a missing key Secret stops the profile before
  anything changes; and that applying without the file removes the models.
- Resilience: the opt-in retry and timeout policy behaves as [`docs/resilience.md`](../docs/resilience.md)
  says.
- Reasoning effort: `e2e/reasoning_effort_test.go` (`TestReasoningEffortReachesTheModel`) applies a
  rendered model, `ModelConfig` and agent that set `reasoningEffort`, and deletes them afterwards. It checks
  that the field reaches the mock through the gateway and through a kagent task. The chart sets no level on a
  model, so on the default stack the installed `claude-opus-5-6` ModelConfig has none and a `sample` task on it
  reaches the mock with no `reasoning_effort`. Tasks on the Sonnet and Haiku agents send none either. The
  levels a deployment file sets are checked under the `openrouter` profile: a `sample` task arrives at the
  mock's OpenRouter route with `xhigh`, and the installed ModelConfigs read back the table in
  [`docs/openrouter.md`](../docs/openrouter.md#reasoning-effort). The `bedrock` tasks must still succeed,
  and `TestBedrockProfileThroughMock` checks that a `reasoning_effort` for `claude-opus-5-6` reaches the
  mock's Bedrock route as adaptive thinking with that effort and no token budget. The unit tests are
  `charts/reasoning_effort_test.go` and `internal/mockllm/reasoning_effort_test.go`. An agent's own level
  is checked too: the CI fixture's `security-verify` runs on `claude-opus-5-6.high`, and the `openrouter`
  run installs `security-audit-max` and checks that a request to its `.max` model, and a task of that agent,
  arrive with a `reasoning` object of effort `max` (`charts/agent_effort_test.go` covers the render). The
  `openrouter` run also lets `sample` allow `max`, and checks that a repository run at that chosen level uses
  `sample.max` and arrives the same way (`charts/allowed_efforts_test.go` covers the render).
- Output limit: the mock's `/stats` holds, under `max_tokens`, the limit of the latest request for each model.
  After an agent task, the cluster tests check that it is 32000, the chart's default on the three Claude names:
  on the mock profile (`sample`, the Sonnet and Haiku test agents, `triage`, `security-verify` at its own
  level and a repository run of `sample` at each of two levels), and on Bedrock's Messages route (`sample`).
  On Converse the test declares the same limit on its Nova model. An OpenRouter model has no default: the
  `openrouter` run declares 48000 on the model `sample` runs on and checks that a `sample` task arrives with it,
  and that a `security-review` task on another model arrives with none, as a `sample` task must in the
  `bedrock,openrouter` run. The unit tests are `internal/mockllm/max_tokens_test.go`.

`testdata/` holds the fixtures the tests apply: an `agents` set and a `dead` backend.

### Run it

```sh
make up      # once, if no cluster is running
make e2e     # go test -tags e2e over ./test/e2e/...
make diag    # after a failure: print the cluster diagnostics CI shows
make down    # when you are done
```

`make e2e` refuses to start while a model points at a live provider. Run
`make profile INFERENCE_PROFILE=mock` first. `TestPersonasThroughGateway`,
`TestPersonaModelRequestHasNoShell`, `TestReviewLostAckRecoveryDispatchesOnce` and the per-request workspace tests skip unless
`DRYDOCK_E2E_ORCHESTRATION_VALUES` names the mock fixture, which `hack/orchestration-kind.sh test` sets in CI.
`make e2e` allows 50 minutes, and CI shard `main` 90, because the workspace tests clone and wait for sandboxes.

CI runs the same tests in job `e2e` on arm64, in ten shards, each on its own cluster. In each,
`hack/orchestration-kind.sh up SHARD` creates the cluster (with metrics-server in shard `main` alone) and `make down` removes it. `hack/orchestration-kind.sh test main`
installs the gateway fixture, runs the `gatewayreview` acceptance and history tests and its two-caller tests
(workspace runs and stopping a run) and then `make e2e` without the tests of the other shards. Each other shard
installs the same fixture and runs the tests the script lists for it, each of which must pass:

| Shard | Its tests |
| --- | --- |
| `sweep` | `TestPerRequestSweepRemovesAFailedAgent`, which waits out a three-minute grace (only this shard sets `orchestration.runStartMinutes`, to 2), with `TestHostileRepository` beside it |
| `cluster` | `TestCrashedRunEndsFailed` and `TestSandboxNetworkFromInside`, one at a time, then the uninstall test |
| `profiles` | the inference profiles, deployment files, self-hosted models and reasoning effort |
| `failures` | refused model calls, a dead backend, failed invocations and inference resilience |
| `runs` | per-request Agents and their sessions |
| `tasks` | tasks and runs through the gateway: stopping, listing, parallel runs, output schema, redelivery, personas |
| `build` | the build agent: its image, credentials, network, admission and runs through the gateway, one at a time. The shard builds the image first and sets `build.enabled`, as `limits` and `pool` do. `TestCrashedBuildRunEndsFailed` runs last, because it kills the worker |
| `limits` | `TestBuildShellLimits`: a build sandbox's shell with a long command, a command past its timeout and a large output |
| `pool` | `TestBuildFilesAndMemory`, then `TestBuildFullWorkerPool`: the worker's memory while a build runs, and more build runs than it holds |

`TestCrashedRunEndsFailed` kills the worker pod that runs every sandbox. `TestSandboxNetworkFromInside` turns the
sandbox shell on in the kagent controller's configuration, sends requests from inside a sandbox and turns the shell
off again; if it cannot show that the shell is off, it ends the whole test run. Both skip off CI.
`TestHostileRepository` reads the public repository
[drydock-hostile-fixtures](https://github.com/HMetcalfeW/drydock-hostile-fixtures) at a pinned commit. Once both
tests of `cluster` passed, `TestControllerPolicySurvivesChartUninstall` runs. It uninstalls the drydock chart, so it
skips unless `DRYDOCK_E2E_UNINSTALL=true`. A test that no shard lists runs in `main`. A pull request skips job
`e2e` when every file it changes is one of these: a file under `docs/` or `infra/aws/`, a `README.md` in any
folder, `AGENTS.md`, `LICENSE`, or another Markdown or `_test.go` file that is not under `test/`,
`charts/drydock/`, a folder of `images/` or a `testdata/` folder. A file in a subfolder of `charts/drydock/` never
skips it, whatever its name, because Helm reads the chart's folders.

## Run tests locally

Run the tests for what you changed, not the whole suite. CI runs the whole suite on every pull request, except that
one that changes no file the cluster tests use skips job `e2e` (see above).

```sh
go test -tags e2e -count=1 -run 'TestGatewayRejectsUnknownModel' ./test/e2e   # one e2e test, cluster running
go test ./test/gatewayreview -run 'TestCrossProtocolThroughFilter'            # one gatewayreview test
```

## Live credentials

By default nothing in `test/` uses a real credential or calls a live provider, and CI never does. The e2e
profile tests run against the in-cluster mock with generated or placeholder values. Four of them run
only in CI (Linux with `GITHUB_ACTIONS=true`) and skip anywhere else, for two reasons:

- The `anthropic` and `openrouter` tests skip because on a workstation the scripts read the key from
  the OS keyring. The run would raise a keychain prompt and could install the real key.
- The `bedrock` and `bedrock,openrouter` tests skip because on a workstation those profiles take their
  credentials from your AWS sign-in, and the mock accepts only the ones the test makes.
  [`docs/bedrock.md`](../docs/bedrock.md#test-it-against-the-mock) says how to run them in CI.

Checks that need a real credential are manual and never run in CI:

- The `gatewayreview` acceptance test with `DRYDOCK_GATEWAY_REVIEW=live`. It sends one model-backed
  synthetic review and may incur inference charges.
- The live checks of the `anthropic`, `openrouter` and `bedrock` profiles, `make bedrock-live` and
  subscription mode. The `anthropic` check is in
  [`docs/deployment.md`](../docs/deployment.md#run-claude-on-your-anthropic-key). The others are in
  [`docs/openrouter.md`](../docs/openrouter.md), [`docs/bedrock.md`](../docs/bedrock.md) and
  [`docs/subscription.md`](../docs/subscription.md).

## Rules

- The gates and the local test rule: [`AGENTS.md#gates`](../AGENTS.md#gates).
- Which checks are manual: [`AGENTS.md#workflow`](../AGENTS.md#workflow).
