# Review a pull request with drydock

The opt-in `kagent/review` Agent reviews selected committed files between two exact revisions. It
uses `kagent-default` and `claude-opus-5-6` at reasoning effort `high`, through the ModelConfig
`claude-opus-5-6.high` that the chart renders for that level. It can reach the submitted material and
the configured inference route. A person chooses the files and criteria, assesses the
findings, and handles any GitHub fetches, comments or approvals.

The persona file states `high`, whatever level your deployment file sets on the model, and on a billed Claude
backend that can raise cost and latency. Reasoning tokens count against the reply's token limit, so a reply that
stops short or ends in cut-off JSON is the sign of a level that is too high for that limit. Another
agent, on Opus at `high` on Anthropic, gave six complete replies with the default limit of 32000 output tokens,
and earlier one empty reply of four with a limit of 4096 ([the record](openrouter.md#live-check-2026-12-20)).
That does not measure `review`, whose replies can be longer. To change the level, or to run at the model's own, set the
agent's `models` list in a file that comes after `review.yaml`. A `null` on the model does not remove it:

```yaml
agents:
  review:
    models:
      - use: claude-opus-5-6
        reasoningEffort: medium   # leave this line out to run at the model's level
```

See [An agent's level](openrouter.md#an-agents-level).

## Enable the reviewer

An administrator installs the reviewer on a drydock release. The release needs the
[AgentGateway orchestration edge](orchestrator.md) configured for `kagent/review`. Run the
installation from a full drydock checkout. Set `drydock_install` to the directory that holds the
installed stack's `.bin` tools and `.kube/config`.

```sh
drydock_install="$PWD"
export PATH="$drydock_install/.bin:$PATH"
drydock_kubeconfig="$drydock_install/.kube/config"
```

Apply the overlay to the existing release. Helm reuses the release's values for this one command, so
the inference profile and the subscription settings stay. These commands install the Agent and wait
until it is ready. They do not invoke a model.

```sh
helm upgrade drydock charts/drydock --namespace drydock-inference \
  --kubeconfig "$drydock_kubeconfig" --kube-context kind-drydock \
  --server-side=true --force-conflicts --reset-then-reuse-values \
  -f charts/drydock/personas/review.yaml
kubectl --kubeconfig "$drydock_kubeconfig" --context kind-drydock \
  -n kagent wait --for=condition=Ready agent/review --timeout=10m
```

This install lasts only until the next `make apply` or `make profile` that does not list the persona file: an
apply takes exactly the files of its own run and drops a persona that none of them holds. To keep the Agent, list
the persona file in `DRYDOCK_VALUES`, before your deployment file if you have one, so that your file can rebind it
([`deployment.md`](deployment.md#use-a-shipped-persona)):

```sh
make profile INFERENCE_PROFILE=<your selection> \
  DRYDOCK_VALUES=$PWD/charts/drydock/personas/review.yaml:$HOME/.config/drydock/deployment.yaml
```

Under a selection that does not name `bedrock`, a tracked file in the repository is accepted, so the
persona file can stay where it is. Under `bedrock` every file must be outside the repository (see
[Bedrock setup](bedrock.md)): copy the persona file there. Read a persona file from anyone else before you
list it. A deployment file has full authority over the release.

## Configure the review client

Run the client through `hack/pr-review.sh`, from a drydock checkout where `make tools` has installed
`.bin`. Install Go in a system directory such as `/usr/local/go/bin` or `/opt/homebrew/bin`. The
wrapper does not take Go from `PATH` or `.bin`. It builds `cmd/pr-review` with `GOFLAGS` empty, no
workspace and no toolchain switch. Before it builds, it refuses any file that git does not track in a
package the build compiles.

For each command, the wrapper mints a 10 minute token for `kagent/drydock-orchestrator`. It mints
through the verified `.bin/kubectl` and a kubeconfig rebuilt from `kind get kubeconfig`. It hands the
token to the client on the client's standard input. You export nothing. The gateway must admit
`system:serviceaccount:kagent:drydock-orchestrator` (see [orchestrator](orchestrator.md)). The gateway's
policy governs access to the review route.

Use the gateway's bare HTTPS origin, with an optional port and root slash. If the platform does not
trust the gateway's certificate, set `DRYDOCK_GATEWAY_CA` to the absolute path of the PEM file that
signs it. The client expects `X-Drydock-Edge: agentgateway` on successful responses.

```bash
export DRYDOCK_GATEWAY_URL=https://agents.example.invalid
```

## Submit a review

Before you submit, check the `claude-opus-5-6` route on the installed profile. Confirm that its
configured provider has model access. With a live profile, a submission sends the review material to
that provider and can incur charges. Approve the criteria and the selected contents of both revisions
for that provider. The diff can include removed text. Remove credentials from both revisions first. The
client refuses common credential file names and common forms of private keys, and that is not a secret
scanner: a password or token in an ordinary file is sent. With the mock, use synthetic material. The mock
always replies `DRYDOCK-MOCK-OK model=claude-opus-5-6`. That reply exercises dispatch but fails review
validation. See the [inference architecture](architecture.md#decisions) and
[Bedrock setup](bedrock.md).

Fetch the PR revisions yourself, or get them some other way. Set `base_ref` and `head_ref` to the
comparison base you intend and the current PR head, both available in your local repository. Replace
the example file with the repository-relative paths to review. The wrapper accepts regular UTF-8 files
at head, including new files. It reads the selected contents from Git commits. Use a local UTF-8
criteria file. Keep the receipt in a private directory outside the reviewed checkout.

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

The input has these limits: 16 paths, a 16 KiB criteria file, 64 KiB per file version, 192 KiB of
selected file contents across the two revisions, a 128 KiB diff and a 256 KiB encoded prompt.
The entire encoded A2A submission body has its own 256 KiB limit. If preflight rejects the input for
size, narrow the selection or shorten the criteria. Keep the receipt path printed above. You need it
to retrieve the review from another process.

## Retrieve or cancel a review

Once the controller accepts a review, you can close the submitting client. Keep the deployment
running while the reviewer works. To retrieve the review, open a fresh terminal at the drydock
checkout. Restore the same trusted gateway URL and CA settings, and use the same caller identity.
The receipt binds the review to the original gateway origin. If you used the `mktemp` command above,
you can list the receipt paths without printing their contents.

```sh
ls -1d "$HOME"/.drydock-pr-review.*/receipt.json
```

The directory name includes the submitted head SHA, so you can pick the right revision. Older
receipt paths without a SHA still work. Set `receipt` to the path for the original submission.

```sh
receipt="/path/to/receipt.json"
hack/pr-review.sh get --receipt "$receipt"
```

`get` refreshes the task from the controller, even after completion. A pending response prints its
task state. Run `get` again to check progress.

If the submission acknowledgement was lost, `get` scans the caller's tasks on the review agent.
It looks for a unique message ID and prompt digest. Then it reads the matching task again to
confirm it. Recovery never submits a second review. A row with missing user history, or with
missing or blank prompt parts, needs its own `GetTask`. Malformed history, even on an unrelated
task, can prevent the client from ruling out another match. The client relies on populated history
being complete. If the controller silently omits earlier user turns, the client cannot detect the
omission. A match in those turns can go unseen.

If your deployment supports it, dedicate an authorized caller identity to reviews. Use the same
identity for submission and recovery. The wrapper and the generic runner `hack/task.sh` share the
default identity. While you use that shared identity, reserve `kagent/review` for `hack/pr-review.sh`
submissions, and send general tasks to another agent.

Recovery has 30 seconds for the whole lookup and caps it at 10,000 tasks. In practice it may check
fewer tasks, especially when listing pages shrink or when missing histories need individual reads.
Replies are limited to 8 MiB. Recovery retries the same listing page with a smaller page size when the
reply exceeds that limit or when the trusted edge returns HTTP 502. That status can indicate an
oversized controller reply. If the reply for a single task still exceeds the limit, recovery stops.

A failed or ambiguous lookup leaves the receipt unresolved and unchanged. If the total changes
while the client pages, wait for activity on the review agent to settle. Then retry `get` with the
same receipt. If the caller's history still exceeds the task limit, or malformed or oversized
history keeps blocking the scan, keep the receipt. Ask the deployment operator to inspect the
caller's review history. Use a new receipt only for a new review submission.

After `get` validates and saves a completed result, verify it through a fresh MCP connection to the
same HTTPS gateway. Use `hack/pr-review.sh verify-mcp --receipt "$receipt"`. The command confirms
the task on the review agent's A2A route. Then it reads the original task and session through MCP
`get_task`. It checks the original input. It validates the artifact against the receipt's base,
head and file anchors, then compares the findings. It makes read-only calls. It prints a
confirmation without review contents.

For gateway acceptance runs, set the same `DRYDOCK_GATEWAY_ACCEPTANCE_ID` for submit, get and
verify-mcp. It must have the prefix `drydock-acceptance-` followed by 32 lowercase hexadecimal
digits. The client sends it as `X-Drydock-Acceptance-ID`, so gateway logs can correlate the
requests.

To cancel a review, run `cancel` with the receipt.

```sh
hack/pr-review.sh cancel --receipt "$receipt"
```

`cancel` asks the controller to cancel the task and records the state that the controller returns.
If the task finished first, the command returns the validated review. A successful cancellation
prints the task state. These cases return a nonzero exit status with a diagnostic: an unconfirmed
cancellation, a later `get` of a canceled task, a task failure, a blocked task, an unresolved
receipt and invalid review output.

Receipts from version 1 have no gateway binding. The client rejects their `get` and `cancel`
operations without contacting the gateway or dispatching again. The original receipt stays intact,
including its `result` field if the previous client saved a validated review.

A completed and valid review prints one JSON object with `base`, `head` and `findings`. Each finding
has a `severity` of `high`, `medium` or `low`, an exact selected `path`, a positive head-relative
`line` and `reasoning`. An empty `findings` array means the model reported no findings. Before you
use the result, read the reasoning against the code. Verify that the recorded head still matches the
PR. For a new head, submit a new review with a new receipt.
