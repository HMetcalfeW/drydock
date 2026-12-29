# images

The Dockerfiles for the container images that drydock builds, other than the mock. The mock image is
built from the root [`Dockerfile`](../Dockerfile), as [`cmd/README.md`](../cmd/README.md#mock-llm)
describes. Each base image is pinned by digest.

| Image folder | Built by | Based on |
|---|---|---|
| [`claude-subscription`](#claude-subscription) | `make subscription-image` | kagent's Claude harness image |
| [`claude-review`](#claude-review) | `hack/local-review-kind.py` | kagent's Claude harness image |
| [`build-agent`](#build-agent) | `make build-image` | kagent's Claude harness image |
| [`orchestration-filter`](#orchestration-filter) | `make orchestration` and CI | `gcr.io/distroless/static` |
| [`snapshot-store`](#snapshot-store) | `make orchestration` and CI | kagent's `golang-adk` image |

## Images on another cluster

Three chart keys take an image.

| Chart key | Image |
|---|---|
| `mock.image` | the mock, `mock-llm` |
| `orchestration.filterImage` | [`orchestration-filter`](#orchestration-filter) |
| `orchestration.snapshotImage` | [`snapshot-store`](#snapshot-store) |

With `DRYDOCK_PLATFORM=existing` or `disposable`, `make profile` refuses an image that the release would
run unless a digest pins it. A tag can move to another image. A digest cannot. Set the keys you use in a
[deployment file](../docs/deployment.md):

```yaml
mock:
  image: <registry>/mock-llm@sha256:<digest>
orchestration:
  filterImage: <registry>/orchestration-filter@sha256:<digest>
  snapshotImage: <registry>/drydock-snapshot-store@sha256:<digest>
```

Replace each `<registry>` and `<digest>`. Use the digest of an image that you pushed, or one from a
[signed release](#signed-releases). On kind, leave these keys out.

## Signed releases

The repository owner runs **release images** from the Actions tab on reviewed `main` after CI passes
for that commit. Each job builds and pushes one image for `linux/amd64` and `linux/arm64` under its
`sha-<commit>` tag, then signs and verifies the digest returned by the build.

- `ghcr.io/hmetcalfew/drydock/mock-llm`
- `ghcr.io/hmetcalfew/drydock/orchestration-filter`
- `ghcr.io/hmetcalfew/drydock/snapshot-store`

The workflow uses its GitHub token to publish. New GHCR packages start private. For existing
packages, grant this repository write access in the package's Actions settings. Give consumers
read access or make the packages public for anonymous pulls. Cosign uses the workflow's GitHub
OIDC identity for keyless signing and records signing information in Sigstore's public
transparency log, even when the package is private.
[GHCR package access](https://docs.github.com/en/packages/working-with-a-github-packages-registry/working-with-the-container-registry),
[Sigstore transparency log](https://docs.sigstore.dev/logging/overview/).

A failed job may leave an unsigned upload. After all three jobs succeed, share the
`repository@sha256:<digest>` references from their summaries. A tag can move after publication.

For a private package, sign in to `ghcr.io` with read access first. With Cosign 3 installed, set
`image` to the full digest reference from the run summary. The pull runs only after verification
of that same reference succeeds.

```sh
image='ghcr.io/hmetcalfew/drydock/mock-llm@sha256:<digest-from-run-summary>'
cosign verify \
  --certificate-identity 'https://github.com/HMetcalfeW/drydock/.github/workflows/release-images.yml@refs/heads/main' \
  --certificate-oidc-issuer 'https://token.actions.githubusercontent.com' \
  "$image" &&
  docker pull "$image"
```

## claude-subscription

The image for opt-in Claude subscription mode. It adds a wrapper at `/usr/local/sbin/claude`, which runs
before the real binary in `/usr/local/bin`. When `CLAUDE_CODE_OAUTH_TOKEN` is set, the wrapper drops the
`ANTHROPIC_API_KEY` placeholder so that Claude Code sends the OAuth token.

- **Built by.** `make subscription-image` runs `hack/subscription-image.sh`. It builds the image, pushes
  it to a local registry on the kind network and enables subscription mode in the chart.
- **Based on.** The Claude harness image that the pinned kagent release ships, referenced by digest.
- **Drift check.** `make drift` runs `hack/check-images.sh`. It fails when the `FROM` line differs from
  `harnessImages.claude` in the pinned kagent chart. It needs network access to ghcr.io.
- **Tests.** `go test ./images` runs the wrapper against a stub binary.
- **Docs.** [`docs/subscription.md`](../docs/subscription.md).

## claude-review

The image for the isolated reviewer harness that a live review uses in subscription mode. Its wrapper accepts only the argument
prefix that kagent's driver builds. It requires the `claude-opus-5-6` model and `CLAUDE_CODE_OAUTH_TOKEN`,
and it starts Claude Code with tools, settings and MCP servers turned off and with `--system-prompt-snapshot off`.
drydock has not checked that the Claude Code in the base image runs that model.

- **Built by.** `hack/local-review-kind.py --provider subscription` calls
  `hack/local_review_subscription.py`, which builds the image, tags it with a hash of its two files and
  pushes it to the local kind registry. No make target builds it.
- **Based on.** The same Claude harness image as `claude-subscription`.
- **Drift check.** None of its own. `make test` runs `hack/local_review_subscription_test.py`, which fails
  when this base differs from the one in `claude-subscription`. The `make drift` check on `claude-subscription`
  then covers both.
- **Docs.** [`docs/pr-review-local.md`](../docs/pr-review-local.md).

## build-agent

A sandbox image with what it takes to change and check Go code: the Go toolchain of `GO_VERSION`, `make`,
`curl`, `tar`, `unzip`, `openssl`, `coreutils`, `findutils` and `diffutils`, on a base that has `bash`, `git`
and `ripgrep`. It holds no credential, C compiler, Docker client or cluster tool, and runs as user 65532.
The image is built locally and is not published.

- **`drydock-patch`.** Run in a git work tree, it prints every change that git does not ignore on stdout
  as one patch against `HEAD`, framed with the base commit, the length in bytes and the sha256. It stages
  nothing. It works on a copy of the index, so what was staged before stays as it was, after a patch and
  after a refusal. It refuses a patch over 24 KiB, or over `DRYDOCK_MAX_PATCH_KIB` (4 to 512). Claude Code replaces
  a command's output of about 30 KB or more with a short preview, so a larger patch may not arrive whole.
- **Claude Code's tools.** `managed-settings.json` leaves six: `Bash`, `Edit`, `NotebookEdit`, `Read`, `TaskStop`
  and `Write`. It removes web search and web fetch, subagents, skills, scheduled jobs and the tools that wait
  for a person. This limits what the agent is offered, not what the sandbox can reach: a program in the shell
  can still send the inference gateway any request that the gateway admits.
- **Built by.** `make build-image` runs `hack/build-image.sh`. It builds the image for the Docker server's
  architecture, pushes it to the local registry on the kind network and prints its reference by digest.
  It refuses to build when `images/build-agent` holds a file that git does not track, ignored or not.
- **Based on.** The same Claude harness image as `claude-subscription`, with the toolchain copied from
  `golang`'s Alpine image, pinned by digest. `make lint` checks that its tag is `GO_VERSION`.
- **Drift check.** `make drift` runs `hack/check-images.sh`, which fails when the final `FROM` line differs
  from `harnessImages.claude` in the pinned kagent chart. It needs network access to ghcr.io.
- **Tests.** `go test ./images` runs `drydock-patch` against temporary repositories.

## orchestration-filter

The image for [`cmd/orchestration-filter`](../cmd/README.md#orchestration-filter). It is a multi-stage
build. A Go builder stage compiles the program for the target platform, and the final stage holds only
the binary, running as user 65532.

- **Built by.** `make orchestration` runs `hack/local-gateway.sh`, which builds it and loads it into kind.
  `hack/orchestration-kind.sh` builds it in CI. `hack/local-review-kind.py` builds it for a live review.
- **Based on.** `golang`, pinned by digest, for the build stage, and `gcr.io/distroless/static:nonroot`,
  pinned by digest, for the final stage. A comment in the Dockerfile asks you to keep the Go tag in step
  with `GO_VERSION` in `install/versions.env`, and `make lint` checks it.
- **Build context.** [`Dockerfile.dockerignore`](orchestration-filter/Dockerfile.dockerignore) limits the
  context to `go.mod`, `go.sum`, `cmd/orchestration-filter` and `internal/orchestration`.
- **Drift check.** None. The build scripts refuse to build from files that git does not track.
  [No secrets](../AGENTS.md#no-secrets) in AGENTS.md describes those checks.
- **Docs.** [`docs/orchestrator.md`](../docs/orchestrator.md).

## snapshot-store

The image for [`cmd/snapshot-store`](../cmd/README.md#snapshot-store). It is a multi-stage build. A Go
builder stage compiles the program for the target platform, and the final stage adds the binary to an
image that has git, running as user 65532. The chart runs it as the store for uploaded folders, Deployment
`drydock-snapshots`, when `orchestration.snapshotImage` is set.

- **Built by.** `make orchestration` runs `hack/local-gateway.sh`, which builds it and loads it into kind.
  `hack/orchestration-kind.sh` builds it in CI.
- **Based on.** `golang`, pinned by digest, for the build stage, and kagent's `golang-adk` image, pinned by
  digest, for the final stage. A comment in the Dockerfile says that it is the image the golden actor
  clones with, so that both ends run one git, and that its digest goes up with `KAGENT_VERSION` in
  `install/versions.env`. `make lint` checks neither that digest nor the Go tag of this Dockerfile.
- **Build context.** [`Dockerfile.dockerignore`](snapshot-store/Dockerfile.dockerignore) limits the context
  to `go.mod`, `go.sum`, `cmd/snapshot-store` and `internal/snapshotstore`, without their test files.
- **Drift check.** `make drift` runs `hack/check-images.sh`. It fails when the final `FROM` line differs from
  `harnessImages.kagent` in the pinned kagent chart. It needs network access to ghcr.io. The build scripts
  refuse to build from files that git does not track.
- **Docs.** [`docs/local-folders.md`](../docs/local-folders.md). For a cluster that is not kind, it also says
  how to build and push this image.
