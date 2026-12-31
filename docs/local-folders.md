# Local folders

`drydock-snapshot` copies a folder on your computer, as it is now, to your drydock gateway, and an agent runs on
that copy. Use it to have an agent review work that you have not committed or pushed, or a folder that is not a
Git repository. If the code is already on GitHub at a commit, run on it there instead
([a public repository](orchestrator.md#run-an-agent-on-one-repository-workspace) or
[a private one](private-repos.md)): you upload nothing, and others can see which commit was reviewed.

> **What the agent reads goes to its model provider.** Whatever the agent opens is sent to the provider of its
> model (Anthropic, Amazon Bedrock or OpenRouter; the receipt's `provider` names it), under that provider's
> terms. Assume that it can be everything you upload. Do not upload a folder that you may not give to that
> provider. Under the `mock` profile no provider is called, and the answer is a fixed test reply, not a review.

The clients in this repository can sign in only to the local kind cluster that `make up` creates. You can
[set up the store on another cluster](#on-an-existing-cluster), but nothing here gets you a token for it.

## Use it

You need:

- a checkout of this repository, and Go;
- git 2.26 or newer in `/usr/bin`, `/opt/homebrew/bin` or `/usr/local/bin` (git is not taken from your `PATH`);
- drydock installed with `make up`. On a cluster from an earlier release, run `make profile` (with your usual
  `INFERENCE_PROFILE` and `DRYDOCK_VALUES`; without them it switches to the mock) and then
  `make orchestration`;
- your assistant [registered with the gateway](orchestrator.md#register-mcp), with `make orchestrator`
  running in a second terminal.

Run the commands below from the checkout.

### 1. Get the command

```sh
go install ./cmd/drydock-snapshot
```

This puts `drydock-snapshot` in `go env GOBIN`, or in `$(go env GOPATH)/bin` when that is empty. Add that
directory to your `PATH`. `go run ./cmd/drydock-snapshot` works in its place, but reports every refusal as exit
status 1.

### 2. Preview, and read the list

A preview sends nothing and opens no network connection. Flags go before the folder.

```sh
drydock-snapshot /home/you/projects/example
```

The output, shortened. The folder is made up:

```text
folder: "/home/you/projects/example"
files: 6, about 24.0 KiB checked out
by top-level entry:
  0.0 KiB  "src/"  1 file
  0.0 KiB  "docs/"  2 files
  0.0 KiB  ".env"  1 file
  0.0 KiB  ".gitignore"  1 file
  0.0 KiB  "README.md"  1 file
...
always: work that is not committed is included; ignore rules outside the folder do not apply (your global ignore file, .git/info/exclude, a .gitignore in a directory above); a file that a .gitignore in the folder excludes is left out even if the repository tracks it; empty directories are not included; links are stored, not followed
left out: ".git", the folder's own repository
left out by .gitignore: 2 (a directory counts once)
  "build/"
  "debug.log"
nested repositories, not included: 1
  "vendored/lib"
...
secret scan: 1 hits
  env-file  ".env"  line 0 (the file name)
remove each secret, or leave the file out with --exclude PATH (it is then not reviewed)
drydock-snapshot: the secret scan found something; nothing was sent
```

Leave the file out, and add `--list` to see every file that would go and every name left out:

```sh
drydock-snapshot --list --exclude .env /home/you/projects/example
```

```text
every file that goes in:
  ".gitignore"
  "README.md"
  "docs/notes.md"
  "docs/readme-link"
  "src/main.go"
every name left out, and why:
  "build/"  ignored by .gitignore
  "debug.log"  ignored by .gitignore
  "vendored/lib"  nested repository
  ".env"  --exclude
  ".git"  the folder's own repository
folder: "/home/you/projects/example"
files: 5, about 20.0 KiB checked out
...
left out by --exclude, not reviewed: 1
  ".env"
...
secret scan: no hit
commit 12fa0afd7ddb18d37fb4f01566d7f9e2f717a0e5
```

**Read the list.** The first block is what leaves your computer. The `commit` is an ID made from the files:
the same files give the same ID, and any change gives another.

### 3. Send

Give `--send` the commit from the preview, and the same `--exclude` flags.

```sh
hack/orchestrator.sh header |
  DRYDOCK_GATEWAY_URL=https://localhost:18443 \
  DRYDOCK_GATEWAY_CA="$PWD/.kube/orchestration-ca.pem" \
  drydock-snapshot --send 12fa0afd7ddb18d37fb4f01566d7f9e2f717a0e5 --exclude .env /home/you/projects/example
```

- `hack/orchestrator.sh header` mints a token that lasts 10 minutes and prints it as a header. The command reads
  it on standard input. Never put a token in an argument, a file or a variable.
- `DRYDOCK_GATEWAY_URL` is the gateway's HTTPS origin, and `DRYDOCK_GATEWAY_CA` is the absolute path of the
  PEM file that signs its certificate. Both are required. `make orchestrator` writes that file. Your folder
  goes to whatever these two name, so take them from your operator or from your own cluster.

The command packs the folder again and prints the summary again. If the files changed since the preview, it
refuses. The last lines are the workspace to give the agent (the first 16 digits are made up here; they stand
for your identity):

```text
secret scan: no hit
commit 12fa0afd7ddb18d37fb4f01566d7f9e2f717a0e5
workspace {"url":"https://drydock-snapshots.kagent.svc/0123456789abcdef/12fa0afd7ddb18d37fb4f01566d7f9e2f717a0e5","commit":"12fa0afd7ddb18d37fb4f01566d7f9e2f717a0e5"}
```

If an assistant runs these commands for you, have it ask you before every `--send`. A preview sends nothing.

### 4. Run an agent on it

Ask your assistant to run an agent on that workspace. It works like a
[run on a repository](orchestrator.md#run-an-agent-on-one-repository-workspace): the same
[agents](orchestrator.md#what-can-take-a-workspace), except that a [build agent](build-agent.md) takes no
folder, `prepare_invoke`, then your approval of `invoke_agent`
([require it](orchestrator.md#require-approval-for-invocation)), then `get_task`.

```json
{"agent":{"namespace":"kagent","name":"sample"},
 "message":"Review src/main.go.",
 "workspace":{"url":"https://drydock-snapshots.kagent.svc/0123456789abcdef/12fa0afd7ddb18d37fb4f01566d7f9e2f717a0e5",
              "commit":"12fa0afd7ddb18d37fb4f01566d7f9e2f717a0e5"}}
```

The receipt says that this is a folder of yours (made-up values, other fields left out; `bytes` counts each file
in 4 KiB blocks on disk):

```json
{"local":true,"files":5,"bytes":20480,"commit_check":"verified","size_check":"within_limit",
 "model":"deepseek-v4-1-flash","provider":"openrouter","run_agent":"dd-run-<20 hex>"}
```

A workspace from `--send` takes its `commit`, never a `ref`. The run has no shell and no memory.

## What goes in

- Every file as it is on disk now, committed or not.
- Only the `.gitignore` files **inside the folder** leave files out. Your global ignore file,
  `.git/info/exclude` and a `.gitignore` in a parent directory do not. A file that a `.gitignore` excludes
  stays out even if the repository tracks it.
- The folder's `.git` is never read, so no history is sent.
- For a folder inside a larger Git work tree, only the folder goes in, and that repository's ignore rules above
  the folder do not apply, so files it ignores may go in. The preview says so.
- A nested repository (a directory with its own `.git`, such as a submodule) is not included. Upload it on its
  own if you want it reviewed.
- A link is stored as a link and not followed, so the file it points to outside the folder is not sent.
- Sockets, pipes, devices and empty directories are not included.
- A path below the folder may be at most 4,095 bytes. A longer one is refused.
- Files are sent byte for byte. A `.gitattributes` in the folder can still change line endings in the agent's
  copy.
- `--exclude PATH` leaves out one file or directory, by its exact path below the folder. Repeat it for more.
  What you leave out is not reviewed.
- The summary counts what is left out and names at most 50 of the ignored files, of the nested repositories and
  of the special files. `--list` names every one, with why. An ignored directory counts and is named once, not
  file by file. A `.gitignore` in the folder can push a name past the summary's 50, so use `--list` on a folder
  that you did not write. `--list` works only with a preview.
- The command refuses the root of the filesystem, your home directory or a folder that holds it, and a folder
  inside `.git`.

Three size limits apply to the files as checked out:

| Limit | Default | Set with |
|---|---|---|
| The command, on your computer | 1024 MiB | `--max-mib` |
| One snapshot, on the gateway | 250 MiB | `orchestration.maxRepositoryMiB` ([more](deployment.md#the-largest-repository-of-a-workspace-run)) |
| All snapshots held at once | 1024 MiB | `orchestration.snapshotStorageMiB` |

## The secret scan

The command scans the files that would go in, and sends nothing while it finds one of these:

- a private key header, PEM or PGP, wherever it stands in a file, such as in a JSON, YAML or source string with
  escaped newlines, or in a comment;
- a private key in base64, as in a Kubernetes Secret or the `client-key-data` of a kubeconfig, line-wrapped or
  not. Only base64 that starts at a PEM header is decoded, so a certificate followed by a key in one value is
  seen, however long the value;
- the shape of an AWS access key ID, or of a GitHub, GitLab personal (`glpat-`), Anthropic, OpenRouter,
  OpenAI, Slack, Stripe or Google key, or a token in `.npmrc`;
- a `config.json`, in any directory, with an `auths` entry that holds an `auth`, `password`, `identitytoken` or
  `registrytoken` value, as Docker writes a login. A `config.json` that is not valid JSON or is over 1 MiB is
  checked only in a `.docker` directory, line by line;
- a file named `.env` or `.env.*` (but not `.env.example`, `.env.sample`, `.env.template` or `.env.dist`),
  `.netrc`, `.git-credentials`, `.pgpass`, `.pypirc`, `.dockercfg`, `id_rsa`, `id_ed25519`, `*.p12` or `*.pfx`;
- a Terraform state or variables file (`*.tfstate`, `*.tfstate.*`, `*.tfvars`, `*.tfvars.json`), a file named
  `kubeconfig`, or a key store (`*.jks`, `*.keystore`, `*.kdbx`, `*.ppk`);
- a file named `.boto`, `.dockerconfigjson`, `.envrc`, `.htpasswd`, `.my.cnf`, `.s3cfg`, `.terraformrc`,
  `terraform.rc`, `.vault-token`, `_netrc`, `id_dsa`, `id_ecdsa`, `id_ecdsa_sk`, `id_ed25519_sk`,
  `application_default_credentials.json`, `client_secret.json`, `credentials.json`, `credentials.tfrc.json`,
  `secret.json`, `secrets.json`, `service-account.json`, `service_account.json` or `serviceaccount.json`, and a
  file `.config/hub` or anything below a directory of that name.

A name counts in any letter case. A file is judged by its own name, not by the names of the directories above
it (apart from `.config/hub`). There is no override. It also stops on test keys. Remove the secret, or leave the
file out with `--exclude`.

**It misses things.** It looks only for the shapes and names above. It does not see a password, a connection
string, a JSON Web Token (JWT), an AWS secret access key without its ID, a token of another service, or a token
or key in UTF-16 text, inside a file name, or in a compressed file or archive. A key in base64 may not be seen when
the encoded value does not start with a PEM header, when anything but spaces and line breaks splits the value
(such as quotes or a written `\n`) before the key's header ends, or when it is URL-safe base64 or encoded
twice. A private key in binary (DER) form is seen only by a name above. A file such as `prod.env`, `*.pem` or
`*.key` is not stopped for its name, and neither is a file for being in a directory such as `secrets`, `.ssh` or
`.aws`. A clean scan does not mean that the folder holds no secret. The scan runs on your computer only: the
gateway does not scan.

## Where the files are afterwards

| Place | For how long | Who can read it |
|---|---|---|
| Your computer: a temporary copy | until the command ends; see below for a command that is killed | you |
| The snapshot store, on the disk of its pod | 60 minutes after the last upload of the same files (`orchestration.snapshotKeepMinutes`), or until the pod restarts, whichever is first | the run that names it; the cluster's operator |
| The run's sandbox: a prepared copy for the agent | while its per-request Agent exists, up to 24 hours by default ([cleanup](orchestrator.md#cleanup)) | the runs on it; the operator |
| Sessions and results | until the session expires, 25 hours after its last activity. A session continued late can last about 49 hours, and an unfinished task keeps it longer | you, through the gateway; the operator |
| The model provider | under its terms. drydock cannot delete it | the provider |

- The temporary copy is made in `drydock-snapshot.<uid>` (`<uid>` is your user ID), a directory in the temporary
  directory (`TMPDIR`, else `/tmp`). It stays after a run. The command uses it only when it is a directory, not a
  link, that you own and that only you can write to, and refuses to pack a folder inside it.
- A command that is killed (`kill -9`, a power loss) cannot remove its temporary copy. A `drydock-snapshot-*`
  directory with your files in it then stays in `drydock-snapshot.<uid>`. The next `drydock-snapshot` that uses the
  same temporary directory removes it once it has not changed for an hour. A command that is still running holds a
  lock (`flock`) on its copy, so another one leaves it, however long it runs. drydock removes a left copy in no
  other way, and on a file system without `flock`, as some network file systems are, not at all. Delete it
  yourself if you want it gone sooner.
- The store has no backup and no delete command. To drop every snapshot at once, the operator restarts it:
  `kubectl -n kagent rollout restart deployment/drydock-snapshots`.
- The gateway runs a snapshot only for the identity that uploaded it, and the store lists nothing. All your
  local clients use one identity by default, so they can use each other's snapshots. While the cluster prepares
  a run, that preparation can reach the whole store, and could fetch another snapshot if it had its full
  address, which holds the identity's digits and the commit. A running agent cannot reach the store.
- The cluster's egress gateway logs a snapshot's address, not its content.
- A run that you started can go on after the store has dropped the snapshot. If the agent's definition changes
  (for example a `make profile` with another prompt or model), its copy is prepared again from the store. After
  the snapshot is gone that fails, and new requests to that run answer `workspace_preparing`.

## Set up

### On kind

`make up` does it all, through `make orchestration`. That target builds the store image, loads it into kind,
sets `orchestration.snapshotImage`, and **writes one line into the cluster's DNS settings**, ConfigMap
`kube-system/coredns`, in its `.:53` block after `ready`:

```text
rewrite name exact drydock-snapshots.kagent.svc drydock-snapshots.kagent.svc.cluster.local
```

Without it, a run cannot find the store: the sandbox that prepares a run asks for exactly the short name, and
cluster DNS answers only the full one. CoreDNS picks the line up in about a minute. No script removes it
(`make down` deletes the cluster).

`make orchestration` changes nothing in the ConfigMap, and stops, when the `.:53` block is not what it expects:
it needs exactly one `.:53 {` block, with exactly one `ready` line, the `reload` plugin, balanced braces, and no
other line that names the store.

### On an existing cluster

1. Set up the [private orchestration gateway](architecture.md#private-orchestration-for-kind).
2. Build the store image from your checkout, for your nodes' architecture, push it to a registry that the
   cluster pulls from, and print its digest:

   ```sh
   docker build -f images/snapshot-store/Dockerfile -t <registry>/drydock-snapshot-store:<tag> .
   docker push <registry>/drydock-snapshot-store:<tag>
   docker buildx imagetools inspect --format '{{println .Manifest.Digest}}' <registry>/drydock-snapshot-store:<tag>
   ```

   The last command prints `sha256:<digest>`.

3. Set `orchestration.snapshotImage` to `<registry>/drydock-snapshot-store@sha256:<digest>` in your
   [deployment file](deployment.md), and run `make profile` with `DRYDOCK_PLATFORM=existing` and your usual
   `INFERENCE_PROFILE` and `DRYDOCK_VALUES`. Off kind a tag is not enough: the script refuses it. The same
   holds for [the other images](../images/README.md#images-on-another-cluster).
4. Add the DNS line above to CoreDNS yourself (`kubectl -n kube-system edit configmap coredns`). Keep
   CoreDNS's `reload` plugin, or restart CoreDNS. A managed cluster may own that ConfigMap and undo your edit.
5. Run `make cluster-check DRYDOCK_PLATFORM=existing` and look for `snapshot dns: present`.
   [AGENTS.md](../AGENTS.md) describes the trust file and the kubeconfig that `existing` needs.

The cluster's domain must be `cluster.local`, and its network must enforce NetworkPolicy. The store accepts an
upload from any client that reaches its write port, so only a NetworkPolicy keeps every other pod out.

### Values

All under `orchestration`. An empty `snapshotImage` means no store: the gateway then takes no upload, and
refuses a snapshot's address.

| Value | Default | Range |
|---|---|---|
| `snapshotImage` | empty (`make orchestration` sets it) | a name with a tag or a `sha256` digest; off kind, only a digest |
| `snapshotKeepMinutes` | 60 | 5 to 1440 |
| `snapshotStorageMiB` | 1024 | 64 to 102400; the store takes the larger of this and `maxRepositoryMiB` |
| `snapshotUploadMinutes` (time for one upload) | 10 | 1 to 60 |
| `snapshotMemoryLimitMiB` (the store's memory limit) | 1024 | 768 to 16384 |
| `maxRepositoryMiB` (one snapshot) | 250 | 1 to 102400 |

## When something fails

### `drydock-snapshot`

Exit status 2 means that nothing left your computer. Status 1 is any other failure.

| Message | What to do |
|---|---|
| `refusing to pack ...`, `... is inside a .git directory`, `... is not a folder` | Name a project folder |
| `the temporary directory is inside the folder` | Set `TMPDIR` to a directory outside it |
| `... must be a directory, not a link, that you own ...` | Remove what is at that path, or set `TMPDIR` to another directory |
| `no git 2.26 or newer starts in ...` | Install git in one of the listed directories |
| `nothing to pack` | Check the folder and its `.gitignore` files |
| `... over the limit of N MiB`, `packing the folder took longer than 10m0s` | Leave files out with `--exclude` or `.gitignore`, or raise `--max-mib` |
| `git cannot hold the name`, `git's fsck fails`, `rename ... or remove it`, `is a link or a special file`, `the path ... is N bytes` | Fix or rename the file it names, or `--exclude` it or a directory above it |
| `cannot read the ...`, `... changed while it was read` | Fix the permissions or exclude the file; run again when nothing is writing to it |
| `--exclude ... names no file or directory` | Give the exact path below the folder |
| `the folder changed since the preview` | Preview again, then send the new commit with the same `--exclude` |
| `the secret scan found something` | Remove the secret, or `--exclude` the file |
| `DRYDOCK_GATEWAY_URL must be set`, `DRYDOCK_GATEWAY_CA ...` | Set the two variables as above |
| `no bearer on standard input` | Pipe the header helper into the command |
| `the gateway's certificate did not verify`, `the connection to the gateway failed`, `answer ... cannot be read` | Check the two variables, and that `make orchestrator` runs; send again |
| `the upload timed out` | Check the gateway and send again. The same files have the same commit |
| status 400 | The upload stopped on the way. Check the connection and send again |
| status 401 | Run the whole send line again, which mints a new token |
| status 403 | Ask the operator to add your identity to `orchestration.allowedSubjects` |
| status 404 | No store: run `make orchestration`, or ask the operator to set `orchestration.snapshotImage` |
| status 413 | Too large for the gateway: leave files out, or ask the operator to raise `orchestration.maxRepositoryMiB` |
| status 422 (a reason, such as `has_delta` or `object_too_large`) | Sending the same files again will not help. For `object_too_large`, leave files out; for any other reason, give it to the operator |
| status 502 | The store did not answer, or the upload took longer than `orchestration.snapshotUploadMinutes` (a large folder on a slow connection). Leave files out, or ask the operator to raise that limit or to check `deployment/drydock-snapshots` |
| status 503 | The store takes one upload at a time. Wait and send again |
| status 507 | The store is full. Wait for snapshots to expire, or ask the operator to restart it or raise `orchestration.snapshotStorageMiB` |
| status 405 or 411, `not this snapshot` | Do not use the answer. Check that the command and the gateway are the same version, with no proxy between them, and tell the operator |

### The run

| Answer | What to do |
|---|---|
| `workspace_not_found` | The gateway holds no snapshot of yours at that address, usually because it expired. Preview and send again |
| `workspace_unresolved` | The store did not answer. Nothing was sent; try again, or have the operator check it |
| `workspace_preparing` | Nothing was sent. Repeat the same call after about 15 seconds. If it never ends for a run that worked before, the snapshot expired and the agent changed: send the folder again |
| `workspace_failed` | The run's agent never became ready and was removed. Nothing was sent. The snapshot may have expired, the worker pool may be full, or **the DNS line may be missing** (operator: `make cluster-check`). Send again, then prepare again |
| `workspace_gone` | The run's agent was removed. Read its results with `list_tasks` and `get_task`, and start a new run |
| `permission_denied` on a follow-up with `session_id` | The gateway no longer offers the run's agent, or the agent has since [become a build agent](build-agent.md#earlier-runs-after-a-switch). Nothing was sent. Read its results with `list_tasks` and `get_task`, and ask the operator |
| `internal` on a follow-up with `session_id` | The run's agent is no longer as the gateway made it for you. Nothing was sent. Read its results with `list_tasks` and `get_task`, and tell the operator |
| `invalid_argument` | Copy `url` and `commit` exactly as `--send` printed them, with no `ref`. It is also the answer when there is no store |

### `make orchestration` and `make cluster-check`

| Message | What to do |
|---|---|
| `cannot add the snapshot store's DNS line to kube-system/coredns: ...; nothing was changed` | Your CoreDNS settings differ from kind's. Fix what the message names, or add the line by hand |
| `could not read` or `could not write` the ConfigMap, or it `is over 65536 bytes` | Check access to `kube-system`; run `make orchestration` again |
| `the snapshot store did not roll out` | Look at the pod of `deployment/drydock-snapshots` in `kagent` |
| `snapshot dns: missing` | Add the line it prints |
| `snapshot dns: unexpected` | Another CoreDNS line names the store. Remove it |
| `snapshot dns: unknown` | The check could not look. Check access to `kagent` and `kube-system` |

## What was verified

- **Tests in this repository** cover the command (what goes in, the refusals, the scan and the upload against a
  test server), the store's checks, the gateway's relay and run, the chart's objects and admission rules, and
  the DNS write against a fake `kubectl`.
- **Cluster tests in CI** (kind, the mock model, mostly [`test/e2e/snapshot_test.go`](../test/e2e/snapshot_test.go))
  take a folder from the command's packages to the files the agent reads, try another caller, read the store's
  pod, network and DNS line, and try the store from a run's shell. The
  [threat model](threat-model.md#uploaded-folders) names each.
- **Measured once** on a throwaway kind cluster with the mock model and a stand-in for the store: a run clones
  the folder with the DNS line and fails without it, a running agent cannot reach the store, and uploads of up
  to 300 MiB pass the HTTPS gateway (the gateway's filter was not in the path).
- **The output above** comes from the command on a made-up folder. Its send step ran against a test stand-in,
  and the receipt is written from the code, not from a run.
- **Not verified:** a live model reading an uploaded folder, any existing cluster (the image commands and the
  DNS line by hand), and a managed CoreDNS.
