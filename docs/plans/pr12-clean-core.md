# PR #12 cut back to a clean core

Status: plan, nothing built. Written 2026-12-08 by the architect on `fix/aws-guards` at `53813f0`
(diff under review: `git diff origin/main...HEAD`, `origin/main` at `8f2b4b8`). It records the owner's
decisions of 2026-12-08 and turns them into two work packages. Builders: read `AGENTS.md` first, then this
file. The work is folded into PR #12; no second pull request.

What the architect did not verify: no test, lint or cluster command was run for this plan. The claims
about `make e2e` on a workstation (D9) and about PR #14 come from reading the code. The `up` change (D7)
was tried in a scratch Makefile on GNU Make 3.81 only. Fable's earlier findings were available as the three
one-line summaries in the brief, not as text; sections D7 and D8 say how each was read.

## 1. Goal

PR #12 keeps the guards that are cheap and invisible to the user, and loses everything that needs a
second entry point, a signing ceremony or stored AWS keys. After the merge:

- `make` is the only interface. Nothing in the tree is named, installed as or documented as a `drydock`
  command (that name belongs to the M2 Go CLI).
- The scripts trust tracked code at the checked-out commit. They no longer compare the tree with HEAD or
  check a signature.
- The OS keyring holds one secret, `ANTHROPIC_API_KEY`. The `bedrock` profile refuses on a workstation
  with a message that names the follow-up; CI still runs it against the mock from the environment.
- Merges go through GitHub. The local `git merge -S` rule is gone.

## 2. Non-goals

- Bedrock credentials derived from the SSO login (`aws sts assume-role` into the invoke role). Separate
  follow-up pull request. Nothing here prepares for it beyond the refusal message.
- OpenBao, or any token issuer other than Kubernetes TokenRequest (`kubectl create token`). M2.
- The M2 `drydock` CLI, or any make target that stands in for it.
- Hash-verifying `.bin` tools on recipes that hold no secret (`cluster`, `install`, `gateway`, `lint`,
  `e2e`). See N2 in section 9.
- Any change to `hack/tools.sh`, `install/binaries.sha256`, `infra/aws/bedrock/` or the chart.
- New guards. Where a cut leaves a gap, the gap is written down as residue, not closed with new code.
  The two exceptions are D7 and D9, both a few lines.

## 3. Threat model (the text for AGENTS.md)

WP2 puts this, as written, at the top of the "No secrets" section of `AGENTS.md`, replacing the
paragraph that starts "**The launcher.**" and the paragraph that starts "Every script that handles a
secret also calls `require_committed_tree` first", and replacing the closing "What stays outside this"
paragraph. `docs/aws-bootstrap.md` ("Threat model of the wrapper") and the header of `hack/aws.sh` are
brought in line with it: both say today that tracked files are defended against.

> **Threat model.** A script that handles a secret or a credential defends against four things:
>
> - files in the repository that git does not track, ignored or not, including `.bin/` (the tools) and
>   `.kube/` (the kubeconfig);
> - the caller's environment variables;
> - your own configuration files that a child process would read: git, curl, kubectl, docker, AWS,
>   OpenTofu and everything under `XDG_*`;
> - stale files in a private temporary directory.
>
> It trusts two things: the tracked files of the commit you checked out, which is what you reviewed,
> and the settings of the AWS profile you name.
>
> It does not defend against code already running as your user. That includes an agent on the host
> that edits a tracked script. The limit on that case is the keychain: every read of a stored secret
> shows a prompt, so deny a prompt that appears when you did not just apply a profile, and never click
> Always Allow. Also outside: a root certificate your system trusts, and a SIGKILL between the creation
> of a private directory and the next sweep. `make` reads `MAKEFLAGS` and `MAKEFILES` before any script
> starts; the scripts clean what they receive from their own start.
>
> On these paths a tool from `.bin` runs only after its sha256 matches `install/binaries.sha256`
> (`trusted_tool`). Recipes that hold no secret (`make cluster`, `install`, `gateway`, `lint`, `e2e`) run
> the `.bin` tools by name, as `make tools` installed them; `hack/make-shell.sh` removes the secret
> variables from their environment.

The last paragraph depends on N2.

## 4. The user's steps after the merge

Nothing beyond these. Each is one command.

1. Store the Anthropic key, once: `hack/secret.sh set ANTHROPIC_API_KEY` (prompts, no echo). This is the
   one step that is a script path and not a make target; the owner's keep list names it that way (D11).
2. `make up`, then `make profile INFERENCE_PROFILE=anthropic`. One keychain prompt: click Allow. The
   profile reads the key once (`put-secret.sh`); the presence checks before it do not prompt.
3. `make task TASK="Say hello"`. No prompt: the token is minted with `kubectl create token`.
4. Codex: `make orchestrator-config` prints the snippet for `~/.codex/config.toml`, whose helper line is
   `http_headers_helper = "<repo>/hack/orchestrator.sh header"`; `make orchestrator` runs the forward.
5. AWS: `AWS_PROFILE=<profile> make aws-plan` prints the plan and its sha256; `AWS_PROFILE=<profile> make
   aws-up` asks for that sha256 on the terminal. The stop drill ("Prove the stop" in
   `docs/aws-bootstrap.md`) is those two commands again after editing `monthly_cap_usd`. Removal is
   `make aws-plan-destroy`, then `make aws-down` with its digest.

The brief wrote `make profile PROFILE=bedrock`; the variable is `INFERENCE_PROFILE`, and that spelling is
used everywhere. `make profile INFERENCE_PROFILE=bedrock` and `make bedrock-credentials` refuse on a
workstation (D4). One consequence for step 5 needs the owner: N3.

Once, on a machine that used the branch before the cut (not part of the pull request, goes in the PR
body): delete `~/.config/drydock/bin/drydock`, `~/.config/drydock/head-signer.asc` and
`~/.config/drydock/launcher.conf` if `hack/install-launcher.sh` was run; run `make orchestrator-config`
again and replace the Claude Code and Codex helper lines, which point at the launcher; and remove any
AWS items from the keychain by hand, because `hack/secret.sh delete` no longer accepts those names:
`security delete-generic-password -s drydock -a AWS_ACCESS_KEY_ID ~/Library/Keychains/login.keychain-db`,
and the same for `AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN`.

## 5. Design

Each decision is marked. `needs Hunter` items are collected in section 9.

**D1. The launcher and its installer are deleted.** `hack/launcher.sh`, `hack/install-launcher.sh`,
`hack/launcher_test.go`. `TestVersionsEnvIsData` lives in `launcher_test.go` by accident and tests a kept
feature: it moves, unchanged, to a new `hack/versions_test.go`. *architect decided: the owner's cut; the
move keeps the only test of the versions.env parser.*

**D2. No tree or signature check survives.** From `hack/lib.sh`: `require_committed_tree`,
`check_tracked_files`, `TRACKED_PATHS`, `verify_head_signature`, `head_signed_by`, `find_gpg`, `GPG_DIRS`
and `git_exact` (its only callers are the first two). The nine call sites go with them: `aws.sh`,
`profile.sh`, `secret.sh`, `task.sh`, `orchestrator.sh`, `bedrock-live.sh`, `subscription-image.sh`,
`put-secret.sh`, `put-aws-secret.sh`. *architect decided: none earns its place. Each defends tracked
files or the commit's author, and the revised model trusts both. The in-scope part, untracked files, is
already covered where a tool reads a whole directory: `check_chart_files` for helm and the module copy
in `aws.sh` for tofu, both kept. An untracked file elsewhere under `hack/` or `profiles/` is run by
nothing.* The gpg scratch directory under `/tmp` (Fable's first finding) disappears with
`head_signed_by`; after the cut the only `/tmp` in `lib.sh` is the `${TMPDIR:-/tmp}/dd.$UID` parent that
the sweep reads.

**D3. `aws.sh` keeps running the committed module.** `materialise_module`, `module_changes`,
`provision_tofu` reading the pins at HEAD, `check_home` and the typed digest are untouched. *architect
decided: the copy from HEAD is how gitignored `*.auto.tfvars` and other untracked files are kept out of
tofu, which is in scope, and it is what makes the typed digest mean "the plan of this commit". It also
refuses an uncommitted edit to a tracked module file, which is stricter than the model asks; loosening
it would be new code for no user-visible gain.*

**D4. The `bedrock` profile refuses on a workstation.** A new `refuse_bedrock_on_workstation` in
`hack/lib.sh` returns 0 when `secrets_from_env` holds (Linux and `GITHUB_ACTIONS=true`) and otherwise
logs the message below and exits 2. `hack/profile.sh` calls it as the first statement of the `bedrock)`
arm that today starts with `private_values=`, so the user is not asked for a values file first.
`profiles/secrets/k8s/put-aws-secret.sh` calls it after its argument checks and before the first
`require_secret`. The three `require_secret AWS_*` lines and the session-token hint stay: they are the CI
path. Nothing reads the keyring, the values file or the cluster before the refusal. *architect decided:
one function for the two entry points (`make profile INFERENCE_PROFILE=bedrock` and `make
bedrock-credentials`), placed where the existing `secrets_from_env` test already decides CI.*

Fixed text (tests and docs depend on the three quoted fragments):

```
error: the bedrock profile does not run on a workstation yet: drydock stores no AWS keys. Credentials
derived from your AWS sign-in (aws sts assume-role into the invoke role) come in the follow-up to PR #12;
until then use INFERENCE_PROFILE=mock or anthropic (docs/bedrock.md)
```

It is one line in the script. Fragments: `does not run on a workstation yet`, `aws sts assume-role`,
`follow-up to PR #12`. The name of the follow-up is N1.

**D5. The keyring holds `ANTHROPIC_API_KEY` only.** A new `keyring_name NAME` in `hack/lib.sh` succeeds
for that one name. `hack/secret.sh` validates with it and its usage line becomes
`usage: secret.sh set|check|delete ANTHROPIC_API_KEY`. `warn_ignored_secrets` keeps today's text for a
keyring name and, for any other name, logs
`warning: NAME is set in your environment and is ignored: it is read from the environment only in CI`.
*architect decided: without this the warning would tell a user with exported AWS keys to run `hack/secret.sh
set AWS_ACCESS_KEY_ID`, which now fails. The `@` marker keeps its meaning (kept as a secret in CI, dropped
elsewhere), so `profile.sh` and `put-aws-secret.sh` keep their `clean_env` lists unchanged. A list per
profile in `profile.sh` would silence the warning for mock runs too; it is not needed and is left out.*

**D6. `aws.sh` keeps two AWS variables and no glob.** `clean_env "AWS_PROFILE AWS_REGION HOME" "$@"`
for `plan`, `plan-destroy`, `up` and `down`. `refuse_aws_overrides` and its call are deleted: no other
`AWS_*` name survives the re-exec, so there is nothing left to refuse by name. With no caller left, the
`NAME*` form is removed from `clean_env` and `withhold_from_children`; a name with `*` then fails the
existing check with `unexpected variable name`. `set -f` stays. `AWS_PROFILE` and `AWS_REGION` are plain
names, so the other children of `aws.sh` (git, curl, unzip) see them. *architect decided: the owner cut
the glob. The two names are not credentials, and marking them `!` would force `make-shell.sh` to unset
`AWS_PROFILE` in other recipes for the sake of one test. Behaviour change to document: an exported
`AWS_ACCESS_KEY_ID` next to `AWS_PROFILE` is now dropped silently and the profile wins, where it was
refused before. That is kinder to anyone whose shell exports keys. A caller who relies on
`AWS_CONFIG_FILE` now gets tofu's "profile not found" instead of a named refusal; `docs/aws-bootstrap.md`
says so in one sentence.*

**D7. `make up` stops calling `$(MAKE)`.** The recipe of six `$(MAKE) x` lines becomes prerequisites,
`up: tools cluster install gateway image-load profile`, with a `.NOTPARALLEL:` line so `make -j` keeps
the order. *architect decided. This is the reading of Fable's third finding: GNU make's `$(MAKE)` is the
bare word `make` when the user typed it that way (Linux; Apple's shim makes it absolute), and the
recipe shell resolves it on the `.bin`-first `PATH`, so a planted `.bin/make` runs. `make tools` never
installs a `make`, so a `.bin/make` is always a plant. The launcher avoided it with
`MAKE=/usr/bin/make`; with the launcher gone the cheapest fix is to not name make at all. Checked in a
scratch Makefile on GNU Make 3.81: the order holds under `-j4`, and `DRYDOCK_SECRET_RECIPE=1` reaches
`profile` only. Not checked on GNU Make 4.x, which CI uses; the `e2e` job's `make up` is the check.* The
audit behind this found no other child that a secret-path script or recipe resolves through `.bin`:
every script sets `PATH` to the system directories in `clean_env` before it starts a process, and every
secret recipe is a path-qualified script run by the absolute `hack/make-shell.sh`. The tests that prove
it per script (`TestSecretScriptsUseOnlyVerifiedTools`, `TestAWSLooksNothingUpInBin`) do not include
`hack/secret.sh`; section 8 adds a test for it.

**D8. The secret make targets.** Read of Fable's second finding: with no launcher, every target that
reaches a secret or a credential is reached through make, so each must be one path-qualified script, not
only `profile`. The targets are `profile`, `bedrock-credentials`, `bedrock-live`, `task`, `orchestrator`,
`orchestrator-token`, `orchestrator-config`, `subscription-image`, `aws-plan`, `aws-plan-destroy`,
`aws-up` and `aws-down`. They already are; a test now says so for the whole list (section 8), where
today it covers only the targets marked `DRYDOCK_SECRET_RECIPE`. That mark shrinks to `profile
bedrock-credentials`: `aws.sh` no longer reads any variable that `make-shell.sh` removes. The help text
of `bedrock-credentials` says it is the CI path until the follow-up. *architect decided: keep the
`bedrock-credentials` target, refusing on a workstation, because the brief asks that the equivalent of
the profile target refuse clearly and the follow-up will reuse it.*

**D9. `make e2e` on a workstation.** `test/e2e` is not in the pull request's diff, and the keyring
change breaks two of its tests away from CI. `TestBedrockProfileThroughMock` passes AWS values in the
environment, which a workstation ignores (today: "not in the keyring"; after the cut: the refusal).
`TestProfileAnthropicNeedsKey` expects `profile.sh anthropic` to fail without a key, but on a machine
that did step 1 the key is in the keyring: the test raises a keychain prompt in the middle of `make
e2e`, and Allow installs the real key. Both get a skip unless `runtime.GOOS == "linux"` and
`GITHUB_ACTIONS=true`, with a message that says why. *architect decided: a keychain prompt from a test
run is exactly the prompt the threat model tells the user to deny. Read from the code, not reproduced.*

**D10. `hack/bedrock-live.sh` stays as it is, Unix socket included.** Only its `require_committed_tree`
line goes. *architect decided: the socket protects the cluster-admin `kubectl proxy`, which has nothing
to do with where AWS keys come from, and the script holds no AWS credential. Until the follow-up it
cannot reach AWS from a workstation: `check_model` refuses a model that is not Bedrock and points at
`make profile INFERENCE_PROFILE=bedrock`, which names the follow-up. No new refusal in this script.*

**D11. Storing the key is `hack/secret.sh set ANTHROPIC_API_KEY`.** *architect decided: the keep list
names the script, it reads the terminal itself, and a `make secret` target would be new surface with
its own tests. One line to add later if the owner wants every step to start with `make`.*

**D12. The orchestrator helper path.** `helper_command`, `codex_snippet` and `cmd_print_config` in
`hack/orchestrator.sh` go back to their text at `71bea1a` (`git diff 53813f0 71bea1a --
hack/orchestrator.sh` is exactly the three hunks): the helper is `$ROOT/hack/orchestrator.sh header`, the
refusal says "the checkout path", and the comment line about the launcher is not printed. *architect
decided: the owner's instruction; the earlier text is already reviewed.*

**D13. Kept without change.** `clean_env`, `trusted_tool`, the scratch `HOME`, the neutral git, curl and
kube settings, `use_cluster_kubeconfig`, `use_docker_host`, `check_chart_files`, the keychain file checks,
`with_secrets` and the CI rule, `make-shell.sh` and its unset list, the versions.env parser, `umask 077`,
`ulimit -c 0`, the private parent and the stale sweep, the typed digest and the saved destroy plan.

## 6. Keep and cut, file by file

"Cut hunk" means remove what the branch added for a cut feature and leave the rest of the file.

| File | Action |
|---|---|
| `hack/launcher.sh` | delete |
| `hack/install-launcher.sh` | delete |
| `hack/launcher_test.go` | delete; move `TestVersionsEnvIsData` to new `hack/versions_test.go` |
| `hack/lib.sh` | cut D2 functions and the glob (D6); add `keyring_name`, `refuse_bedrock_on_workstation`; reword `warn_ignored_secrets` (D5); keep the rest |
| `hack/aws.sh` | cut `require_committed_tree`, `refuse_aws_overrides`, `!AWS_*` (D6); fix the header comment's threat model; keep the rest (D3) |
| `hack/profile.sh` | cut `require_committed_tree`; add the refusal call (D4); header comment says AWS values are the CI path |
| `profiles/secrets/k8s/put-aws-secret.sh` | cut `require_committed_tree`; add the refusal call (D4); header comment no longer says the keyring |
| `profiles/secrets/k8s/put-secret.sh` | cut `require_committed_tree` |
| `hack/secret.sh` | cut `require_committed_tree` and the three AWS names (D5); header comment |
| `hack/task.sh`, `hack/bedrock-live.sh`, `hack/subscription-image.sh` | cut `require_committed_tree`, nothing else |
| `hack/orchestrator.sh` | cut `require_committed_tree` and its comment; D12 |
| `hack/make-shell.sh` | comment only: the marked targets are `profile` and `bedrock-credentials` |
| `Makefile` | D7, D8; fix the comment above `DRYDOCK_SECRET_RECIPE`; nothing else |
| `hack/tools.sh`, `install/binaries.sha256`, `infra/aws/bedrock/*` | keep unchanged |
| `hack/hack_test.go`, `aws_test.go`, `boundaries_test.go`, `cleanenv_test.go`, `keyring_test.go`, `trusted_test.go`, `orchestrator_test.go`, `subscription_test.go`, `profiles/profiles_test.go` | section 8 |
| `test/e2e/bedrock_test.go`, `test/e2e/suite_test.go` | D9 (not in the branch's diff today) |
| `AGENTS.md` | section 3; cut the launcher, signature and `git merge -S` text; `drydock VERB` back to make targets; Bedrock bullets say CI only until the follow-up; keyring text names one secret |
| `README.md` | cut the launcher paragraph; quickstart and profile table back to `make` and `hack/secret.sh`; the bedrock row says CI only until the follow-up |
| `docs/aws-bootstrap.md` | threat model section per section 3; `drydock aws-*` back to `make aws-*`; the override list replaced by D6's sentence; N3 |
| `docs/bedrock.md` | "Credentials and refresh" rewritten: the Secret, the CI path, the workstation refusal and the follow-up; no keyring steps for AWS; live check notes it needs the follow-up |
| `docs/m1.md`, `docs/orchestrator.md`, `docs/subscription.md` | cut the launcher text; commands back to `make` and script paths; helper line per section 4 step 4 |
| `docs/plans/bedrock.md` | the "Superseded" note (lines 9 to 13): drop the launcher sentence, say the keyring holds the Anthropic key only and point here |
| `docs/architecture.md` | two table rows and one paragraph that say the Secrets come "from env": Anthropic from the keyring (CI: environment), Bedrock in CI only until the follow-up (not in the branch's diff today) |

For the docs, `git diff 71bea1a 53813f0 -- <file>` shows the launcher hunks to reverse; the same commit
also added the typed-digest text, which stays.

## 7. Work packages

Two packages. They own disjoint files and may run in parallel, each in its own git worktree of
`fix/aws-guards`. WP2 needs nothing from WP1 but the fixed strings of D4, D5 and D6, which this plan
pins; if WP1 has to change one, it reports it under DEVIATIONS and the orchestrator relays it. Neither
package commits. Neither touches the cluster, AWS, the real keyring or the network beyond what `make
lint` does by itself.

### WP1: scripts, Makefile and tests (one builder)

Owns: `hack/*.sh`, `hack/*_test.go`, `profiles/secrets/k8s/*.sh`, `profiles/profiles_test.go`,
`Makefile`, `test/e2e/bedrock_test.go`, `test/e2e/suite_test.go`.

Spec: D1 to D10, D12, and section 8. Order that keeps the suite green at each step: D12 and D1; D2 with
its fixture and test changes; D5 and D4; D6; D7 and D8; D9. Shell stays bash 3.2 compatible, `shfmt -i 2
-ci`. Go tests stay table-driven. No test fixture commits a tree only to satisfy the deleted check:
`fixture.env()` in `hack/hack_test.go` and `sandbox.run()` in `profiles/profiles_test.go` stop calling
`commitTree`; `trackedPaths` and `noCommit` go if nothing uses them. The AWS fixture commits its own
module and pins and still needs to. If dropping the implicit commit breaks tests for a reason other
than the deleted check, keep `commitTree` as an explicit helper and say so under DEVIATIONS.

The full hack suite takes about 15 minutes on macOS. Iterate with `-run`; run the whole thing once at
the end.

Acceptance:

```sh
go test -race -count=1 -timeout 40m ./hack/... ./profiles/...
go vet -tags e2e ./test/e2e/...
make lint
make test
test ! -e hack/launcher.sh && test ! -e hack/install-launcher.sh && test ! -e hack/launcher_test.go
! rg -n 'launcher|head-signer|require_committed_tree|check_tracked_files|verify_head_signature|head_signed_by|find_gpg|GPG_DIRS|TRACKED_PATHS|git_exact|drydock-gpg|refuse_aws_overrides' hack profiles Makefile test
! rg -n '\$\(MAKE\)' Makefile
! rg -n 'clean_env "[^"]*\*' hack profiles
```

If `make lint` cannot run where the builder works (it initialises providers), run its offline parts and
list the rest under COULD NOT RUN: `.bin/shellcheck $(find hack profiles images -name '*.sh' | sort)`,
`go tool shfmt -d -i 2 -ci hack profiles images`, `.bin/golangci-lint run`.

Dependencies: none.

### WP2: documentation (one builder)

Owns: `AGENTS.md`, `README.md`, `docs/aws-bootstrap.md`, `docs/bedrock.md`, `docs/m1.md`,
`docs/orchestrator.md`, `docs/subscription.md`, `docs/architecture.md`, `docs/plans/bedrock.md`. Does not
edit this plan or `docs/plans/m2-design.md`.

Spec: section 3 verbatim; section 6's doc rows; section 4 is the only user flow the docs describe for
secrets. Reversing the hunks of `53813f0` is not enough in `AGENTS.md`: the `require_committed_tree`
paragraph and the signer pin were already there at `71bea1a`, and both go. The docs describe what exists after the cut and say nothing about what was removed, except the
one sentence per document that names the Bedrock follow-up. `drydock render` in `AGENTS.md` and
`docs/plans/bedrock.md` predates the branch and stays. No M2 feature is described as built.

Acceptance:

```sh
! rg -n 'launcher|head-signer|merge -S|require_committed_tree|signed HEAD|secret set AWS_|drydock (up|profile|task|aws-plan|aws-plan-destroy|aws-up|aws-down|bedrock-live|secret|header|forward)\b' \
  AGENTS.md README.md docs --glob '!docs/plans/pr12-clean-core.md' --glob '!docs/plans/m2-design.md'
rg -n 'Threat model' AGENTS.md
rg -n 'hack/orchestrator.sh header' docs/orchestrator.md
rg -n 'follow-up' AGENTS.md README.md docs/bedrock.md
.bin/gitleaks dir --config .gitleaks.toml --redact --no-banner .
```

Dependencies: the fixed strings of D4, D5, D6; N1 and N3 change one sentence each if answered.

### After both: one reviewer

An independent reviewer gets `git diff origin/main...HEAD` plus the staged work, this plan and the
playbook, and no builder summary. It runs five of the mutation checks of section 8 of its own choosing.

## 8. Test plan

### Deleted

| Test | Why |
|---|---|
| `TestLauncher`, `TestInstallLauncher`, `newLauncherFixture`, `importKeys` (`launcher_test.go`) | D1 |
| `TestTrackedFilesMustBeWhatHEADHas`, `TestHeadMustBeSignedByThePinnedKey`, `gpgFixture`, `newGPG`, `sign` (`boundaries_test.go`) | D2 |
| `TestKeyringBedrockReadsThreeEntries` (`keyring_test.go`) | D4, D5; replaced below |
| `TestAWSGuardsNeverPrintOverrideValues`, `overrideVariables` as guard cases, the six "… set → must not be set" guard cases (`aws_test.go`) | D6; replaced below |

### Changed

| Test | Change |
|---|---|
| `TestChartFilesMustBeTracked` | a modified tracked chart file now runs (exit 0); untracked and ignored files are still refused before any tool; "without a git work tree" expects `git cannot list the files of charts/drydock` |
| `TestCoreWorktreeInTheGitConfigIsIgnored` | kept; drops the commit-then-tamper steps it no longer needs |
| `TestCleanEnvTreatsPatternsAsWords` | `*` and `AWS_*` are both refused with `unexpected variable name`; the file-named-like-a-variable case stays |
| `TestAWSOnlyTofuGetsTheUsersHome`, `TestAWSNoChildSeesAnAWSVariable` | other children may see `AWS_PROFILE` and `AWS_REGION` and no other `AWS_*` name; tofu's list is unchanged |
| `TestMakeAWSTargets`, `TestMakeDryRunTargets` | adapt to D7 and D8 where they name the marked targets |
| `TestMakeUpRunsNoPlantedMake` | inverted: with `MAKE=make` and a planted `.bin/make` that writes a marker, `make -n up` leaves no marker and prints the six steps in order (`hack/tools.sh`, terraform, `hack/install-kagent.sh`, `hack/install-gateway.sh`, `kind load`, `hack/profile.sh`). A second case really runs `make -j4 up` in a fixture whose step scripts and tools are recording stubs (as `makeStubFixture` does for two of them) and asserts the recorded order |
| `TestSecretRecipesRunOnlyPathQualifiedScripts` | the list is the twelve targets of D8, fixed in the test, not read from the Makefile; `task` may carry its one builtin guard line (`test -n "$TASK" || { echo …; exit 2; }`); a second assertion reads the marked list from the Makefile and requires exactly `profile bedrock-credentials` |
| `TestSecretHelper` | the absent case uses an empty keyring; AWS names join the usage cases (`set`, `check`, `delete` with each of the three names exit 2 before any tool) |
| `TestOrchestratorPrintConfig`, `TestOrchestratorPrintConfigPaths`, `TestOrchestratorCodexSnippetNeedsAPlainPath`, `orchRootAt` | back to their form at `71bea1a`: the helper is `<root>/hack/orchestrator.sh`, and the checkout directory is what carries the odd characters |
| every fixture comment that names `require_committed_tree` or `TRACKED_PATHS` | reworded or removed with the code |

### Added

| Test (file) | Positive | Negative |
|---|---|---|
| `TestBedrockRefusesOnAWorkstation` (`keyring_test.go`) | Linux with `GITHUB_ACTIONS=true`: `profile.sh bedrock` and `put-aws-secret.sh` run and write the Secret from the environment | macOS; Linux with `GITHUB_ACTIONS=false`; macOS with `GITHUB_ACTIONS=true`; Linux with `GITHUB_ACTIONS=yes`: both scripts exit 2, stderr holds the three fragments of D4, no `security`, `secret-tool`, `kind`, `kubectl` or `helm` call is recorded, a missing values file is not mentioned, and exported AWS canary values appear in no output and no child environment |
| `TestSecretHelperRunsNothingPlanted` (`keyring_test.go`) | `secret.sh set` (value from the tty file) and `check`, on the macOS and the Linux keyring stubs, under `hostileEnv` and a `.bin`-first `PATH` full of planted tools: exit 0, the value is stored, the keyring tool's environment is `HOME` alone (plus the bus address on Linux) | no marker file, no planted tool ran, the typed value is in no argument and no child environment. `secret.sh` is on no such list today, and it is where the key is typed |
| `TestIgnoredSecretWarning` (`keyring_test.go`) | `ANTHROPIC_API_KEY` exported on a workstation: the warning carries the store command | `AWS_ACCESS_KEY_ID` exported with `profile.sh mock`: the warning says CI only and does not contain `secret.sh set` |
| `TestAWSDropsEveryOtherAWSVariable` (`aws_test.go`) | for each former override name, `AWS_BEARER_TOKEN_BEDROCK` and `AWS_CA_BUNDLE`, set next to `AWS_PROFILE`: `plan` exits 0 and tofu gets `AWS_PROFILE` | the name is in no child's environment and its value in no output; `up` and `down` once each with the full set |
| `TestVersionsEnvIsData` (`versions_test.go`) | moved, unchanged | moved, unchanged |
| skip helper (`test/e2e`) | in CI both tests run as today | away from CI both skip with the reason; compiled by `go vet -tags e2e` |

### Every output path

| Path | macOS workstation | Linux workstation | CI (Linux, `GITHUB_ACTIONS=true`) |
|---|---|---|---|
| `profile.sh anthropic` | keychain, one read (`TestKeyringSecretReachesPutSecretOnStdin`) | Secret Service (same test) | environment (`TestKeyringCIReadsTheEnvironmentOnLinuxOnly`) |
| `profile.sh bedrock`, `put-aws-secret.sh` | refuses | refuses | environment, mock (`TestProfileScriptBedrock`, `TestPutAWSSecret`, e2e) |
| `secret.sh set`, `check`, `delete` | `TestSecretHelper` | `TestSecretHelper` | not used |
| `aws.sh plan`, `plan-destroy`, `up`, `down` | `TestAWS*` with the tty file | same | never run |
| `orchestrator.sh print-config`: Claude line, Codex snippet, Codex fallback | all three asserted | same | never run |

### Mutation checks on what remains

Each mutation is made by hand, the named test must fail, and the mutation is reverted. The builder runs
all of them and reports the result per row; the reviewer repeats five.

| # | Mutation | Must fail |
|---|---|---|
| 1 | `clean_env`: delete the `withhold_from_children` call | `TestSecretsAreNotInAnyChildEnvironment` |
| 2 | `clean_env`: skip the "not the clean one" loop | `TestCleanEnvIgnoresAMarkerFromTheCaller` |
| 3 | `secrets_from_env`: drop the platform test | `TestKeyringIgnoresAnExportedSecretAndWarns`, `TestBedrockRefusesOnAWorkstation` |
| 4 | `trusted_tool`: drop the hash comparison | `TestTrustedTool`, `TestSecretScriptsUseOnlyVerifiedTools` |
| 5 | `private_home`: leave `HOME` as it was | `TestHostileHomeConfigSteersNoChild` |
| 6 | `private_home`: drop `GIT_CONFIG_GLOBAL=/dev/null` | `TestHostileHomeConfigSteersNoChild` |
| 7 | `use_cluster_kubeconfig`: point `KUBECONFIG` at kind's raw output | `TestSecretScriptsUseAKubeconfigOfTheirOwn` |
| 8 | `check_chart_files`: return early | `TestChartFilesMustBeTracked` |
| 9 | `read_secret`: drop the keychain file operand | `TestKeychainFileIsNamedAndChecked` |
| 10 | `secret.sh set`: drop `-T ""` | `TestSecretHelper` |
| 11 | `secret.sh`: accept `AWS_ACCESS_KEY_ID` again | `TestSecretHelper` |
| 12 | `profile.sh`: delete the refusal call | `TestBedrockRefusesOnAWorkstation` |
| 13 | `put-aws-secret.sh`: delete the refusal call | `TestBedrockRefusesOnAWorkstation` |
| 14 | `make-shell.sh`: drop `ANTHROPIC_API_KEY` from the unset list | `TestMakeKeepsSecretsOutOfOtherRecipes` |
| 15 | `Makefile`: add `cluster` to the marked targets | `TestSecretRecipesRunOnlyPathQualifiedScripts` |
| 16 | `Makefile`: put one `$(MAKE) profile` line back in `up` | `TestMakeUpRunsNoPlantedMake` |
| 17 | `lib.sh`: read `install/versions.env` with `.` | `TestVersionsEnvIsData` |
| 18 | `ask_consent`: read standard input, not `TTY_DEV` | `TestAWSUp` |
| 19 | `apply_saved`: drop the digest check after init | `TestAWSUp` |
| 20 | `aws.sh`: add `AWS_ACCESS_KEY_ID` to the `clean_env` list | `TestAWSDropsEveryOtherAWSVariable` |
| 21 | `sweep_stale_dirs`: make it a no-op | `TestStalePrivateDirectoriesAreSweptAtStart` |
| 22 | `clean_env`: drop `umask 077` | `TestChildrenRunWithUmask077AndNoCoreFiles` |
| 23 | `helper_command`: name any other path | `TestOrchestratorPrintConfig` |

A row whose test does not fail is a finding for the reviewer, not something to patch around.

## 9. Risks and open decisions

### needs Hunter

- **N1. The follow-up's name in the refusal.** The message says "the follow-up to PR #12". If the
  follow-up has an issue or a branch name, give it and the builder substitutes it in D4's text, its test
  and the docs. Default if unanswered: the wording as written.
- **N2. How far "`.bin` is in scope" reaches.** This plan delivers: no `.bin` tool is handed a secret or
  a credential unless its hash matches, and `make up` no longer runs a `.bin/make`. It does not deliver:
  a replaced `.bin/terraform` or `.bin/kind` still runs, as your user, during `make cluster`, `install`,
  `gateway`, `lint` and `e2e`, as on `main`. Closing that means a hash check in every recipe, which is a
  change to M1's tool convention and not a cut. Default if unanswered: leave it, and the last paragraph
  of section 3 says so in `AGENTS.md`.
- **N3. The stop drill needs one Bedrock request, and drydock cannot make it from a workstation until
  the follow-up.** "Prove the stop" step 1 says to make a request as the invoke role, "for example the
  live check", and step 2 starts "after the first live check". With the `bedrock` profile refusing,
  `make bedrock-live` cannot reach AWS. Either the docs say to make that one request with the AWS CLI
  under the `drydock-invoke` profile, or the drill waits for the follow-up. Default if unanswered: the
  docs say "with the AWS CLI as that role; drydock's own live check needs the follow-up", in general
  words unless the docs builder has checked the exact `aws bedrock-runtime` command against the CLI's
  own help.

### architect decided (collected from section 5)

D1 delete the launcher, move one test. D2 no tree or signature check survives. D3 `aws.sh` still runs
the committed module. D4 one refusal function, two call sites, exit 2. D5 one keyring name, truthful
warning, no per-profile list. D6 two plain AWS names, no glob, silent drop instead of refusal. D7 `up`
by prerequisites. D8 twelve targets tested, two marked. D9 two e2e tests skip away from CI. D10
`bedrock-live.sh` unchanged. D11 no `make secret` target. D12 helper text from `71bea1a`.

### Risks

| Risk | Effect | Handling |
|---|---|---|
| Fable's findings 2 and 3 were read from one-line summaries | D7 or D8 may answer a different point than the one made | each says how it was read; the orchestrator corrects before building if the original text differs |
| `.NOTPARALLEL` and prerequisite order on GNU Make 4.x | `make up` in CI runs steps out of order | the `-j4` case of `TestMakeUpRunsNoPlantedMake` runs under CI's make in job `check`; job `e2e` runs the real `make up` |
| Removing the implicit fixture commit | a test that silently relied on HEAD fails for an unrelated reason | WP1's fallback keeps an explicit `commitTree` and reports it |
| D9 is derived from reading, and the e2e suite cannot be run by the builders | the skip condition is wrong in CI and the bedrock e2e stops running there | the CI log of job `e2e` must show `TestBedrockProfileThroughMock` as run, not skipped; the reviewer checks the first green run |
| No Bedrock on a workstation between this merge and the follow-up | the bedrock path is exercised by CI's mock only; on macOS it cannot be exercised at all | the owner's decision; the docs say it once per document |
| A user exports `AWS_CONFIG_FILE` (D6) | tofu reports a missing profile instead of a named refusal | one sentence in `docs/aws-bootstrap.md` |
| The 15 minute suite tempts a builder to run only `-run` subsets | a late failure in an untouched test | the acceptance command is the whole suite, once, with its output in the handoff |
| Merge conflict with PR #14 in `hack/orchestrator.sh`, `hack/task.sh`, their tests, `Makefile`, `AGENTS.md`, `docs/orchestrator.md` | whichever merges second resolves | section 10; merge PR #12 first |

## 10. PR #14 after this cut

PR #14 (`feat/agentgateway-orchestration`) rewrites `hack/orchestrator.sh` and `hack/task.sh` to go
through the gateway and adds `hack/gateway-client.sh`. Easier after the cut: its helper line is already
`<repo>/hack/orchestrator.sh header …`, so there is no launcher verb table to extend and no installed
copy to keep in step; its new sourced file needs no place in `TRACKED_PATHS` and its fixtures no
committed tree; and it can merge through GitHub, where a signer pin would have refused the web-flow
merge commit. The textual conflict in `orchestrator.sh` shrinks to the parts #14 rewrites anyway.
Unchanged, and still the real work of the adaptation: #14 drops `clean_env`, `trusted_tool` and
`use_cluster_kubeconfig` from both scripts and takes `DRYDOCK_GATEWAY_TOKEN` from the caller's
environment. That contradicts two kept rules (a secret comes from the environment only in CI; Kubernetes
TokenRequest is the issuer for the gateway and the orchestrator), so #14 has to call `clean_env` first
with `DRYDOCK_GATEWAY_URL`, `CLAUDE_CODE_MCP_SERVER_URL` and `KAGENT_TASK_TIMEOUT` in its list, keep
`mint_token` through the verified kubectl and the rebuilt kubeconfig, run curl from the system
directories with `-q`, and keep its `task` recipe within the form `TestSecretRecipesRunOnlyPathQualifiedScripts`
now checks for all twelve targets. Slightly harder: that test and the hostile-environment tables now
cover `task` and the orchestrator targets by name, so #14's rewritten scripts must pass them rather than
replace them; and if #14 keeps any token variable for CI, the name goes into `make-shell.sh`'s unset list.
