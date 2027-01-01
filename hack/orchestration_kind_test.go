package hack_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/e2eguard"
)

const kindFixtureScript = "orchestration-kind.sh"
const testCorrelation = "drydock-acceptance-0123456789abcdef0123456789abcdef"
const seedCorrelation = "drydock-acceptance-00000000000000000000000000000002"
const historyCorrelation = "drydock-acceptance-00000000000000000000000000000003"

// buildImageByDigest is what the fixture's build-image.sh prints, unless a case writes build-image-output.
const buildImageByDigest = "172.18.0.5:5000/drydock/build-agent@sha256:" +
	"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// newKindFixture runs orchestration-kind.sh with the shared fixture: verified stubs of kubectl, helm, kind
// and jq in .bin, docker, make, openssl and curl stubs in the system directories, and go in GO_DIRS.
func newKindFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, kindFixtureScript, "gateway-client.sh", "host-kubeconfig.sh", "lib-mock-guard.sh")
	f.gitInit(t)
	// The build shards run build-image.sh, which has tests of its own: a stub stands for it here.
	writeFile(t, filepath.Join(f.root, "hack", "build-image.sh"), "#!/bin/sh\nREC='"+f.rec+"'\n. \"$REC/rec.sh\"\nrecord \"$@\"\n"+
		"[ ! -f \"$REC/build-image-fails\" ] || exit 1\n"+
		"cat \"$REC/build-image-output\" 2>/dev/null || echo '"+buildImageByDigest+"'\n", 0o700)
	f.trusted(t, "jq", `exec "`+realJQ(t)+`" "$@"`)
	f.trusted(t, "kubectl", kindKubectlStub)
	f.trusted(t, "helm", `
case "$*" in
  *" get values "*) printf '{"subscription":{"enabled":%s}}\n' "${SUBSCRIPTION:-false}" ;;
  *" status "*) echo "{\"version\":${RELEASE_VERSION:-2},\"info\":{\"status\":\"deployed\"}}" ;;
  *" upgrade "*)
    case "$*" in *" -f charts/drydock/personas/review.yaml "*) ;; *) exit 64 ;; esac
    case "$*" in *" -f charts/drydock/personas/triage.yaml "*) ;; *) exit 64 ;; esac
    case "$*" in *" -f charts/drydock/personas/security-verify.yaml "*) ;; *) exit 64 ;; esac
    # security-review is not installed by this fixture: nothing in it calls that persona.
    case "$*" in *personas/security-review.yaml*) exit 64 ;; esac ;;
  *) exit 64 ;;
esac`)
	f.trusted(t, "kind", `case "$1" in
  get) cat <<'KUBECONFIG_EOF'
`+kubeconfigBody+`KUBECONFIG_EOF
    ;;
  load) case "$*" in
      "load docker-image drydock/orchestration-filter:ci --name drydock") ;;
      "load docker-image drydock/snapshot-store:ci --name drydock") ;;
      *) exit 64 ;;
    esac ;;
  *) exit 64 ;;
esac`)
	f.stub(t, "docker", `
case "$1" in
  ps) [ "${EXISTING_KIND:-}" != yes ] || echo existing ;;
  port) echo "${API_ENDPOINT:-127.0.0.1:34567}" ;;
  version) echo arm64 ;;
  build) ;;
  *) exit 64 ;;
esac`)
	f.stub(t, "make", `
case "$1" in
  up)
    [ "$INFERENCE_PROFILE" = mock ] || exit 64
    mkdir -p "$ROOT/.kube"
    ;;
  e2e)
    command -v go > "$REC/e2e-go"
    printf '%s\n' "$PATH" > "$REC/e2e-path"
    printf '%s\n' "${DRYDOCK_HOST_KUBECONFIG_BASELINE:-}" > "$REC/e2e-baseline"
    printf '%s\n' "${DRYDOCK_E2E_BUILD_IMAGE-unset}" >> "$REC/e2e-build-image"
    printf 'run=%s skip=%s uninstall=%s\n' "${DRYDOCK_E2E_RUN-unset}" "${DRYDOCK_E2E_SKIP-unset}" \
      "${DRYDOCK_E2E_UNINSTALL-unset}" >> "$REC/e2e-runs"
    # What go test -v prints: for each test -run names, its PASS line or the lines a case chose for it.
    asked="${DRYDOCK_E2E_RUN-}"
    asked="${asked#^}"
    asked="${asked%\$}"
    asked="${asked#(}"
    asked="${asked%)}"
    for name in $(printf '%s' "$asked" | tr '|' ' '); do
      if [ -f "$REC/e2e-output-$name" ]; then
        cat "$REC/e2e-output-$name"
      else
        echo "--- PASS: $name (364.00s)"
      fi
    done
    [ -f "$REC/triage-ready" ] || exit 1
    [ -f "$REC/security-verify-ready" ] || exit 1
    cp "$DRYDOCK_E2E_ORCHESTRATION_VALUES" "$REC/e2e-values.yaml"
    cp "$DRYDOCK_E2E_PRIVATE_VALUES" "$REC/e2e-private-values.yaml"
    case "${DRYDOCK_HOST_KUBECONFIG_BASELINE:-}" in
      absent|file:*) ;;
      *) exit 66 ;;
    esac
    [ "$DRYDOCK_GATEWAY_URL" = https://localhost:18443 ] && [ -f "$DRYDOCK_GATEWAY_CA" ] &&
      [ -z "${DRYDOCK_GATEWAY_TOKEN+x}${DRYDOCK_GATEWAY_OTHER_TOKEN+x}${SSL_CERT_FILE+x}${CURL_CA_BUNDLE+x}" ] &&
      [ -z "${DRYDOCK_GATEWAY_OTHER_TASK_ID+x}${DRYDOCK_GATEWAY_OTHER_CONTEXT_ID+x}${DRYDOCK_GATEWAY_CI_OWNER_REF_PATH+x}" ] &&
      [ "$(grep -c 'allowedAgents:' "$DRYDOCK_E2E_ORCHESTRATION_VALUES")" = 1 ] &&
      grep -Fxq '    - triage' "$DRYDOCK_E2E_ORCHESTRATION_VALUES" &&
      grep -Fxq '    - security-review' "$DRYDOCK_E2E_ORCHESTRATION_VALUES" &&
      grep -Fxq '    - security-verify' "$DRYDOCK_E2E_ORCHESTRATION_VALUES" &&
      grep -q 'e2e-claude-haiku-5-5' "$DRYDOCK_E2E_ORCHESTRATION_VALUES" &&
      grep -q 'system:serviceaccount:kagent:drydock-orchestrator' "$DRYDOCK_E2E_ORCHESTRATION_VALUES"
    ;;
  *) exit 64 ;;
esac`)
	f.stub(t, "openssl", `
case "$1" in
  req)
    while [ "$#" -gt 0 ]; do
      case "$1" in -keyout|-out) touch "$2"; shift ;; esac
      shift
    done
    ;;
  *) exit 64 ;;
esac`)
	f.stub(t, "curl", "exit 65")
	realEnv, err := exec.LookPath("env")
	require.NoError(t, err)
	f.stub(t, "env", `exec '`+realEnv+`' "$@"`)
	f.goStub(t, f.goDir(), "1.27.4", kindGoStub)
	// A checkout tracks go.mod, which the filter builds from (check_filter_files).
	gitRun(t, f.root, "add", "go.mod")
	gitRun(t, f.root, "commit", "-q", "-m", "go.mod")
	return f
}

const kindKubectlStub = `
case "$*" in
  *" get agentgatewaymodel "*)
    url="${MODEL_URL:-http://mock-llm.drydock-inference.svc.cluster.local:8080/v1}"
    status='"status":{"parents":[{"conditions":[{"type":"Accepted","status":"True","observedGeneration":1},{"type":"ResolvedRefs","status":"True","observedGeneration":1}]}]}'
    items=""
    for m in claude-opus-5-6 claude-sonnet-5-5 claude-haiku-5-5 ${EXTRA_MODEL:-}; do
      items="$items$(printf '{"metadata":{"name":"%s","generation":1},"spec":{"provider":"OpenAI","baseURL":"%s"},%s},' "$m" "$url" "$status")"
    done
    [ "${NO_DECISION_MODEL:-}" = yes ] ||
      items="$items$(printf '{"metadata":{"name":"jev-1-14","generation":1},"spec":{"provider":"%s","baseURL":"%s","custom":{"formats":[{"type":"%s"}]%s}},%s},' \
        "${DECISION_PROVIDER:-Custom}" "${DECISION_URL:-$url}" "${DECISION_FORMAT:-Decisions}" "${DECISION_CUSTOM_EXTRA:-}" "$status")"
    printf '{"items":[%s]}\n' "${items%,}" ;;
  *" get secret "*) ;;
  *" get harness.api.kagent.dev/claude-subscription "*) ;;
  *" create secret tls "*|*" create serviceaccount "*|*" rollout status "*) ;;
  *" get gateway "*)
    echo '{"metadata":{"generation":1},"status":{"conditions":[{"type":"Accepted","status":"True","observedGeneration":1},{"type":"Programmed","status":"True","observedGeneration":1}],"listeners":[{"name":"https","attachedRoutes":1,"conditions":[{"type":"ResolvedRefs","status":"True","observedGeneration":1}]}]}}' ;;
  *" get httproute "*)
    echo '{"metadata":{"generation":2},"status":{"parents":[{"parentRef":{"name":"orchestration","sectionName":"https"},"conditions":[{"type":"Accepted","status":"True","observedGeneration":2},{"type":"ResolvedRefs","status":"True","observedGeneration":2}]}]}}' ;;
  *" get svc orchestration "*) echo '{"spec":{"type":"ClusterIP","ports":[{"port":443}]}}' ;;
  "-n kagent wait --for=condition=Ready agent/review --timeout=10m")
    [ "${REVIEW_UNREADY:-}" != yes ] || exit 1
    touch "$REC/review-ready" ;;
  "-n kagent wait --for=condition=Ready agent/triage --timeout=10m")
    [ "${TRIAGE_UNREADY:-}" != yes ] || exit 1
    touch "$REC/triage-ready" ;;
  "-n kagent wait --for=condition=Ready agent/security-verify --timeout=10m")
    [ "${SECURITY_VERIFY_UNREADY:-}" != yes ] || exit 1
    touch "$REC/security-verify-ready" ;;
  *" auth can-i "*)
    if [ "${ALLOW_PORTFORWARD:-}" = yes ]; then echo yes; exit 0; fi
    echo no; exit 1 ;;
  *" port-forward --address 127.0.0.1 svc/orchestration 18443:443")
    echo 'Forwarding from 127.0.0.1:18443 -> 443'
    exec sleep 40 ;;
  *" create token drydock-e2e-owner "*"--duration=15m"*)
    if [ -f "$REC/owner-token-minted" ]; then
      echo "${RENEWED_OWNER_TOKEN:-caller-a-renewed.fixture}"
    else
      touch "$REC/owner-token-minted"
      echo caller-a.fixture
    fi ;;
  *" create token drydock-e2e-other "*"--duration=20m"*) echo caller-b.fixture ;;
  *" create token drydock-e2e-owner "*"--duration=30m"*) echo caller-a-workspace.fixture ;;
  *" create token drydock-e2e-other "*"--duration=30m"*) echo caller-b-workspace.fixture ;;
  *" logs -l gateway.networking.k8s.io/gateway-name=orchestration "*)
    echo "startup message"
    echo '{"fields":{"drydock_acceptance_id":"` + seedCorrelation + `","drydock_path":"/mcp","http.status":200}}'
    echo '{"fields":{"drydock_acceptance_id":"` + testCorrelation + `","drydock_path":"/mcp","http.status":200}}'
    echo '{"fields":{"drydock_acceptance_id":"` + testCorrelation + `","drydock_path":"/agents/kagent/review","http.status":200}}'
    echo '{"fields":{"drydock_acceptance_id":"` + historyCorrelation + `","drydock_path":"/mcp","http.status":200}}'
    echo '{"fields":{"drydock_acceptance_id":"` + historyCorrelation + `","drydock_path":"/agents/kagent/review","http.status":200}}' ;;
  *) exit 64 ;;
esac`

const kindGoStub = `
case " $* " in
  *" list "* | *" test -c "*)
    # The warm-up of up: check_build_files lists the package's directory, then go compiles its test binary,
    # with the same environment as the runs below and no token.
    [ "$GOFLAGS" = "" ] && [ "$GOWORK" = off ] && [ "$GOTOOLCHAIN" = local ] || exit 69
    [ -z "${DRYDOCK_GATEWAY_TOKEN+x}${DRYDOCK_GATEWAY_OTHER_TOKEN+x}" ] || exit 66
    case " $* " in *" list "*) for last in "$@"; do :; done; echo "$FIXTURE_ROOT/${last#./}" ;; esac
    exit 0 ;;
esac
[ -f "$REC/review-ready" ] || exit 68
[ -f "$DRYDOCK_GATEWAY_CA" ] && [ -z "${SSL_CERT_FILE+x}${CURL_CA_BUNDLE+x}" ] || exit 65
[ "$GOFLAGS" = "" ] && [ "$GOWORK" = off ] && [ "$GOTOOLCHAIN" = local ] || exit 69
[ "$DRYDOCK_GATEWAY_REVIEW" = mock ] &&
  [ "$DRYDOCK_GATEWAY_URL" = https://localhost:18443 ] &&
  { [ "$DRYDOCK_GATEWAY_OTHER_TOKEN" = caller-b.fixture ] || [ "$DRYDOCK_GATEWAY_OTHER_TOKEN" = caller-b-workspace.fixture ]; } || exit 66
case "$*" in
  *TestGatewayReviewSeedControl*)
    [ -z "${DRYDOCK_GATEWAY_TOKEN+x}" ] && [ -n "$DRYDOCK_GATEWAY_CI_SEED_PATH" ] || exit 67
    echo '{"id":"task-fixture","contextId":"context-fixture"}' > "$DRYDOCK_GATEWAY_CI_SEED_PATH"
    echo "Gateway access-log correlation ID ` + seedCorrelation + `" ;;
  *TestGatewayReviewAcceptance*)
    [ "$DRYDOCK_GATEWAY_CI_MOCK" = true ] && [ "$DRYDOCK_GATEWAY_TOKEN" = caller-a.fixture ] &&
      [ "$DRYDOCK_GATEWAY_OTHER_TASK_ID" = task-fixture ] &&
      [ "$DRYDOCK_GATEWAY_OTHER_CONTEXT_ID" = context-fixture ] &&
      [ -n "$DRYDOCK_GATEWAY_CI_OWNER_REF_PATH" ] || exit 67
    if [ -f "$REC/bad-owner-ref" ]; then
      echo '{"id":"owner-task-fixture","contextId":"owner-context-fixture"}' > "$DRYDOCK_GATEWAY_CI_OWNER_REF_PATH"
    elif [ ! -f "$REC/skip-owner-ref" ]; then
      echo '{"id":"owner-task-fixture","contextId":"owner-context-fixture","messageId":"owner-message-fixture"}' > "$DRYDOCK_GATEWAY_CI_OWNER_REF_PATH"
    fi
    echo "Gateway access-log correlation ID ` + testCorrelation + `" ;;
  *TestGatewayReviewHistoryCompleteness*)
    [ "$DRYDOCK_GATEWAY_CI_MOCK" = true ] && [ "$DRYDOCK_GATEWAY_TOKEN" = caller-a-renewed.fixture ] &&
      [ "$DRYDOCK_GATEWAY_OTHER_TASK_ID" = task-fixture ] &&
      [ "$DRYDOCK_GATEWAY_OTHER_CONTEXT_ID" = context-fixture ] &&
      [ -f "$DRYDOCK_GATEWAY_CI_OWNER_REF_PATH" ] &&
      grep -q '"owner-message-fixture"' "$DRYDOCK_GATEWAY_CI_OWNER_REF_PATH" || exit 67
    echo "Gateway access-log correlation ID ` + historyCorrelation + `" ;;
  *'-run ^TestGateway(Workspace|Cancel)TwoCallers$ '*)
    [ "$DRYDOCK_GATEWAY_CI_MOCK" = true ] && [ "$DRYDOCK_GATEWAY_CI_WORKSPACE" = true ] &&
      [ "$DRYDOCK_GATEWAY_TOKEN" = caller-a-workspace.fixture ] &&
      [ "$DRYDOCK_GATEWAY_OTHER_TOKEN" = caller-b-workspace.fixture ] || exit 67 ;;
  *) exit 64 ;;
esac`

func allowedAgentsOf(t *testing.T, values string) []string {
	t.Helper()
	var agents []string
	in := false
	for _, line := range strings.Split(values, "\n") {
		switch {
		case line == "  allowedAgents:":
			in = true
		case in && strings.HasPrefix(line, "    - "):
			agents = append(agents, strings.TrimPrefix(line, "    - "))
		case in:
			in = false
		}
	}
	require.NotEmpty(t, agents, "no allowedAgents in:\n%s", values)
	return agents
}

func (f *fixture) kindEnv(extra ...string) []string {
	env := []string{
		"CI=true", "GITHUB_ACTIONS=true", "RUNNER_ENVIRONMENT=github-hosted", "GITHUB_WORKSPACE=" + f.root,
		"GITHUB_RUN_ID=23", "GITHUB_RUN_ATTEMPT=1", "GITHUB_JOB=e2e", "GITHUB_OUTPUT=" + filepath.Join(f.rec, "output"),
		"RUNNER_TEMP=" + f.rec,
	}
	for _, kv := range extra {
		if kv != "" {
			env = append(env, kv)
		}
	}
	return env
}

func TestOrchestrationKindCI(t *testing.T) {
	t.Parallel()
	t.Run("runs mock acceptance and the e2e suite", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		up := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv("INFERENCE_PROFILE=bedrock")...)
		require.Zero(t, up.code, up.stderr)
		output, err := os.ReadFile(filepath.Join(f.rec, "output"))
		require.NoError(t, err)
		assert.Equal(t, "owned=true\n", string(output))

		res := f.run(t, kindFixtureScript, []string{"test", "main"},
			f.kindEnv("SSL_CERT_FILE=/planted/ca.pem", "CURL_CA_BUNDLE=/planted/ca.pem", "DRYDOCK_E2E_UNINSTALL=true",
				"DRYDOCK_E2E_BUILD_IMAGE=planted/image")...)
		require.Zero(t, res.code, res.stderr)
		assert.Contains(t, res.stderr, "confirmed the MCP control invocation")
		assert.Contains(t, res.stderr, "confirmed successful A2A and MCP requests")
		assert.Contains(t, res.stderr, "confirmed history completeness and MCP contract checks")
		assert.Equal(t, []string{"make\tup", "make\te2e"}, f.callsTo(t, "make"))
		assert.Equal(t, append(warmupGoCalls(f.root),
			"go\t-C\t"+f.root+"\ttest\t-count=1\t-v\t-run\t^TestGatewayReviewSeedControl$\t./test/gatewayreview",
			"go\t-C\t"+f.root+"\ttest\t-count=1\t-v\t-run\t^TestGatewayReviewAcceptance$\t./test/gatewayreview",
			"go\t-C\t"+f.root+"\ttest\t-count=1\t-v\t-run\t^TestGatewayReviewHistoryCompleteness$\t./test/gatewayreview",
			"go\t-C\t"+f.root+"\ttest\t-count=1\t-v\t-timeout\t20m\t-run\t^TestGateway(Workspace|Cancel)TwoCallers$\t./test/gatewayreview",
		), f.callsTo(t, "go"))
		calls := strings.Join(f.calls(t), "\n")
		assert.NotEmpty(t, f.callsTo(t, "env"), "env wrapper must capture argv of env -i calls")
		for _, tok := range []string{"caller-a.fixture", "caller-a-renewed.fixture", "caller-b.fixture", "caller-a-workspace.fixture", "caller-b-workspace.fixture"} {
			assert.NotContains(t, calls, tok, "no argument list (including env) carries a token")
			assert.NotContains(t, res.stdout+res.stderr, tok)
		}
		// The test callers' tokens reach go test via stdin into bash -p, and no other child's env.
		for _, tool := range []string{"kubectl", "helm", "kind", "jq", "docker", "make", "openssl", "env"} {
			for _, env := range f.childEnvs(t, tool) {
				for name, value := range env {
					assert.NotContains(t, value, "caller-a.fixture", "%s received a token in %s", tool, name)
					assert.NotContains(t, value, "caller-a-renewed.fixture", "%s received a token in %s", tool, name)
					assert.NotContains(t, value, "caller-b.fixture", "%s received a token in %s", tool, name)
					assert.NotContains(t, value, "caller-a-workspace.fixture", "%s received a token in %s", tool, name)
					assert.NotContains(t, value, "caller-b-workspace.fixture", "%s received a token in %s", tool, name)
				}
			}
		}
		assert.Len(t, f.childEnvs(t, "go"), 8, "four of the warm-up and four test runs")
		baseline, err := os.ReadFile(filepath.Join(f.rec, "e2e-baseline"))
		require.NoError(t, err)
		assert.Equal(t, "absent", strings.TrimSpace(string(baseline)))
		assert.Equal(t, "run=unset skip="+shardPattern(listedTests(t))+" uninstall=unset", recorded(t, f, "e2e-runs"),
			"main runs once, leaves out the other shards' tests only, and never opts in to the uninstall, whatever the caller exported")
		assert.Empty(t, f.callsTo(t, "build-image.sh"), "only shards build, limits and pool build the build agent's image")
		assert.Equal(t, "unset", recorded(t, f, "e2e-build-image"), "a caller's image does not reach make e2e")
	})

	// Both halves matter: a two-caller test that the pattern misses never runs against a cluster, and an
	// in-memory fixture that it takes would pass there without one.
	t.Run("the two-caller run selects every two-caller gateway test and no other", func(t *testing.T) {
		t.Parallel()
		script, err := os.ReadFile(filepath.Join(repoRoot(t), "hack", kindFixtureScript))
		require.NoError(t, err)
		run := regexp.MustCompile(`-run '([^']*TwoCallers\$)'`).FindSubmatch(script)
		require.NotNil(t, run, "no two-caller -run pattern in the script")
		selected := regexp.MustCompile(string(run[1]))
		files, err := filepath.Glob(filepath.Join(repoRoot(t), "test", "gatewayreview", "*_test.go"))
		require.NoError(t, err)
		hosted := regexp.MustCompile(`^TestGateway\w*TwoCallers$`)
		var want, got []string
		for _, file := range files {
			declared, err := declaredFunctions(file)
			require.NoError(t, err)
			for name := range declared {
				if hosted.MatchString(name) {
					want = append(want, name)
				}
				if strings.HasPrefix(name, "Test") && selected.MatchString(name) {
					got = append(got, name)
				}
			}
		}
		require.Contains(t, want, "TestGatewayCancelTwoCallers")
		require.Contains(t, want, "TestGatewayWorkspaceTwoCallers")
		assert.ElementsMatch(t, want, got)
	})

	// The fixture lists exactly these agents. The gateway admits them and every agent the release declares, so a
	// name added here widens what it admits: the list is compared whole.
	t.Run("admits exactly the listed agents and installs only the overlays the mock profile can serve", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		up := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
		require.Zero(t, up.code, up.stderr)
		res := f.run(t, kindFixtureScript, []string{"test", "main"}, f.kindEnv()...)
		require.Zero(t, res.code, res.stderr)

		values, err := os.ReadFile(filepath.Join(f.rec, "e2e-values.yaml"))
		require.NoError(t, err, "make e2e saw the fixture's values file")
		assert.Equal(t, []string{
			"review", "triage", "sample", "security-review", "security-verify", "security-audit-max",
			"e2e-claude-sonnet-5-5", "e2e-claude-haiku-5-5",
		}, allowedAgentsOf(t, string(values)))

		helm := f.callsTo(t, "helm")
		var upgrade string
		for _, c := range helm {
			if strings.HasPrefix(c, "helm\t-n\tdrydock-inference\tupgrade\t") {
				upgrade = c
			}
		}
		require.NotEmpty(t, upgrade, "the fixture upgrades the release: %v", helm)
		args := strings.Split(upgrade, "\t")
		for _, overlay := range []string{"review", "triage", "security-verify"} {
			assert.Contains(t, args, "charts/drydock/personas/"+overlay+".yaml", "the mock profile installs %s", overlay)
		}
		assert.NotContains(t, args, "charts/drydock/personas/security-review.yaml",
			"the mock fixture admits security-review without installing it")
		assert.NotContains(t, args, "charts/drydock/personas/build.yaml", "only shards build, limits and pool install the build agent")
		assert.NotContains(t, "\n"+string(values), "\nbuild:", "only shards build, limits and pool switch build on")

		assert.Contains(t, string(values), "\n  filterImage: drydock/orchestration-filter:ci\n  snapshotImage: drydock/snapshot-store:ci\n")
		assert.Contains(t, f.callsTo(t, "docker"), "docker\tbuild\t-f\timages/snapshot-store/Dockerfile\t-t\tdrydock/snapshot-store:ci\t.")
		assert.Contains(t, f.callsTo(t, "kind"), "kind\tload\tdocker-image\tdrydock/snapshot-store:ci\t--name\tdrydock")
		assert.Contains(t, strings.Join(f.callsTo(t, "kubectl"), "\n"), "rollout\tstatus\tdeployment/drydock-snapshots")
	})

	// The chart refuses a private repository list beside more than one caller, so the list is not in the
	// fixture's own file: it is in a second one with the orchestrator as the only caller.
	t.Run("gives make e2e the synthetic private repository for one caller only", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		up := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
		require.Zero(t, up.code, up.stderr)
		res := f.run(t, kindFixtureScript, []string{"test", "main"},
			f.kindEnv("DRYDOCK_E2E_PRIVATE_VALUES=/planted/values.yaml")...)
		require.Zero(t, res.code, res.stderr)

		private, err := os.ReadFile(filepath.Join(f.rec, "e2e-private-values.yaml"))
		require.NoError(t, err, "make e2e saw the private values file, not the caller's")
		assert.Equal(t, "orchestration:\n"+
			"  allowedSubjects:\n    - system:serviceaccount:kagent:drydock-orchestrator\n"+
			"  privateRepositories:\n    drydock-e2e/private-fixture: {secretName: drydock-e2e-git-read}\n",
			string(private))
		values, err := os.ReadFile(filepath.Join(f.rec, "e2e-values.yaml"))
		require.NoError(t, err)
		assert.NotContains(t, string(values), "privateRepositories")
		for _, c := range f.callsTo(t, "kubectl") {
			assert.NotContains(t, c, "drydock-e2e-git-read", "the Secret is never created")
		}
	})

	t.Run("make e2e finds the verified go before a system one", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		ciGo := t.TempDir()
		f.goStub(t, ciGo, "1.27.4", kindGoStub)
		writeFile(t, filepath.Join(f.stubs, "go"), "#!/bin/sh\necho 'go version go1.26.11 linux/arm64'\nexit 1\n", 0o700)
		path := "PATH=" + ciGo + ":" + f.stubs + ":" + f.sys
		up := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv(path)...)
		require.Zero(t, up.code, up.stderr)
		res := f.run(t, kindFixtureScript, []string{"test", "main"}, f.kindEnv(path)...)
		require.Zero(t, res.code, res.stderr)
		got, err := os.ReadFile(filepath.Join(f.rec, "e2e-go"))
		require.NoError(t, err)
		resolved, err := filepath.EvalSymlinks(ciGo)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(resolved, "go"), strings.TrimSpace(string(got)), "make e2e must run the verified go")
		assert.Len(t, f.callsTo(t, "go"), 8, "the warm-up and the gateway tests ran the CI go")
	})

	for _, tc := range []struct {
		name   string
		action string
		env    string
		reason string
	}{
		{"local runner", "up", "RUNNER_ENVIRONMENT=self-hosted", "requires a GitHub-hosted e2e runner"},
		{"a Docker host from the caller", "up", "DOCKER_HOST=tcp://example.invalid:2376", "requires a GitHub-hosted e2e runner"},
		{"existing kind cluster", "up", "EXISTING_KIND=yes", "already exists"},
		{"missing ownership marker", "test", "", "was not created by this CI job"},
		{"different API server", "test", "API_ENDPOINT=127.0.0.1:1", "kubeconfig must identify"},
		{"different model endpoint", "test", "MODEL_URL=https://example.invalid/v1", "exact mock endpoint"},
		{"decision model on another endpoint", "test", "DECISION_URL=https://openrouter.example.invalid/api/v1", "exact mock endpoint"},
		{"decision model that serves another format", "test", "DECISION_FORMAT=Completions", "exact mock endpoint"},
		{"decision model with a backendRef", "test", `DECISION_CUSTOM_EXTRA=,"backendRef":{"name":"elsewhere"}`, "exact mock endpoint"},
		{"decision model with a providerOverride", "test", `DECISION_CUSTOM_EXTRA=,"providerOverride":{}`, "exact mock endpoint"},
		{"subscription enabled", "test", "SUBSCRIPTION=true", "subscription must be disabled"},
		{"release without the local gateway step", "test", "RELEASE_VERSION=1", "freshly deployed drydock release"},
		{"release upgraded after make up", "test", "RELEASE_VERSION=3", "freshly deployed drydock release"},
		{"review agent unready", "test", "REVIEW_UNREADY=yes", "review agent did not become ready"},
		{"triage agent unready", "test", "TRIAGE_UNREADY=yes", "triage agent did not become ready"},
		{"security-verify agent unready", "test", "SECURITY_VERIFY_UNREADY=yes", "security-verify agent did not become ready"},
		{"port forward allowed", "test", "ALLOW_PORTFORWARD=yes", "ordinary ServiceAccount denial"},
	} {
		invocations := [][]string{{tc.action, "main"}}
		if tc.action == "test" {
			invocations = [][]string{{"test", "main"}, {"test", "cluster"}}
		}
		for _, args := range invocations {
			t.Run(tc.name+": "+strings.Join(args, " "), func(t *testing.T) {
				t.Parallel()
				f := newKindFixture(t)
				if tc.action == "test" && tc.env != "" {
					seedOwnedCluster(t, f)
				}
				res := f.run(t, kindFixtureScript, args, f.kindEnv(tc.env)...)
				require.Equal(t, 1, res.code, res.stderr)
				assert.Contains(t, res.stderr, tc.reason)
				if tc.action == "up" {
					assert.Empty(t, callsContaining(f.callsTo(t, "docker"), "docker\tbuild"), "nothing is built")
				}
				assert.Empty(t, f.callsTo(t, "curl"))
				assert.Empty(t, f.callsTo(t, "go"))
				assert.Empty(t, f.callsTo(t, "make"))
			})
		}
	}

	t.Run("up refuses a checkout with existing state or kubeconfig", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			path string
		}{
			{"existing kind state", "infra/kind/terraform.tfstate"},
			{"existing kube directory", ".kube/config"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := newKindFixture(t)
				f.write(t, tc.path, "existing\n")
				res := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
				assert.Equal(t, 1, res.code, res.stderr)
				assert.Contains(t, res.stderr, "the orchestration fixture requires a fresh checkout")
				assert.Empty(t, f.callsTo(t, "make"))
				assert.Empty(t, f.callsTo(t, "docker"))
			})
		}
	})

	t.Run("an untracked file in the filter's sources is refused before the build", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		seedOwnedCluster(t, f)
		f.write(t, "internal/orchestration/planted.go", "package orchestration\n")
		res := f.run(t, kindFixtureScript, []string{"test", "main"}, f.kindEnv()...)
		require.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "the orchestration filter's sources hold files git does not track")
		assert.Empty(t, f.callsTo(t, "docker"), "nothing is built")
		assert.Empty(t, f.callsTo(t, "kubectl"))
		assert.Empty(t, f.callsTo(t, "go"))
		assert.Empty(t, f.callsTo(t, "make"))
	})

	t.Run("an untracked file in the store's sources is refused before the build", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		seedOwnedCluster(t, f)
		f.write(t, "internal/snapshotstore/planted.go", "package snapshotstore\n")
		res := f.run(t, kindFixtureScript, []string{"test", "main"}, f.kindEnv()...)
		require.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "the snapshot store's sources hold files git does not track")
		assert.Empty(t, f.callsTo(t, "docker"), "nothing is built")
		assert.Empty(t, f.callsTo(t, "kubectl"))
		assert.Empty(t, f.callsTo(t, "make"))
	})

	t.Run("an untracked file in the acceptance test's sources is refused before tokens are minted", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct{ planted, content string }{
			{"test/gatewayreview/planted_test.go", "package gatewayreview\n"},
			{"internal/prreview/planted.go", "package prreview\n"},
			{"internal/secretrules/planted.go", "package secretrules\n"},
		} {
			t.Run(tc.planted, func(t *testing.T) {
				t.Parallel()
				f := newKindFixture(t)
				seedOwnedCluster(t, f)
				f.write(t, tc.planted, tc.content)
				res := f.run(t, kindFixtureScript, []string{"test", "main"}, f.kindEnv()...)
				require.Equal(t, 1, res.code, res.stderr)
				assert.Contains(t, res.stderr, "the gateway acceptance test sources hold files git does not track")
				assert.Contains(t, res.stderr, tc.planted)
				assert.Empty(t, f.callsTo(t, "docker"), "nothing is built")
				assert.Empty(t, f.callsTo(t, "kubectl"), "no tokens are minted")
				assert.Empty(t, f.callsTo(t, "go"))
				assert.Empty(t, f.callsTo(t, "make"))
			})
		}
	})

	t.Run("refuses history check when renewed owner token matches initial or other token", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name  string
			token string
		}{
			{"same as initial owner token", "caller-a.fixture"},
			{"same as other caller token", "caller-b.fixture"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := newKindFixture(t)
				seedOwnedCluster(t, f)
				res := f.run(t, kindFixtureScript, []string{"test", "main"}, f.kindEnv("RENEWED_OWNER_TOKEN="+tc.token)...)
				assert.Equal(t, 1, res.code, res.stderr)
				assert.Contains(t, res.stderr, "expected a renewed distinct ServiceAccount token for the owner")
				assert.Len(t, f.callsTo(t, "go"), 2, "history check must not run without a distinct renewed token")
				assert.Empty(t, f.callsTo(t, "make"))
				assert.NotContains(t, res.stdout+res.stderr, "caller-a.fixture")
				assert.NotContains(t, res.stdout+res.stderr, "caller-b.fixture")
			})
		}
	})

	t.Run("refuses history check when acceptance omits or corrupts owner task handoff", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			marker string
		}{
			{"missing handoff file", "skip-owner-ref"},
			{"handoff missing messageId", "bad-owner-ref"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := newKindFixture(t)
				seedOwnedCluster(t, f)
				writeFile(t, filepath.Join(f.rec, tc.marker), "yes\n", 0o600)
				res := f.run(t, kindFixtureScript, []string{"test", "main"}, f.kindEnv()...)
				assert.Equal(t, 1, res.code, res.stderr)
				assert.Contains(t, res.stderr, "the gateway acceptance run did not record its owner task handoff")
				assert.Len(t, f.callsTo(t, "go"), 2, "history check must not run without a valid owner handoff")
				assert.Empty(t, f.callsTo(t, "make"))
			})
		}
	})

	t.Run("a planted .bin tool is refused before it runs", func(t *testing.T) {
		for _, shard := range []string{"main", "cluster"} {
			for _, tool := range []string{"kubectl", "helm", "kind", "jq"} {
				t.Run(shard+" "+tool, func(t *testing.T) {
					t.Parallel()
					f := newKindFixture(t)
					seedOwnedCluster(t, f)
					plant(t, f, tool)
					res := f.run(t, kindFixtureScript, []string{"test", shard}, f.kindEnv()...)
					assert.Equal(t, 1, res.code, res.stderr)
					assert.Contains(t, res.stderr, tool+" in .bin is not the verified binary")
					assert.Empty(t, f.plantedRuns(t))
					assert.Empty(t, f.callsTo(t, "go"))
					assert.Empty(t, f.callsTo(t, "make"))
				})
			}
		}
	})
}

// recorded returns the trimmed contents of a file a stub wrote in the recorder directory.
func recorded(t *testing.T, f *fixture, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.rec, name)) //nolint:gosec // test temp file
	require.NoError(t, err)
	return strings.TrimSpace(string(data))
}

// runShard runs up and then test SHARD on a fresh fixture; outputs holds, by test name, what make e2e prints
// instead of that test's PASS line in the run that asks for it.
func runShard(t *testing.T, shard string, outputs map[string]string) (*fixture, result) {
	t.Helper()
	f := newKindFixture(t)
	for name, output := range outputs {
		writeFile(t, filepath.Join(f.rec, "e2e-output-"+name), output, 0o600)
	}
	up := f.run(t, kindFixtureScript, []string{"up", shard}, f.kindEnv()...)
	require.Zero(t, up.code, up.stderr)
	return f, f.run(t, kindFixtureScript, []string{"test", shard}, f.kindEnv()...)
}

func callsContaining(calls []string, part string) []string {
	var out []string
	for _, c := range calls {
		if strings.Contains(c, part) {
			out = append(out, c)
		}
	}
	return out
}

func TestOrchestrationKindListedShards(t *testing.T) {
	t.Parallel()
	clusterTests, uninstall := shardTests(t, "cluster"), uninstallTestName(t)
	shardRun := func(t *testing.T, shard string) string {
		t.Helper()
		return "run=" + shardPattern(shardTests(t, shard)) + " skip=unset uninstall=unset"
	}
	clusterRun := shardRun(t, "cluster")
	uninstallRun := "run=^" + uninstall + "$ skip=unset uninstall=true"
	// echoResults is a make stub that prints the PASS line of every test -run names.
	const echoResults = `
for name in $(printf '%s' "$DRYDOCK_E2E_RUN" | tr '^()|$' '     '); do
  echo "--- PASS: $name (364.00s)"
done`

	// The shards of the workflow's matrix; TestOrchestrationKindCI runs main.
	for _, shard := range ciShards(t, loadCIWorkflow(t)) {
		if shard == "main" {
			continue
		}
		names := shardTests(t, shard)
		runs, makes := shardRun(t, shard), []string{"make\tup\t" + skipMetricsServer, "make\te2e"}
		if shard == "cluster" {
			runs, makes = runs+"\n"+uninstallRun, append(makes, "make\te2e")
			names = append(names, uninstall)
		}

		t.Run(shard+" installs the same fixture and runs its own tests", func(t *testing.T) {
			t.Parallel()
			f, res := runShard(t, shard, nil)
			require.Zero(t, res.code, res.stderr)
			for _, name := range names {
				assert.Contains(t, res.stdout, "--- PASS: "+name+" (", "the e2e output still reaches the job log")
			}
			assert.Equal(t, makes, f.callsTo(t, "make"))
			assert.Equal(t, runs, recorded(t, f, "e2e-runs"), "only shard cluster uninstalls, in a run of its own")
			assert.Equal(t, "absent", recorded(t, f, "e2e-baseline"))

			// Only shards build, limits and pool build the build agent's image, switch build on with it, install the
			// build agent and hand their tests the image. Only build admits the one Agent its tests apply by hand.
			images, built := slices.Repeat([]string{"unset"}, len(makes)-1), []string(nil)
			agents := []string{
				"review", "triage", "sample", "security-review", "security-verify", "security-audit-max",
				"e2e-claude-sonnet-5-5", "e2e-claude-haiku-5-5",
			}
			values := "\n" + recorded(t, f, "e2e-values.yaml") + "\n"
			var upgrades []string
			for _, c := range callsContaining(f.callsTo(t, "helm"), "\tupgrade\t") {
				upgrades = append(upgrades, strings.Split(c, "\t")...)
			}
			if shard == "build" {
				agents = append(agents, "e2e-build-warm")
			}
			if slices.Contains(buildImageShards, shard) {
				images, built = []string{buildImageByDigest}, []string{"build-image.sh"}
				assert.Contains(t, values, "\nbuild:\n  enabled: true\n  image: "+buildImageByDigest+"\n  maxPatchKiB: 4\n")
				assert.Contains(t, upgrades, "charts/drydock/personas/build.yaml")
			} else {
				assert.NotContains(t, values, "\nbuild:")
				assert.NotContains(t, upgrades, "charts/drydock/personas/build.yaml")
			}
			assert.Equal(t, images, strings.Split(recorded(t, f, "e2e-build-image"), "\n"))
			assert.Equal(t, built, f.callsTo(t, "build-image.sh"))
			assert.Equal(t, agents, allowedAgentsOf(t, recorded(t, f, "e2e-values.yaml")+"\n"))

			kubectl := f.callsTo(t, "kubectl")
			for _, want := range []string{
				"agent/review\t--timeout=10m", "agent/triage\t--timeout=10m", "agent/security-verify\t--timeout=10m",
				"auth\tcan-i", "port-forward", "create\tsecret\ttls",
			} {
				assert.NotEmpty(t, callsContaining(kubectl, want), "the shard keeps %q", want)
			}
			assert.NotEmpty(t, callsContaining(f.callsTo(t, "helm"), "\tupgrade\t"), "the shard installs the fixture")

			assert.Equal(t, warmupGoCalls(f.root), f.callsTo(t, "go"), "no gateway acceptance run")
			assert.Empty(t, callsContaining(kubectl, "create\ttoken"), "no token is minted")
			assert.NotContains(t, res.stderr, "in Gateway access logs")
		})

		// Shard cluster has its own cases below.
		if shard == "cluster" {
			continue
		}
		t.Run(shard+" fails without the PASS line of one of its tests", func(t *testing.T) {
			t.Parallel()
			last := names[len(names)-1]
			_, res := runShard(t, shard, map[string]string{last: "--- SKIP: " + last + " (0.00s)\nPASS\n"})
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, last+" did not run and pass")
		})
	}

	// Without the line of each of its tests, shard cluster does not uninstall the release.
	for _, target := range append(shardTests(t, "cluster"), uninstall) {
		stopped := clusterRun
		if target == uninstall {
			stopped = clusterRun + "\n" + uninstallRun
		}
		t.Run("cluster fails without the PASS line of "+target, func(t *testing.T) {
			t.Parallel()
			f, res := runShard(t, "cluster", map[string]string{target: "testing: warning: no tests to run\nPASS\n"})
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, target+" did not run and pass")
			assert.Equal(t, stopped, recorded(t, f, "e2e-runs"))
		})
	}

	for _, tc := range []struct {
		name    string
		failing string
		runs    int
	}{
		{"a failing cluster run keeps its exit status and nothing is uninstalled", clusterTests[0], 1},
		{"a failing uninstall run keeps its exit status", uninstall, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newKindFixture(t)
			up := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
			require.Zero(t, up.code, up.stderr)
			// Each run prints its PASS line, so only the exit status tells the failing one apart.
			f.stub(t, "make", echoResults+`
case "${DRYDOCK_E2E_RUN-}" in *'`+tc.failing+`'*) exit 17 ;; esac`)
			res := f.run(t, kindFixtureScript, []string{"test", "cluster"}, f.kindEnv()...)
			assert.Equal(t, 17, res.code, res.stderr)
			assert.Len(t, callsContaining(f.callsTo(t, "make"), "make\te2e"), tc.runs)
		})
	}

	for _, changedBy := range []string{clusterTests[0], uninstall} {
		t.Run("a host kubeconfig changed by the run of "+changedBy+" fails the shard", func(t *testing.T) {
			t.Parallel()
			f := newKindFixture(t)
			up := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
			require.Zero(t, up.code, up.stderr)
			target := filepath.Join(f.home, ".kube", "config")
			f.stub(t, "make", `
case "${DRYDOCK_E2E_RUN-}" in *'`+changedBy+`'*)
  mkdir -p '`+filepath.Dir(target)+`'
  echo changed > '`+target+`'
  ;;
esac`+echoResults)
			res := f.run(t, kindFixtureScript, []string{"test", "cluster"}, f.kindEnv()...)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, "host kubeconfig changed: file was created")
		})
	}
}

// buildImageShards are the shards that build the build agent's image.
var buildImageShards = []string{"build", "limits", "pool"}

// TestOrchestrationKindBuildImage: shards build, limits and pool run nothing without their image by digest. A
// test that got no image, or a tag that can move, would skip itself or prove something about another image.
func TestOrchestrationKindBuildImage(t *testing.T) {
	t.Parallel()
	digest := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name   string
		file   string
		output string
		want   string
	}{
		{"the build fails", "build-image-fails", "", "the build agent's image could not be built"},
		{"nothing is printed", "build-image-output", "", "did not print the image by its digest"},
		{"a tag", "build-image-output", "172.18.0.5:5000/drydock/build-agent:dev\n", "did not print the image by its digest"},
		{"a short digest", "build-image-output", "172.18.0.5:5000/drydock/build-agent@sha256:abc\n", "did not print the image by its digest"},
		{"another registry", "build-image-output", "example.test:5000/drydock/build-agent@sha256:" + digest + "\n", "did not print the image by its digest"},
		{"another image", "build-image-output", "172.18.0.5:5000/drydock/other@sha256:" + digest + "\n", "did not print the image by its digest"},
		{"a second line", "build-image-output", buildImageByDigest + "\nmore\n", "did not print the image by its digest"},
	} {
		// Every case for shard build, and one for each of the others, which go through the same gate.
		shards := []string{"build"}
		if tc.name == "the build fails" {
			shards = buildImageShards
		}
		for _, shard := range shards {
			t.Run(shard+": "+tc.name, func(t *testing.T) {
				t.Parallel()
				f := newKindFixture(t)
				up := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
				require.Zero(t, up.code, up.stderr)
				writeFile(t, filepath.Join(f.rec, tc.file), tc.output, 0o600)
				res := f.run(t, kindFixtureScript, []string{"test", shard}, f.kindEnv()...)
				assert.Equal(t, 1, res.code, res.stderr)
				assert.Contains(t, res.stderr, tc.want)
				assert.Equal(t, []string{"make\tup"}, f.callsTo(t, "make"), "no e2e run")
				assert.Empty(t, callsContaining(f.callsTo(t, "helm"), "\tupgrade\t"), "the fixture is not installed")
			})
		}
	}
}

// TestOrchestrationKindStartDeadline: only shard sweep shortens the start deadline of a per-request Agent, so
// that the sweep test waits less. Every other shard runs its tests with the chart's default.
func TestOrchestrationKindStartDeadline(t *testing.T) {
	t.Parallel()
	for _, shard := range ciShards(t, loadCIWorkflow(t)) {
		var want []string
		if shard == "sweep" {
			want = []string{"  runStartMinutes: 2"}
		}
		t.Run(shard, func(t *testing.T) {
			t.Parallel()
			f, res := runShard(t, shard, nil)
			require.Zero(t, res.code, res.stderr)
			values := recorded(t, f, "e2e-values.yaml")
			var got []string
			for _, line := range strings.Split(values, "\n") {
				if strings.Contains(line, "runStartMinutes") {
					got = append(got, line)
				}
			}
			assert.Equal(t, want, got, "make e2e saw:\n%s", values)
			assert.True(t, strings.HasPrefix(values, "orchestration:\n"), "the key is under orchestration:\n%s", values)
			assert.Equal(t, 1, strings.Count("\n"+values, "\norchestration:\n"))
		})
	}
}

// TestOrchestrationKindShardArgument: the shard is allow-listed, and anything else stops before any work.
func TestOrchestrationKindShardArgument(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"no action", nil},
		{"unknown action", []string{"down"}},
		{"unknown action with a shard", []string{"down", "main"}},
		{"no shard", []string{"test"}},
		{"empty shard", []string{"test", ""}},
		{"unknown shard", []string{"test", "both"}},
		{"wrong case", []string{"test", "Sweep"}},
		{"two shards in one word", []string{"test", "main sweep"}},
		{"a test name", []string{"test", "TestPerRequestSweepRemovesAFailedAgent"}},
		{"up: no shard", []string{"up"}},
		{"up: empty shard", []string{"up", ""}},
		{"up: unknown shard", []string{"up", "both"}},
		{"up: wrong case", []string{"up", "Main"}},
		{"up: two shards in one word", []string{"up", "main sweep"}},
		{"up: a make variable", []string{"up", "DRYDOCK_UP_METRICS_SERVER=skip"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newKindFixture(t)
			// up refuses a checkout that has a cluster's state, so only test gets one.
			if len(tc.args) == 0 || tc.args[0] != "up" {
				seedOwnedCluster(t, f)
			}
			res := f.run(t, kindFixtureScript, tc.args, f.kindEnv()...)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, "usage: orchestration-kind.sh")
			for _, tool := range []string{"make", "go", "kubectl", "helm", "kind", "docker"} {
				assert.Empty(t, f.callsTo(t, tool), "%s must not run", tool)
			}
		})
	}
}

// skipMetricsServer is the argument of make up in every shard but main.
const skipMetricsServer = "DRYDOCK_UP_METRICS_SERVER=skip"

// TestOrchestrationKindUpShard: up takes every shard that test takes, and only main installs metrics-server,
// whatever the caller exported.
func TestOrchestrationKindUpShard(t *testing.T) {
	t.Parallel()
	shards := scriptShards(t)
	require.Contains(t, shards, "main")
	for _, shard := range shards {
		t.Run(shard, func(t *testing.T) {
			t.Parallel()
			f := newKindFixture(t)
			// Not f.run: that hands the script its caller's whole environment back after clean_env, and what
			// this test shows is that a value the caller exports does not reach make.
			cmd := exec.CommandContext(t.Context(), filepath.Join(f.root, "hack", kindFixtureScript), "up", shard) //nolint:gosec // fixture script
			cmd.Env = f.env(f.kindEnv(skipMetricsServer)...)
			res := f.finish(t, kindFixtureScript, cmd)
			require.Zero(t, res.code, res.stderr)
			want := "make\tup"
			if shard != "main" {
				want += "\t" + skipMetricsServer
			}
			assert.Equal(t, []string{want}, f.callsTo(t, "make"))
			envs := f.childEnvs(t, "make")
			require.NotEmpty(t, envs)
			for _, env := range envs {
				assert.NotContains(t, env, "DRYDOCK_UP_METRICS_SERVER", "the caller's value does not reach make")
			}
		})
	}
}

// TestOrchestrationKindE2EGo: make e2e runs go by name, so which go it finds is decided by the PATH
// orchestration-kind.sh gives it. On a runner an older go sits in a system directory (and in the fixed
// directories of use_go) while actions/setup-go puts the release go.mod names first on the job's PATH; the
// go use_go verified must be the first directory of the recipe's PATH, never one behind /usr/bin.
func TestOrchestrationKindE2EGo(t *testing.T) {
	t.Parallel()
	// A system go that answers `go version` and fails everything else, as a stale one fails a go.mod it cannot build.
	const oldGo = "#!/bin/sh\n[ \"$1\" = version ] && { echo 'go version go1.26.11 linux/arm64'; exit 0; }\nexit 1\n"
	resolved := func(t *testing.T, dir string) string {
		t.Helper()
		dir, err := filepath.EvalSymlinks(dir)
		require.NoError(t, err)
		return dir
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, f *fixture) (env []string, wantDir string) // wantDir is the go make e2e must find
		want  string                                                        // the refusal; empty means make e2e ran
	}{
		{name: "CI: the setup-go go beats an older go in a system directory and in the fixed ones",
			setup: func(t *testing.T, f *fixture) ([]string, string) {
				t.Helper()
				ciGo := t.TempDir()
				f.goStub(t, ciGo, "1.27.4", kindGoStub)
				f.goStub(t, f.goDir(), "1.26.11", kindGoStub)
				writeFile(t, filepath.Join(f.stubs, "go"), oldGo, 0o700)
				return []string{"PATH=" + ciGo + ":" + f.stubs + ":" + f.sys}, resolved(t, ciGo)
			}},
		{name: "CI: GOROOT/bin is the go make e2e finds when it is the one that is new enough",
			setup: func(t *testing.T, f *fixture) ([]string, string) {
				t.Helper()
				goroot := t.TempDir()
				f.goStub(t, filepath.Join(goroot, "bin"), "1.27.4", kindGoStub)
				f.goStub(t, f.goDir(), "1.26.11", kindGoStub)
				writeFile(t, filepath.Join(f.stubs, "go"), oldGo, 0o700)
				return []string{"GOROOT=" + goroot}, resolved(t, filepath.Join(goroot, "bin"))
			}},
		{name: "CI: with no go on the job's PATH the fixed directory's go beats a system one",
			setup: func(t *testing.T, f *fixture) ([]string, string) {
				t.Helper()
				writeFile(t, filepath.Join(f.stubs, "go"), oldGo, 0o700)
				return []string{"PATH=" + f.stubs + ":" + f.sys}, resolved(t, f.goDir())
			}},
		{name: "CI: no go as new as go.mod is refused before anything runs",
			want: "go.mod requires go >= 1.27.4, and no go in",
			setup: func(t *testing.T, f *fixture) ([]string, string) {
				t.Helper()
				ciGo := t.TempDir()
				f.goStub(t, ciGo, "1.27.3", kindGoStub)
				f.goStub(t, f.goDir(), "1.26.11", kindGoStub)
				writeFile(t, filepath.Join(f.stubs, "go"), oldGo, 0o700)
				return []string{"PATH=" + ciGo + ":" + f.stubs + ":" + f.sys}, ""
			}},
		{name: "CI: a newer go in .bin on the job's PATH is not used",
			want: "(go1.26.11)",
			setup: func(t *testing.T, f *fixture) ([]string, string) {
				t.Helper()
				bin := filepath.Join(f.root, ".bin")
				f.goStub(t, bin, "1.27.4", kindGoStub)
				f.goStub(t, f.goDir(), "1.26.11", kindGoStub)
				return []string{"PATH=" + bin + ":" + f.stubs + ":" + f.sys}, ""
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newKindFixture(t)
			env, wantDir := tc.setup(t, f)
			seedOwnedCluster(t, f)
			res := f.run(t, kindFixtureScript, []string{"test", "main"}, f.kindEnv(env...)...)
			if tc.want != "" {
				assert.Equal(t, 1, res.code, res.stderr)
				assert.Contains(t, res.stderr, tc.want)
				assert.Empty(t, f.callsTo(t, "go"), "no go builds")
				assert.Empty(t, f.callsTo(t, "make"), "make e2e never runs")
				assert.Empty(t, f.callsTo(t, "kubectl"), "nothing is minted")
				assert.NoFileExists(t, filepath.Join(f.rec, "e2e-go"))
				return
			}
			require.Zero(t, res.code, res.stderr)
			got, err := os.ReadFile(filepath.Join(f.rec, "e2e-go"))
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(wantDir, "go"), strings.TrimSpace(string(got)), "make e2e must run the verified go")
			path, err := os.ReadFile(filepath.Join(f.rec, "e2e-path"))
			require.NoError(t, err)
			assert.True(t, strings.HasPrefix(strings.TrimSpace(string(path)), wantDir+":"),
				"the verified go's directory is the first of make e2e's PATH: %s", path)
		})
	}
}

func seedOwnedCluster(t *testing.T, f *fixture) {
	t.Helper()
	f.write(t, ".kube/orchestration-ci-run", "23:1:e2e\n")
	f.write(t, ".kube/orchestration-ci-kubeconfig", "real=absent\n")
}

func TestOrchestrationKindHostKubeconfig(t *testing.T) {
	t.Parallel()
	c := newHackCanary()

	t.Run("passes existing real host kubeconfig baseline through to make e2e", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		realKube := filepath.Join(f.home, ".kube", "config")
		writeFile(t, realKube, c.yaml, 0o600)
		wantDigest, err := e2eguard.HostKubeconfigDigest(realKube)
		require.NoError(t, err)

		up := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
		require.Zero(t, up.code, up.stderr)
		res := f.run(t, kindFixtureScript, []string{"test", "main"}, f.kindEnv()...)
		require.Zero(t, res.code, res.stderr)
		got, err := os.ReadFile(filepath.Join(f.rec, "e2e-baseline"))
		require.NoError(t, err)
		assert.Equal(t, wantDigest, strings.TrimSpace(string(got)))
	})

	t.Run("up fails without echoing secrets when make up creates real host kubeconfig", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		writeFile(t, filepath.Join(f.rec, "canary.yaml"), c.yaml, 0o600)
		target := filepath.Join(f.home, ".kube", "config")
		f.stub(t, "make", `
if [ "$1" = up ]; then
  mkdir -p "$ROOT/.kube" '`+filepath.Dir(target)+`'
  cp "$REC/canary.yaml" '`+target+`'
  exit 0
fi
exit 64`)
		res := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "host kubeconfig changed: file was created")
		assertNoHackCanaryLeak(t, res.stdout+res.stderr, c, sha(c.yaml))
		assert.NoFileExists(t, filepath.Join(f.root, ".kube", "orchestration-ci-run"))
		assert.NoFileExists(t, filepath.Join(f.root, ".kube", "orchestration-ci-kubeconfig"))
	})

	t.Run("up fails without echoing secrets when make up modifies existing real host kubeconfig without kind-drydock", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		target := filepath.Join(f.home, ".kube", "config")
		writeFile(t, target, c.yaml, 0o600)
		updated := c.yaml + "# edited without drydock\n"
		writeFile(t, filepath.Join(f.rec, "updated.yaml"), updated, 0o600)
		f.stub(t, "make", `
if [ "$1" = up ]; then
  mkdir -p "$ROOT/.kube"
  cp "$REC/updated.yaml" '`+target+`'
  exit 0
fi
exit 64`)
		res := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "host kubeconfig changed: digest differs")
		assertNoHackCanaryLeak(t, res.stdout+res.stderr, c, sha(c.yaml), sha(updated))
		assert.NoFileExists(t, filepath.Join(f.root, ".kube", "orchestration-ci-run"))
	})

	t.Run("up fails when make up deletes existing real host kubeconfig", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		target := filepath.Join(f.home, ".kube", "config")
		writeFile(t, target, c.yaml, 0o600)
		f.stub(t, "make", `
if [ "$1" = up ]; then
  mkdir -p "$ROOT/.kube"
  rm -f '`+target+`'
  exit 0
fi
exit 64`)
		res := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "host kubeconfig changed: file was removed")
		assertNoHackCanaryLeak(t, res.stdout+res.stderr, c, sha(c.yaml))
		assert.NoFileExists(t, filepath.Join(f.root, ".kube", "orchestration-ci-run"))
	})

	t.Run("up fails when make up creates scratch HOME kubeconfig", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		writeFile(t, filepath.Join(f.rec, "canary.yaml"), c.yaml, 0o600)
		f.stub(t, "make", `
if [ "$1" = up ]; then
  mkdir -p "$ROOT/.kube" "$HOME/.kube"
  cp "$REC/canary.yaml" "$HOME/.kube/config"
  exit 0
fi
exit 64`)
		res := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "host kubeconfig changed: file was created")
		assertNoHackCanaryLeak(t, res.stdout+res.stderr, c, sha(c.yaml))
		assert.NoFileExists(t, filepath.Join(f.root, ".kube", "orchestration-ci-run"))
	})

	t.Run("up still reports host kubeconfig mutation when make up exits non-zero", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		writeFile(t, filepath.Join(f.rec, "canary.yaml"), c.yaml, 0o600)
		target := filepath.Join(f.home, ".kube", "config")
		f.stub(t, "make", `
if [ "$1" = up ]; then
  mkdir -p '`+filepath.Dir(target)+`'
  cp "$REC/canary.yaml" '`+target+`'
  exit 42
fi
exit 64`)
		res := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
		assert.Equal(t, 42, res.code, res.stderr)
		assert.Contains(t, res.stderr, "host kubeconfig changed: file was created")
		assertNoHackCanaryLeak(t, res.stdout+res.stderr, c, sha(c.yaml))
		assert.NoFileExists(t, filepath.Join(f.root, ".kube", "orchestration-ci-run"))
	})

	t.Run("test fails when kubeconfig baseline from up is missing", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		f.write(t, ".kube/orchestration-ci-run", "23:1:e2e\n")
		res := f.run(t, kindFixtureScript, []string{"test", "main"}, f.kindEnv()...)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "the host kubeconfig baseline from up is missing")
		assert.Empty(t, f.callsTo(t, "make"))
		assert.Empty(t, f.callsTo(t, "go"))
	})

	t.Run("test fails when real host kubeconfig changed before test", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		up := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
		require.Zero(t, up.code, up.stderr)
		writeFile(t, filepath.Join(f.home, ".kube", "config"), c.yaml, 0o600)

		res := f.run(t, kindFixtureScript, []string{"test", "main"}, f.kindEnv()...)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "host kubeconfig changed: file was created")
		assertNoHackCanaryLeak(t, res.stdout+res.stderr, c, sha(c.yaml))
		assert.Equal(t, []string{"make\tup"}, f.callsTo(t, "make"))
	})

	t.Run("test fails without echoing secrets when make e2e mutates real host kubeconfig", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		up := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
		require.Zero(t, up.code, up.stderr)
		writeFile(t, filepath.Join(f.rec, "canary.yaml"), c.yaml, 0o600)
		target := filepath.Join(f.home, ".kube", "config")
		f.stub(t, "make", `
if [ "$1" = e2e ]; then
  mkdir -p '`+filepath.Dir(target)+`'
  cp "$REC/canary.yaml" '`+target+`'
  exit 0
fi
exit 64`)
		res := f.run(t, kindFixtureScript, []string{"test", "main"}, f.kindEnv()...)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "host kubeconfig changed: file was created")
		assertNoHackCanaryLeak(t, res.stdout+res.stderr, c, sha(c.yaml))
	})

	t.Run("test fails without echoing secrets when make e2e mutates scratch HOME kubeconfig", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		up := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
		require.Zero(t, up.code, up.stderr)
		writeFile(t, filepath.Join(f.rec, "canary.yaml"), c.yaml, 0o600)
		f.stub(t, "make", `
if [ "$1" = e2e ]; then
  mkdir -p "$HOME/.kube"
  cp "$REC/canary.yaml" "$HOME/.kube/config"
  exit 0
fi
exit 64`)
		res := f.run(t, kindFixtureScript, []string{"test", "main"}, f.kindEnv()...)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "host kubeconfig changed: file was created")
		assertNoHackCanaryLeak(t, res.stdout+res.stderr, c, sha(c.yaml))
	})

	t.Run("test still reports host kubeconfig mutation when make e2e exits non-zero", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		up := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
		require.Zero(t, up.code, up.stderr)
		writeFile(t, filepath.Join(f.rec, "canary.yaml"), c.yaml, 0o600)
		target := filepath.Join(f.home, ".kube", "config")
		f.stub(t, "make", `
if [ "$1" = e2e ]; then
  mkdir -p '`+filepath.Dir(target)+`'
  cp "$REC/canary.yaml" '`+target+`'
  exit 17
fi
exit 64`)
		res := f.run(t, kindFixtureScript, []string{"test", "main"}, f.kindEnv()...)
		assert.Equal(t, 17, res.code, res.stderr)
		assert.Contains(t, res.stderr, "host kubeconfig changed: file was created")
		assertNoHackCanaryLeak(t, res.stdout+res.stderr, c, sha(c.yaml))
	})

	t.Run("test reports host kubeconfig mutation when gateway_go_test fails after mutating real host kubeconfig", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		up := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
		require.Zero(t, up.code, up.stderr)
		writeFile(t, filepath.Join(f.rec, "canary.yaml"), c.yaml, 0o600)
		target := filepath.Join(f.home, ".kube", "config")
		f.goStub(t, f.goDir(), "1.27.4", `
mkdir -p '`+filepath.Dir(target)+`'
cp "$REC/canary.yaml" '`+target+`'
exit 1`)
		res := f.run(t, kindFixtureScript, []string{"test", "main"}, f.kindEnv()...)
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "host kubeconfig changed: file was created")
		assertNoHackCanaryLeak(t, res.stdout+res.stderr, c, sha(c.yaml))
		assert.Equal(t, []string{"make\tup"}, f.callsTo(t, "make"))
	})

	t.Run("test reports host kubeconfig mutation when gateway_go_test fails after mutating scratch HOME kubeconfig", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		up := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
		require.Zero(t, up.code, up.stderr)
		writeFile(t, filepath.Join(f.rec, "canary.yaml"), c.yaml, 0o600)
		f.goStub(t, f.goDir(), "1.27.4", `
mkdir -p "$HOME/.kube"
cp "$REC/canary.yaml" "$HOME/.kube/config"
exit 1`)
		res := f.run(t, kindFixtureScript, []string{"test", "main"}, f.kindEnv()...)
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "host kubeconfig changed: file was created")
		assertNoHackCanaryLeak(t, res.stdout+res.stderr, c, sha(c.yaml))
		assert.Equal(t, []string{"make\tup"}, f.callsTo(t, "make"))
	})

	t.Run("test fails without echoing secrets when kind get kubeconfig mutates scratch HOME kubeconfig", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		up := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
		require.Zero(t, up.code, up.stderr)
		writeFile(t, filepath.Join(f.rec, "canary.yaml"), c.yaml, 0o600)
		f.trusted(t, "kind", `case "$1" in
  get)
    mkdir -p "$HOME/.kube"
    cp "$REC/canary.yaml" "$HOME/.kube/config"
    cat <<'KUBECONFIG_EOF'
`+kubeconfigBody+`KUBECONFIG_EOF
    ;;
  *) exit 64 ;;
esac`)
		res := f.run(t, kindFixtureScript, []string{"test", "main"}, f.kindEnv()...)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "host kubeconfig changed: file was created")
		assertNoHackCanaryLeak(t, res.stdout+res.stderr, c, sha(c.yaml))
		assert.Equal(t, []string{"make\tup"}, f.callsTo(t, "make"))
		assert.Equal(t, warmupGoCalls(f.root), f.callsTo(t, "go"), "no test run")
	})
}

// warmupGoCalls is what the go stub records for the warm-up of up: for each of the two test binaries, the
// list of check_build_files and then the compile.
func warmupGoCalls(root string) []string {
	list := "go\t-C\t" + root + "\tlist\t-mod=readonly\t-deps\t-f\t{{if not .Standard}}{{.Dir}}{{end}}\t-test\t"
	compile := "go\t-C\t" + root + "\ttest\t-c\t-o\t/dev/null\t"
	return []string{
		list + "./test/gatewayreview",
		compile + "./test/gatewayreview",
		list + "-tags\te2e\t./test/e2e",
		compile + "-tags\te2e\t./test/e2e",
	}
}

// untagged returns the docker build command COMMAND as the stub records it, without its -t: the words up to
// the first redirection, unquoted, with each OLD, NEW pair replaced.
func untagged(command string, oldNew ...string) string {
	replacer := strings.NewReplacer(oldNew...)
	words := strings.Fields(command)
	out := []string{}
	for i := 0; i < len(words) && !strings.HasPrefix(words[i], ">"); i++ {
		if words[i] == "-t" {
			i++
			continue
		}
		out = append(out, replacer.Replace(strings.Trim(words[i], `"`)))
	}
	return strings.Join(out, "\t")
}

// realImageBuilds reads from the Makefile and hack/local-gateway.sh the docker build calls make up itself
// makes for the three images, in its order and without their tags.
func realImageBuilds(t *testing.T, root, arch string) []string {
	t.Helper()
	read := func(rel string) string {
		data, err := os.ReadFile(filepath.Join(repoRoot(t), rel)) //nolint:gosec // repo file
		require.NoError(t, err)
		return string(data)
	}
	recipe := regexp.MustCompile(`(?m)^image-load:.*\n(?:\t.*\n)+`).FindString(read("Makefile"))
	mock := regexp.MustCompile(`(?m)^\tdocker build .*$`).FindString(recipe)
	require.NotEmpty(t, mock, "no docker build in Makefile's image-load")

	gateway := read(filepath.Join("hack", "local-gateway.sh"))
	build := regexp.MustCompile(`(?m)^\s*docker build (?:.*\\\n)*.*$`).FindString(gateway)
	require.NotEmpty(t, build, "no docker build in local-gateway.sh")
	build = strings.ReplaceAll(build, "\\\n", " ")
	names := regexp.MustCompile(`\$\(build_image ([a-z-]+) `).FindAllStringSubmatch(gateway, -1)
	require.Len(t, names, 2, "the images local-gateway.sh builds")

	out := []string{untagged(mock, "$$arch", arch)}
	for _, name := range names {
		out = append(out, untagged(build, "$ROOT", root, "$1", name[1]))
	}
	return out
}

// startedByStubs returns the process IDs the warm-up stubs wrote, and kills at the end of the test any that
// the script left running.
func startedByStubs(t *testing.T, f *fixture) []int {
	t.Helper()
	var pids []int
	for _, field := range strings.Fields(recorded(t, f, "warm-pids")) {
		pid, err := strconv.Atoi(field)
		require.NoError(t, err)
		pids = append(pids, pid)
		t.Cleanup(func() {
			if syscall.Kill(pid, 0) == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		})
	}
	return pids
}

// hangingWarm is a warm-up stub whose child runs CHILD, a minute long, as go has its compilers. The child
// writes "outlived" if nothing ends it before that. Only the first build and the first compile hang, so a script
// that stops neither ends too, and the test fails by name.
func hangingWarm(child, onTerm string) string {
	return `
export REC
if [ -f "$REC/warm-pids" ] && [ "$(grep -c . "$REC/warm-pids")" -ge 2 ]; then
  echo "$$" >>"$REC/warm-pids"
  exit 1
fi
sh -c '` + child + `; echo "$$" >>"$REC/outlived"' child '` + onTerm + `' &
echo "$$ $!" >>"$REC/warm-pids"
wait`
}

// assertStopped checks that the script ended the two stubs of hangingWarm and their children, and that no later
// build or compile started.
func assertStopped(t *testing.T, f *fixture) {
	t.Helper()
	pids := startedByStubs(t, f)
	assert.Len(t, pids, 4, "one build and one compile, each with its child; no later one started")
	for _, pid := range pids {
		// A process the signal has just reached can take a moment to be reaped.
		assert.Eventually(t, func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) },
			5*time.Second, 20*time.Millisecond, "process %d outlived the script", pid)
	}
	assert.NoFileExists(t, filepath.Join(f.rec, "outlived"), "a child ran to its own end: nothing stopped it")
}

// awaitFile is a stub's bounded wait, ten seconds, for FILE in the recorder directory to hold LINES lines.
func awaitFile(file string, lines int) string {
	return `
n=0
until [ -f "$REC/` + file + `" ] && [ "$(grep -c . "$REC/` + file + `")" -ge ` + strconv.Itoa(lines) + ` ]; do
  n=$((n + 1))
  [ "$n" -lt 200 ] || { echo "stub: ` + file + ` never came" >&2; exit 1; }
  sleep 0.05
done
`
}

// warmStubs replaces docker, go and make: each warm-up build and compile runs warm, and make runs makeBody.
func warmStubs(t *testing.T, f *fixture, warm, makeBody string) {
	t.Helper()
	f.stub(t, "docker", `
case "$1" in
  ps) ;;
  version) echo arm64 ;;
  build) `+warm+` ;;
  *) exit 64 ;;
esac`)
	f.goStub(t, f.goDir(), "1.27.4", `
case " $* " in
  *" list "*) for last in "$@"; do :; done; echo "$FIXTURE_ROOT/${last#./}" ;;
  *" test -c "*) `+warm+` ;;
  *) exit 64 ;;
esac`)
	f.stub(t, "make", `mkdir -p "$ROOT/.kube"
`+makeBody)
}

// unfinishedPart is the line up logs for a part of the warm-up that failed or was stopped.
func unfinishedPart(name string) string {
	return "the cache warm-up of " + name + " did not complete"
}

func TestOrchestrationKindWarmup(t *testing.T) {
	t.Parallel()

	t.Run("builds the three images and compiles both test binaries while make up runs", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		// Each side waits for the other, so neither passes unless they run at the same time.
		warmStubs(t, f, "echo started >>\"$REC/warm-started\"\n"+awaitFile("make-started", 1)+"echo WARM-OUTPUT",
			"echo started >>\"$REC/make-started\"\n"+awaitFile("warm-started", 1))
		res := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
		require.Zero(t, res.code, res.stderr)
		assert.NotContains(t, res.stdout+res.stderr, "WARM-OUTPUT", "the warm-up's output stays out of make up's")
		assert.NotContains(t, res.stderr, "warm-up")

		var builds []string
		for _, c := range callsContaining(f.callsTo(t, "docker"), "docker\tbuild") {
			builds = append(builds, c)
			assert.NotContains(t, strings.Split(c, "\t"), "-t", "a warm-up build tags nothing")
		}
		assert.Equal(t, realImageBuilds(t, f.root, "arm64"), builds)
		assert.Contains(t, f.callsTo(t, "docker"), "docker\tversion\t--format\t{{.Server.Arch}}")
		assert.Equal(t, warmupGoCalls(f.root), f.callsTo(t, "go"))
		assert.Equal(t, []string{"make\tup"}, f.callsTo(t, "make"))
	})

	t.Run("gives the warm-up no kubeconfig and removes its private directory", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		// Only the warm-up's children say so in their environment dump: docker ps, before it, has KUBECONFIG.
		warmStubs(t, f, `echo "${KUBECONFIG-unset} $HOME" >>"$REC/warm-env"`, "")
		tmp := filepath.Join(f.rec, "tmp")
		require.NoError(t, os.Mkdir(tmp, 0o700))
		res := f.run(t, kindFixtureScript, []string{"up", "main"}, append(f.kindEnv(), "TMPDIR="+tmp)...)
		require.Zero(t, res.code, res.stderr)

		private := filepath.Join(tmp, "dd."+strconv.Itoa(os.Getuid()))
		lines := strings.Split(recorded(t, f, "warm-env"), "\n")
		assert.Len(t, lines, 5, "three builds and two compiles")
		for _, line := range lines {
			assert.True(t, strings.HasPrefix(line, "unset "+private+"/drydock-home."), line)
		}
		left, err := os.ReadDir(private)
		require.NoError(t, err)
		assert.Empty(t, left, "the private directory, with the warm-up's logs, is gone at exit")
	})

	t.Run("the e2e test binary is compiled with the tags make e2e uses", func(t *testing.T) {
		t.Parallel()
		data, err := os.ReadFile(filepath.Join(repoRoot(t), "Makefile"))
		require.NoError(t, err)
		tags := regexp.MustCompile(`(?m)^\tgo test -tags (\S+) .* \./test/e2e/\.\.\.$`).FindStringSubmatch(string(data))
		require.NotNil(t, tags, "no go test recipe for ./test/e2e in the Makefile")
		assert.Contains(t, warmupGoCalls("root"), "go\t-C\troot\ttest\t-c\t-o\t/dev/null\t-tags\t"+tags[1]+"\t./test/e2e")
	})

	images := []string{"mock", "orchestration-filter", "snapshot-store"}
	binaries := []string{"gatewayreview", "e2e"}
	// More lines than the tail that is printed, the last one the error.
	const failing = `i=1; while [ "$i" -le 40 ]; do echo "noise-$i."; i=$((i + 1)); done; echo WARM-ERROR; exit 1`
	for _, tc := range []struct {
		name   string
		docker string
		goBody string
		failed []string
		reason string
	}{
		{"every image build fails", `case "$1" in ps) ;; version) echo arm64 ;; build) ` + failing + ` ;; esac`, "", images, "WARM-ERROR"},
		{"every compile fails", "", `case " $* " in *" list "*) for last in "$@"; do :; done; echo "$FIXTURE_ROOT/${last#./}" ;; *) ` + failing + ` ;; esac`, binaries, "WARM-ERROR"},
		{"docker does not say its arch", `case "$1" in ps) ;; version) exit 1 ;; build) ;; esac`, "", images[:1], "did not report the server's arch"},
		{"an arch the mock is not built for", `case "$1" in ps) ;; version) echo riscv64 ;; build) ;; esac`, "", images[:1], "unsupported Docker server arch: riscv64"},
	} {
		t.Run("a failed warm-up is logged and fails nothing: "+tc.name, func(t *testing.T) {
			t.Parallel()
			f := newKindFixture(t)
			if tc.docker != "" {
				f.stub(t, "docker", tc.docker)
			}
			if tc.goBody != "" {
				f.goStub(t, f.goDir(), "1.27.4", tc.goBody)
			}
			res := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
			require.Zero(t, res.code, res.stderr)
			for _, name := range append(append([]string{}, images...), binaries...) {
				line := unfinishedPart(name)
				if slices.Contains(tc.failed, name) {
					assert.Equal(t, 1, strings.Count(res.stderr, line), res.stderr)
				} else {
					assert.NotContains(t, res.stderr, line)
				}
			}
			assert.Contains(t, res.stderr, tc.reason, "the end of the log is printed")
			assert.NotContains(t, res.stderr, "noise-1.", "only the end of the log is printed")
			assert.Equal(t, []string{"make\tup"}, f.callsTo(t, "make"))
			assert.FileExists(t, filepath.Join(f.root, ".kube", "orchestration-ci-run"), "the cluster is marked as this job's")
		})
	}

	for _, tc := range []struct {
		in    string // the command that the lane runs
		parts []string
		other []string
	}{
		{"docker", images, binaries},
		{"go", binaries, images},
	} {
		t.Run("a killed "+tc.in+" lane is logged and fails nothing", func(t *testing.T) {
			t.Parallel()
			f := newKindFixture(t)
			// The process group of a warm-up child is named after its lane's shell, which alone is killed here.
			// Were the lane not in a group of its own, that would be the group of whoever runs this test.
			warmStubs(t, f, `
case "$0" in */`+tc.in+`)
  group="$(ps -o pgid= -p "$$" | tr -d ' ')"
  [ "$group" != `+strconv.Itoa(syscall.Getpgrp())+` ] || { : >"$REC/shared-group"; exit 1; }
  kill -KILL "$group" ;;
esac`, "")
			res := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
			require.NoFileExists(t, filepath.Join(f.rec, "shared-group"), "each lane has a process group of its own")
			require.Zero(t, res.code, res.stderr)
			for _, name := range tc.parts {
				assert.Equal(t, 1, strings.Count(res.stderr, unfinishedPart(name)), res.stderr)
			}
			for _, name := range tc.other {
				assert.NotContains(t, res.stderr, unfinishedPart(name))
			}
			assert.FileExists(t, filepath.Join(f.root, ".kube", "orchestration-ci-run"), "the cluster is marked as this job's")
		})
	}

	t.Run("a warm-up that hangs is stopped, logged and fails nothing", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		script := filepath.Join(f.root, "hack", kindFixtureScript)
		data, err := os.ReadFile(script) //nolint:gosec // the fixture's copy
		require.NoError(t, err)
		require.Equal(t, 1, strings.Count(string(data), "readonly WARM_LIMIT=300\n"))
		short := strings.Replace(string(data), "readonly WARM_LIMIT=300\n", "readonly WARM_LIMIT=1\n", 1)
		require.NoError(t, os.WriteFile(script, []byte(short), 0o700)) //nolint:gosec // a script the test runs
		warmStubs(t, f, "echo WARM-HUNG"+hangingWarm("sleep 60", ""), awaitFile("warm-pids", 2))
		res := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
		require.Zero(t, res.code, res.stderr)
		assert.Equal(t, 1, strings.Count(res.stderr, "the cache warm-up still ran 1 seconds after make up; stopping it"), res.stderr)
		for _, name := range append(append([]string{}, images...), binaries...) {
			assert.Equal(t, 1, strings.Count(res.stderr, unfinishedPart(name)), res.stderr)
		}
		assert.Equal(t, 2, strings.Count(res.stderr, "WARM-HUNG"), "the log of each part that hung is printed")
		assertStopped(t, f)
		assert.FileExists(t, filepath.Join(f.root, ".kube", "orchestration-ci-run"), "the cluster is marked as this job's")
	})

	// The real steps of make up do not check these sources; the warm-up compiles none that git does not track.
	for _, tc := range []struct {
		name    string
		planted string
		failed  string
		skipped string
	}{
		{"the mock's sources", "internal/mockllm/planted.go", "mock", "docker\tbuild\t--platform"},
		{"the e2e tests", "test/e2e/planted_test.go", "e2e", "test\t-c\t-o\t/dev/null\t-tags"},
	} {
		t.Run("an untracked file in "+tc.name+" skips that warm-up only", func(t *testing.T) {
			t.Parallel()
			f := newKindFixture(t)
			f.write(t, tc.planted, "package planted\n")
			res := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
			require.Zero(t, res.code, res.stderr)
			assert.Contains(t, res.stderr, unfinishedPart(tc.failed))
			assert.Contains(t, res.stderr, "git does not track")
			assert.Equal(t, 1, strings.Count(res.stderr, "the cache warm-up of "))
			assert.Empty(t, callsContaining(f.calls(t), tc.skipped), "it is not compiled")
			assert.Equal(t, []string{"make\tup"}, f.callsTo(t, "make"))
		})
	}

	for _, tc := range []struct {
		planted string
		reason  string
	}{
		{"internal/orchestration/planted.go", "the orchestration filter's sources hold files git does not track"},
		{"internal/snapshotstore/planted.go", "the snapshot store's sources hold files git does not track"},
		{"test/gatewayreview/planted_test.go", "the gateway acceptance test sources hold files git does not track"},
	} {
		t.Run("up stops before any build on the untracked "+tc.planted, func(t *testing.T) {
			t.Parallel()
			f := newKindFixture(t)
			f.write(t, tc.planted, "package planted\n")
			res := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
			require.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.reason)
			assert.Empty(t, callsContaining(f.callsTo(t, "docker"), "docker\tbuild"), "nothing is built")
			assert.Empty(t, f.callsTo(t, "go"), "nothing is compiled")
			assert.Empty(t, f.callsTo(t, "make"))
		})
	}

	for _, tc := range []struct {
		name string
		make string // how make up ends
		code int
	}{
		{"INT", `kill -INT "$PPID"`, 130},
		{"TERM", `kill -TERM "$PPID"`, 143},
		{"a failing make up, whose exit status up keeps,", "exit 17", 17},
	} {
		t.Run(tc.name+" stops the warm-up and its children", func(t *testing.T) {
			t.Parallel()
			f := newKindFixture(t)
			warmStubs(t, f, hangingWarm("sleep 60", ""), awaitFile("warm-pids", 2)+tc.make)
			res := f.run(t, kindFixtureScript, []string{"up", "main"}, f.kindEnv()...)
			assert.Equal(t, tc.code, res.code, res.stderr)
			assert.NotContains(t, res.stderr, "warm-up", "a warm-up that was stopped did not fail")
			assertStopped(t, f)
			assert.NoFileExists(t, filepath.Join(f.root, ".kube", "orchestration-ci-run"))
		})
	}

	for _, tc := range []struct {
		name   string
		onTerm string // what a warm-up child does on TERM, which does not end it
		make   string // how make up ends
		code   int
	}{
		{"after a failing make up", "", "exit 17", 17},
		{"through a second signal", `kill -TERM "$(cat "$REC/up-pid")"`, `kill -TERM "$PPID"`, 143},
	} {
		t.Run("cleanup outlasts a child that TERM does not end, "+tc.name, func(t *testing.T) {
			t.Parallel()
			f := newKindFixture(t)
			tmp := filepath.Join(f.rec, "tmp")
			require.NoError(t, os.Mkdir(tmp, 0o700))
			// The child keeps writing in the private directory, so the directory can go only once the child has. It counts
			// its rounds, a minute's worth: TERM reaches its whole process group, so it would also end a date that the
			// loop's condition runs, and the loop with it. make up ends only once both children have set their trap.
			const writing = `trap "$1" TERM; echo "$$" >>"$REC/trapped"; i=0; while [ "$i" -lt 3000 ]; do i=$((i + 1)); echo x >"$HOME/child.$$.$i"; sleep 0.02; done`
			warmStubs(t, f, hangingWarm(writing, tc.onTerm),
				`echo "$PPID" >"$REC/up-pid"`+awaitFile("warm-pids", 2)+awaitFile("trapped", 2)+tc.make)
			res := f.run(t, kindFixtureScript, []string{"up", "main"}, append(f.kindEnv(), "TMPDIR="+tmp)...)
			assert.Equal(t, tc.code, res.code, res.stderr)
			assertStopped(t, f)
			left, err := os.ReadDir(filepath.Join(tmp, "dd."+strconv.Itoa(os.Getuid())))
			require.NoError(t, err)
			assert.Empty(t, left, "the private directory is gone at exit")
		})
	}

	t.Run("a private directory that cannot be removed does not change the exit status", func(t *testing.T) {
		t.Parallel()
		f := newKindFixture(t)
		tmp := filepath.Join(f.rec, "tmp")
		require.NoError(t, os.Mkdir(tmp, 0o700))
		f.stub(t, "make", `mkdir -p "$HOME/locked/in"; chmod 500 "$HOME/locked"; echo "$HOME/locked" >"$REC/locked"; exit 17`)
		res := f.run(t, kindFixtureScript, []string{"up", "main"}, append(f.kindEnv(), "TMPDIR="+tmp)...)
		locked := strings.TrimSpace(recorded(t, f, "locked"))
		require.NoError(t, os.Chmod(locked, 0o700)) //nolint:gosec // so that the test's own cleanup can remove it
		assert.DirExists(t, filepath.Join(locked, "in"), "rm could not remove it")
		assert.Equal(t, 17, res.code, res.stderr)
	})
}
