package hack_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const kindFixtureScript = "orchestration-kind.sh"
const testCorrelation = "drydock-acceptance-0123456789abcdef0123456789abcdef"
const seedCorrelation = "drydock-acceptance-00000000000000000000000000000002"

// newKindFixture runs orchestration-kind.sh with the shared fixture: verified stubs of kubectl, helm, kind
// and jq in .bin, docker, make, openssl and curl stubs in the system directories, and go in GO_DIRS.
func newKindFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, kindFixtureScript, "gateway-client.sh")
	f.gitInit(t)
	f.trusted(t, "jq", `exec "`+realJQ(t)+`" "$@"`)
	f.trusted(t, "kubectl", kindKubectlStub)
	f.trusted(t, "helm", `
case "$*" in
  *" get values "*) printf '{"subscription":{"enabled":%s}}\n' "${SUBSCRIPTION:-false}" ;;
  *" status "*) echo "{\"version\":${RELEASE_VERSION:-2},\"info\":{\"status\":\"deployed\"}}" ;;
  *" upgrade "*) ;;
  *) exit 64 ;;
esac`)
	f.trusted(t, "kind", `case "$1" in
  get) cat <<'KUBECONFIG_EOF'
`+kubeconfigBody+`KUBECONFIG_EOF
    ;;
  load) [ "$*" = "load docker-image drydock/orchestration-filter:ci --name drydock" ] ;;
  *) exit 64 ;;
esac`)
	f.stub(t, "docker", `
case "$1" in
  ps) [ "${EXISTING_KIND:-}" != yes ] || echo existing ;;
  port) echo "${API_ENDPOINT:-127.0.0.1:34567}" ;;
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
    [ "$DRYDOCK_GATEWAY_URL" = https://localhost:18443 ] && [ -f "$DRYDOCK_GATEWAY_CA" ] &&
      [ -z "${DRYDOCK_GATEWAY_TOKEN+x}${DRYDOCK_GATEWAY_OTHER_TOKEN+x}${SSL_CERT_FILE+x}${CURL_CA_BUNDLE+x}" ] &&
      [ -z "${DRYDOCK_GATEWAY_OTHER_TASK_ID+x}${DRYDOCK_GATEWAY_OTHER_CONTEXT_ID+x}" ] &&
      [ "$(grep -c 'allowedAgents:' "$DRYDOCK_E2E_ORCHESTRATION_VALUES")" = 1 ] &&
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
	f.goStub(t, f.goDir(), "1.27.4", kindGoStub)
	// A checkout tracks go.mod, which the filter builds from (check_filter_files).
	gitRun(t, f.root, "add", "go.mod")
	gitRun(t, f.root, "commit", "-q", "-m", "go.mod")
	return f
}

const kindKubectlStub = `
case "$*" in
  *" get agentgatewaymodel "*)
    printf '{"items":[%s]}\n' "$(for m in claude-opus-5-5 claude-sonnet-5-5 claude-haiku-5-5; do
      printf '{"metadata":{"name":"%s"},"spec":{"provider":"OpenAI","baseURL":"%s"}},' "$m" "${MODEL_URL:-http://mock-llm.drydock-inference.svc.cluster.local:8080/v1}"
    done | sed 's/,$//')" ;;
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
[ -f "$DRYDOCK_GATEWAY_CA" ] && [ -z "${SSL_CERT_FILE+x}${CURL_CA_BUNDLE+x}" ] || exit 65
[ "$GOFLAGS" = "" ] && [ "$GOWORK" = off ] && [ "$GOTOOLCHAIN" = local ] || exit 69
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
	t.Run("runs mock acceptance and the e2e suite", func(t *testing.T) {
		f := newKindFixture(t)
		up := f.run(t, kindFixtureScript, []string{"up"}, f.kindEnv("INFERENCE_PROFILE=bedrock")...)
		require.Zero(t, up.code, up.stderr)
		output, err := os.ReadFile(filepath.Join(f.rec, "output"))
		require.NoError(t, err)
		assert.Equal(t, "owned=true\n", string(output))

		res := f.run(t, kindFixtureScript, []string{"test"}, f.kindEnv("SSL_CERT_FILE=/planted/ca.pem", "CURL_CA_BUNDLE=/planted/ca.pem")...)
		require.Zero(t, res.code, res.stderr)
		assert.Contains(t, res.stderr, "confirmed the MCP control invocation")
		assert.Contains(t, res.stderr, "confirmed successful A2A and MCP requests")
		assert.Equal(t, []string{"make\tup", "make\te2e"}, f.callsTo(t, "make"))
		assert.Equal(t, []string{
			"go\t-C\t" + f.root + "\ttest\t-count=1\t-v\t-run\t^TestGatewayReviewSeedControl$\t./test/gatewayreview",
			"go\t-C\t" + f.root + "\ttest\t-count=1\t-v\t-run\t^TestGatewayReviewAcceptance$\t./test/gatewayreview",
		}, f.callsTo(t, "go"))
		calls := strings.Join(f.calls(t), "\n")
		assert.NotContains(t, calls, "caller-a.fixture", "no argument list carries a token")
		assert.NotContains(t, calls, "caller-b.fixture", "no argument list carries a token")
		assert.NotContains(t, res.stdout+res.stderr, "caller-a.fixture")
		assert.NotContains(t, res.stdout+res.stderr, "caller-b.fixture")
		// The test callers' tokens reach go test, which needs both identities, and no other child.
		for _, tool := range []string{"kubectl", "helm", "kind", "jq", "docker", "make", "openssl"} {
			for _, env := range f.childEnvs(t, tool) {
				for name, value := range env {
					assert.NotContains(t, value, "caller-a.fixture", "%s received a token in %s", tool, name)
					assert.NotContains(t, value, "caller-b.fixture", "%s received a token in %s", tool, name)
				}
			}
		}
		assert.Len(t, f.childEnvs(t, "go"), 2)
	})

	// The e2e recipe runs go by name: the go use_go verified (here the CI job's, newer) comes before a stale
	// one in a system directory.
	t.Run("make e2e finds the verified go before a system one", func(t *testing.T) {
		f := newKindFixture(t)
		ciGo := t.TempDir()
		f.goStub(t, ciGo, "1.27.4", kindGoStub)
		writeFile(t, filepath.Join(f.stubs, "go"), "#!/bin/sh\necho 'go version go1.26.11 linux/arm64'\nexit 1\n", 0o700)
		path := "PATH=" + ciGo + ":" + f.stubs + ":" + f.sys
		up := f.run(t, kindFixtureScript, []string{"up"}, f.kindEnv(path)...)
		require.Zero(t, up.code, up.stderr)
		res := f.run(t, kindFixtureScript, []string{"test"}, f.kindEnv(path)...)
		require.Zero(t, res.code, res.stderr)
		got, err := os.ReadFile(filepath.Join(f.rec, "e2e-go"))
		require.NoError(t, err)
		resolved, err := filepath.EvalSymlinks(ciGo)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(resolved, "go"), strings.TrimSpace(string(got)), "make e2e must run the verified go")
		assert.Len(t, f.callsTo(t, "go"), 2, "the gateway tests ran the CI go")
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
		{"subscription enabled", "test", "SUBSCRIPTION=true", "subscription must be disabled"},
		{"release without the local gateway step", "test", "RELEASE_VERSION=1", "freshly deployed drydock release"},
		{"release upgraded after make up", "test", "RELEASE_VERSION=3", "freshly deployed drydock release"},
		{"review agent unready", "test", "REVIEW_UNREADY=yes", "review agent did not become ready"},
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

	t.Run("an untracked file in the filter's sources is refused before the build", func(t *testing.T) {
		f := newKindFixture(t)
		f.write(t, ".kube/orchestration-ci-run", "23:1:e2e\n")
		f.write(t, "internal/orchestration/planted.go", "package orchestration\n")
		res := f.run(t, kindFixtureScript, []string{"test"}, f.kindEnv()...)
		require.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "the orchestration filter's sources hold files git does not track")
		assert.Empty(t, f.callsTo(t, "docker"), "nothing is built")
		assert.Empty(t, f.callsTo(t, "kubectl"))
		assert.Empty(t, f.callsTo(t, "go"))
		assert.Empty(t, f.callsTo(t, "make"))
	})

	t.Run("a planted .bin tool is refused before it runs", func(t *testing.T) {
		for _, tool := range []string{"kubectl", "helm", "kind", "jq"} {
			t.Run(tool, func(t *testing.T) {
				f := newKindFixture(t)
				f.write(t, ".kube/orchestration-ci-run", "23:1:e2e\n")
				plant(t, f, tool)
				res := f.run(t, kindFixtureScript, []string{"test"}, f.kindEnv()...)
				assert.Equal(t, 1, res.code, res.stderr)
				assert.Contains(t, res.stderr, tool+" in .bin is not the verified binary")
				assert.Empty(t, f.plantedRuns(t))
				assert.Empty(t, f.callsTo(t, "go"))
			})
		}
	})
}
