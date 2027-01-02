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
| [`snapshot-store`](#snapshot-store) | `make orchestration` and CI | `scratch`, with git from kagent's `golang-adk` image |

## Images on another cluster

Three chart keys take an image that another cluster pulls from a registry. Two more work on kind only:
`subscription.image` belongs to [subscription mode](#claude-subscription), which `make subscription-image` sets up,
and `build.image` to [build agents](#build-agent), whose image `make build-image` builds.

| Chart key | Image |
|---|---|
| `mock.image` | the mock, `mock-llm` |
| `orchestration.filterImage` | [`orchestration-filter`](#orchestration-filter) |
| `orchestration.snapshotImage` | [`snapshot-store`](#snapshot-store) |

With `DRYDOCK_PLATFORM=existing` or `disposable`, `make profile` refuses an image that the release would
run unless a digest pins it. A tag can move to another image. A digest cannot. Only `make profile` checks
this: the chart itself accepts a tag for the filter and the snapshot store, and the kind default for the mock, so
a `helm upgrade` that you run yourself, or a GitOps tool, installs those too. Set the keys you use in a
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
for that commit. Each job builds one image for `linux/amd64` and `linux/arm64`, with an SBOM and build
provenance, into a registry on the runner's loopback address and scans it there. Only a build that
passes the scan is copied to GHCR. It is signed and verified there before its `sha-<commit>` tag is
written. Never run it from another branch: the checks that refuse one are in the workflow file, so a changed copy
on that branch can drop them.

- `ghcr.io/hmetcalfew/drydock/mock-llm`
- `ghcr.io/hmetcalfew/drydock/orchestration-filter`
- `ghcr.io/hmetcalfew/drydock/snapshot-store`

**The scan.** `hack/image-scan.sh` runs the pinned Grype on both platforms. A Critical or High finding
fails the release, whether or not a fix exists. Medium and lower findings do not fail it, nor do those whose
severity Grype gives as Unknown. A report with any other severity, or with a vulnerability id that is empty or
holds a space or a character that is not printable ASCII, cannot be read, so that scan counts as not completed
and fails. A finding can be accepted for one image in
[`install/accepted-vulnerabilities.json`](../install/accepted-vulnerabilities.json), with a reason and
an expiry date at most 90 days ahead. The same file accepts a Critical finding of an upstream image of the
platform (`make scan-platform`), under that image's repository. An expired entry, of either kind, fails every scan
until a pull request removes or renews it.

**Tags.** A build that passed the scan is first copied to GHCR under `scanned-<digest>`, the 64 hex
characters of its digest. Such a tag says only that the image passed the scan, not that it was signed or
released: do not deploy from it. Then the job asks about `sha-<commit>`. When that tag is absent, the job
signs the digest, verifies the signature and writes the tag last, so a failure at signing leaves only the
`scanned-…` tag, and a rerun works. When the tag exists, the job signs nothing and writes nothing more.
It passes only if the image that the tag names verifies as signed by this workflow for this commit. If it
does not, look at that package version, delete it and run the workflow again. When the registry does not
say whether the tag exists, the job stops. GHCR has no immutable tags: someone with write access to a
package can still move a tag outside the workflow, so deploy by `repository@sha256:<digest>`, never by
tag.

**First release.** The copy under `scanned-…` creates the package, so that the registry can then say
whether it has the release tag. The workflow publishes with its GitHub token, so a new package takes this
repository's visibility, which is public. The nightly scan reads GHCR without a login, so check that a new
package is public. For a package that something else created, grant this repository write access in the
package's Actions settings.
[Packages and GitHub Actions](https://docs.github.com/en/packages/managing-github-packages-using-github-actions-workflows/publishing-and-installing-a-package-with-github-actions).

**After a release.** A failed job, and a run that finds `sha-<commit>` already there, may leave a
`scanned-…` tag behind. After all three jobs succeed, share the `repository@sha256:<digest>` references
from their summaries, and add the three to
[`install/published-images.txt`](../install/published-images.txt) in a pull request, so that the nightly
scan covers them. Older images stay listed while people may still run them. Take one off when it has a
Critical or High finding that the new release fixes, and note it under "Taken off" in that file with the
image to move to.

**Verify an image.** Cosign signs with the workflow's GitHub OIDC identity, without a key, and records
signing information in Sigstore's public
[transparency log](https://docs.sigstore.dev/logging/overview/), even when the package is private. For a
private package, sign in to `ghcr.io` with read access first. With Cosign 3 installed, set `image` to
the full digest reference from the run summary. The pull runs only after verification of that same
reference succeeds.

```sh
image='ghcr.io/hmetcalfew/drydock/mock-llm@sha256:<digest-from-run-summary>'
cosign verify \
  --certificate-identity 'https://github.com/HMetcalfeW/drydock/.github/workflows/release-images.yml@refs/heads/main' \
  --certificate-oidc-issuer 'https://token.actions.githubusercontent.com' \
  "$image" &&
  docker pull "$image"
```

The identity names the workflow file and the branch it ran from. Someone who can push a branch here could run a
changed copy of the workflow from it, or publish a package without it, but no such image passes this check. Deploy
only an image that does.

To require that the image was signed by a run for one commit as well, add
`--certificate-github-workflow-sha <full commit SHA>` to the `cosign verify` command.

**Read its SBOM and provenance.** Both are attestations inside the image index, so the signature over
the index digest covers them. With Docker Buildx, for the same `image`:

```sh
docker buildx imagetools inspect "$image" --format '{{ json .SBOM }}'
docker buildx imagetools inspect "$image" --format '{{ json .Provenance }}'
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
  after a refusal. The patch holds what `git add` would store, so a line-ending rule in `.gitattributes`, or a
  clean filter set in the sandbox's git configuration, has been applied. It refuses a patch over 24 KiB, or
  over `DRYDOCK_MAX_PATCH_KIB` (4 to 512). Claude Code replaces a command's output of about 30 KB or more with
  a short preview, so a larger patch may not arrive whole.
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
builder stage compiles the program for the target platform, and the final stage is built from `scratch`. The
chart runs it as the store for uploaded folders, Deployment `drydock-snapshots`, when
`orchestration.snapshotImage` is set.

- **What is in it.** The store, `git`, the libraries that git needs (the musl loader, `libpcre2` and `libz`),
  `/etc/os-release` and a package record, `/lib/apk/db/installed`. There is no shell, no package manager and
  no other program. It runs as user 65532.
- **Why there is a package record.** A vulnerability scanner learns what is installed from that file. Without
  it, a scanner finds no git in the image and reports nothing for it, even when that git has a known flaw. The
  record holds the entries of four packages: `git`, `musl`, `pcre2` and `zlib`.
- **Built by.** `make orchestration` runs `hack/local-gateway.sh`, which builds it and loads it into kind.
  `hack/orchestration-kind.sh` builds it in CI.
- **Based on.** `golang`, pinned by digest, for the build stage and the stage that collects the files. git and
  its libraries come from kagent's `golang-adk` image, pinned by digest, in the stage named `kagent`, which
  runs nothing. It is the image the golden actor clones with, so both ends run one git. Its digest goes up with
  `KAGENT_VERSION` in `install/versions.env`.
- **Build context.** [`Dockerfile.dockerignore`](snapshot-store/Dockerfile.dockerignore) limits the context
  to `go.mod`, `go.sum`, `cmd/snapshot-store` and `internal/snapshotstore`, without their test files.
- **Image check.** `make image` runs `hack/check-snapshot-image.sh`. For `linux/amd64` and `linux/arm64` it
  fails unless the image holds exactly the files listed in the script, the record names the four packages,
  `os-release` says `alpine` and the programs and libraries are built for that platform, with modes that let
  user 65532 run the programs. git, the loader, the libraries and `os-release` must be byte for byte those of
  the image that the `kagent` stage names, and the record must be that image's entries for the four packages.
  On the Docker server's platform it also checks the user, starts the store with no configuration, which must
  exit naming the missing setting, and runs the git commands that the store uses, with no network, a read-only
  root and no capabilities.
- **Vulnerability scan.** The nightly runs `make scan-built` on the image that `main` builds, and
  `make scan-published` on the released one.
- **Drift check.** `make drift` runs `hack/check-images.sh`. It fails when the `kagent` stage differs from
  `harnessImages.kagent` in the pinned kagent chart or when the final stage is not `FROM scratch`. It needs
  network access to ghcr.io. `make lint` (`hack/check-versions.sh`) checks the Go tag. The build scripts refuse
  to build from files that git does not track.
- **Looking inside.** `kubectl exec` has no shell to start here. Add a debug container that has one. The Pod
  shares its process namespace and the debug container runs as the store's user, so it can read the store's
  files under `/proc`. Those files include users' source.

  ```sh
  pod="$(kubectl -n kagent get pod -l app.kubernetes.io/name=drydock-snapshots -o name)"
  kubectl -n kagent debug -it "$pod" --image=busybox:1.37 --profile=restricted -- sh
  # in the debug container
  ls "/proc/$(pidof snapshot-store)/root/var/lib/drydock-snapshots"
  ```

- **Docs.** [`docs/local-folders.md`](../docs/local-folders.md). For a cluster that is not kind, it also says
  how to build and push this image.
