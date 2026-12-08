# AGENTS.md

Rules for anyone, human or agent, changing this repo. Read `docs/architecture.md` first.

## Where the project is

M1 is built and on `main`: the kagent and Agent Substrate stack on kind, agentgateway, the mock,
controller authentication, the `anthropic` and `bedrock` profiles and the opt-in subscription mode. M2 (a Go CLI
`drydock`, `drydock.yaml`, a catalog of persona agents) is planned, not built; its approved design is
`docs/plans/m2-design.md`. Do not document or reference M2 features as if they exist. drydock's own
Kubernetes resources are a Helm chart, `charts/drydock`, installed as release `drydock` by
`make profile` (see "Helm chart" below).

## Workflow

- Work on a `feat/`, `fix/`, `docs/`, `test/` or `chore/` (dependency and tooling changes) branch,
  never directly on `main`.
- Conventional commits with a scope (`fix(security): ...`), first line under 72 characters, the body
  explaining why. Commits are GPG-signed and signed off: `git commit -S --signoff`.
- No AI attribution anywhere: no `Co-Authored-By` trailer, no "Generated with" line, in commits, PR
  bodies or files.
- Every change goes through a pull request. Both CI jobs, `check` and `e2e` on arm64, must be green
  before merge. Merge with a merge commit, not a squash, as PRs #1 to #3 were.
- Parallel work uses separate `git worktree`s, never a shared working tree.
- Plans live in `docs/plans/<slug>.md` and are the source of truth for their milestone.
- A behaviour change ships with tests, positive and negative.
- Checks that need a live credential (the `anthropic` profile, the `bedrock` profile and
  `drydock bedrock-live`, subscription mode) are manual and never run in CI. The `bedrock` profile reads a
  private values file outside the repository and is documented in [`docs/bedrock.md`](docs/bedrock.md);
  CI exercises it only against the mock, with synthetic values.

## Gates

Run these in order; CI runs them in the same order (job `check`, then job `e2e`). CI only sets up Go
and calls these `make` targets, and every tool they need is the pinned binary in `.bin/`, so a local
run and a CI run use the same tools.

```sh
make tools    # sha256-verified binaries into .bin/: kubectl, helm, kind, kagent, jq, gitleaks, terraform, tflint, golangci-lint, shellcheck, tofu, tflint-ruleset-aws (twelve tools)
make lint     # versions, `hack/tools.sh --check-binaries` (install/binaries.sha256 is complete and matches checksums.txt), go mod tidy, golangci-lint (also fails on unformatted Go: make fmt rewrites it), shellcheck, shfmt, actionlint, terraform, tflint, `hack/aws.sh lint` (`tofu fmt`, `validate` and tflint on `infra/aws/bedrock`), hack/lint-chart.sh (`helm lint --strict` and strict kubeconform against `install/crd-schemas` for the custom resources), gitleaks (working tree and commit history)
make test     # the mocked `tofu test` of `infra/aws/bedrock` (`hack/aws.sh test`), then go test -race, including the chart golden tests (need the pinned helm from make tools); fails under 85.0% total coverage
make build    # go build, plus linux/amd64 and linux/arm64 cross-compiles of the mock
make image    # docker build for amd64 and arm64
make drift    # install/kagent-export matches what the pinned CLI would install; install/crd-schemas matches the pinned CRDs (hack/crd-schemas.sh); images/claude-subscription is based on kagent's Claude harness image; `hack/tools.sh --verify-binaries` (install/binaries.sha256 matches the binaries inside the pinned archives of every platform) (needs network)
```

With a cluster (Docker running):

```sh
make up
make e2e
make down
```

The host needs only Go, Docker and make (plus `curl`, `tar` and `unzip`). `make lint` checks that
`make tools` has put its tools in `.bin/`, which the Makefile and every script put first on `PATH`.
The AWS module for Bedrock (`infra/aws/bedrock`, setup in [`docs/aws-bootstrap.md`](docs/aws-bootstrap.md))
has more verbs, never run by CI: `drydock aws-plan`, `aws-plan-destroy`, `aws-up` and `aws-down` (the `make aws-*`
targets run the same script). They need `AWS_PROFILE`. `aws-up` applies only the plan `aws-plan` saved, and
`aws-down` only the destroy plan `aws-plan-destroy` saved. Each asks for that plan's sha256, which the planning step
printed, on the terminal (`/dev/tty`) and compares it with the saved file's: consent is typed by a person, never read
from the environment (`DRYDOCK_AWS_APPLY` and `DRYDOCK_AWS_DESTROY` no longer exist), a pipe or a file, and with no
terminal the step refuses. State, tfvars and plans live in
`<your home directory>/.config/drydock` (the home of the password database; `XDG_CONFIG_HOME` is ignored, and the
directory and the files read from it must be yours, not links, not writable by others), never in the repo. They run OpenTofu under `env -i` with a fixed allow-list, in a copy of the module
made from the files git tracks at HEAD (a module with uncommitted, untracked or ignored files is
refused), so commit module changes before `drydock aws-plan`.

After a failed `make e2e`, `make diag` prints the cluster diagnostics that CI shows. `make ci-prep` frees runner disk for the e2e job and refuses to run unless `CI=true`.

`make orchestrator`, `make orchestrator-token` and `make orchestrator-config` (the Claude Code and Codex header helper is `drydock header`) set up a local Claude Code or Codex session against the cluster ([`docs/orchestrator.md`](docs/orchestrator.md)); CI never runs them.

## Controller authentication

The kagent controller runs in `trusted-proxy` mode (`install/values/kagent.yaml`), with
NetworkPolicies and the `drydock-orchestrator` ServiceAccount and Role rendered by the drydock chart
(`charts/drydock/templates/security/`, installed by `make profile`, part of `make up`).
`trusted-proxy` does not verify JWT signatures, so the boundary is NetworkPolicy plus RBAC on
`pods/portforward`. Rules for changes:

- Never revert the controller to `mode: insecure`, widen a NetworkPolicy, or add a route from the
  sandbox to the controller without a test in `test/e2e/security_test.go` that fails first.
- Scripts reach the controller only through `kubectl port-forward` with a token from
  `kubectl create token`, kept in a shell variable: no file, no argv, no log line (see `hack/task.sh`).
  The one exception is the orchestrator bridge: `hack/orchestrator.sh header` and `token` print a
  short-lived token on stdout by design, for a harness to consume directly. Never redirect it to a
  file or a log ([`docs/orchestrator.md`](docs/orchestrator.md)).
- The stock `kagent` CLI and `kagent dashboard` cannot authenticate; do not call them against the cluster.
- `make drift` covers the auth values: after editing `install/values/kagent.yaml` run
  `hack/drift.sh --update`.
- `helm uninstall drydock` deletes the controller's NetworkPolicy while kagent keeps running in
  `trusted-proxy` mode. Follow it at once with `make profile` or `make down`.

## Helm chart

`charts/drydock` holds drydock's own resources: the gateway, the three `AgentgatewayModel`s, the mock,
the ModelConfigs, the `sample` agent, the security objects and the opt-in subscription objects. Its
values are shaped like the planned `drydock.yaml` (`providers`, `models`, `agents`) and
`values.schema.json` is strict. Rules for changing it:

- Never add a Secret, a `lookup` or a `.Files` read, and never a value key that can hold a
  credential. A provider names a Secret that the caller creates out of band; the chart does not.
- Never add a toggle for the security templates (`templates/security/`). They render in every case.
  The schema rejects an unknown key, so a toggle needs a schema change that a reviewer will see.
- Keep the schema closed: `additionalProperties: false` on every object, and a negative test for each
  new rule.
- Goldens in `charts/testdata/golden` change only through `go test ./charts -update` (with the pinned
  helm on `PATH`, as `make test` does). Review the golden diff line by line as part of the change.
- Add no labels or annotations to templated objects; Helm records ownership at install.
- A change to a template or to values needs the golden diff, the schema tests and `make lint` green.
- A new rendered custom resource kind needs its JSON schema: add `group/Kind` to `KINDS` in
  `hack/crd-schemas.sh` and run `hack/crd-schemas.sh --update`. Without it `hack/lint-chart.sh` fails
  with "could not find schema".

An existing M1 cluster, installed before the chart, is not supported: recreate it with
`make down && make up`. In-place adoption (`--take-ownership`) is deliberately unsupported. Recreating
destroys the Secrets `kagent/claude-oauth-token` and `drydock-inference/anthropic-api-key`: re-create
the token with the silent command in step 3 of [`docs/subscription.md`](docs/subscription.md) and run
`make subscription-image` again, and run `drydock profile anthropic` with
`ANTHROPIC_API_KEY` in the keyring (`hack/secret.sh set ANTHROPIC_API_KEY`) to store the key again. The Bedrock
credentials in `drydock-inference/bedrock-credentials` go too: run `make bedrock-credentials` (or
`drydock profile bedrock`) with fresh AWS session credentials in the keyring.

## Versions

`install/versions.env` is the only place to bump a version. Five files restate some pins (`go.mod`,
`terraform/kind/versions.tf`, `infra/aws/bedrock/versions.tf` for `OPENTOFU_VERSION` and the AWS provider
(`AWS_PROVIDER_VERSION`, a constant in `hack/check-versions.sh`), `Dockerfile`, and
`install/kagent-config.yaml` for `install.substrate.version`); `hack/check-versions.sh` fails `make lint` when they disagree. It also
fails when an installed `.bin/terraform`, `tofu`, `tflint`, `golangci-lint` or `shellcheck` is not at its pin
(run `make tools`), or when `KUBERNETES_VERSION` is not the version in the `KIND_NODE_IMAGE` tag. To bump:

1. Edit `install/versions.env` (and the five restated files if the pin appears there).
2. If a downloaded tool changed, update `install/checksums.txt` and run
   `hack/tools.sh --verify-all`, then `hack/tools.sh --update-binaries` (it rewrites
   `install/binaries.sha256`, the tracked sha256 of every tool's binary on every platform; `make lint`
   fails when it is stale), then `make tools` to install the new version into `.bin/`.
3. If kagent or its config changed, run `hack/drift.sh --update`, review the diff of
   `install/kagent-export/`, then `make drift`.
4. If a CRD-bearing pin changed (`KAGENT_VERSION`, `AGENTGATEWAY_VERSION`, `GATEWAY_API_VERSION`), run
   `hack/crd-schemas.sh --update` and review the diff of `install/crd-schemas/`, then `make drift`. A
   Kubernetes bump moves `KUBERNETES_VERSION` and `KIND_NODE_IMAGE` together, and
   `KUBERNETES_JSON_SCHEMA_REF` to a `yannh/kubernetes-json-schema` commit that has the new
   `v$KUBERNETES_VERSION` directory; then `make lint`.
5. If the Terraform provider changed, run
   `terraform -chdir=terraform/kind providers lock -platform=darwin_arm64 -platform=linux_amd64 -platform=linux_arm64`.
   If `OPENTOFU_VERSION` or the AWS provider changed (also update `AWS_PROVIDER_VERSION` in
   `hack/check-versions.sh`), run
   `tofu -chdir=infra/aws/bedrock providers lock -platform=darwin_arm64 -platform=linux_amd64 -platform=linux_arm64`.
6. Run the gates. GitHub Actions in `.github/workflows/ci.yml` stay pinned by full commit SHA with a
   version comment.

## No secrets

Nothing secret enters the tree, the tests, the logs or the workflow. `make lint` runs gitleaks twice: `gitleaks dir` over the working tree and
`gitleaks git` over every commit in history, so a secret committed and later deleted still fails.
The history scan is skipped with a log line in a repo with no commits yet. CI checks out with
`fetch-depth: 0` in job `check` so the scan sees the whole history.
**The launcher.** The commands that handle a secret or a credential are run as `drydock VERB`, a launcher that
lives outside the repository (`hack/launcher.sh` is its tracked source; `hack/install-launcher.sh
<gpg-fingerprint>` installs it as `<home>/.config/drydock/bin/drydock`, mode 500, with your public key as
`head-signer.asc` and `launcher.conf` naming this checkout, and prints its sha256). The installer is the one
trust-on-first-use step: run it only from a HEAD you have reviewed, with your own fingerprint. The verbs are `up`,
`profile`, `task`, `aws-plan`, `aws-plan-destroy`, `aws-up`, `aws-down`, `bedrock-live`, `secret set|check|delete NAME`,
`header` and `forward`, and nothing else; each is one fixed command run from the repository root with absolute
tools (`/usr/bin/make up` with `MAKE=/usr/bin/make`, `hack/task.sh ARGS`). Before it runs anything from the
repository the launcher refuses, with no skip, unless (a) the key is pinned, (b) HEAD is signed by that key, (c) every
file HEAD tracks, in the whole tree, is byte for byte what HEAD has, executable bit included, read by git with no
configuration (no system or global file, no hooks, fsmonitor, attributes or replace objects, a scratch `HOME`, the git
directory and work tree named on the command line), (d) nothing untracked, ignored or not, is under `hack/`,
`profiles/`, `charts/`, `install/` or `images/`, and the Makefile is tracked, and (e) its own bytes equal
`hack/launcher.sh` at that HEAD (if not, review the change and run the installer again). It sources nothing from the
repository and uses only `/usr/bin/git`, gpg from fixed directories, `/usr/bin/make` and the system tools. The
in-repo scripts keep their own checks (below) for CI, where there is no pin, and they cannot check themselves: a
script that already runs is the code it verifies. Outside the launcher, `make` gets none of this: it reads
`install/versions.env` and the Makefile as they are on disk, and the `.bin`-first `PATH` applies. `lib.sh` reads
`install/versions.env` as data (an anchored `KEY=VALUE` per line), never as shell. Merge locally with `git merge -S`
and push: GitHub's own web-flow key must not be in the pin. A keychain prompt that appears when you did not just run
`drydock` is an attack: deny it.

Secret paths use only hash-verified tools and a clean environment. `.bin/` is ignored by git, so anything
can be put in it, and every script puts it first on `PATH`; the caller's environment can hold
`CDPATH`, `DEVELOPER_DIR`, `SDKROOT`, `BASH_ENV` or an exported function. So a script that hands a
secret or a credential to a tool (`profiles/secrets/k8s/put-secret.sh`, `put-aws-secret.sh`,
`hack/profile.sh`, `hack/task.sh`, `hack/orchestrator.sh`, `hack/bedrock-live.sh`,
`hack/subscription-image.sh` for helm, and `hack/aws.sh`) starts as `#!/bin/bash -p` (no `BASH_ENV`, no imported functions) and calls
`clean_env` from `hack/lib.sh` right after sourcing it. `clean_env` re-executes the script once under
`/usr/bin/env -i` with an explicit list: `PATH=/usr/bin:/bin:/usr/sbin:/sbin`, `LANG=C`, `LC_ALL=C`,
`TERM`, an absolute `TMPDIR`, and only the variables that script documents (a script's header names
them; a `!` in front of a name marks a secret). The re-executed process checks that nothing else is
exported, so a marker set by the caller cannot skip it. A project tool runs only through
`trusted_tool NAME`, which returns `.bin/NAME` only when its sha256 is the one in
`install/binaries.sha256`. A secret goes to a tool on stdin, never in its environment
(`withhold_from_children`, which `clean_env` calls for the `!` names as the first thing the re-executed
script does, before it starts any process, git included: a global git config with `trace2.envVars`
would write an exported secret to a file; the home directory is read from the password database with
bash's own `~` expansion, not with `id`). After that every child of the script runs with `HOME` set to a
fresh empty 0700 directory that is removed on exit, `XDG_*` and `CURL_HOME` unset, `GIT_CONFIG_GLOBAL=/dev/null`,
`GIT_CONFIG_NOSYSTEM=1` and `KUBERC=off`, so no file under the user's home (`~/.gitconfig`, `~/.curlrc`,
`~/.kube/kuberc`, `~/.docker/config.json`, `~/.jq`, `~/.config/...`) steers one. The user's own home
is a shell variable (`REAL_HOME`) read only for the inputs that need it: the private values file path and
Docker Desktop's socket. docker and kind are pointed at the daemon through `DOCKER_HOST`, taken from a fixed
list of sockets (`~/.docker/run/docker.sock`, `/var/run/docker.sock`) that must be owned by the user or
root (`use_docker_host`); a Docker context is not read. `curl` is always called with `-q` first.
`hack/aws.sh` is the one exception: tofu keeps the user's real `HOME` (the profile's config and SSO cache),
its other children get the scratch one, and its providers are checked against the tracked lock file
(a provider planted in an implied local mirror is rejected). The Makefile's `SHELL` is
`hack/make-shell.sh` by absolute path (it starts `/bin/bash -p`, so `BASH_ENV` and `SHELLOPTS` are not read),
not a `bash` that make looks up on the `.bin`-first `PATH`, and not `/bin/bash`, with which GNU make 3.81
runs simple recipe lines with its own `PATH` and the host's tools win over `.bin`. make's own environment
(`MAKEFLAGS`, `MAKEFILES`, `MAKEOVERRIDES`) is outside this guarantee: a caller who sets those controls make, and
the scripts clean what they receive only from their own start. Run `hack/profile.sh` directly
(`hack/profile.sh anthropic`) to keep make out of the path altogether. kubectl and helm reach the cluster through a kubeconfig the script writes
from the verified `kind get kubeconfig` into a private temp directory (`use_cluster_kubeconfig`), which
is refused when it names an `exec` or `auth-provider` plugin, a proxy, a credential file or any server
but `https://127.0.0.1:PORT`; `.kube/config` is never used on these paths. `profile.sh` and
`subscription-image.sh` refuse a `charts/drydock` that holds a file git does not track, ignored or not
(`check_chart_files`; tracked edits are allowed). `hack/aws.sh` runs tofu from the release archive
checked against the checksum tracked in git. `plan`, `up` and `down` run the committed module only;
`lint` and `test` run the working tree's module (so they gate uncommitted edits), with no credential
reachable (empty `HOME`, `/dev/null` AWS files). New code on such a path does the same, with a test
that a planted `.bin/<tool>`, a `CDPATH` and the like have no effect.

Every script that handles a secret also calls `require_committed_tree` first. Every file HEAD tracks under
`hack/`, `profiles/`, `charts/`, `install/`, `images/` and the `Makefile` must be byte for byte what HEAD has (hashed
without filters, compared with HEAD's own blob ids, with git reading no global, system, attributes, hook or
fsmonitor configuration and the work tree named on the command line), so a modified script, chart file or pin
is refused. If you pin a signing key (the public key, mode 600, at `<home>/.config/drydock/head-signer.asc`),
HEAD must be signed by a key in that file: gpg runs with a scratch `GNUPGHOME` that holds only those keys.
Do not put GitHub's web-flow key in that file: it signs every commit made in the web UI, for every GitHub
user. A pull request merged on GitHub therefore leaves a merge commit these scripts refuse once a pin exists;
with a pin, merge locally with `git merge -S` and push. With no pin these in-repo scripts do not check the
signature (CI and a first checkout have none); the launcher, which runs the same commands, refuses without one. `umask 077` and
`ulimit -c 0` apply to everything these scripts start. Private directories are made in `<TMPDIR>/dd.<uid>`
(a real directory of yours, never a link); stale `drydock-home.*` ones in it that are over an hour old (a SIGKILL
runs no trap) are removed at the next start, and `TMPDIR` itself is never scanned. The kubeconfig is still a
file in the private directory because kubectl and helm read it again by path. `hack/orchestrator.sh forward`
listens on a loopback port by design: what it serves needs the orchestrator's token. `hack/task.sh` also uses
a port-forward: the kagent controller wants its own bearer token, and the API server's service proxy drops the
`Authorization` header, so a `kubectl proxy --unix-socket` cannot carry it (`hack/bedrock-live.sh` needs no
token and does use a Unix socket).

What stays outside this: code that already runs as your user (it can edit `.git`, your keyring and your shell
startup files), a trusted root added to your keychain, and a SIGKILL between creating a private directory and the
next sweep.

The credentials are `ANTHROPIC_API_KEY`, used only by the `anthropic` profile, and the AWS session
variables below, used only by the `bedrock` profile. The Anthropic key:

- It is read from the OS keyring by `hack/profile.sh anthropic` (`read_secret` in `hack/lib.sh`, after the
  environment is cleaned), which exits 2 with the store command if there is no entry. Store it with
  `drydock secret set ANTHROPIC_API_KEY` (macOS: `security add-generic-password -s drydock -a NAME -T ""` on the
  login keychain file, with the value hex-encoded on the standard input of `security -i`, because security's own
  prompt cannot be combined with a keychain operand; Linux: `secret-tool store`, value on stdin); `check` and
  `delete` do the rest. On macOS the item is stored with an empty trusted-application list (`-T ""`) and every
  `security` call names `<home>/Library/Keychains/login.keychain-db`, which must be a regular file of yours that is
  not a link and not writable by the group or others (the search list and default keychain are preferences anything
  running as you can change): so every read of the key shows a keychain prompt, and you must click Allow, never
  Always Allow, which would trust `/usr/bin/security` and let any process of yours read it silently. A key exported in your
  shell is ignored, with a warning that names the variable. CI (`GITHUB_ACTIONS=true` on Linux) is the one place the
  environment is read; nothing a pre-start hook of your shell (`MAKEFLAGS`, `LD_PRELOAD`, `BASH_ENV`) can see holds a secret.
- `profiles/secrets/k8s/put-secret.sh` pipes it through stdin into the Secret `anthropic-api-key`
  with a server-side apply. It is never in a file, an argument or a log line.
- The agentgateway reads that Secret and sends the key to Anthropic.
- CI never has the key and never runs the anthropic profile; the live call is a manual check.

The `bedrock` profile ([`docs/bedrock.md`](docs/bedrock.md)) adds `AWS_ACCESS_KEY_ID`,
`AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN` (all required; `AWS_CREDENTIAL_EXPIRATION` is optional
and is not a credential), and `DRYDOCK_LIVE=bedrock` (a switch for the live check, not a secret):

- `hack/profile.sh bedrock` and `profiles/secrets/k8s/put-aws-secret.sh` read the three AWS values
  from the keyring (`drydock secret set AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`; deriving
  them from a named profile at run time is not built) and write the Secret `bedrock-credentials` with a server-side apply.
  The values are never in a file, an argument or a log line. The session token is required so a
  long-lived IAM key is refused.
- The agentgateway reads that Secret and signs requests to Bedrock. No sandbox holds an AWS credential.
- CI never has an AWS credential and never calls AWS. `drydock bedrock-live` is manual and sends two
  requests.
- **An AWS account ID, an ARN, a region choice or a Bedrock model ID of a real deployment never enters
  the tree**: not in a value file, a test, a doc, a golden or a comment. They live in the private
  values file (`$DRYDOCK_VALUES`, else `${XDG_CONFIG_HOME:-$HOME/.config}/drydock/values.yaml`), which
  must stay outside the repository; the profile script refuses a path inside it, or in any directory
  with a `.git` in it or above it (a bare dotfiles repository used through `--git-dir` and
  `--work-tree` leaves none and is a known miss). Fixtures and docs use
  synthetic values or the AWS documentation accounts only. `make lint` fails on an ARN that carries an
  account and on an account ID assigned to an `aws_account`-shaped key or written after "AWS account"
  in prose, on an `Account` key with a 12-digit value (JSON or YAML, as `aws sts get-caller-identity` prints it)
  and in an ECR registry host (classic or dual-stack), in the tree and in history. Known misses: a bare `account_id = ...`, a number with no
  AWS context, and an account split across lines or encoded; no pattern can tell those from other
  twelve-digit values.
  Do not commit the output of `drydock render`, `helm template` or `helm get values` for a bedrock
  release.

The opt-in subscription mode ([`docs/subscription.md`](docs/subscription.md)) adds one more credential
path: the user's own Claude Code token (`claude setup-token`). It lives only in the Secret
`kagent/claude-oauth-token`, which the user creates with the silent command in that document (read
from the terminal, piped through stdin; never a file, argument or log line). The sandbox sees only the
placeholder `kagent-credential-injected`; the Substrate egress gateway injects the token. No script,
test, manifest or workflow in this repo takes, stores or prints it.

`OLLAMA_API_KEY=not-a-secret` in `hack/install-kagent.sh` is a placeholder the kagent CLI demands, not
a credential.

## Conventions

- Model IDs are exactly `claude-opus-5-5`, `claude-sonnet-5-5` and `claude-haiku-5-5`, never with a
  date suffix.
- Every script sources `hack/lib.sh`; nothing reads or writes `~/.kube/config`.
- Shell: bash 3.2 compatible, `shellcheck` clean, `shfmt -i 2 -ci`. Makefile: GNU Make 3.81 compatible.
- Go: tests are table-driven with `t.Run`; `require` for preconditions, `assert` for claims.
- Do not commit generated state (`.bin`, `.cache`, `.kube`, `*.tfstate`).
