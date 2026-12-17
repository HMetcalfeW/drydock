# Review a pull request with drydock

The opt-in `kagent/review` Agent reviews selected committed files between two exact revisions. It
uses `kagent-default` and the existing `claude-opus-5-5` ModelConfig, with access to the submitted
material and the configured inference route. A person chooses the files and criteria, assesses the
findings, and handles any GitHub fetches, comments, or approvals.

## Enable the reviewer

An administrator installs the reviewer on a drydock release with the
[AgentGateway orchestration edge](orchestrator.md) configured for `kagent/review`. Run the
installation from a full drydock checkout. Set `drydock_install` to the directory with the
installed stack's `.bin` tools and `.kube/config`.

```sh
drydock_install="$PWD"
export PATH="$drydock_install/.bin:$PATH"
drydock_kubeconfig="$drydock_install/.kube/config"
```

Apply the overlay to the existing release. Helm reuses the release's inference profile and
subscription settings. These commands install the Agent and check readiness without invoking a
model.

```sh
helm upgrade drydock charts/drydock --namespace drydock-inference \
  --kubeconfig "$drydock_kubeconfig" --kube-context kind-drydock \
  --server-side=true --force-conflicts --reset-then-reuse-values \
  -f charts/drydock/personas/review.yaml
kubectl --kubeconfig "$drydock_kubeconfig" --context kind-drydock \
  -n kagent wait --for=condition=Ready agent/review --timeout=10m
```

## Configure the review client

Run the client through `hack/pr-review.sh` from a drydock checkout whose `make tools` installed
`.bin`. Go must be installed in a system directory such as `/usr/local/go/bin` or
`/opt/homebrew/bin`. The wrapper does not take Go from `PATH` or `.bin`. It builds `cmd/pr-review`
with `GOFLAGS` empty, no workspace and no toolchain switch. Before building, it refuses a file git
does not track in any package the build compiles.

For each command the wrapper mints a 10 minute token for `kagent/drydock-orchestrator`. It mints
through the verified `.bin/kubectl` and a kubeconfig rebuilt from `kind get kubeconfig`, and hands the
token to the client on its standard input. Nothing is exported. The gateway must admit
`system:serviceaccount:kagent:drydock-orchestrator` ([orchestrator](orchestrator.md)), and its policy
governs access to the review route.

Use the gateway's bare HTTPS origin, with an optional port and root slash. If the gateway's
certificate is not trusted by the platform, set `DRYDOCK_GATEWAY_CA` to the absolute path of the PEM
file that signs it. The client expects `X-Drydock-Edge: agentgateway` on successful responses.

```bash
export DRYDOCK_GATEWAY_URL=https://agents.example.invalid
```

## Submit a review

Before submitting, check the `claude-opus-5-5` route on the installed profile and confirm that its
configured provider has model access. An explicit submission with a live profile sends the review
material to that provider and can incur charges. Approve the criteria and selected contents in
both revisions for that provider. The diff can include removed text. Use synthetic material with
the mock. It always replies `DRYDOCK-MOCK-OK model=claude-opus-5-5`, which exercises dispatch but
fails review validation. See the [inference architecture](architecture.md#decisions) and
[Bedrock setup](bedrock.md).

Fetch or otherwise obtain the PR revisions yourself. Set `base_ref` and `head_ref` to the intended
comparison base and the current PR head available in your local repository. Replace the example
file with the repository-relative paths to review. The wrapper accepts regular UTF-8 files at head,
including new files, and reads the selected contents from Git commits. Use a local UTF-8 criteria
file and keep the receipt in a private directory outside the reviewed checkout.

```sh
review_repo="/path/to/reviewed-repo"
base_ref=BASE_REF
head_ref=HEAD_REF
base=$(git -C "$review_repo" rev-parse --verify "${base_ref}^{commit}") &&
head=$(git -C "$review_repo" rev-parse --verify "${head_ref}^{commit}") &&
review_dir=$(mktemp -d "$HOME/.drydock-pr-review.$head.XXXXXXXX") &&
receipt="$review_dir/receipt.json" &&
printf '%s\n' "$receipt" &&
hack/pr-review.sh submit --repo "$review_repo" --base "$base" --head "$head" \
  --criteria "$HOME/review-criteria.txt" --receipt "$receipt" -- src/example.go
```

The input is limited to 16 paths, a 16 KiB criteria file, 64 KiB per file version, 192 KiB in
selected file contents across the two revisions, a 128 KiB diff, and a 256 KiB encoded prompt.
The entire encoded A2A submission body also has a 256 KiB limit. Narrow the selection or shorten
the criteria if preflight rejects the input for size. Keep the receipt path printed above to
retrieve the review from another process.

## Retrieve or cancel a review

Once the controller accepts a review, you can close the submitting client. Keep the deployment
running while the reviewer works. From a fresh terminal at the drydock checkout, restore the same
trusted gateway URL and CA settings and use the same caller identity. The receipt binds the review
to the original gateway origin. If you used the `mktemp` command above, you can list the receipt
paths without printing their contents.

```sh
ls -1d "$HOME"/.drydock-pr-review.*/receipt.json
```

The directory name includes the submitted head SHA so you can pick the right revision. Older
receipt paths without a SHA still work. Set `receipt` to the path for the original submission.

```sh
receipt="/path/to/receipt.json"
hack/pr-review.sh get --receipt "$receipt"
```

`get` refreshes the task from the controller, even after completion. A pending response prints its
task state. Run `get` again to check progress.

If the submission acknowledgement was lost, `get` scans the caller's tasks on the review agent
for a unique message ID and prompt digest, then reads the matching task again to confirm it.
Recovery never submits a second review. A row with missing user history or missing or blank
prompt parts needs its own `GetTask`. Malformed history, even on an unrelated task, can prevent
the client from ruling out another match. The client relies on populated history being complete.
If the controller silently omits earlier user turns, the client cannot detect the omission, and
a match in those turns can go unseen.

Dedicate an authorized caller identity to reviews where your deployment supports it and use the
same identity for submission and recovery. The wrapper and the generic runner `hack/task.sh`
share the default identity. With that setup, reserve `kagent/review` for `hack/pr-review.sh`
submissions and send general tasks to another agent.

Recovery has 30 seconds for the whole lookup and caps it at 10,000 tasks. In practice it may
finish fewer, especially when listing pages shrink or missing histories require individual reads.
Replies are limited to 8 MiB. Recovery retries the same listing page with a smaller size if the
reply exceeds that limit or the trusted edge returns HTTP 502, which can indicate an oversized
controller reply. A reply that still exceeds the limit for a single task stops recovery.

A failed or ambiguous lookup leaves the receipt unresolved and unchanged. If the total changes
while paging, wait for activity on the review agent to settle, then retry `get` with the same
receipt. If the caller's history still exceeds the task limit or malformed or oversized history
keeps blocking the scan, retain the receipt and ask the deployment operator to inspect the
caller's review history. Use a new receipt only for a new review submission.

After `get` validates and saves a completed result, use
`hack/pr-review.sh verify-mcp --receipt "$receipt"` to verify it through a fresh MCP connection
to the same HTTPS gateway. The command confirms the task on the review agent's A2A route,
then reads the original task and session through MCP `get_task`. It checks the original input
and validates the artifact against the receipt's base, head, and file anchors before comparing
findings. It makes read-only calls and prints a confirmation without review contents.

For gateway acceptance runs, set the same `DRYDOCK_GATEWAY_ACCEPTANCE_ID` for submit, get, and
verify-mcp. It must use the prefix `drydock-acceptance-` followed by 32 lowercase hexadecimal
digits. The client sends it as `X-Drydock-Acceptance-ID` so gateway logs can correlate the
requests.

```sh
hack/pr-review.sh cancel --receipt "$receipt"
```

`cancel` asks the controller to cancel the task and records the state it returns. If the task
finished first, the command returns the validated review. Successful cancellation prints the task
state. An unconfirmed cancellation, later `get` of a canceled task, task failure, blocked task,
unresolved receipt or invalid review output returns a nonzero exit status with a diagnostic.

Receipts from version 1 have no gateway binding. The client rejects their `get` and `cancel`
operations without contacting the gateway or dispatching again. The original receipt remains
intact, including its `result` field if the previous client saved a validated review.

A completed and valid review prints one JSON object with `base`, `head` and `findings`. Each finding
has a `severity` of `high`, `medium` or `low`, an exact selected `path`, a positive head-relative
`line` and `reasoning`. An empty `findings` array means the model reported no findings. Read the
reasoning against the code and verify that the recorded head still matches the PR before using the
result. For a new head, submit a new review with a new receipt.
