# cmd

The Go programs that drydock builds. Each subfolder is one `package main`. `mock-llm`,
`orchestration-filter` and `snapshot-store` keep their request handling in a package under
[`internal/`](../internal), and their `main.go` sets up the process around it. `drydock-snapshot` keeps
its work in `internal/snapshot` in the same way, with the private key and some file name rules of its scan
in `internal/secretrules`. `pr-review` keeps its gateway client in its own folder
and takes only the snapshot, receipt and result code from `internal/prreview`. `drydock-patch-fetch` also
keeps its gateway client in its own folder. It checks the patch in `internal/patch`, and reads the gateway's
settings and the bearer with `internal/snapshot`.

`drydock-snapshot` and `snapshot-store` are the two ends of sending a local folder to drydock: the first
sends it to the gateway from your computer, and the second keeps it for a run to clone.
[Local folders](../docs/local-folders.md) says how to use them.

| Program | Runs | Logic in |
|---|---|---|
| [`mock-llm`](#mock-llm) | In the cluster, as an image | `internal/mockllm` |
| [`orchestration-filter`](#orchestration-filter) | In the cluster, as an image | `internal/orchestration` |
| [`pr-review`](#pr-review) | On a workstation | `cmd/pr-review` and `internal/prreview` |
| [`drydock-snapshot`](#drydock-snapshot) | On a workstation | `internal/snapshot` and `internal/secretrules` |
| [`snapshot-store`](#snapshot-store) | In the cluster, as an image | `internal/snapshotstore` |
| [`drydock-patch-fetch`](#drydock-patch-fetch) | On a workstation | `cmd/drydock-patch-fetch` and `internal/patch` |

## mock-llm

A mock model server. It answers chat completions on the OpenAI-compatible route
`/v1/chat/completions` and on the OpenRouter route `/api/v1/chat/completions`, and it answers the
Bedrock Anthropic-native Messages route `/anthropic/v1/messages`. With it drydock can prove that a
request travelled from an agent through the gateway to a backend without calling a paid model. On the
Bedrock route it also records the thinking type and effort that arrived.

- **What `main.go` does.** It parses the one flag, `--addr`, which defaults to `:8080`, then listens
  and shuts down on SIGINT or SIGTERM. The routes and the responses are in `internal/mockllm`.
- **Where it runs.** It runs as the `mock-llm` Deployment in `drydock-inference`. The chart renders it
  from [`mock-llm.yaml`](../charts/drydock/templates/inference/mock-llm.yaml) for the profiles that
  use the mock. The CI e2e job runs it.
- **How it is built.** The root [`Dockerfile`](../Dockerfile) builds `drydock/mock-llm:dev`.
  `make image` builds it for amd64 and arm64. `make image-load` builds it for the Docker server's
  architecture and loads it into kind, and `make up` runs that step. `make build` cross-compiles the
  binary for linux/amd64 and linux/arm64.
- **Docs.** [`docs/architecture.md`](../docs/architecture.md) describes the mock.
  [`docs/resilience.md`](../docs/resilience.md) describes its fault marker.

## orchestration-filter

The private ingress filter for kagent. It sits behind the `orchestration` Gateway and in front of the
kagent controller. It checks each caller's bearer token and the agent that the request names, then
forwards the permitted MCP and A2A requests. The chart sets its `DRYDOCK_*` environment variables.

- **What `main.go` does.** It reads those variables and the service-account CA and token that the pod
  mounts, builds the TokenReview client and a client for per-request Agents (plain `net/http`, using the filter's
  ServiceAccount token and the mounted CA), parses `DRYDOCK_AGENT_DEFINITIONS` and
  `DRYDOCK_WORKSPACE_AGENTS` and `DRYDOCK_MAX_REPOSITORY_MIB` (250 when unset; a bad value stops the
  start), the limits `DRYDOCK_MAX_RUNS` (20 by default), `DRYDOCK_RUN_START_MINUTES` (5),
  `DRYDOCK_RUN_MAX_AGE_HOURS` (24), `DRYDOCK_ROUTING_CONFIDENCE` (0.7), `DRYDOCK_RESULT_PAGE_KIB` (128),
  `DRYDOCK_LIST_RUNS` (20) and
  `DRYDOCK_MAX_CALLS` (48, the [calls it serves at once](../docs/deployment.md#calls-at-once-memory-and-replicas)),
  each from the key of the same name under `orchestration`
  ([`docs/deployment.md`](../docs/deployment.md#limits-of-workspace-runs-and-results); a value that is not a
  number or is out of range stops the start) and serves HTTP. For a workspace run the filter
  also makes anonymous calls to `github.com` (the commit check, or the resolution of a `ref`,
  [`docs/orchestrator.md`](../docs/orchestrator.md#what-commit_check-means)), to `api.github.com` (the
  [size check](../docs/orchestrator.md#the-size-limit): the list of files) and to
  `raw.githubusercontent.com` (up to 16 `.gitattributes` files of the same check). On a stop signal it answers
  `/readyz` with 503 for ten seconds, then shuts the server down. The checks and the forwarding are in
  `internal/orchestration`.
- **Where it runs.** It runs as the `orchestration-filter` Deployment in the `kagent` namespace when
  the chart's `orchestration.enabled` value is on. The chart's
  [`filter.yaml`](../charts/drydock/templates/orchestration/filter.yaml) renders it with the image that
  `orchestration.filterImage` names.
- **How it is built.** [`images/orchestration-filter/Dockerfile`](../images/orchestration-filter/Dockerfile)
  builds it (see [`images/README.md`](../images/README.md#orchestration-filter)). `make orchestration`
  runs `hack/local-gateway.sh`, which builds the image and loads it into kind, and `make up` runs that
  step. CI's `hack/orchestration-kind.sh` builds its own copy for the e2e job.
- **Docs.** [`docs/orchestrator.md`](../docs/orchestrator.md) covers the gateway and its callers.
  [`docs/architecture.md`](../docs/architecture.md) shows where the filter sits in the stack.
- **Rules.** [Controller authentication](../AGENTS.md#controller-authentication) in AGENTS.md makes the
  filter the only orchestration peer that may reach the controller.

## pr-review

A client for reviewing a pull request with the `review` agent. Its commands are `submit`, `get`,
`verify-mcp` and `cancel`. It sends the review material to the gateway over A2A and reads the result
back. It keeps a receipt file, so a lost connection can be recovered without starting a second run.

- **What is in the folder.** `main.go` parses the commands and flags. `gateway.go` builds the client
  from `DRYDOCK_GATEWAY_URL`, `DRYDOCK_GATEWAY_CA` and the bearer on standard input, and `a2a.go` is the
  A2A client. `workflow.go` runs the `submit`, `get` and `cancel` commands and validates the result.
  `recovery.go` finds a task again after a lost reply, and `mcp.go` is the MCP client behind
  `verify-mcp`. This logic is in the folder, not under `internal/`. `internal/prreview` holds the
  snapshot, receipt and result code.
- **Where it runs.** It runs on a workstation, against the private HTTPS gateway. It is not an image,
  and nothing in the cluster runs it.
- **How it is built and started.** Run `hack/pr-review.sh submit|get|verify-mcp|cancel`. The script
  builds `./cmd/pr-review` from the working tree, mints a short-lived token and hands it to the client
  on standard input. `hack/local-review-kind.py` builds and runs the same client for a live review on
  local kind. `make build` compiles it with the other packages.
- **Docs.** [`docs/pr-review.md`](../docs/pr-review.md) describes the commands and the review inputs.
  [`docs/pr-review-local.md`](../docs/pr-review-local.md) describes the live run on kind.
- **Frozen.** AGENTS.md freezes new feature growth in `cmd/pr-review` and `internal/prreview`. See
  [Declarative-first](../AGENTS.md#declarative-first).

## drydock-snapshot

A command that packs a folder as a one-commit Git snapshot. `drydock-snapshot FOLDER` is a preview: it sums
up what goes in (by top-level entry and by the largest files) and what is left out, scans the files for
secrets and prints the commit ID, and nothing leaves the computer. `--list` also prints every file that goes
in and every name that is left out, with why. Work that is not committed goes in, and only the `.gitignore`
files inside the folder leave files out, so a file that your own Git ignores by another rule goes in.
`drydock-snapshot --send COMMIT FOLDER` packs the folder again and, if it still gives that commit and the
scan finds nothing, sends it to the gateway with one `POST /snapshots`. `--exclude PATH` leaves out one file
or directory, and `--max-mib` limits the size (1024 by default). A file that `git fsck` fails, such as a
`.gitattributes` line over 2048 bytes or a bad URL in `.gitmodules`, is refused by name, as the gateway
would refuse it. So is a path of more than 4,095 bytes below the folder. The exit status is 0 when done, 2
when refused before anything left the computer and 1 otherwise.

- **What `main.go` does.** It parses the flags and the folder, catches the stop signals and prints the
  summary. With `--send` it also reads `DRYDOCK_GATEWAY_URL`, `DRYDOCK_GATEWAY_CA` and, on standard
  input, the JSON that a header helper prints with the bearer. The snapshot, the scan and the upload are
  in `internal/snapshot`; the scan also uses `internal/secretrules`.
- **Temporary copies.** A run works in a private directory under `drydock-snapshot.<uid>` in the temporary
  directory, and first removes the copies that killed runs left there
  ([details](../docs/local-folders.md#where-the-files-are-afterwards)).
- **What it needs.** git 2.26 or newer in `/usr/bin`, `/opt/homebrew/bin` or `/usr/local/bin`. It does
  not take git from `PATH`, and it does not open the folder's own `.git`.
- **What the scan misses.** It looks for a fixed list of key and token shapes and file names,
  so a preview with no hit does not show that a folder holds no secret
  ([the secret scan](../docs/local-folders.md#the-secret-scan)).
- **Where it runs.** It runs on a workstation. It is not an image, and nothing in the cluster runs it.
- **How it is built and started.** No script builds it. From a checkout, `go run ./cmd/drydock-snapshot
  FOLDER` runs the preview, and `make build` compiles it with the other packages.
- **Docs.** [Local folders](../docs/local-folders.md).

## snapshot-store

A server that keeps one-commit Git snapshots for a short time. It takes uploads over plain HTTP and serves
them read-only over TLS, so that they can be cloned. It keeps a snapshot only when the pack is one commit
with no parent, holds every object of that commit and no other, holds only files, links and directories,
and checks out within the size limit. Nothing outlives the process.

- **What `main.go` does.** It reads the `DRYDOCK_SNAPSHOT_*` variables. `ROOT` (a directory, which is
  emptied at start), `LIMIT_MIB`, `STORAGE_MIB` and `KEEP_MINUTES` must be set. `WRITE_ADDR` (`:8080`),
  `READ_ADDR` (`:8443`) and `CERT` (the pod certificate's path) have defaults. It then serves both
  listeners, removes expired snapshots every minute and, on a stop signal, ends uploads and gives the
  other requests ten seconds. The checks and the serving are in `internal/snapshotstore`.
- **Where it runs.** In the cluster, as Deployment `drydock-snapshots` in `kagent`, which the chart
  renders while `orchestration.enabled` is on and `orchestration.snapshotImage` is set. The write listener
  trusts the caller fingerprint in the path, so a network policy admits only the orchestration filter to
  it, and only the egress gateway to the read listener.
- **How it is built.** [`images/snapshot-store/Dockerfile`](../images/snapshot-store/Dockerfile) holds the
  image (see [`images/README.md`](../images/README.md#snapshot-store)). `make orchestration`, part of
  `make up`, builds it and loads it into kind, and CI's `hack/orchestration-kind.sh` builds its own.
  `make build` compiles the program with the other packages.
- **Docs.** [Local folders](../docs/local-folders.md).

## drydock-patch-fetch

A command that writes a patch from a task's record to a file on your computer:
`drydock-patch-fetch --session ID --task ID --commit COMMIT --out FILE [--max-kib N]`. The task's shell
tool must have printed one patch (identical copies count as one). A `-----BEGIN DRYDOCK PATCH-----` line
comes first, then the lines with the base commit, the size and the sha256, then an empty line, the patch and an
`-----END DRYDOCK PATCH-----` line. A [build agent](../docs/build-agent.md) prints one with `drydock-patch`. Only
results of a tool named exactly `Bash` count, and not those of a call marked as failed. Nothing in a message from
the user counts.

The command writes `FILE`, which must not exist, only when the task has finished, the base is `COMMIT`, the
size and the sha256 match, the patch is no larger than `--max-kib` (24 by default, 1 to 512), and it reads as
`git diff --binary --full-index` output that renames or copies no file and changes no symbolic link or
submodule. It refuses a path with a part that is empty, `.`, `..` or `.git` in any letter case. Other
spellings that some file systems read as `.git` (`git~1`, `.git.`, `.git ` and the like) are refused by git
itself when it applies the patch. A patch whose text is not UTF-8 cannot pass through the task's record,
which changes the bytes it cannot read, so it is refused, for its size or as "sha256 does not match". The
exit status is 0 when written, 1 when refused and 2 for wrong use.

The command writes a temporary file beside `FILE` and then links it into place, so the file system must have
hard links. A command that is killed can leave a `.drydock-patch-*` file there.

With `make orchestrator` running:

```sh
hack/orchestrator.sh header |
  DRYDOCK_GATEWAY_URL=https://localhost:18443 \
  DRYDOCK_GATEWAY_CA="$PWD/.kube/orchestration-ca.pem" \
  go run ./cmd/drydock-patch-fetch --session SESSION --task TASK --commit FULL_SHA --out change.patch
```

The command never applies the patch and starts no process. It prints one chain of commands to paste at the
top of your clone. The chain applies the patch in a new worktree and stops at the first step that fails. Its
last command shows the change, new files included, whatever the patch's `.gitattributes` says. It goes through
`less`, which shows an escape character as `ESC` instead of sending it to the terminal. Other characters can
still hide or reorder text there, so when the patch holds a control character (tabs and line ends aside) or a
bidirectional control, the output numbers the lines of the patch file that hold one. It lists the first ten
and counts the rest. When the run failed, was canceled or was rejected, the output says so. These warnings and
the commands come after the changed paths, so a long list of paths does not push them off the screen.

git can leave out a file whose binary data it cannot read, and every file after it, and still report success,
so when a path is binary, check that `git status --short` names every binary path.

The command prints every changed path. Some come first: binary paths, paths on a fixed list of names that
often run code or steer a tool, and paths whose mode in the patch says they can be run. The list is not
complete. A mode in a patch is the patch's own claim: git keeps the mode the file has, so an executable file
can be missing from the first ones.

The patch is untrusted: code in the sandbox chose it, and a passing check does not make it safe. Read the
whole change before you run anything from it.

- **What is in the folder.** `main.go` parses the flags, writes the file and prints the result.
  `gateway.go` reads the task with `get_task` over MCP. As `drydock-snapshot` does, it takes the gateway from
  `DRYDOCK_GATEWAY_URL`, its CA from `DRYDOCK_GATEWAY_CA` and, on standard input, the JSON that a header
  helper prints with the bearer. The search for the patch and the reading of it are in `internal/patch`.
- **Where it runs.** It runs on a workstation. It is not an image, and nothing in the cluster runs it.
- **How it is built and started.** No script builds it. From a checkout, `go run
  ./cmd/drydock-patch-fetch` runs it, and `make build` compiles it with the other packages.
