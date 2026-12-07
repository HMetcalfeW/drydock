# An opt-in A2A pull request review

A trusted local operator can ask one review Agent to assess selected committed files between two exact revisions. A second process can retrieve the task and its validated findings from the controller using a private receipt. The receipt identifies the reviewer, both commits and the actual terminal state. A new head requires its own review.

The pilot uses the generic Agent template, the existing inference profile and the controller's existing orchestrator identity. The operator obtains revisions and checks model access before submission. GitHub integration, author-model routing, hosted callers, shared credentials and other M2 personas are outside this pilot. See the [M1 architecture](../architecture.md) and [M2 persona contract](m2-design.md#7-persona-contract).

## Operator interface

```sh
hack/pr-review.sh submit --repo DIR --base FULL_SHA --head FULL_SHA --criteria FILE --receipt FILE -- PATH...
hack/pr-review.sh get --receipt FILE
hack/pr-review.sh cancel --receipt FILE
```

Each invocation owns its loopback port-forward and short-lived token. Submit requests asynchronous execution and records the response. Get refreshes the receipt from the controller, including after completion. Cancel asks the controller to cancel the particular task and records the returned state, which can already be completed. A completed review prints validated JSON. Pending, canceled, failed, blocked, unresolved and invalid-output states must be distinguishable to the caller. A transport failure preserves the last confirmed state and IDs for a later get.

## Package contracts

The values overlay registers `kagent/review`. Review uses a separate conversation and accepts a single JSON input encoded as text. It receives the base and head commit IDs, operator criteria, the scoped diff and selected head file contents. It treats both revisions' contents as untrusted evidence. Its output is exactly one JSON object.

```json
{"base":"<full base SHA>","head":"<full head SHA>","findings":[{"severity":"high","path":"src/example.go","line":17,"reasoning":"The new check runs after the value is dereferenced."}]}
```

The example describes the shape only. A clean review uses an explicit empty array. Accept only `high`, `medium` or `low`, a selected path, a positive line in the reviewed head and nonempty reasoning. Require both SHAs to match. Reject missing fields, trailing payloads, invalid types, multiple candidate results and mock marker replies. The validator checks structure and coordinates. A person assesses the reasoning. Offline protocol fixtures may exercise successful validation without being represented as model reviews.

The Go domain package provides the following shared interface. Builders may choose internal representation and unexported helpers.

```go
func Prepare(repo, base, head, criteriaFile string, paths []string) (Snapshot, error)
func (s Snapshot) Prompt() (string, error)
func (s Snapshot) Validate(raw []byte) (Result, error)

type Receipt struct {
    Version int
    Reviewer, MessageID, PromptSHA256, ContextID, TaskID, State string
    Snapshot Snapshot
    Result *Result
}

func CreateReceipt(path string, r Receipt) error
func LoadReceipt(path string) (Receipt, error)
func SaveReceipt(path string, r Receipt) error
```

The receipt retains the base/head and selected path/line-count index needed for fresh validation. The prompt, criteria, blobs, diff, bearer, raw controller replies and rejected output stay out of it. The operator selects a private location outside the checkout for receipts. Prepare and validate accept bounded inputs. Set explicit limits for paths, blobs, diff, criteria, output and findings. Refuse oversize inputs before dispatch. The encoded submission fits the 256 KiB inline budget in M2 §7.2.

## Work packages

1. **Review Agent and operator instructions.** Own `charts/drydock/personas/review.yaml`, `charts/charts_test.go`, `charts/testdata/golden/mock-review.yaml` and `docs/pr-review.md`. Register the persona as a values overlay using the existing generic Agent template and an existing ModelConfig. Its prompt names the contract, including clean output and head-relative locations. Provide the exact opt-in Helm command with the same namespace, release and value reuse as the current install, plus a readiness check. The guide covers how to submit approved content, read results from another process, cancel, handle ambiguous submission, interpret mock output and keep a reviewed SHA tied to the PR. A live profile sends submitted content to its configured model provider. The review Agent needs no GitHub, host filesystem or tool access. Verify the default release has only its current agents, the overlay adds exactly the intended Agent, the existing security resources are equivalent, and the rendered Agent has the expected prompt, model and harness. Generate the golden with the pinned Helm via `go test ./charts -update`, then run `go test ./charts`. Dependencies are the documented interface and output contract.
2. **Review snapshot and receipt.** Own `internal/prreview/*.go`, including its tests. Read committed objects using exact full commit IDs and literal, clean repository-relative file names. Reject directories, pathspec magic, traversal, symlinks, submodules, unsafe credential paths, binary data and unsupported changes before dispatch. Disable external diff, textconv, rename following and Git replacement objects. Bound blob reads and subprocess output. A scoped patch can include removed text, so both revisions must be appropriate for the configured provider. Include only explicitly selected files and the supplied criteria. Use strict decoding for results. Persist receipts privately, exclusively on creation and by atomic replacement on update. Validate loaded receipts before trusting IDs. Cover dirty checkouts, revisions pointing to different content, incidental files, hostile paths, newly added head files, unsupported/deleted files, size limits, bad outputs, receipt collision, permissions and round trips. Run `go test -race -cover ./internal/prreview`. No implementation dependency on the other packages.
3. **A2A transport and terminal entry point.** Own `cmd/pr-review/*.go`, `hack/pr-review.sh`, and `hack/pr_review_test.go`. Use the existing shell library and authenticated port-forward conventions. Read the ten-minute orchestrator bearer from the token subprocess through a private pipe in the Go client. Use an owned ephemeral loopback port, cap HTTP calls and bodies, disable proxying and redirects, and close the forward on every exit. Never follow a URL from the card or model output. Verify the authenticated reviewer card before submitting. Create the receipt with a random message ID before the first send. Serialize overlapping writers to a receipt or guard updates against stale writes. Once a receipt exists, submit cannot start another turn using it. Send a new initial message with `returnImmediately` and omit context and task IDs. Record the controller's assigned IDs before processing artifacts. Handle A2A JSON-RPC success, errors, known task states and unexpected/direct messages explicitly. Use the pinned wire shapes for task wrappers versus raw task reads and a final artifact with exactly one candidate review. Preserve safe state on every error. Run `go test -race -cover ./cmd/pr-review` and the wrapper tests in `./hack`. The domain signatures are the only code dependency. Chart installation is needed only for a cluster check.

## Lost acknowledgements

kagent 1.0.1 assigns the context on an initial send. A supplied context continues a prior session. Its creation retry key includes authenticated creator, Agent and message ID. Its own scheduler reconciles an uncertain send by looking for the persisted user message in task history. Follow that lookup path using the same orchestrator identity. Before dispatch persist the SHA-256 of the exact prompt text bytes. Enumerate a bounded number of pages of `ListTasks` for `kagent/review`, requesting history and matching the user role, saved message ID and digest of its text. Only accept a unique match after a complete scan. Reaching the page budget with a continuation token means the scan is incomplete. Use `GetTask` for the unique match and verify the returned task identity and context before validating its result against the receipt's base and head. An incomplete scan, ambiguous match or empty result leaves the receipt unresolved. Subsequent get can retry the lookup. Never repeat `SendMessage` for recovery. Once the acknowledgement is known, fresh clients call `GetTask` directly. See the [pinned gateway contract](https://github.com/kagent-dev/kagent/blob/v1.0.1/docs/architecture/a2a-gateway.md).

## Verification and decisions

- Exercise submit, fresh-client get, clean review, located findings, failed task, cancellation including a completion race, invalid artifact and mock marker. Use a fixed authenticated HTTP fixture that asserts the actual JSON-RPC methods and counts submits. Drop one acknowledgement after accepting the task. The second process must recover the same task ID with exactly one submission. Also exercise incomplete history, repeated page tokens, mismatched task IDs, unauthorized RPC, and transport failure before an ID is available.
- Check packaged chart, shell and Go behavior through the repository gates in `AGENTS.md`. Use an isolated mock deployment for cluster verification when available, including a fresh process and an observed terminal state. Record live model or untested lifecycle paths separately. Changing an existing operator deployment and issuing a paid review require the operator's intended profile and authorization.
- **Architect decided** to keep a single Go helper behind a shell entry point. A new public M2 CLI, provider integration or GitHub identity would add dependencies to a local, read-only review.
- **Architect decided** to return findings against existing head lines. Unsupported deletions and oversized selections get a precise preflight error. Full-head content permits locations outside changed hunks when the selected file supplies the evidence.
- **Architect decided** to retain a private receipt across failure. A process crash before the send can leave it unresolved, as can missing upstream history. The operator can inspect it again without incurring another model turn.
