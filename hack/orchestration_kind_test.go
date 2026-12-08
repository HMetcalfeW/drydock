package hack_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const kindFixtureScript = "orchestration-kind.sh"
const testCorrelation = "drydock-acceptance-0123456789abcdef0123456789abcdef"
const seedCorrelation = "drydock-acceptance-00000000000000000000000000000002"

func newKindFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{root: t.TempDir(), stubs: t.TempDir(), rec: t.TempDir(), sys: systemBin(t)}
	for _, script := range []string{"lib.sh", kindFixtureScript} {
		copyFile(t, filepath.Join(repoRoot(t), "hack", script), filepath.Join(f.root, "hack", script), 0o700)
	}
	f.write(t, "install/versions.env", "# synthetic fixture pins\n")
	writeFile(t, filepath.Join(f.rec, "rec.sh"), recorderLib, 0o600)
	t.Setenv("PATH", filepath.Join(repoRoot(t), ".bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	jq, err := exec.LookPath("jq")
	require.NoError(t, err, "install the repo's pinned tools with make tools")
	require.NoError(t, os.Symlink(jq, filepath.Join(f.stubs, "jq")))
	f.stub(t, "docker", `
case "$1" in
  context) echo default ;;
  ps) [ "${EXISTING_KIND:-}" != yes ] || echo existing ;;
  port) echo '127.0.0.1:44443' ;;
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
    [ "$DRYDOCK_GATEWAY_URL" = https://localhost:18443 ] &&
      [ "$DRYDOCK_GATEWAY_TOKEN" = caller-a.fixture ] &&
      [ -f "$REC/triage-ready" ] &&
      [ -f "$SSL_CERT_FILE" ] && [ "$CURL_CA_BUNDLE" = "$SSL_CERT_FILE" ] &&
      [ -z "${DRYDOCK_GATEWAY_OTHER_TOKEN:-}${DRYDOCK_GATEWAY_OTHER_TASK_ID:-}${DRYDOCK_GATEWAY_OTHER_CONTEXT_ID:-}" ] &&
      [ "$(grep -c 'allowedAgents:' "$DRYDOCK_E2E_ORCHESTRATION_VALUES")" = 1 ] &&
      grep -Fxq '    - triage' "$DRYDOCK_E2E_ORCHESTRATION_VALUES" &&
      grep -q 'e2e-claude-haiku-5-5' "$DRYDOCK_E2E_ORCHESTRATION_VALUES"
    ;;
  *) exit 64 ;;
esac`)
	f.stub(t, "kind", `[ "$*" = "load docker-image drydock/orchestration-filter:ci --name drydock" ]`)
	f.stub(t, "helm", `
case "$*" in
  *" get values "*) printf '{"subscription":{"enabled":%s}}\n' "${SUBSCRIPTION:-false}" ;;
  *" status "*) echo '{"version":1,"info":{"status":"deployed"}}' ;;
  *" upgrade "*)
    case "$*" in *" -f charts/drydock/personas/review.yaml "*) ;; *) exit 64 ;; esac
    case "$*" in *" -f charts/drydock/personas/triage.yaml "*) ;; *) exit 64 ;; esac ;;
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
	f.stub(t, "kubectl", kindKubectlStub)
	f.stub(t, "curl", "exit 65")
	f.stub(t, "go", kindGoStub)
	return f
}

const kindKubectlStub = `
case "$*" in
  "config view --minify -o json")
    printf '{"current-context":"kind-drydock","clusters":[{"cluster":{"server":"%s"}}]}\n' "${API_SERVER:-https://127.0.0.1:44443}" ;;
  *" get agentgatewaymodel "*)
    jq -nc --arg url "${MODEL_URL:-http://mock-llm.drydock-inference.svc.cluster.local:8080/v1}" '
      {items:[["claude-opus-5-5","claude-sonnet-5-5","claude-haiku-5-5"][] |
        {metadata:{name:.},spec:{provider:"OpenAI",baseURL:$url}}]}' ;;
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
  *" auth can-i "*)
    if [ "${ALLOW_PORTFORWARD:-}" = yes ]; then echo yes; exit 0; fi
    echo no; exit 1 ;;
  *" port-forward --address 127.0.0.1 svc/orchestration 18443:443")
    echo 'Forwarding from 127.0.0.1:18443 -> 443'
    exec sleep 40 ;;
  *" create token drydock-e2e-owner "*) echo caller-a.fixture ;;
  *" create token drydock-e2e-other "*) echo caller-b.fixture ;;
  *" logs -l gateway.networking.k8s.io/gateway-name=orchestration "*)
    echo "startup message"
    echo '{"fields":{"drydock_acceptance_id":"` + seedCorrelation + `","drydock_path":"/mcp","http.status":200}}'
    echo '{"fields":{"drydock_acceptance_id":"` + testCorrelation + `","drydock_path":"/mcp","http.status":200}}'
    echo '{"fields":{"drydock_acceptance_id":"` + testCorrelation + `","drydock_path":"/agents/kagent/review","http.status":200}}' ;;
  *) exit 64 ;;
esac`

const kindGoStub = `
[ -f "$REC/review-ready" ] || exit 68
[ -f "$CURL_CA_BUNDLE" ] && [ "$CURL_CA_BUNDLE" = "$SSL_CERT_FILE" ] || exit 65
[ "$DRYDOCK_GATEWAY_REVIEW" = mock ] &&
  [ "$DRYDOCK_GATEWAY_URL" = https://localhost:18443 ] &&
  [ "$DRYDOCK_GATEWAY_OTHER_TOKEN" = caller-b.fixture ] || exit 66
case "$*" in
  *TestGatewayReviewSeedControl*)
    [ -z "${DRYDOCK_GATEWAY_TOKEN:-}" ] && [ -n "$DRYDOCK_GATEWAY_CI_SEED_PATH" ] || exit 67
    echo '{"id":"task-fixture","contextId":"context-fixture"}' > "$DRYDOCK_GATEWAY_CI_SEED_PATH"
    echo "Gateway access-log correlation ID ` + seedCorrelation + `" ;;
  *TestGatewayReviewAcceptance*)
    [ "$DRYDOCK_GATEWAY_CI_MOCK" = true ] && [ "$DRYDOCK_GATEWAY_TOKEN" = caller-a.fixture ] &&
      [ "$DRYDOCK_GATEWAY_OTHER_TASK_ID" = task-fixture ] &&
      [ "$DRYDOCK_GATEWAY_OTHER_CONTEXT_ID" = context-fixture ] || exit 67
    echo "Gateway access-log correlation ID ` + testCorrelation + `" ;;
  *) exit 64 ;;
esac`

func (f *fixture) kindEnv(extra ...string) []string {
	return append([]string{
		"CI=true", "GITHUB_ACTIONS=true", "RUNNER_ENVIRONMENT=github-hosted", "GITHUB_WORKSPACE=" + f.root,
		"GITHUB_RUN_ID=23", "GITHUB_RUN_ATTEMPT=1", "GITHUB_JOB=e2e", "GITHUB_OUTPUT=" + filepath.Join(f.rec, "output"),
		"RUNNER_TEMP=" + f.rec,
	}, extra...)
}

func TestOrchestrationKindCI(t *testing.T) {
	t.Run("runs mock acceptance and the e2e suite", func(t *testing.T) {
		f := newKindFixture(t)
		up := f.run(t, kindFixtureScript, []string{"up"}, f.kindEnv("INFERENCE_PROFILE=bedrock")...)
		require.Zero(t, up.code, up.stderr)
		output, err := os.ReadFile(filepath.Join(f.rec, "output"))
		require.NoError(t, err)
		assert.Equal(t, "owned=true\n", string(output))

		res := f.run(t, kindFixtureScript, []string{"test"}, f.kindEnv()...)
		require.Zero(t, res.code, res.stderr)
		assert.Contains(t, res.stderr, "confirmed the MCP control invocation")
		assert.Contains(t, res.stderr, "confirmed successful A2A and MCP requests")
		assert.Equal(t, []string{"make\tup", "make\te2e"}, f.callsTo(t, "make"))
		assert.Equal(t, []string{
			"go\ttest\t-count=1\t-v\t-run\t^TestGatewayReviewSeedControl$\t./test/gatewayreview",
			"go\ttest\t-count=1\t-v\t-run\t^TestGatewayReviewAcceptance$\t./test/gatewayreview",
		}, f.callsTo(t, "go"))
		for _, tool := range []string{"curl", "go", "helm", "kubectl", "make"} {
			args := strings.Join(f.callsTo(t, tool), "\n")
			assert.NotContains(t, args, "caller-a.fixture")
			assert.NotContains(t, args, "caller-b.fixture")
		}
		assert.NotContains(t, res.stdout+res.stderr, "caller-a.fixture")
		assert.NotContains(t, res.stdout+res.stderr, "caller-b.fixture")
	})

	for _, tc := range []struct {
		name   string
		action string
		env    string
		reason string
	}{
		{"local runner", "up", "RUNNER_ENVIRONMENT=self-hosted", "requires a GitHub-hosted e2e runner"},
		{"existing kind cluster", "up", "EXISTING_KIND=yes", "already exists"},
		{"missing ownership marker", "test", "", "was not created by this CI job"},
		{"different API server", "test", "API_SERVER=https://example.invalid", "kubeconfig must identify"},
		{"different model endpoint", "test", "MODEL_URL=https://example.invalid/v1", "exact mock endpoint"},
		{"subscription enabled", "test", "SUBSCRIPTION=true", "subscription must be disabled"},
		{"review agent unready", "test", "REVIEW_UNREADY=yes", "review agent did not become ready"},
		{"triage agent unready", "test", "TRIAGE_UNREADY=yes", "triage agent did not become ready"},
		{"port forward allowed", "test", "ALLOW_PORTFORWARD=yes", "ordinary ServiceAccount denial"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newKindFixture(t)
			if tc.action == "test" && tc.env != "" {
				f.write(t, ".kube/orchestration-ci-run", "23:1:e2e\n")
			}
			res := f.run(t, kindFixtureScript, []string{tc.action}, f.kindEnv(tc.env)...)
			require.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.reason)
			assert.Empty(t, f.callsTo(t, "curl"))
			assert.Empty(t, f.callsTo(t, "go"))
			assert.Empty(t, f.callsTo(t, "make"))
		})
	}
}
