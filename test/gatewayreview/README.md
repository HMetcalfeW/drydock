# Gateway review acceptance

`go test ./test/gatewayreview` runs in-memory fixtures for A2A and native Streamable HTTP MCP. They include the orchestration filter with a synthetic controller and exercise request routing, ownership checks, and review output validation.

The standalone acceptance test runs against an installed HTTPS AgentGateway and the `kagent/review` agent. CI runs it through `hack/orchestration-kind.sh test main` against a mock deployment on a throwaway kind cluster. That script mints three short-lived TokenRequest tokens with `kubectl create token` for two dedicated ServiceAccounts admitted by the CI gateway (an initial owner token, a renewed owner token for the follow-up history check, and an other-caller token). It pipes them over stdin to a clean shell that exports them only to `go test ./test/gatewayreview` (never in `env`'s argument list or through `make`). No workstation target exports them, and `make` removes both names from every recipe. The test sends one fixed public example of a Go function and an invented diff. The same configured gateway origin receives every request. Its TLS certificate must validate against `DRYDOCK_GATEWAY_CA` when that is set, and otherwise against the system trust store.

The test reads these inputs from its process environment.

| Input | Required value |
| --- | --- |
| `DRYDOCK_GATEWAY_URL` | Bare HTTPS origin for the deployed AgentGateway listener, such as `https://review.example.invalid`. |
| `DRYDOCK_GATEWAY_CA` | Optional absolute path of the PEM file that signs the gateway's certificate. |
| `DRYDOCK_GATEWAY_TOKEN` | Minted bearer for the subject that will submit and read the synthetic review. |
| `DRYDOCK_GATEWAY_OTHER_TOKEN` | Minted bearer for a separately authorized subject that can read its own review, without the `Bearer` prefix. |
| `DRYDOCK_GATEWAY_OTHER_TASK_ID` | Task ID of a pre-existing, completed synthetic review owned by the other subject on this `kagent/review` deployment. |
| `DRYDOCK_GATEWAY_OTHER_CONTEXT_ID` | Context ID paired with that task. This is the MCP session ID. |
| `DRYDOCK_GATEWAY_CI_MOCK` | Optional (`true`) in the hosted CI mock fixture to enable hosted-only checks (triage card, isolation checks, and follow-up history verification). |
| `DRYDOCK_GATEWAY_CI_WORKSPACE` | Optional (`true`) in the hosted CI mock fixture only, to run `TestGatewayWorkspaceTwoCallers` and `TestGatewayCancelTwoCallers`; without it those tests skip. |
| `DRYDOCK_GATEWAY_CI_OWNER_REF_PATH` | Optional private file path used only in the hosted CI mock fixture for `TestGatewayReviewAcceptance` to hand the non-secret owner task, context, and message IDs to `TestGatewayReviewHistoryCompleteness`. |

CI uses this command for the attested mock deployment (see `gateway_go_test` in `hack/orchestration-kind.sh`).

```sh
DRYDOCK_GATEWAY_REVIEW=mock go test -count=1 -v -run '^TestGatewayReviewAcceptance$' ./test/gatewayreview
```

Mock mode expects the mock model marker in both protocols. With explicit authorization for one model-backed synthetic review, use `DRYDOCK_GATEWAY_REVIEW=live` in the same command. Live mode requires the same review artifact to pass the PR review validator for the synthetic input. A provider-backed run may incur inference charges.

Before submitting work, preflight fetches the A2A agent card (`review`, plus `sample` in mock mode and `triage` in the hosted CI mock fixture) and verifies the agent identity, advertised gateway URL, and description against the chart files in this checkout (`charts/drydock/values.yaml`, `charts/drydock/personas/review.yaml`, and `charts/drydock/personas/triage.yaml`). The test checks that the other subject can read its completed control task through both protocols and verifies the submitting subject cannot read it. It then performs one A2A 1.0 `SendMessage`, polls `GetTask` to a bounded deadline, and creates a fresh MCP client for `get_task`. Both responses must identify the original task and context, include the original submission in the history, and return the same completed artifact. The other subject must receive the task or session ownership denial through both interfaces. If submission is unresolved, investigate the original request before running another test.

In the hosted CI mock fixture `TestGatewayReviewAcceptance` also checks the advisory `suggest_agent` tool, which the mock profile's decision model makes the tenth tool. Both callers must list exactly ten tools, with `suggest_agent` read-only; each must get the mock's winner for a task that names only `triage` (advisory result from `jev-1-14`, suggested `triage`, confidence 0.8, every admitted agent listed highest probability first, triage first at 0.8); and an empty, a blank and a 16385-byte task must each be a tool error with the `invalid_argument` code. The mock's own counters are not reachable from this test; `test/e2e` reads them. The in-memory fixtures (`TestSuggestToolListFixture`, `TestSuggestInputFixture`) run the real filter with and without a decision model.

In the hosted CI mock fixture (`hack/orchestration-kind.sh test main`), `TestGatewayReviewAcceptance` also writes a non-secret owner task handoff (`DRYDOCK_GATEWAY_CI_OWNER_REF_PATH`), after which the runner mints a distinct renewed token for the owner ServiceAccount and runs `TestGatewayReviewHistoryCompleteness`. That follow-up verifies:

- renewed-identity lost-acknowledgement recovery of the prior task purely by `messageId` and prompt through unscoped A2A `ListTasks` (without `historyLength`);
- multi-page, multi-turn `ListTasks` (both context-scoped and unscoped, without `historyLength`) returning exact full `History` identical to `GetTask`, including a ~6 KiB padded turn and cross-subject isolation;
- immediate in-flight A2A-to-MCP visibility (`list_sessions`, `list_tasks`, `get_task`) and cross-subject denial during a delayed mock completion;
- MCP `list_sessions` RFC3339 timestamps, ascending session ID ordering, pagination (`all_states` true and false), and cross-subject isolation;
- MCP `list_tasks` and `get_task` oldest-first ordering, `max_bytes: 4096` clipping/truncation reporting, `from_item` paging, full unclipped retrieval, and cross-subject denial.

The `kagent/review` agent reads only the message: its workspace holds no repository, and its prompt tells it to use no tool, although the harness offers it file tools and `ask_user`. Each of its tasks here records one user message. So live `TestGatewayReviewHistoryCompleteness` proves multi-page and multi-turn-across-session `ListTasks` vs `GetTask` parity and MCP session/task contracts, while silent omission of an earlier user message within the same task is verified by offline fault-injection tests (and upstream `kagent v1.1.0`'s `LIMIT NULL` history loader) until a live multi-user-message-per-task fixture or authoritative lookup exists.

`TestGatewayWorkspaceTwoCallers` runs in the hosted CI mock fixture after the history check, with a fresh pair of tokens (`hack/orchestration-kind.sh test main`). The owner prepares a request for `sample` with a `workspace` (GitHub's public `octocat/Hello-World` at a pinned commit), dispatches it asynchronously (repeating the identical `invoke_agent` while it answers `workspace_preparing`), and reads the mock's answer. The other caller's receipt for the same agent, URL and commit must name a different `run_agent` and fingerprint, and the other caller must not be able to read or list the owner's session, prepare a continuation of it, send with the owner's receipt, or reconcile it (`outcome_unknown`). The owner's `list_runs` must show its run, and the other caller's must not. The sandbox and the filter fetch from `github.com`, so the runner needs internet access. The in-memory `TestWorkspaceTwoCallersFixture` (every isolation failure the check must catch), `TestCheckReceipt` and `TestLoadWorkspaceAcceptance` run with `go test ./test/gatewayreview`.

`TestGatewayCancelTwoCallers` checks that only its own caller can stop a run. It needs the same two callers and the same environment as `TestGatewayWorkspaceTwoCallers`, but no repository. The owner starts a run that the mock holds for nine seconds. While it works, the other caller, and the owner with the ID of another of its sessions, call `cancel_task` on it. Both must get `not_found`, the task must still be working, and it must then complete with the mock's answer. The owner's `cancel_task` on the completed task must answer `TASK_STATE_COMPLETED`. CI runs it against a cluster: `hack/orchestration-kind.sh test main` picks it in the same `go test` as `TestGatewayWorkspaceTwoCallers`, with the same pair of tokens. The in-memory `TestCancelTwoCallersFixture` (each failure the check must catch) runs with `go test ./test/gatewayreview`. It answers for the gateway itself, so it tests the check, not `cancel_task`.

The listener provides `X-Drydock-Edge: agentgateway` on each response. Correlate the emitted `drydock-acceptance-…` ID with the AgentGateway access log field `drydock_acceptance_id` and confirm entries for `/agents/kagent/review` and `/mcp` on the expected listener. Record the inference profile with this evidence. The test reports the generated correlation ID and outcome without printing bearer values, task IDs, request bodies, or response bodies.
