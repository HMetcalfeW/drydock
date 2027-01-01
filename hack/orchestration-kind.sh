#!/bin/bash -p
# Bootstraps and exercises the private HTTPS gateway on a fresh GitHub-hosted kind runner (job e2e only):
#   hack/orchestration-kind.sh up SHARD    make up with the mock profile, on a cluster this job creates and owns,
#                                          filling the build caches in the background meanwhile. SHARD is one of
#                                          test's below; only main installs metrics-server
#   hack/orchestration-kind.sh test main   installs the gateway fixture, runs the gateway acceptance tests, then
#                                          make e2e through the gateway, without the other shards' tests
#   hack/orchestration-kind.sh test SHARD  installs the same fixture, then runs make e2e with SHARD's tests alone,
#                                          each of which must run and pass. SHARD is sweep, cluster, profiles,
#                                          failures, runs, tasks, build, limits or pool; cluster then runs
#                                          UNINSTALL_TEST alone, and build, limits and pool first build the build
#                                          agent's image (hack/build-image.sh) and hand their tests the reference
#                                          by digest
# CI runs the ten shards side by side, each on its own runner and cluster. The test lists are below.
# While make up runs, up builds the mock, filter and snapshot store images, untagged, and compiles the two
# test binaries, so the later steps find their layers in the BuildKit cache and their packages in the Go
# build cache. Those steps still build and check everything. A failed warm-up fails nothing: once make up is
# done, up waits for the rest of the warm-up, stops it after five minutes, and logs each part that did not
# complete, with the end of its log. When make up fails, or on INT or TERM, up stops the warm-up as it exits. bash
# runs a trap only when its foreground child has ended, so a signal sent to this script alone takes effect
# once make up returns.
# It mints ServiceAccount tokens, so it is on a secret path: it re-executes itself once under env -i
# (clean_env), keeping only the GitHub Actions variables it checks; kubectl, helm, kind and jq are the
# binaries make tools verified (trusted_tool) and reach the cluster through a kubeconfig of its own
# (use_cluster_kubeconfig); docker, openssl and everything else come from the system directories, go from
# use_go (setup-go's directory on the job's PATH first, then the fixed ones; never .bin or the repository),
# and make e2e gets that go's directory first on its PATH. The filter and snapshot store images and the gateway
# acceptance tests build from tracked files only (check_filter_files, check_snapshot_files,
# check_gateway_test_files), and the warm-up compiles tracked files only too (those checks, and
# check_image_sources and check_build_files for what they leave out). The gateway's CA goes to
# every client as DRYDOCK_GATEWAY_CA, a path, never as SSL_CERT_FILE or CURL_CA_BUNDLE.
# The acceptance and history checks need two caller identities (initial owner, renewed owner, and other), so
# this is the one place tokens reach a process in its environment: gateway_go_test pipes the optional owner
# and other TokenRequest tokens from bash's builtin printf into a clean bash -p that exports them and execs
# `go test ./test/gatewayreview`, keeping them out of env's argv, on the CI runner only and never through
# make. make e2e holds no token: hack/orchestrator.sh header and hack/task.sh mint their own for
# kagent/drydock-orchestrator, which the fixture admits.
_here="${BASH_SOURCE[0]%/*}"
[ "$_here" != "${BASH_SOURCE[0]}" ] || _here=.
# shellcheck disable=SC1091
. "$_here/lib.sh"
unset _here
clean_env "DRYDOCK_PLATFORM CI GITHUB_ACTIONS RUNNER_ENVIRONMENT GITHUB_WORKSPACE GITHUB_RUN_ID GITHUB_RUN_ATTEMPT GITHUB_JOB GITHUB_OUTPUT RUNNER_TEMP DOCKER_HOST DOCKER_CONTEXT" "$@"
require_kind_platform
# shellcheck disable=SC1091
. "$ROOT/hack/gateway-client.sh"
# shellcheck disable=SC1091
. "$ROOT/hack/lib-mock-guard.sh"

readonly NS=kagent INFERENCE_NS=drydock-inference CLUSTER=drydock
readonly OWNER=drydock-e2e-owner OTHER=drydock-e2e-other ORCHESTRATOR=drydock-orchestrator
readonly AUDIENCE=kagent-invocation IMAGE=drydock/orchestration-filter:ci STORE_IMAGE=drydock/snapshot-store:ci
readonly MARKER="$ROOT/.kube/orchestration-ci-run"
readonly KUBECONFIG_BASELINE="$ROOT/.kube/orchestration-ci-kubeconfig"
readonly MOCK_URL=http://mock-llm.drydock-inference.svc.cluster.local:8080/v1
readonly FIXTURE_PORT=18443
readonly CI_VARS="CI GITHUB_ACTIONS RUNNER_ENVIRONMENT GITHUB_JOB"
# The parts of the cache warm-up, and how many seconds up waits for them once make up is done.
readonly WARM_PARTS="mock orchestration-filter snapshot-store gatewayreview e2e"
readonly WARM_LIMIT=300
# The e2e tests of each shard but main. Shard main skips every name in these lists, so a test that no list
# names, a new one included, runs in main.
# sweep: both call t.Parallel and run side by side. The first waits out the grace of the filter's sweep, which is
# three minutes here: only this shard's fixture sets orchestration.runStartMinutes, to 2.
readonly SWEEP_TESTS=(TestPerRequestSweepRemovesAFailedAgent TestHostileRepository)
# cluster: each changes the whole cluster, so neither calls t.Parallel. The first kills the worker that runs every
# sandbox; the second turns the sandbox shell on, and ends the run if it cannot turn it off again.
readonly CLUSTER_TESTS=(TestCrashedRunEndsFailed TestSandboxNetworkFromInside)
readonly PROFILES_TESTS=(TestOpenRouterProfileThroughMock TestBedrockProfileThroughMock TestCombinedProfileThroughMock TestSelfHostedModelThroughMock TestReasoningEffortReachesTheModel TestProfileDeploymentFileDeclaresAnAgent TestProfileKeepsSubscription TestProfileAppliesOnlyWhatIsDeclared TestProfileRefusesBeforeChanging)
# failures: TestDeadBackendFailsTask breaks inference and puts the mock back when it ends. TestProfileSwapRestores
# runs after it and checks that applying the mock profile points every model at the mock.
readonly FAILURES_TESTS=(TestRefusedModelCalls TestDeadBackendFailsTask TestProfileSwapRestores TestOrchestratorFailedInvocationKeepsReference TestOrchestratorLabelsRefusedModelCall TestInferenceResilience)
readonly RUNS_TESTS=(TestPerRequestResendAfterRecreate TestPerRequestEffortThroughGateway TestPerRequestTaskOutlivesItsAgent TestPerRequestRunThroughGateway TestRunSessionsListedOnlyToTheirCaller TestPerRequestBranchRefThroughGateway TestPerRequestAgentCannotBeNamed TestPerRequestAgentsAreMCPOnly TestPerRequestSessionAfterAgentDeleted TestPerRequestAgentFinalizerRemoval TestPerRequestRefusals TestPerRequestEffortAdmission)
readonly TASKS_TESTS=(TestCancelTaskThroughGateway TestOrchestratorGateway TestListRunsThroughGateway TestParallelRunsOverlap TestOutputSchemaThroughGateway TestTaskRedeliveryRunsTheModelOnce TestReviewLostAckRecoveryDispatchesOnce TestPersonasThroughGateway)
# build, limits and pool: the release's build agent, with build switched on for these shards alone, on the image
# each one built. They run that image in sandboxes. Each test skips itself unless DRYDOCK_E2E_BUILD_IMAGE is set,
# which only these shards do. None calls t.Parallel. Shard build kills the worker, last of all.
readonly BUILD_TESTS=(TestBuildHarnessProof TestBuildSandboxHoldsNoCredential TestBuildAgentEgress TestReviewAgentsHaveNoShellBesideBuild TestOnlyBuildAgentsUseTheBuildHarness TestBuildAgentRunsThroughGateway TestBuildAgentAdmission TestCrashedBuildRunEndsFailed)
# limits and pool hold what takes longest to observe, so that no shard waits for all of it: the shell's limits;
# then the worker's memory and, after it, a full worker pool.
readonly LIMITS_TESTS=(TestBuildShellLimits)
readonly POOL_TESTS=(TestBuildFilesAndMemory TestBuildFullWorkerPool)
# UNINSTALL_TEST removes the release. It skips itself unless DRYDOCK_E2E_UNINSTALL=true, which only shard
# cluster sets, in a run of its own.
readonly UNINSTALL_TEST=TestControllerPolicySurvivesChartUninstall

KUBECTL=""
HELM=""
KIND=""
JQ=""
run_key=""
scratch=""
test_baseline=""
verify_on_exit=0
overlay=""
private_values=""
forward_pid=""
# The cache warm-up of up: the process groups of its two lanes, and the directory of its logs.
warm_lanes=""
warm_dir=""

# The verified tools, called by name below.
kubectl() { "$KUBECTL" "$@"; }
helm() { "$HELM" "$@"; }
jq() { "$JQ" "$@"; }
kind() { env "PATH=$SYSTEM_PATH:$DOCKER_DIRS" "$KIND" "$@"; }

ci_only() {
  [ "${CI:-}" = true ] && [ "${GITHUB_ACTIONS:-}" = true ] &&
    [ "${RUNNER_ENVIRONMENT:-}" = github-hosted ] &&
    [ -n "${GITHUB_WORKSPACE:-}" ] && [ "$(cd "$GITHUB_WORKSPACE" && pwd -P)" = "$(cd "$ROOT" && pwd -P)" ] &&
    [[ "${GITHUB_RUN_ID:-}:${GITHUB_RUN_ATTEMPT:-}:${GITHUB_JOB:-}" =~ ^[0-9]+:[0-9]+:e2e$ ]] &&
    [ -z "${DOCKER_HOST:-}${DOCKER_CONTEXT:-}" ] ||
    die "the orchestration fixture requires a GitHub-hosted e2e runner with local Docker"
  run_key="$GITHUB_RUN_ID:$GITHUB_RUN_ATTEMPT:$GITHUB_JOB"
  use_docker_path
  use_docker_host
}

# ci_env: the GitHub Actions variables a child that checks for the hosted fixture needs, as NAME=VALUE.
ci_env() {
  local name
  for name in $CI_VARS; do
    printf '%s=%s\n' "$name" "${!name}"
  done
}

# warm NAME COMMAND...: runs COMMAND, which only fills a cache, without the kubeconfig and with its output in
# a log of its own. A failure, a die included, goes no further: it leaves NAME.unfinished for finish_warmup.
warm() {
  local name="$1"
  shift
  if (
    export -n KUBECONFIG
    "$@"
  ) >"$warm_dir/$name.log" 2>&1; then
    rm -f "$warm_dir/$name.unfinished"
  fi
}

# warm_mock: the build of Makefile's image-load, untagged.
warm_mock() {
  local arch
  check_image_sources "mock LLM image" go.mod go.sum cmd/mock-llm internal/mockllm
  arch="$(docker version --format '{{.Server.Arch}}')" || die "docker did not report the server's arch"
  case "$arch" in
    aarch64 | arm64) arch=arm64 ;;
    x86_64 | amd64) arch=amd64 ;;
    *) die "unsupported Docker server arch: $arch" ;;
  esac
  docker build --platform "linux/$arch" .
}

# warm_image NAME: the build of build_image in local-gateway.sh, untagged.
warm_image() {
  docker build --provenance=false --sbom=false -q -f "$ROOT/images/$1/Dockerfile" "$ROOT"
}

# warm_test_binary PACKAGE [FLAG...]: compiles the test binary of PACKAGE with the go, the build environment and
# the build tags of the test step, and throws the binary away.
warm_test_binary() {
  local package="$1"
  shift
  use_go
  check_build_files -test "$@" "$package"
  env -i "${GO_ENV[@]}" "$GO" -C "$ROOT" test -c -o /dev/null "$@" "$package"
}

warm_images() {
  warm mock warm_mock
  warm orchestration-filter warm_image orchestration-filter
  warm snapshot-store warm_image snapshot-store
}

warm_test_binaries() {
  warm gatewayreview warm_test_binary ./test/gatewayreview
  warm e2e warm_test_binary ./test/e2e -tags e2e
}

# start_warmup: runs the two lanes in the background. set -m gives each lane a process group of its own, so that
# the functions below reach docker, go and the compilers too, which can outlive the lane's shell.
start_warmup() {
  local name
  warm_dir="$(mktemp -d "$SCRATCH_HOME/warm.XXXXXX")"
  for name in $WARM_PARTS; do
    : >"$warm_dir/$name.log"
    : >"$warm_dir/$name.unfinished"
  done
  set -m
  warm_images </dev/null &
  warm_lanes="$!"
  warm_test_binaries </dev/null &
  warm_lanes="$warm_lanes $!"
  set +m
}

# lanes_end LIMIT: waits up to LIMIT seconds for every process of both lanes to end; fails if one has not.
lanes_end() {
  local lane end=$((SECONDS + $1))
  for lane in $warm_lanes; do
    while kill -0 -- "-$lane" 2>/dev/null; do
      [ "$SECONDS" -lt "$end" ] || return 1
      sleep 0.2
    done
  done
}

signal_lanes() {
  local lane
  for lane in $warm_lanes; do
    kill "-$1" -- "-$lane" 2>/dev/null || true
  done
}

# stop_warmup: ends what is left of the warm-up, with KILL if TERM has not done it in about three seconds. GitHub
# kills a cancelled step about ten seconds after its first signal.
stop_warmup() {
  signal_lanes TERM
  if ! lanes_end 3; then
    signal_lanes KILL
    lanes_end 3 || true
  fi
  warm_lanes=""
}

# finish_warmup: waits for the warm-up, stops it after WARM_LIMIT seconds, and logs each part that did not
# complete.
finish_warmup() {
  local name
  if ! lanes_end "$WARM_LIMIT"; then
    log "warning: the cache warm-up still ran $WARM_LIMIT seconds after make up; stopping it"
    stop_warmup
  fi
  warm_lanes=""
  for name in $WARM_PARTS; do
    [ -e "$warm_dir/$name.unfinished" ] || continue
    log "warning: the cache warm-up of $name did not complete; the real step still builds it. The end of its log:"
    tail -n 20 "$warm_dir/$name.log" >&2
  done
}

# up_cleanup: up's EXIT trap. A second signal must not cut it short, and a directory that cannot be removed,
# which rm reports, must not change the exit status.
up_cleanup() {
  trap '' INT TERM
  stop_warmup
  remove_private_dirs || true
}

# up SHARD: only shard main runs a test that uses metrics-server (TestMetricsServer).
up() {
  local existing baseline_tmp rc=0 verify_rc=0 metrics=""
  [ "$1" = main ] || metrics=DRYDOCK_UP_METRICS_SERVER=skip
  [ ! -e "$ROOT/.kube" ] && [ ! -e "$ROOT/infra/kind/terraform.tfstate" ] ||
    die "the orchestration fixture requires a fresh checkout"
  existing="$(docker ps -aq --filter "label=io.x-k8s.kind.cluster=$CLUSTER")" ||
    die "could not check for an existing kind cluster"
  [ -z "$existing" ] || die "a kind cluster named $CLUSTER already exists"
  baseline_tmp="$SCRATCH_HOME/host-kubeconfig.baseline"
  "$ROOT/hack/host-kubeconfig.sh" record "$baseline_tmp"
  printf 'owned=true\n' >>"${GITHUB_OUTPUT:?GitHub step output path required}"
  check_filter_files
  check_snapshot_files
  check_gateway_test_files
  trap up_cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  start_warmup
  INFERENCE_PROFILE=mock make up ${metrics:+"$metrics"} || rc=$?
  [ "$rc" -ne 0 ] || finish_warmup
  "$ROOT/hack/host-kubeconfig.sh" verify "$baseline_tmp" || verify_rc=$?
  [ "$rc" -eq 0 ] || exit "$rc"
  [ "$verify_rc" -eq 0 ] || exit "$verify_rc"
  cp "$baseline_tmp" "$KUBECONFIG_BASELINE"
  chmod 600 "$KUBECONFIG_BASELINE"
  printf '%s\n' "$run_key" >"$MARKER"
}

require_owned_cluster() {
  local endpoint
  [ -f "$MARKER" ] && [ "$(<"$MARKER")" = "$run_key" ] ||
    die "the fresh kind cluster was not created by this CI job"
  [ -f "$KUBECONFIG_BASELINE" ] && [ ! -L "$KUBECONFIG_BASELINE" ] ||
    die "the host kubeconfig baseline from up is missing"
  endpoint="$(docker port drydock-control-plane 6443/tcp)" || die "the local kind API endpoint was not found"
  [[ "$endpoint" =~ ^127\.0\.0\.1:[0-9]+$ ]] || die "the local kind API endpoint is not on loopback"
  # use_cluster_kubeconfig accepts only https://127.0.0.1:PORT; it must be this container's.
  grep -Fqx "    server: https://$endpoint" "$KUBECONFIG" ||
    die "the generated kubeconfig must identify the local CI kind cluster"
}

# builds_agent SHARD: whether SHARD builds the build agent's image and installs the fixture with build agents on.
builds_agent() {
  case "$1" in
    build | limits | pool) return 0 ;;
    *) return 1 ;;
  esac
}

# install_fixture SHARD IMAGE: IMAGE is the build agent's image by digest where builds_agent SHARD, else empty.
install_fixture() {
  local shard="$1" image="$2"
  local personas=(-f charts/drydock/personas/review.yaml -f charts/drydock/personas/triage.yaml
    -f charts/drydock/personas/security-verify.yaml)
  docker build -f images/orchestration-filter/Dockerfile -t "$IMAGE" .
  kind load docker-image "$IMAGE" --name "$CLUSTER"
  docker build -f images/snapshot-store/Dockerfile -t "$STORE_IMAGE" .
  kind load docker-image "$STORE_IMAGE" --name "$CLUSTER"
  openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=localhost -addext subjectAltName=DNS:localhost \
    -keyout "$scratch/tls.key" -out "$scratch/tls.crt" 2>"$scratch/openssl.log" ||
    die "could not generate the ephemeral gateway certificate"
  kubectl -n "$NS" create secret tls drydock-e2e-orchestration-tls --cert "$scratch/tls.crt" --key "$scratch/tls.key"
  rm -f "$scratch/tls.key"
  kubectl -n "$NS" create serviceaccount "$OWNER"
  kubectl -n "$NS" create serviceaccount "$OTHER"

  overlay="$scratch/orchestration.yaml"
  {
    printf 'orchestration:\n  enabled: true\n  hostname: localhost\n  tlsSecretRef: drydock-e2e-orchestration-tls\n'
    [ "$shard" != sweep ] || printf '  runStartMinutes: 2\n'
    printf '  publicPort: %s\n  filterImage: %s\n  snapshotImage: %s\n  allowedSubjects:\n' "$FIXTURE_PORT" "$IMAGE" "$STORE_IMAGE"
    printf '    - system:serviceaccount:kagent:%s\n' "$OWNER" "$OTHER" "$ORCHESTRATOR"
    printf '  allowedAgents:\n'
    printf '    - %s\n' review triage sample security-review security-verify security-audit-max e2e-claude-sonnet-5-5 e2e-claude-haiku-5-5
    # Shard build applies this Agent by hand, beside the release's build agent, which needs no entry.
    [ "$shard" != build ] || printf '    - %s\n' e2e-build-warm
    # The smallest patch limit the chart takes, so that a small change is over it.
    ! builds_agent "$shard" || printf 'build:\n  enabled: true\n  image: %s\n  maxPatchKiB: 4\n' "$image"
  } >"$overlay"
  # A private repository list takes exactly one caller, and this fixture admits three, so the synthetic entry
  # and that caller go in a file of their own, which TestPrivateRepository applies for its duration. The
  # Secret is never created.
  private_values="$scratch/private-repositories.yaml"
  {
    printf 'orchestration:\n  allowedSubjects:\n    - system:serviceaccount:kagent:%s\n' "$ORCHESTRATOR"
    printf '  privateRepositories:\n    drydock-e2e/private-fixture: {secretName: drydock-e2e-git-read}\n'
  } >"$private_values"
  check_chart_files
  # security-review and security-audit-max are admitted above but not installed here: no check in this fixture
  # calls them. security-review's model is claude-opus-5-6, which the mock profile serves, the same as
  # security-verify's. security-audit-max needs an OpenRouter model, so the OpenRouter e2e run installs it.
  ! builds_agent "$shard" || personas+=(-f charts/drydock/personas/build.yaml)
  helm -n "$INFERENCE_NS" upgrade drydock charts/drydock --reset-then-reuse-values -f "$overlay" \
    "${personas[@]}" --server-side=true --force-conflicts
}

require_denied() {
  local account="$1" verdict rc=0
  shift
  verdict="$(kubectl -n "$NS" auth can-i --as="system:serviceaccount:$NS:$account" \
    --as-group=system:authenticated --as-group=system:serviceaccounts --as-group="system:serviceaccounts:$NS" "$@" 2>/dev/null)" ||
    rc=$?
  [ "$rc" -eq 1 ] && [ "$verdict" = no ] || die "expected ordinary ServiceAccount denial for $*"
}

require_scoped_callers() {
  local account
  for account in "$OWNER" "$OTHER"; do
    require_denied "$account" get pods --subresource=portforward
    require_denied "$account" create pods --subresource=portforward
    require_denied "$account" create pods
    require_denied "$account" create serviceaccounts --subresource=token
    require_denied "$account" get services/kagent-controller --subresource=proxy
    require_denied "$account" create services/kagent-controller --subresource=proxy
    require_denied "$account" get pods --subresource=proxy
    require_denied "$account" create pods --subresource=proxy
  done
}

open_gateway() {
  local deadline=$((SECONDS + 30))
  kubectl -n "$NS" port-forward --address 127.0.0.1 svc/orchestration "$FIXTURE_PORT:443" >"$scratch/forward.log" 2>&1 &
  forward_pid=$!
  until grep -Fxq "Forwarding from 127.0.0.1:$FIXTURE_PORT -> 443" "$scratch/forward.log"; do
    kill -0 "$forward_pid" 2>/dev/null && [ "$SECONDS" -lt "$deadline" ] ||
      die "the loopback orchestration Gateway tunnel did not become ready"
    sleep 1
  done
}

# check_gateway_test_files: exits when go.mod, go.sum, test/gatewayreview or its in-repo dependencies hold a
# file git does not track, ignored or not: go test ./test/gatewayreview would compile such a file with
# minted ServiceAccount tokens in its environment. git runs as in check_filter_files.
check_gateway_test_files() {
  local extra
  command -v git >/dev/null 2>&1 || die "git not found; it is needed to check that test/gatewayreview builds from tracked files only"
  extra="$(git -c core.attributesFile=/dev/null -c core.excludesFile=/dev/null -c core.hooksPath=/dev/null -c core.fsmonitor=false \
    -C "$ROOT" --work-tree="$ROOT" ls-files -o -z -- go.mod go.sum test/gatewayreview internal/prreview internal/secretrules internal/orchestration | tr '\0' '\n')" ||
    die "git cannot list the files test/gatewayreview builds from; is $ROOT a git work tree?"
  [ -z "$extra" ] || die "the gateway acceptance test sources hold files git does not track (untracked or ignored); go test would compile them. Remove them or commit them:
$(printf '%s\n' "$extra" | head -n 20)"
}

# gateway_go_test LOG OWNER_TOKEN OTHER_TOKEN NAME=VALUE... -- GO-TEST-ARGS...: runs go test in an explicit
# environment (use_go's, the CI variables, the gateway's origin and CA, and the given variables), its output
# also in LOG. Optional owner and other tokens travel over stdin from bash's builtin printf rather than
# through env's argument list, so neither token appears in any child's argv.
gateway_go_test() {
  local log="$1" tok_owner="$2" tok_other="$3" vars=()
  shift 3
  while [ "$1" != -- ]; do
    vars+=("$1")
    shift
  done
  shift
  # shellcheck disable=SC2046 # one NAME=VALUE per line, no spaces in the values
  printf '%s\n%s\n' "$tok_owner" "$tok_other" |
    env -i "${GO_ENV[@]}" $(ci_env) "DRYDOCK_GATEWAY_URL=https://localhost:$FIXTURE_PORT" \
      "DRYDOCK_GATEWAY_CA=$scratch/tls.crt" "${vars[@]}" \
      /bin/bash -p -c '
        set -e
        IFS= read -r DRYDOCK_GATEWAY_TOKEN
        IFS= read -r DRYDOCK_GATEWAY_OTHER_TOKEN
        [ -z "$DRYDOCK_GATEWAY_TOKEN" ] || export DRYDOCK_GATEWAY_TOKEN
        [ -z "$DRYDOCK_GATEWAY_OTHER_TOKEN" ] || export DRYDOCK_GATEWAY_OTHER_TOKEN
        exec "$@" </dev/null
      ' _ "$GO" -C "$ROOT" test "$@" | tee "$log"
  tok_owner=""
  tok_other=""
}

seed_other_review() {
  local result="$scratch/control.json" task context
  gateway_go_test "$scratch/seed.log" "" "$other_token" DRYDOCK_GATEWAY_REVIEW=mock \
    "DRYDOCK_GATEWAY_CI_SEED_PATH=$result" -- -count=1 -v -run '^TestGatewayReviewSeedControl$' ./test/gatewayreview
  task="$(jq -er '.id' "$result")" || die "the MCP control review did not return a task"
  context="$(jq -er '.contextId' "$result")" || die "the MCP control review did not return a context"
  other_task="$task"
  other_context="$context"
  verify_access_logs "$scratch/seed.log" '["/mcp"]' "the MCP control invocation"
}

verify_access_logs() {
  local log_file="$1" paths="$2" operation="$3" id deadline=$((SECONDS + 30))
  id="$(awk '/Gateway access-log correlation ID drydock-acceptance-/ {print $NF}' "$log_file")"
  [[ "$id" =~ ^drydock-acceptance-[a-f0-9]{32}$ ]] || die "the verifier did not report one valid correlation ID"
  until kubectl -n "$NS" logs -l gateway.networking.k8s.io/gateway-name=orchestration --tail=-1 |
    jq -Ren --arg id "$id" --argjson paths "$paths" '
      [inputs | fromjson? | (.fields // .) | select(.drydock_acceptance_id == $id and .["http.status"] == 200)
       | .drydock_path] | ($paths - . | length) == 0
    ' >/dev/null; do
    [ "$SECONDS" -lt "$deadline" ] || die "Gateway access logs did not show $operation for $id"
    sleep 1
  done
  log "confirmed $operation in Gateway access logs for $id"
}

cleanup() {
  owner_token=""
  renewed_owner_token=""
  other_token=""
  if [ "$verify_on_exit" -eq 1 ]; then
    if [ -f "$KUBECONFIG_BASELINE" ] && [ ! -L "$KUBECONFIG_BASELINE" ]; then
      "$ROOT/hack/host-kubeconfig.sh" verify --real-only "$KUBECONFIG_BASELINE" || true
    fi
    [ -z "$test_baseline" ] || "$ROOT/hack/host-kubeconfig.sh" verify "$test_baseline" || true
  fi
  if [ -n "$forward_pid" ]; then
    kill "$forward_pid" 2>/dev/null || true
    wait "$forward_pid" 2>/dev/null || true
  fi
  [ -z "$scratch" ] || rm -rf "$scratch"
  remove_private_dirs
}

# mint TTL ACCOUNT: prints a TokenRequest token for a test caller; kubectl's own errors go to stderr.
mint() {
  kubectl -n "$NS" create token "$2" --audience="$AUDIENCE" --duration="$1"
}

# gateway_acceptance: the three gateway acceptance runs and their access-log checks (shard main). It mints
# the two test callers' tokens and drops them before it returns.
gateway_acceptance() {
  local owner_token renewed_owner_token="" other_token other_task other_context
  owner_token="$(mint 15m "$OWNER")"
  other_token="$(mint 20m "$OTHER")"
  local token_re='^[[:alnum:]_.-]+$'
  [[ "$owner_token" =~ $token_re && "$other_token" =~ $token_re && "$owner_token" != "$other_token" ]] ||
    die "expected two distinct ServiceAccount tokens"
  seed_other_review
  gateway_go_test "$scratch/acceptance.log" "$owner_token" "$other_token" \
    DRYDOCK_GATEWAY_REVIEW=mock DRYDOCK_GATEWAY_CI_MOCK=true \
    "DRYDOCK_GATEWAY_OTHER_TASK_ID=$other_task" "DRYDOCK_GATEWAY_OTHER_CONTEXT_ID=$other_context" \
    "DRYDOCK_GATEWAY_CI_OWNER_REF_PATH=$scratch/owner.json" \
    -- -count=1 -v -run '^TestGatewayReviewAcceptance$' ./test/gatewayreview
  jq -e 'all(.id, .contextId, .messageId; type == "string" and length > 0)' "$scratch/owner.json" >/dev/null ||
    die "the gateway acceptance run did not record its owner task handoff"
  renewed_owner_token="$(mint 15m "$OWNER")"
  [[ "$renewed_owner_token" =~ $token_re && "$renewed_owner_token" != "$owner_token" && "$renewed_owner_token" != "$other_token" ]] ||
    die "expected a renewed distinct ServiceAccount token for the owner"
  owner_token="$renewed_owner_token"
  renewed_owner_token=""
  gateway_go_test "$scratch/history.log" "$owner_token" "$other_token" \
    DRYDOCK_GATEWAY_REVIEW=mock DRYDOCK_GATEWAY_CI_MOCK=true \
    "DRYDOCK_GATEWAY_OTHER_TASK_ID=$other_task" "DRYDOCK_GATEWAY_OTHER_CONTEXT_ID=$other_context" \
    "DRYDOCK_GATEWAY_CI_OWNER_REF_PATH=$scratch/owner.json" \
    -- -count=1 -v -run '^TestGatewayReviewHistoryCompleteness$' ./test/gatewayreview
  # The two-caller tests, of workspace runs and of stopping a run, get fresh tokens that outlive them: the
  # workspace one waits for a sandbox to clone from github.com. Both skip unless
  # DRYDOCK_GATEWAY_CI_WORKSPACE=true, which only this fixture sets.
  owner_token="$(mint 30m "$OWNER")"
  other_token="$(mint 30m "$OTHER")"
  [[ "$owner_token" =~ $token_re && "$other_token" =~ $token_re && "$owner_token" != "$other_token" ]] ||
    die "expected two distinct ServiceAccount tokens for the two-caller tests"
  gateway_go_test "$scratch/workspace.log" "$owner_token" "$other_token" \
    DRYDOCK_GATEWAY_REVIEW=mock DRYDOCK_GATEWAY_CI_MOCK=true DRYDOCK_GATEWAY_CI_WORKSPACE=true \
    -- -count=1 -v -timeout 20m -run '^TestGateway(Workspace|Cancel)TwoCallers$' ./test/gatewayreview
  owner_token=""
  other_token=""
  verify_access_logs "$scratch/acceptance.log" '["/mcp","/agents/kagent/review"]' "successful A2A and MCP requests"
  verify_access_logs "$scratch/history.log" '["/mcp","/agents/kagent/review"]' "history completeness and MCP contract checks"
}

# run_e2e SELECTOR LOG [NAME=VALUE...]: make e2e through the gateway, SELECTOR being its DRYDOCK_E2E_RUN or
# DRYDOCK_E2E_SKIP word, its output also in LOG; host_baseline is the caller's. make e2e holds no token. Its
# tools are the .bin ones by name, as for every recipe without a secret, and its kubeconfig is the
# repository's, which make up wrote. The recipe runs go by name, so the directory of the go use_go verified
# comes first: a system go (older, on a runner image) must not win.
run_e2e() {
  local selector="$1" log="$2"
  shift 2
  # shellcheck disable=SC2046 # one NAME=VALUE per line, no spaces in the values
  env -i "${GO_ENV[@]}" "PATH=${GO%/*}:$SYSTEM_PATH:$DOCKER_DIRS" $(ci_env) "DOCKER_HOST=$DOCKER_HOST" \
    "DOCKER_CONFIG=$DOCKER_CONFIG" "DRYDOCK_GATEWAY_URL=https://localhost:$FIXTURE_PORT" \
    "DRYDOCK_GATEWAY_CA=$scratch/tls.crt" "DRYDOCK_E2E_ORCHESTRATION_VALUES=$overlay" \
    "DRYDOCK_E2E_PRIVATE_VALUES=$private_values" \
    "DRYDOCK_HOST_KUBECONFIG_BASELINE=$host_baseline" "$selector" "$@" \
    make e2e | tee "$log"
}

# passed NAME LOG: go test passes when -run matches nothing and when the test skips, so every shard but main
# asks for the test's own PASS line.
passed() {
  grep -q "^--- PASS: $1 (" "$2"
}

# shard_tests SHARD: prints the tests that SHARD's selector names, one a line: the shard's own or, for main,
# which skips them, those of every other shard.
shard_tests() {
  case "$1" in
    main) printf '%s\n' "${SWEEP_TESTS[@]}" "${CLUSTER_TESTS[@]}" "${PROFILES_TESTS[@]}" \
      "${FAILURES_TESTS[@]}" "${RUNS_TESTS[@]}" "${TASKS_TESTS[@]}" "${BUILD_TESTS[@]}" \
      "${LIMITS_TESTS[@]}" "${POOL_TESTS[@]}" ;;
    sweep) printf '%s\n' "${SWEEP_TESTS[@]}" ;;
    cluster) printf '%s\n' "${CLUSTER_TESTS[@]}" ;;
    profiles) printf '%s\n' "${PROFILES_TESTS[@]}" ;;
    failures) printf '%s\n' "${FAILURES_TESTS[@]}" ;;
    runs) printf '%s\n' "${RUNS_TESTS[@]}" ;;
    tasks) printf '%s\n' "${TASKS_TESTS[@]}" ;;
    build) printf '%s\n' "${BUILD_TESTS[@]}" ;;
    limits) printf '%s\n' "${LIMITS_TESTS[@]}" ;;
    pool) printf '%s\n' "${POOL_TESTS[@]}" ;;
  esac
}

# build_agent_image: builds the build agent's image, pushes it to the local registry and prints it by digest.
build_agent_image() {
  local image
  image="$("$ROOT/hack/build-image.sh")" || die "the build agent's image could not be built"
  [[ "$image" =~ ^[0-9.]+:5000/drydock/build-agent@sha256:[a-f0-9]{64}$ ]] ||
    die "hack/build-image.sh did not print the image by its digest"
  printf '%s\n' "$image"
}

# shard_pattern SHARD: the -run pattern, for main the -skip pattern, that matches shard_tests exactly, ^(A|B)$.
shard_pattern() {
  local name pattern=""
  for name in $(shard_tests "$1"); do
    pattern="$pattern|$name"
  done
  printf '^(%s)$' "${pattern#|}"
}

# shard_unpassed SHARD LOG: prints the first of SHARD's tests with no PASS line in LOG, or nothing.
shard_unpassed() {
  local name
  for name in $(shard_tests "$1"); do
    passed "$name" "$2" || {
      printf '%s\n' "$name"
      return 0
    }
  done
}

# test_fixture SHARD: installs the fixture and runs SHARD's tests.
test_fixture() {
  local shard="$1" selector=DRYDOCK_E2E_SKIP host_baseline e2e_rc=0 verify_rc=0 unpassed build_image=""
  [ "$shard" = main ] || selector=DRYDOCK_E2E_RUN
  KUBECTL="$(trusted_tool kubectl)"
  HELM="$(trusted_tool helm)"
  KIND="$(trusted_tool kind)"
  JQ="$(trusted_tool jq)"
  require_cmd openssl "install openssl"
  trap cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  scratch="$(mktemp -d "$SCRATCH_HOME/orchestration.XXXXXX")"
  test_baseline="$scratch/host-kubeconfig.baseline"
  "$ROOT/hack/host-kubeconfig.sh" record "$test_baseline"
  verify_on_exit=1
  use_go
  check_filter_files
  check_snapshot_files
  check_gateway_test_files
  use_cluster_kubeconfig
  require_owned_cluster
  "$ROOT/hack/host-kubeconfig.sh" verify --real-only "$KUBECONFIG_BASELINE"
  "$ROOT/hack/host-kubeconfig.sh" verify "$test_baseline"
  host_baseline="$("$ROOT/hack/host-kubeconfig.sh" print-real "$KUBECONFIG_BASELINE")"
  require_mock_models
  # Revision 1 is profile.sh's install, revision 2 the local gateway's upgrade (local-gateway.sh); the
  # fixture's own upgrade replaces the local gateway's certificate, image and callers.
  helm -n "$INFERENCE_NS" status drydock -o json |
    jq -e '.version == 2 and .info.status == "deployed"' >/dev/null ||
    die "the orchestration fixture requires the freshly deployed drydock release"

  ! builds_agent "$shard" || build_image="$(build_agent_image)"
  install_fixture "$shard" "$build_image"
  wait_for_gateway
  kubectl -n "$NS" wait --for=condition=Ready agent/review --timeout=10m ||
    die "the review agent did not become ready"
  kubectl -n "$NS" wait --for=condition=Ready agent/triage --timeout=10m ||
    die "the triage agent did not become ready"
  kubectl -n "$NS" wait --for=condition=Ready agent/security-verify --timeout=10m ||
    die "the security-verify agent did not become ready"
  require_scoped_callers
  require_mock_models
  open_gateway
  [ "$shard" != main ] || gateway_acceptance
  "$ROOT/hack/host-kubeconfig.sh" verify --real-only "$KUBECONFIG_BASELINE"
  "$ROOT/hack/host-kubeconfig.sh" verify "$test_baseline"
  run_e2e "$selector=$(shard_pattern "$shard")" "$scratch/e2e.log" \
    ${build_image:+"DRYDOCK_E2E_BUILD_IMAGE=$build_image"} || e2e_rc=$?
  # UNINSTALL_TEST destroys the release, so it runs last, in a run of its own, and only once every test of
  # shard cluster ran and passed.
  if [ "$shard" = cluster ] && [ "$e2e_rc" -eq 0 ] && [ -z "$(shard_unpassed cluster "$scratch/e2e.log")" ]; then
    run_e2e "DRYDOCK_E2E_RUN=^$UNINSTALL_TEST\$" "$scratch/uninstall.log" DRYDOCK_E2E_UNINSTALL=true || e2e_rc=$?
  fi
  verify_on_exit=0
  "$ROOT/hack/host-kubeconfig.sh" verify --real-only "$KUBECONFIG_BASELINE" || verify_rc=$?
  "$ROOT/hack/host-kubeconfig.sh" verify "$test_baseline" || verify_rc=$?
  [ "$e2e_rc" -eq 0 ] || exit "$e2e_rc"
  [ "$verify_rc" -eq 0 ] || exit "$verify_rc"
  [ "$shard" != main ] || return 0
  unpassed="$(shard_unpassed "$shard" "$scratch/e2e.log")"
  [ -z "$unpassed" ] || die "$unpassed did not run and pass"
  [ "$shard" != cluster ] || passed "$UNINSTALL_TEST" "$scratch/uninstall.log" || die "$UNINSTALL_TEST did not run and pass"
}

cd "$ROOT" || exit 1
ci_only
case "${1:-}" in
  up)
    case "${2:-}" in
      main | sweep | cluster | profiles | failures | runs | tasks | build | limits | pool) up "$2" ;;
      *) die "usage: orchestration-kind.sh up main|sweep|cluster|profiles|failures|runs|tasks|build|limits|pool" ;;
    esac
    ;;
  test)
    case "${2:-}" in
      main | sweep | cluster | profiles | failures | runs | tasks | build | limits | pool) test_fixture "$2" ;;
      *) die "usage: orchestration-kind.sh test main|sweep|cluster|profiles|failures|runs|tasks|build|limits|pool" ;;
    esac
    ;;
  *) die "usage: orchestration-kind.sh up|test main|sweep|cluster|profiles|failures|runs|tasks|build|limits|pool" ;;
esac
