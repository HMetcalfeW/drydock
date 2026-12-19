# hack

This directory holds the Bash, Python and Go helpers behind the `make` targets, and a few commands you run directly.

Most people should run the `make` target, not the script. Run `make help` to list the targets. The tables below name the target for each script and say who runs it.

## Commands you run

| File | What it does | Run by |
|---|---|---|
| `profile.sh` | Installs the drydock chart with an inference profile: `mock`, `anthropic`, `bedrock`, `openrouter`, or a pair such as `anthropic,openrouter`. | `make profile INFERENCE_PROFILE=<selection>` |
| `secret.sh` | Stores, checks or deletes `ANTHROPIC_API_KEY` and `OPENROUTER_API_KEY` in the OS keyring. | You, as `hack/secret.sh set ANTHROPIC_API_KEY` |
| `task.sh` | Sends one task to an agent through the orchestration gateway and prints the reply. | `make task TASK="..."` |
| `orchestrator.sh` | Forwards the local orchestration gateway and prints the Claude Code and Codex registration. Its `header` command mints the bearer header both clients run. See [orchestrator.md](../docs/orchestrator.md). | `make orchestrator`, `make orchestrator-config` |
| `pr-review.sh` | Runs the PR review client against the orchestration gateway. See [pr-review.md](../docs/pr-review.md). | You, as `hack/pr-review.sh submit` |
| `aws.sh` | Plans, applies and destroys the Bedrock module in `infra/aws/bedrock` with OpenTofu. Its `lint` and `test` commands need no credentials. See [aws-bootstrap.md](../docs/aws-bootstrap.md). | `make aws-plan`, `make aws-up`, `make aws-plan-destroy`, `make aws-down`. `make lint` and `make test` call `lint` and `test`. |
| `bedrock-live.sh` | Sends two small billed requests to Bedrock through the gateway. Needs `DRYDOCK_LIVE=bedrock`. See [bedrock.md](../docs/bedrock.md). | `make bedrock-live` |
| `subscription-image.sh` | Builds the Claude subscription image, publishes it to a local registry and enables subscription mode in the chart. See [subscription.md](../docs/subscription.md). | `make subscription-image` |
| `diag.sh` | Prints cluster diagnostics after a failed run. Reads no Secrets and never fails. | `make diag`, and CI after a failed e2e job |

## Cluster setup

These scripts are the steps of `make up`, together with `profile.sh` above.

| File | What it does | Run by |
|---|---|---|
| `host-kubeconfig.sh` | Records a fingerprint of `~/.kube/config` before `make up` and checks that it is unchanged afterward. `make down` removes the record. | `make up`, `make down` |
| `tools.sh` | Downloads the pinned tools into `.bin/` and verifies each one against `install/checksums.txt`. Its flags check and update `install/binaries.sha256`. | `make tools`. `make lint` and `make drift` call it with `--check-binaries` and `--verify-binaries`. |
| `install-kagent.sh` | Installs kagent and Agent Substrate with the pinned CLI and `install/kagent-config.yaml`. | `make install` |
| `install-gateway.sh` | Installs the Gateway API CRDs and the agentgateway control plane. | `make gateway` |
| `local-gateway.sh` | Installs the private orchestration gateway on kind: the filter image, its TLS Secret and the chart's orchestration values. | `make orchestration` |

## Lint, version and drift checks

| File | What it does | Run by |
|---|---|---|
| `check-versions.sh` | Fails when a file that restates a pin from `install/versions.env` disagrees with it. | `make lint` |
| `lint-chart.sh` | Runs `helm lint --strict` and strict kubeconform on the chart for its defaults, each profile and subscription mode. | `make lint` |
| `drift.sh` | Fails when `install/kagent-export/` differs from what the pinned kagent CLI would install. `--update` rewrites it. | `make drift` |
| `crd-schemas.sh` | Fails when `install/crd-schemas/` differs from the schemas generated from the pinned CRDs. `--update` rewrites it. | `make drift` |
| `crdschemas/main.go` | The Go program that turns CRDs into the JSON schemas kubeconform reads. | `crd-schemas.sh` |
| `check-images.sh` | Fails unless the base image of `images/claude-subscription` is the Claude harness image that the pinned kagent ships. | `make drift` |

## CI only

| File | What it does | Run by |
|---|---|---|
| `ci-prep.sh` | Frees disk on the GitHub Actions runner and lets gVisor create user namespaces. Refuses to run unless `CI=true`. | `make ci-prep` |
| `orchestration-kind.sh` | The `up` command runs `make up` with the mock profile on a cluster the job owns. The `test` command installs the gateway fixture, runs the gateway acceptance tests, then runs `make e2e`. | The `e2e` job, as `hack/orchestration-kind.sh up` and `test` |

## Shared code

| File | What it does | Run by |
|---|---|---|
| `lib.sh` | Puts `.bin/` first on `PATH`, reads `install/versions.env` as data, and defines `clean_env`, `trusted_tool`, `read_secret`, `log` and `die`. | Sourced by the other shell scripts here, except `gateway-client.sh` and `make-shell.sh` |
| `gateway-client.sh` | Holds what the gateway clients share, including minting a short-lived token for `kagent/drydock-orchestrator`. | Sourced by `task.sh`, `orchestrator.sh`, `pr-review.sh`, `local-gateway.sh` and `orchestration-kind.sh` |
| `make-shell.sh` | The shell `make` runs every recipe with. It removes secret variables from the recipe's environment, except for `make profile` and `make bedrock-credentials`. | `SHELL` in the `Makefile` |
| `test-slots.py` | Runs a command while holding one of four slots, so at most four full test runs go at once across worktrees. `DRYDOCK_TEST_SLOTS` changes the number. CI takes no slot. | `make test` |

## Local review

| File | What it does | Run by |
|---|---|---|
| `local-review-kind.py` | Runs one native PR review on your local kind cluster through a temporary private gateway. See [pr-review-local.md](../docs/pr-review-local.md). | You, as `hack/local-review-kind.py` |
| `local_review_subscription.py` | Builds the reviewer image and returns the `Harness` and `ModelConfig` for `--provider subscription`. | `local-review-kind.py` |

## Rules for scripts that handle a secret

A script that handles a secret or a credential follows these rules:

- It starts with `#!/bin/bash -p`, so Bash ignores `BASH_ENV` and imported functions.
- It calls `clean_env` right after sourcing `lib.sh`. `clean_env` runs the script again under `env -i` with an explicit list of variables.
- It runs a project tool only through `trusted_tool`, which returns `.bin/<tool>` when its sha256 matches `install/binaries.sha256`.
- It gives a secret to a tool on standard input, not in an argument or a file. The header of `orchestration-kind.sh` names the one exception.

The header comment of a script names the environment variables it keeps. The first argument of its `clean_env` call holds the same list, and a `!` before a name marks a secret. The header is part of the script's contract, so change it together with the call.

[AGENTS.md, "No secrets"](../AGENTS.md#no-secrets) has the threat model and the details.

## Tests

The Go tests for the scripts are the `*_test.go` files in this directory, in package `hack_test`. Most tests copy the scripts they need into a temporary tree with stub tools, so they never touch `.bin/`, `.cache/` or `.kube/`. `crdschemas/main_test.go` tests the Go program. The Python tests are `local_review_kind_test.py` and `local_review_subscription_test.py`.

Run the tests for the script you changed. CI runs the full suite on every pull request.

```sh
go test ./hack -run 'TestTaskSh'
go test ./hack/crdschemas
/usr/bin/python3 -I -B -m unittest discover -s hack -p 'local_review*_test.py'
```

`readme_test.go` fails when a file in `hack/` or `hack/crdschemas/` is missing from this README. Add each new script to the table that fits it.

[AGENTS.md, "Gates"](../AGENTS.md#gates) lists the CI targets and says when a new test calls `t.Parallel()`.
