# drydock: one command to a sandboxed-agent stack on kind.
# Compatible with GNU Make 3.81 (the macOS default).
include install/versions.env

# An absolute wrapper, not `bash` (looked up on the PATH exported below, where .bin comes first: a planted
# .bin/bash would see the secrets of `make profile`) and not /bin/bash (GNU make 3.81 then runs simple
# recipe lines itself with its own PATH, so the host's tools would win over .bin). See hack/make-shell.sh.
SHELL := $(CURDIR)/hack/make-shell.sh

# make hands its whole environment to every recipe, and most recipes run unverified tools by name on
# the .bin-first PATH. A secret the caller set (ANTHROPIC_API_KEY, the AWS session variables) is
# therefore removed from a recipe's environment by hack/make-shell.sh, unless the recipe is one of the
# two targets below that read one, each a single path-qualified script that re-executes itself under
# env -i. This is a file assignment, so a DRYDOCK_SECRET_RECIPE in the caller's environment does not
# enable it for any other target.
export DRYDOCK_SECRET_RECIPE :=
profile bedrock-credentials: export DRYDOCK_SECRET_RECIPE := 1
export DRYDOCK_EXISTING_ADMIN_RECIPE :=
cluster-check install gateway profile diag eks-setup: export DRYDOCK_EXISTING_ADMIN_RECIPE := 1
.DEFAULT_GOAL := help

# Parse-time GNU Make 3.81 guards run before hack/make-shell.sh or any prerequisite.
# Match exact values with ifeq chains (filter-out splits whitespace and would accept "kind existing").
_drydock_platform_raw := $(value DRYDOCK_PLATFORM)
_drydock_platform :=
ifeq ($(_drydock_platform_raw),)
_drydock_platform := kind
endif
ifeq ($(_drydock_platform_raw),kind)
_drydock_platform := kind
endif
ifeq ($(_drydock_platform_raw),existing)
_drydock_platform := existing
endif
ifeq ($(_drydock_platform_raw),disposable)
_drydock_platform := disposable
endif
ifeq ($(_drydock_platform),)
$(error invalid DRYDOCK_PLATFORM '$(_drydock_platform_raw)'; expected kind, existing, or disposable)
endif

ifneq ($(_drydock_platform),existing)
ifneq ($(value DRYDOCK_KUBECONFIG),)
$(error DRYDOCK_KUBECONFIG is allowed only when DRYDOCK_PLATFORM=existing (got $(_drydock_platform)))
endif
endif

ifneq ($(_drydock_platform),disposable)
ifneq ($(value DRYDOCK_DISPOSABLE_TRUST_FILE),)
$(error DRYDOCK_DISPOSABLE_TRUST_FILE is allowed only when DRYDOCK_PLATFORM=disposable (got $(_drydock_platform)))
endif
ifneq ($(value DRYDOCK_DISPOSABLE_TRUST_SHA256),)
$(error DRYDOCK_DISPOSABLE_TRUST_SHA256 is allowed only when DRYDOCK_PLATFORM=disposable (got $(_drydock_platform)))
endif
endif

ifeq ($(_drydock_platform),kind)
ifneq ($(value DRYDOCK_KAGENT_CONFIG),)
$(error DRYDOCK_KAGENT_CONFIG is allowed only when DRYDOCK_PLATFORM=existing or disposable (got $(_drydock_platform)))
endif
endif

_drydock_kind_only_goals := up down cluster metrics-server image-load subscription-image build-image orchestration orchestrator e2e bedrock-live bedrock-credentials task host-kubeconfig-before
ifneq ($(_drydock_platform),kind)
ifneq ($(filter $(_drydock_kind_only_goals),$(MAKECMDGOALS)),)
$(error target(s) '$(filter $(_drydock_kind_only_goals),$(MAKECMDGOALS))' require DRYDOCK_PLATFORM=kind (got $(_drydock_platform)))
endif
endif

# `up` runs its steps as prerequisites, in order, and never starts a sub-make: make's own name is the bare
# word `make` when the user typed it so, and the .bin-first PATH would resolve it to a planted .bin/make.
.NOTPARALLEL:

# Pinned tools in .bin and the repo-local kubeconfig win over anything on the host.
# Under existing/disposable, keep KUBECONFIG fail-closed (ENOTDIR) so no unmigrated tool falls back to ~/.kube/config.
export PATH := $(CURDIR)/.bin:$(PATH)
ifeq ($(_drydock_platform),kind)
export KUBECONFIG := $(CURDIR)/.kube/config
else
export KUBECONFIG := /dev/null/drydock-disabled
endif

INFERENCE_PROFILE ?= mock

# Recipes read these as shell variables ("$$VAR"), never as Make text, so a value with shell
# metacharacters stays one argument for the script to validate.
export INFERENCE_PROFILE

# How many parts of `make lint` run at once. RUN_PARTS_PY refuses anything but a positive integer.
LINT_JOBS ?= 4
export LINT_JOBS
LINT_PARTS := lint-pins lint-go lint-shell lint-tofu lint-cloud lint-chart lint-secrets

TF_DIR := infra/kind
TF_VARS := -var node_image=$(KIND_NODE_IMAGE) -var kubeconfig_path=$(CURDIR)/.kube/config
MOCK_IMAGE := drydock/mock-llm
SHELL_DIRS := hack profiles images

.PHONY: help tools cluster metrics-server cluster-check install gateway build image image-load subscription-image build-image profile orchestration host-kubeconfig-before up down task ui orchestrator orchestrator-token orchestrator-config \
	aws-plan aws-plan-destroy aws-up aws-down eks-plan eks-plan-destroy eks-up eks-down eks-setup eks-scan lint lint-prereqs $(LINT_PARTS) fmt test test-unit test-hack drift check-latest-pins vulncheck scan-published scan-built scan-platform e2e diag ci-prep

help: ## List the available targets
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "  %-12s %s\n", $$1, $$2}' Makefile

tools: ## Download and sha256-verify the pinned tools into .bin
	hack/tools.sh

cluster: ## Create the kind cluster with OpenTofu (kubeconfig in .kube/config)
	mkdir -p .kube
	tofu -chdir=$(TF_DIR) init -input=false -lockfile=readonly
	tofu -chdir=$(TF_DIR) apply -input=false -auto-approve $(TF_VARS)

metrics-server: ## Install metrics-server from the pinned, sha256-verified manifest (kubectl top and HPA metrics)
	hack/install-metrics-server.sh

cluster-check: ## Read-only preflight check of cluster connectivity, version, and node readiness
	hack/cluster-check.sh

install: ## Install kagent and Substrate with the pinned CLI
	hack/install-kagent.sh

gateway: ## Install the Gateway API CRDs and agentgateway
	hack/install-gateway.sh

build: ## Build all packages and cross-compile the mock for linux/amd64 and linux/arm64
	go build ./...
	GOOS=linux GOARCH=amd64 go build -o /dev/null ./cmd/mock-llm
	GOOS=linux GOARCH=arm64 go build -o /dev/null ./cmd/mock-llm

image: ## Build the mock LLM image for amd64 and arm64 and tag the Docker server's arch as :dev; check the snapshot store image
	. hack/lib.sh && check_image_sources "mock LLM image" go.mod go.sum cmd/mock-llm internal/mockllm
	docker build --platform linux/amd64 -t $(MOCK_IMAGE):dev-amd64 .
	docker build --platform linux/arm64 -t $(MOCK_IMAGE):dev-arm64 .
	arch=$$(docker version --format '{{.Server.Arch}}') && \
	case "$$arch" in aarch64) arch=arm64 ;; x86_64) arch=amd64 ;; esac && \
	docker tag $(MOCK_IMAGE):dev-$$arch $(MOCK_IMAGE):dev
	hack/check-snapshot-image.sh

image-load: ## Build the mock image for the Docker server's arch and load it into the kind cluster
	. hack/lib.sh && check_image_sources "mock LLM image" go.mod go.sum cmd/mock-llm internal/mockllm
	arch=$$(docker version --format '{{.Server.Arch}}') && \
	case "$$arch" in aarch64|arm64) arch=arm64 ;; x86_64|amd64) arch=amd64 ;; *) echo "image-load: unsupported Docker server arch: $$arch" >&2; exit 1 ;; esac && \
	docker build --platform "linux/$$arch" -t $(MOCK_IMAGE):dev .
	kind load docker-image $(MOCK_IMAGE):dev --name drydock

subscription-image: ## Opt-in Claude subscription mode: build the wrapper image, publish it to a local registry, enable it in the chart
	hack/subscription-image.sh

build-image: ## Build the build agent's image and push it to the local registry (kind only); prints its reference by digest
	hack/build-image.sh

profile: ## Install the drydock chart with a profile (INFERENCE_PROFILE=mock|anthropic|bedrock|openrouter, or anthropic,openrouter; default mock)
	hack/profile.sh "$$INFERENCE_PROFILE"

orchestration: ## Install the private orchestration gateway on kind (filter and snapshot store images, DNS line, TLS Secret, chart values); part of make up
	hack/local-gateway.sh

.PHONY: bedrock-credentials bedrock-live

bedrock-credentials: ## Store AWS session credentials in the bedrock Secret: assume-role into the invoke role from your AWS sign-in (CI: from the environment) (docs/bedrock.md)
	profiles/secrets/k8s/put-aws-secret.sh drydock-inference bedrock-credentials

bedrock-live: ## Manual, billed: two small requests to Bedrock through the gateway (needs DRYDOCK_LIVE=bedrock)
	hack/bedrock-live.sh

host-kubeconfig-before:
	hack/host-kubeconfig.sh record .kube/host-kubeconfig-before

# `make up DRYDOCK_UP_METRICS_SERVER=skip` leaves metrics-server out: CI does so in every e2e shard but main, the
# one that runs TestMetricsServer. Only that exact value does.
_drydock_up_metrics_server := metrics-server
ifeq ($(value DRYDOCK_UP_METRICS_SERVER),skip)
_drydock_up_metrics_server :=
endif

up: host-kubeconfig-before tools cluster $(_drydock_up_metrics_server) install gateway image-load profile orchestration ## Create the whole stack: tools, cluster, metrics-server, kagent, gateway, image, drydock chart, orchestration gateway
	hack/host-kubeconfig.sh verify --remove .kube/host-kubeconfig-before

down: ## Destroy the kind cluster and the local image registry
	@if test -x "$(CURDIR)/.bin/tofu"; then \
		tofu -chdir=$(TF_DIR) init -input=false -lockfile=readonly && \
		tofu -chdir=$(TF_DIR) destroy -input=false -auto-approve $(TF_VARS); \
	else \
		echo "make down: .bin/tofu is absent, so make cluster never ran here; skipping tofu destroy"; \
	fi
	-docker rm -f drydock-registry >/dev/null 2>&1
	hack/host-kubeconfig.sh clean .kube/host-kubeconfig-before

task: ## Send a task to the sample agent through the orchestration gateway: make task TASK="..."
	@test -n "$$TASK" || { echo 'usage: make task TASK="what to do"' >&2; exit 2; }
	hack/task.sh "$$TASK"

ui: ## Not installed: kagent's UI cannot send the token the controller requires (see docs/architecture.md)
	@echo "make ui: drydock does not install kagent's UI, because the UI cannot send the bearer token that the controller requires." >&2
	@echo 'See docs/architecture.md, "Controller authentication".' >&2
	@exit 1

orchestrator: ## Forward the local orchestration gateway to https://localhost:18443 for Claude Code and Codex and print their registration; Ctrl-C stops it
	@hack/orchestrator.sh forward

orchestrator-token: ## Removed: Claude Code and Codex run hack/orchestrator.sh header, which mints a token per connection
	@hack/orchestrator.sh token

orchestrator-config: ## Print the gateway MCP registration for Claude Code and Codex: DRYDOCK_GATEWAY_URL's, else the local one make orchestrator serves
	@hack/orchestrator.sh print-config

aws-plan: ## Bedrock on AWS: save a plan for infra/aws/bedrock (needs AWS_PROFILE; docs/aws-bootstrap.md)
	hack/aws.sh plan

aws-up: ## Bedrock on AWS: apply the saved plan and only that (needs AWS_PROFILE and a terminal: it asks for the sha256 aws-plan printed)
	hack/aws.sh up

aws-plan-destroy: ## Bedrock on AWS: save a plan that destroys what aws-up made; prints its sha256 (needs AWS_PROFILE)
	hack/aws.sh plan-destroy

aws-down: ## Bedrock on AWS: apply the saved destroy plan and only that (needs AWS_PROFILE and a terminal: it asks for the sha256 aws-plan-destroy printed)
	hack/aws.sh down

eks-plan: ## EKS on AWS: save a plan for infra/aws/eks (needs AWS_PROFILE; docs/eks.md)
	hack/aws.sh eks plan

eks-up: ## EKS on AWS: apply the saved plan and only that (needs AWS_PROFILE and a terminal: it asks for the sha256 eks-plan printed; docs/eks.md)
	hack/aws.sh eks up

eks-plan-destroy: ## EKS on AWS: save a plan that destroys what eks-up made; prints its sha256 (needs AWS_PROFILE; docs/eks.md)
	hack/aws.sh eks plan-destroy

eks-down: ## EKS on AWS: apply the saved destroy plan and only that (needs AWS_PROFILE and a terminal: it asks for the sha256 eks-plan-destroy printed; docs/eks.md)
	hack/aws.sh eks down

eks-setup: ## EKS on AWS: apply the default StorageClass (DRYDOCK_PLATFORM=existing or disposable; docs/eks.md)
	hack/eks-setup.sh

eks-scan: ## EKS on AWS: list what is left in every region; deletes nothing (needs AWS_PROFILE; docs/eks.md)
	hack/eks-scan.sh

# Every lint tool is the pinned one in .bin, so a local run and CI run the same binaries.
lint-prereqs:
	@for t in golangci-lint shellcheck tflint tofu helm gitleaks; do \
		test -x "$(CURDIR)/.bin/$$t" || { echo "missing tool: $$t; install: run make tools" >&2; exit 1; }; \
	done

fmt: lint-prereqs ## Rewrite Go files with the formatters from .golangci.yml (make lint fails on unformatted code)
	golangci-lint fmt

# The parts of `make lint`, each a target that runs alone too. `lint` runs the same commands, at most LINT_JOBS
# at once.
lint-pins = hack/check-versions.sh && hack/tools.sh --check-binaries
lint-go = go mod tidy -diff && hack/golangci-lint.sh run
lint-shell = shellcheck $$(find $(SHELL_DIRS) -name "*.sh" | sort) && go tool shfmt -d -i 2 -ci $(SHELL_DIRS) && go tool actionlint
lint-tofu = tofu fmt -check -recursive $(TF_DIR) && tofu -chdir=$(TF_DIR) init -input=false -backend=false -lockfile=readonly && tofu -chdir=$(TF_DIR) validate && tflint --config="$(CURDIR)/.tflint.hcl" --chdir=$(TF_DIR)
lint-cloud = hack/aws.sh lint
lint-chart = hack/lint-chart.sh
lint-secrets = gitleaks dir --config .gitleaks-dir.toml --redact --no-banner . && if git rev-parse --verify --quiet HEAD >/dev/null 2>&1; then echo "gitleaks git: scanning commit history"; gitleaks git --config .gitleaks.toml --redact --verbose --no-banner .; else echo "gitleaks git: no commits yet, skipping history scan"; fi

# Each command of a part is printed before it runs, unexpanded, as make prints a recipe line, so a failure shows
# which one it was. It is a bash DEBUG trap, which a part alone and `make lint` put before the part's commands.
ECHO_EACH = trap "echo \"+ \$$BASH_COMMAND\"" DEBUG

# A part alone runs under RUN_PARTS_PY too, streamed (after `--`). bash with a DEBUG trap stays the parent of what
# it runs, and make passes a TERM sent to it alone only to its own child, which must therefore stop the rest.
$(LINT_PARTS): lint-prereqs
	@$(RUN_PARTS) "make $@" 1 "$(SHELL)" -- $@ "$(SHELL)" -c "$$DRYDOCK_ECHO_EACH; "'$($@)'

lint: lint-prereqs ## Run every static check, including the secrets scan, LINT_JOBS (4) parts at once; each of lint-{pins,go,shell,tofu,cloud,chart,secrets} runs alone too
	@$(RUN_PARTS) "make lint" "$$LINT_JOBS" "$(SHELL)" $(foreach p,$(LINT_PARTS),$p '$($p)')

# `lint`, `test` and `test-unit` run commands side by side with the program below, and each part of `lint` alone
# runs under it too. make cannot do it here:
# .NOTPARALLEL holds, no recipe starts a sub-make, and make 3.81 has no --output-sync. Its arguments:
#   LABEL JOBS SHELL [NAME COMMAND]... [-- NAME ARGV...]
# Each COMMAND runs in SHELL after ECHO_EACH, at most JOBS at once. Its start is printed, and its output whole
# when it ends. The part after `--` streams instead, and the others print after it. Every part finishes, and the
# failed ones are named, the one that streamed with its exit status. Each part has a process group of its own.
# However the program ends while parts run (HUP, INT, QUIT, TERM or an error such as a broken stdout), it stops
# their groups (KILL after 30 s); after a signal it then prints what the parts wrote.
define RUN_PARTS_PY
import os, signal, subprocess, sys, tempfile, time

label, jobs, shell, *args = sys.argv[1:]
if not (jobs.isascii() and jobs.isdigit() and int(jobs) > 0):
    sys.exit("%s: LINT_JOBS must be a positive integer, not %r" % (label, jobs))
if sys.stdout is None:
    sys.exit("%s: standard output is closed" % label)
echo = os.environ["DRYDOCK_ECHO_EACH"] + "; "
cut = args.index("--") if "--" in args else len(args)
pending = [(args[i], [shell, "-c", echo + args[i + 1]], tempfile.TemporaryFile()) for i in range(0, cut, 2)]
if args[cut + 1:]:
    pending.append((args[cut + 1], args[cut + 2:], None))
running, done, failed, stop = {}, [], [], []
for number in (signal.SIGHUP, signal.SIGINT, signal.SIGQUIT, signal.SIGTERM):
    signal.signal(number, lambda received, _: stop.append(received))

def send(part, number):
    try:
        os.killpg(part.pid, number)
        return True
    except OSError:
        return False

def show(name, status, out):
    print("== %s: %s" % (name, status), flush=True)
    out.seek(0)
    sys.stdout.buffer.write(out.read())
    sys.stdout.flush()

try:
    while (pending or running) and not stop:
        while pending and len(running) < int(jobs):
            name, argv, out = pending.pop(0)
            part = subprocess.Popen(argv, stdin=subprocess.DEVNULL, stdout=out, stderr=out, preexec_fn=os.setpgrp)
            running[part] = (name, out)
            if out:
                print("== %s: started" % name, flush=True)
        time.sleep(0.05)
        for part in [p for p in running if p.poll() is not None]:
            name, out = running.pop(part)
            if part.returncode:
                failed.append(name if out else "%s (exit %d)" % (name, part.returncode))
            if out:
                status = "FAILED (exit %d)" % part.returncode if part.returncode else "ok"
                done.append((name, status, out))
        if all(out for _, out in running.values()):
            for entry in done:
                show(*entry)
            done.clear()
finally:
    for part in running:
        send(part, signal.SIGTERM)
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline and any([p.poll() is None or send(p, 0) for p in running]):
        time.sleep(0.05)
    for part in running:
        send(part, signal.SIGKILL)
        part.wait()

if stop:
    for entry in done + [(name, "stopped", out) for name, out in running.values() if out]:
        show(*entry)
    print("%s: stopped while running: %s" % (label, " ".join(n for n, _ in running.values())), file=sys.stderr)
    sys.exit(128 + stop[0])
if failed:
    sys.exit("%s: failed: %s" % (label, " ".join(failed)))
endef
lint $(LINT_PARTS) test test-unit: export DRYDOCK_RUN_PARTS_PY = $(value RUN_PARTS_PY)
lint $(LINT_PARTS) test test-unit: export DRYDOCK_ECHO_EACH = $(ECHO_EACH)
RUN_PARTS = /usr/bin/python3 -I -B -c "$$DRYDOCK_RUN_PARTS_PY"

# The race detector runs on every package but ./hack, whose tests mostly exec shell scripts (it only slows them
# down). hack/test-slots.py lets at most DRYDOCK_TEST_SLOTS (default 4) of these Go runs go at once on a
# workstation, and does nothing in CI. The package list is read first, so a failing go list fails the target;
# the race run and ./hack run concurrently inside the slot (buffering ./hack output so logs do not interleave),
# both always finish even if one fails, and the target fails if either does.
# ./hack has no code of its own, so leaving it out loses no coverage.
# CI runs the two halves apart, `test-unit` and `test-hack`, each on its own runner. All three targets are made
# of the pieces below, so the halves cannot drift from `test`. Each Go run gets a process group of its own, and
# on INT or TERM the recipe stops that group: go test alone would leave its test binaries running.
# CI passes a TEST_TIMEOUT below its job's limit; a loaded workstation needs the longer one.
TEST_TIMEOUT = 40m
LIST_PKGS = pkgs=$$(go list ./...) || exit 1
RACE_TEST = go test -race -timeout $(TEST_TIMEOUT) -coverprofile=coverage.out $$(printf "%s\n" "$$pkgs" | grep -v "/hack$$")
HACK_TEST = go test -timeout $(TEST_TIMEOUT) ./hack
IN_GROUP = /usr/bin/python3 -I -B -c "import os,sys; os.setpgrp(); os.execvp(sys.argv[1], sys.argv[1:])"
# $(call STOPPABLE,COMMAND): runs COMMAND, the one Go run of a half, and exits with its status.
STOPPABLE = pid=""; stop() { trap "" INT TERM; if [ -n "$$pid" ]; then kill -TERM -- -"$$pid" 2>/dev/null || kill -TERM "$$pid" 2>/dev/null || true; wait "$$pid" 2>/dev/null || true; fi; exit "$$1"; }; trap "stop 130" INT; trap "stop 143" TERM; $(IN_GROUP) $(1) & pid=$$!; wait "$$pid"

# The mocked tofu tests and the Python tests run beside the race run, their output held until it ends. They take
# no slot.
NON_GO_TESTS = hack/aws.sh test && /usr/bin/python3 -I -B -m unittest discover -s hack -p "local_review*_test.py"
BESIDE_NON_GO = $(RUN_PARTS) "make $@" 2 "$(SHELL)" non-go-tests '$(NON_GO_TESTS)' -- go-tests

define COVERAGE_GATE
@total=$$(go tool cover -func=coverage.out | awk '/^total:/ {gsub("%", "", $$3); print $$3}'); \
echo "total coverage: $$total%"; \
awk -v t="$$total" 'BEGIN {exit !(t + 0 >= 85.0)}' || { echo "coverage $$total% is below 85.0%" >&2; exit 1; }
endef

test: ## Run the mocked tofu tests and the unit tests (race detector on every package but ./hack); fail under 85.0% total coverage
	$(BESIDE_NON_GO) /usr/bin/python3 -I -B hack/test-slots.py "$(SHELL)" -c '$(LIST_PKGS); hack_out=$$(mktemp) || exit 1; race_pid=""; hack_pid=""; cleanup() { if [ -n "$$race_pid" ]; then kill -TERM -- -"$$race_pid" 2>/dev/null || kill -TERM "$$race_pid" 2>/dev/null || true; wait "$$race_pid" 2>/dev/null || true; fi; if [ -n "$$hack_pid" ]; then kill -TERM -- -"$$hack_pid" 2>/dev/null || kill -TERM "$$hack_pid" 2>/dev/null || true; wait "$$hack_pid" 2>/dev/null || true; fi; rm -f -- "$$hack_out"; }; stop() { cleanup; trap - EXIT; exit "$$1"; }; trap cleanup EXIT; trap "stop 130" INT; trap "stop 143" TERM; $(IN_GROUP) $(RACE_TEST) & race_pid=$$!; $(IN_GROUP) $(HACK_TEST) >"$$hack_out" 2>&1 & hack_pid=$$!; wait "$$race_pid"; race=$$?; race_pid=""; wait "$$hack_pid"; hack=$$?; hack_pid=""; cat "$$hack_out"; [ $$race -eq 0 ] && [ $$hack -eq 0 ]'
	$(COVERAGE_GATE)

test-unit: ## make test without ./hack: the mocked tofu tests, the Python tests, the race run and the 85.0% coverage gate
	$(BESIDE_NON_GO) /usr/bin/python3 -I -B hack/test-slots.py "$(SHELL)" -c '$(LIST_PKGS); $(call STOPPABLE,$(RACE_TEST))'
	$(COVERAGE_GATE)

test-hack: ## The ./hack tests of make test, without the race detector
	/usr/bin/python3 -I -B hack/test-slots.py "$(SHELL)" -c '$(call STOPPABLE,$(HACK_TEST))'

drift: ## Fail if the kagent install plan differs from install/kagent-export, install/crd-schemas differs from the pinned CRDs, install/core-schemas differs from the pinned upstream schemas, an image base is stale, or install/binaries.sha256 differs from the binaries in the pinned tool archives of every platform
	hack/drift.sh
	hack/crd-schemas.sh
	hack/check-images.sh
	hack/tools.sh --verify-binaries

check-latest-pins: ## Fail when a watched pin of install/versions.env is behind its latest stable upstream release (needs network; the nightly runs it, and so can you)
	hack/check-latest-pins.sh

vulncheck: ## Fail when the Go code reaches a known vulnerability (needs network: the Go vulnerability database; the nightly runs it, and so can you)
	go tool govulncheck ./...

scan-published: ## Fail when a published image has a Critical or High finding that is not accepted, or an acceptance has expired (needs network and 8 GB free; the nightly runs it, and so can you)
	hack/image-scan.sh --published

scan-built: ## Fail when the snapshot store image that this checkout builds has such a finding (needs Docker, network and 8 GB free; the nightly runs it, and so can you)
	hack/image-scan.sh --built

scan-platform: ## Scan the platform's upstream images: fails on a Critical finding not accepted in install/accepted-vulnerabilities.json, only counts High ones, and fails when a scan did not complete or the list of images cannot be trusted (needs network and 8 GB free; the nightly runs it, and so can you)
	hack/image-scan.sh --platform

# DRYDOCK_E2E_RUN and DRYDOCK_E2E_SKIP are go test's -run and -skip patterns, which CI's e2e shards set
# (hack/orchestration-kind.sh). Unset or empty, every test runs.
e2e: ## Run the end-to-end tests against the running cluster
	go test -tags e2e -count=1 -timeout 50m -v -run "$$DRYDOCK_E2E_RUN" -skip "$$DRYDOCK_E2E_SKIP" ./test/e2e/...

diag: ## Print bounded, redacted cluster diagnostics (never fails on kind; fails closed on existing/disposable)
	hack/diag.sh

ci-prep: ## CI only (needs CI=true): free runner disk when it is short, and allow user namespaces for the e2e job
	hack/ci-prep.sh
