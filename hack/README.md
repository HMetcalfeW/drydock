# hack

This directory holds the Bash, Python and Go helpers behind the `make` targets, and a few commands you run directly.

Most people should run the `make` target, not the script. Run `make help` to list the targets. The tables below name the target for each script and say who runs it.

## Commands you run

| File | What it does | Run by |
|---|---|---|
| `profile.sh` | Installs the drydock chart with an inference profile: `mock`, `anthropic`, `bedrock`, `openrouter`, or a pair such as `anthropic,openrouter`. The profile is provider wiring only, and your choices (models, hosts, reasoning levels, agents) come from the deployment files of `DRYDOCK_VALUES`; a selection that names `openrouter` exits 2 without one. The release holds exactly what the run declares (the chart defaults, the profile files and those files), carrying only `orchestration` and `subscription` over from the last apply. See [deployment.md](../docs/deployment.md). | `make profile INFERENCE_PROFILE=<selection>` |
| `secret.sh` | Stores, checks or deletes `ANTHROPIC_API_KEY` and `OPENROUTER_API_KEY` in the OS keyring. | You, as `hack/secret.sh set ANTHROPIC_API_KEY` |
| `task.sh` | Sends one task to an agent through the orchestration gateway and prints the reply. | `make task TASK="..."` |
| `orchestrator.sh` | Forwards the local orchestration gateway and prints the Claude Code and Codex registration. Its `header` command mints the bearer header both clients run. See [orchestrator.md](../docs/orchestrator.md). | `make orchestrator`, `make orchestrator-config` |
| `pr-review.sh` | Runs the PR review client against the orchestration gateway. See [pr-review.md](../docs/pr-review.md). | You, as `hack/pr-review.sh submit` |
| `aws.sh` | Plans, applies and destroys the Bedrock module in `infra/aws/bedrock` or, after the word `eks`, the EKS module in `infra/aws/eks`, with OpenTofu. `eks output trust` and `eks output caller_trust` print those outputs of the EKS state. Its `lint` and `test` commands cover both modules and need no credentials. See [aws-bootstrap.md](../docs/aws-bootstrap.md). | `make aws-plan`, `make aws-up`, `make aws-plan-destroy`, `make aws-down`, and the same four with `eks-`. `make lint` calls `lint`; `make test` and `make test-unit` call `test`. |
| `eks-scan.sh` | Says whether anything of a destroyed EKS cluster is left in the AWS account, so that nothing goes on being billed. It only reads, in every enabled region and in IAM, with the sign-in of `AWS_PROFILE` and the private `eks.tfvars`. Exits 0 only when every call answered and nothing is left, 1 when something is left or a call failed, and 2 when it refuses. | `make eks-scan`, or `hack/eks-scan.sh` for its own exit status |
| `eks-setup.sh` | Applies the default StorageClass of `install/eks/` to an `existing` or `disposable` cluster. It applies only the committed file, and applies nothing while another class is the default. See [eks.md](../docs/eks.md). | `make eks-setup` |
| `bedrock-live.sh` | Sends two small billed requests to Bedrock through the gateway. Needs `DRYDOCK_LIVE=bedrock`. See [bedrock.md](../docs/bedrock.md). | `make bedrock-live` |
| `subscription-image.sh` | Builds the Claude subscription image, publishes it to a local registry and enables subscription mode in the chart. See [subscription.md](../docs/subscription.md). | `make subscription-image` |
| `build-image.sh` | Builds the build agent's sandbox image, pushes it to a local registry and prints its reference by digest. It refuses a file in `images/build-agent` that git does not track, ignored or not. kind only; it makes no cluster call and reads no secret. See [images](../images/README.md#build-agent). | `make build-image` |
| `diag.sh` | Prints cluster diagnostics after a failed run. Reads no Secrets and never fails. | `make diag`, and CI after a failed e2e job |
| `cluster-check.sh` | Runs a read-only cluster preflight check: `/readyz`, Kubernetes version, Linux node readiness and architecture, required core API groups and namespace status, and, where there is a snapshot store, whether CoreDNS has the store's DNS line. It also reports the default StorageClass, the network policy setting, the nodes labelled for worker pods and, off kind, a Kubernetes version below `KUBERNETES_PATCHED_VERSION`, which never change the exit status. | `make cluster-check` |
| `verify-mock-models.sh` | Verifies that the target cluster routes only to `mock-llm`, carries no paid provider Secrets, disables subscription mode and reports ready gateways and routes. | `make verify-mock-models` |

## Cluster setup

These scripts are the steps of `make up`, together with `profile.sh` above.

| File | What it does | Run by |
|---|---|---|
| `host-kubeconfig.sh` | Records a fingerprint of `~/.kube/config` before `make up` and checks that it is unchanged afterward. `make down` removes the record. | `make up`, `make down` |
| `tools.sh` | Downloads the pinned tools into `.bin/` and verifies each one against `install/checksums.txt`. In a linked worktree an install copies a download that the main checkout already holds in `.cache/` instead, and uses the copy only when it has that digest. A tool already in `.bin/` is kept when its sha256 is the one tracked in `install/binaries.sha256`. A version bump changes `install/versions.env`, `install/checksums.txt` and then `install/binaries.sha256` (`hack/tools.sh --verify-all`, then `--update-binaries`) before `make tools` installs the new version. `make tools` stops when `install/checksums.txt` names an asset digest the tracked line was not made from. Its flags check and update `install/binaries.sha256`. | `make tools`. `make lint` and `make drift` call it with `--check-binaries` and `--verify-binaries`. |
| `install-metrics-server.sh` | Installs metrics-server into `kube-system` from the pinned, sha256-verified upstream manifest, so `kubectl top` and the resource-metrics API work on kind. | `make metrics-server` |
| `install-kagent.sh` | Applies the `kagent` Namespace and the controller's deny-all base NetworkPolicy, then installs kagent and Agent Substrate with the pinned CLI and `install/kagent-config.yaml`. Between the two, on a cluster that already runs the stack, it deletes Substrate's Job `ate-system/rustfs-bucket-init` when the chart gives it another image, because a Job's template cannot be changed. | `make install` |
| `install-gateway.sh` | Installs the Gateway API CRDs and the agentgateway control plane. | `make gateway` |
| `local-gateway.sh` | Installs the private orchestration gateway on kind: the filter and snapshot store images, the store's DNS line in CoreDNS, the gateway's TLS Secret and the chart's orchestration values (`allowedAgents` is seeded once with the e2e suite's two Agents, and a list the release already holds is left alone). | `make orchestration` |

## Lint, version and drift checks

| File | What it does | Run by |
|---|---|---|
| `check-versions.sh` | Fails when a file that restates a pin from `install/versions.env` disagrees with it. | `make lint` |
| `golangci-lint.sh` | Builds and caches `.bin/custom-gcl` from `.custom-gcl.yml` with the pinned `.bin/golangci-lint`, rebuilding when `.custom-gcl.yml`, `.bin/golangci-lint` or the Go toolchain changes, then execs it. | `make lint`, `make lint-go` |
| `check-latest-pins.sh` | Fails when one of the ten pins that it lists (the platform's, and those of Helm, kind, OpenTofu, Grype and kubectl) is behind the latest stable `vX.Y.Z` tag of its upstream repository, read with `git ls-remote` and no credential. `KUBECTL_VERSION` is compared within its own minor. Exits 0 when every pin is current, 1 when a pin is behind, 2 when one could not be checked and 3 when the script could not start. Git gets only `PATH` of the caller's environment. | `make check-latest-pins`, in the `static` job of the scheduled nightly only (never a pull request, a push or a manual run); run it by hand any time |
| `image-scan.sh` | Scans images pinned by digest with the pinned Grype, for amd64 and arm64. For an image of drydock's on `localhost:5000` or `ghcr.io` it fails on a Critical or High finding, with a fix or without one, that `install/accepted-vulnerabilities.json` does not accept for that image by name. An acceptance holds through its `expires` date, at most 90 days ahead, and an expired one fails every scan. `--published` scans the images of `install/published-images.txt`, and a list with no image fails. `--built` builds the snapshot store image of the checkout for both platforms, saves each to a file and scans it with the acceptances of `snapshot-store`, so it needs Docker; Grype reads no image from a registry, but a cold build pulls the base images. It runs `check-snapshot-image.sh` first and scans nothing when that fails, because Grype finds no Alpine package in an image with no package record, so a flaw in git would go unreported. `--platform` scans the upstream images: the image lines of `install/oci-digests.txt`, the agentgateway, metrics-server, registry and PostgreSQL pins of `install/versions.env`, and the images that the `kagent`, `substrate`, `substrate-atelet` and `substrate-podcert` charts pin by digest (today kagent's claude-harness, codex-harness and golang-adk and Substrate's agentgateway build, RustFS and the AWS CLI). The pinned `helm` renders each chart by its recorded digest with `install/kagent-export/values/<chart>.yaml`; an `image`, `workerImage` or `guestImage` line without a digest must be a kagent or Substrate image of the record at its tag, and an empty `workerImage` or `guestImage` is skipped. Any other line without a digest that holds `ghcr.io/kagent-dev/` must be `key: reference` with such an image, whatever the key. The images that only build or create something (the kind node, BuildKit, the SBOM scanner, the Go builder) are left out. It counts the Critical and High findings for each image and platform in a table, also appended to `GITHUB_STEP_SUMMARY`. Then it names each Critical finding that `install/accepted-vulnerabilities.json` does not accept for its image, and fails for it; a High finding fails nothing. There `image` is the repository with its registry and without a tag or digest (`docker.io/library/postgres`). Exits 0 when the scan passed; 1 for a scan that did not complete, less than 8 GB free or an unverified tool, with `--built` also for a failed image check, a failed build or a file in the store's sources that git does not track, with `--platform` also for a chart that cannot be rendered or a summary that cannot be written, and for an unaccepted finding (with `--platform` a Critical one), an expired acceptance or an empty published list; 2 for a usage error or a reference or file that breaks the rules (with `--platform`, a malformed or empty list, a missing values file or record of a chart, a line with `@sha256:` that is not `key: repository[:tag]@sha256:<64 hex>`, a tagged image that the record does not hold, a chart that renders no image, or a `kagent` or `substrate` chart that pins none by digest). Needs network. | `make scan-published`, `make scan-built` and `make scan-platform`, in the `image-scan` job of the scheduled nightly only (and release-images.yml scans each build); `hack/image-scan.sh IMAGE REF` by hand |
| `lint-chart.sh` | Runs `helm lint --strict` and strict kubeconform on the chart for its defaults, each profile (the `openrouter` profile with `examples/openrouter-deployment.yaml`, since it does not render alone), a self-hosted provider (over the `mock` profile) and subscription mode. | `make lint` |
| `drift.sh` | Fails when `install/kagent-export/` differs from what the pinned kagent CLI would install, or when the agentgateway image digests in `install/versions.env` are not what `cr.agentgateway.dev` serves for the pinned version (needs network). `--update` rewrites the export. | `make drift` |
| `crd-schemas.sh` | Fails when `install/crd-schemas/` differs from the schemas generated from the pinned CRDs, or `install/core-schemas/` from those of the pinned schema commit. `--update` rewrites both. | `make drift` |
| `crdschemas/main.go` | The Go program that turns CRDs into the JSON schemas kubeconform reads, and strips the core ones (`-core`). | `crd-schemas.sh` |
| `check-images.sh` | Fails unless the base images of `images/claude-subscription` and `images/build-agent` are the Claude harness image that the pinned kagent ships, the stage named `kagent` of `images/snapshot-store` is its `golang-adk` image and that Dockerfile ends in `FROM scratch`. | `make drift` |
| `check-snapshot-image.sh` | Builds the snapshot store image for amd64 and arm64 and fails unless each holds exactly the files listed in the script, a package record that names git, musl, pcre2 and zlib, and an `os-release` that says alpine, with programs and libraries that are ELF files of that platform's machine and programs that the image's user can execute. git, the loader, the libraries and `os-release` must be byte for byte those of the image that the Dockerfile's `kagent` stage names, and the package record must be that image's entries for the four packages. On the Docker server's platform it also checks the user, starts the store with no configuration, which must exit naming the missing setting, and runs git's commands that the store uses, with no network, a read-only root and no capabilities. It refuses a file in the store's sources that git does not track. It makes no cluster call and reads no secret, and it removes the tag and the containers it makes. | `make image` and `image-scan.sh --built` |

## CI only

| File | What it does | Run by |
|---|---|---|
| `ci-prep.sh` | Frees disk on the GitHub Actions runner when `/` has less than 40 GB free and lets gVisor create user namespaces. Refuses to run unless `CI=true`. | `make ci-prep` |
| `orchestration-kind.sh` | `up SHARD` runs `make up` with the mock profile on a cluster the job owns, and only shard `main`, which runs `TestMetricsServer`, installs metrics-server: every other shard passes `DRYDOCK_UP_METRICS_SERVER=skip`. Meanwhile it builds the mock, filter and snapshot store images and compiles the two test binaries to fill the caches; a failure there is logged and fails nothing, and what still runs five minutes after `make up` is stopped. `test main` installs the gateway fixture, runs the gateway acceptance tests, then runs `make e2e` without the other shards' tests. `test SHARD` (`sweep`, `cluster`, `profiles`, `failures`, `runs`, `tasks`, `build`, `limits` or `pool`) installs the same fixture, runs the tests the script lists for that shard and requires each to pass; `cluster` then runs the uninstall test, which removes the chart, and `build`, `limits` and `pool` first build the build agent's image with `build-image.sh`. | The ten shards of the `e2e` job, as `hack/orchestration-kind.sh up SHARD` and `test SHARD` |

## Shared code

| File | What it does | Run by |
|---|---|---|
| `lib.sh` | Puts `.bin/` first on `PATH`, reads `install/versions.env` as data, and defines `clean_env`, `trusted_tool`, `read_secret`, `log` and `die`. | Sourced by the other shell scripts here, except `gateway-client.sh` and `make-shell.sh` |
| `existing-admin.sh` | Writes the private admin kubeconfig for `existing` and `disposable` targets: from the four mTLS fields of a kubeconfig you supply, or, for a trust file with an `eks` object, with the one `exec` entry that runs the system `aws`. It checks the EKS identity and the disposable cluster marker. | Sourced by `lib.sh` from `use_cluster_kubeconfig` and `try_cluster_kubeconfig` |
| `lib-mock-guard.sh` | Holds the shared read-only mock-safety check that ensures active models (judged by provider, never by name) and gateways route only to `mock-llm` with no paid provider Secrets. | Sourced by `verify-mock-models.sh` and `orchestration-kind.sh` |
| `gateway-client.sh` | Holds what the gateway clients share, including minting a short-lived token for `kagent/drydock-orchestrator`. | Sourced by `task.sh`, `orchestrator.sh`, `pr-review.sh`, `local-gateway.sh` and `orchestration-kind.sh` |
| `make-shell.sh` | The shell `make` runs every recipe with. It removes `ANTHROPIC_API_KEY`, `OPENROUTER_API_KEY` and the AWS credential variables from a recipe's environment, except for `make profile` and `make bedrock-credentials`. It also removes `DRYDOCK_GATEWAY_TOKEN` and `DRYDOCK_GATEWAY_OTHER_TOKEN` from every recipe, those two targets included. | `SHELL` in the `Makefile` |
| `test-slots.py` | Runs a command while holding one of four slots, so at most four full test runs go at once across worktrees. `DRYDOCK_TEST_SLOTS` changes the number. CI takes no slot. | `make test`, `make test-unit`, `make test-hack` |

## Local review

| File | What it does | Run by |
|---|---|---|
| `local-review-kind.py` | Runs one native PR review on your local kind cluster through a temporary private gateway. See [pr-review-local.md](../docs/pr-review-local.md). | You, as `hack/local-review-kind.py` |
| `local_review_subscription.py` | Builds the reviewer image and returns the `Harness` and `ModelConfig` for `--provider subscription`. | `local-review-kind.py` |

## Scripts that handle a secret

Scripts that handle a secret or a credential follow the rules in [AGENTS.md, "No secrets"](../AGENTS.md#no-secrets). The header comment of such a script lists the environment variables it keeps, and so does the first argument of its `clean_env` call, so the header is part of the contract: change the two together.

## Tests

The Go tests for the scripts are the `*_test.go` files in this directory, in package `hack_test`. Most tests copy the scripts they need into a temporary tree with stub tools, so they never touch `.bin/`, `.cache/` or `.kube/`. `crdschemas/main_test.go` tests the Go program. The Python tests are `local_review_kind_test.py` and `local_review_subscription_test.py`.

Run the tests for the script you changed. CI runs the full suite on every pull request.

```sh
go test ./hack -run 'TestTaskSh'
go test ./hack/crdschemas
/usr/bin/python3 -I -B -m unittest discover -s hack -p 'local_review*_test.py'
```

`readme_test.go` fails when a file that git tracks in `hack/` or `hack/crdschemas/` has no row in this README. The first cell of the row is the file name in backticks, as in the tables above, and a mention in a sentence does not count. `git add` a new file first, because the test lists tracked files, then add its row to the table that fits it.

[AGENTS.md, "Gates"](../AGENTS.md#gates) lists the CI targets and says when a new test calls `t.Parallel()`.
