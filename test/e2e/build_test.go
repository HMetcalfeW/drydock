//go:build e2e

package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/HMetcalfeW/drydock/internal/e2eguard"
)

// The build agent on a cluster: the chart's Harness, EgressPolicy, ModelConfig and template with the image the
// shard built, runs that the filter creates, and tasks through the gateway in which the mock model drives Claude
// Code's own tools. TestBuildHarnessProof asserts what decides whether the harness works and logs everything
// else it observes, and the three tests after it log what takes longest to observe; each test after those holds
// one thing the release promises about the build agent. They log names, shapes and sizes, never a token or a
// header's value. None calls t.Parallel: those of one shard share its worker pool, and the last test of shard
// build kills its worker.
const (
	buildImageEnv = "DRYDOCK_E2E_BUILD_IMAGE"
	// The chart's build agent (personas/build.yaml), the name of its Harness and EgressPolicy, its model on
	// the mock and its ModelConfig.
	buildAgent   = "build"
	buildHarness = "drydock-build"
	buildModel   = "claude-sonnet-5-5"
	buildConfig  = "claude-sonnet-5-5.build"
	// A second Agent on the chart's Harness, applied by hand, whose model keeps the x-api-key header that the
	// chart's models drop: it shows that the harness sends it. The model's name starts as the chart's does, so
	// Claude Code treats it as that model.
	buildWarmAgent     = "e2e-build-warm"
	buildControlModel  = "claude-sonnet-5-5-control"
	buildControlConfig = "claude-sonnet-5-5.control"
	buildGateway       = "http://inference-gateway.drydock-inference.svc.cluster.local:8080"
	buildCheckout      = "/data/workspace"
	// buildPatchKiB is the patch limit that the shard's fixture sets, the smallest the chart takes.
	buildPatchKiB = 4

	buildBudget     = 44 * time.Minute
	buildTurnBudget = 5 * time.Minute

	// The mock's bounds on a script (internal/mockllm/script.go): a larger one is refused whole.
	buildMaxArgBytes    = 4 << 10
	buildMaxScriptBytes = 16 << 10
)

var (
	buildImageRef = regexp.MustCompile(`^[a-z0-9.:/_-]+@sha256:[a-f0-9]{64}$`)
	// buildToken and buildQuery are what a logged text may not keep: a signed token or key, and a URL's query.
	buildToken = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+|sk-[A-Za-z0-9_-]{8,}`)
	buildQuery = regexp.MustCompile(`(https?://[^\s?"']+)\?[^\s"']*`)
	buildProbe = regexp.MustCompile(`(?m)^probe (\S+) rc=(\d+) remote-headers=(\d+) headers=\S* code=(\d{3}) `)

	// buildOrigins are the origins the chart's build EgressPolicy grants.
	buildOrigins = []string{
		"https://proxy.golang.org", "https://sum.golang.org", "https://github.com",
		"https://release-assets.githubusercontent.com", "https://dl.k8s.io", "https://get.helm.sh",
	}

	// buildHarnessEnv is what the chart's build Harness sets for the shell.
	buildHarnessEnv = [][2]string{
		{"GOTOOLCHAIN", "local"},
		{"GOPROXY", "https://proxy.golang.org|direct"},
		{"GOSUMDB", "sum.golang.org"},
		{"CGO_ENABLED", "0"},
		{"GOPATH", "/data/go"},
		{"GOCACHE", "/data/go-cache"},
		{"GOMODCACHE", "/data/go/pkg/mod"},
		{"GOTMPDIR", "/data"},
		{"DRYDOCK_MAX_PATCH_KIB", strconv.Itoa(buildPatchKiB)},
		{"BASH_MAX_OUTPUT_LENGTH", "150000"},
		{"BASH_DEFAULT_TIMEOUT_MS", "1200000"},
		{"BASH_MAX_TIMEOUT_MS", "1200000"},
	}
)

type buildObject struct {
	resource, name string
	manifest       map[string]any
}

func buildKagent(kind, name string, spec map[string]any) map[string]any {
	return map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       kind,
		"metadata":   map[string]any{"name": name, "namespace": nsKagent},
		"spec":       spec,
	}
}

func (o buildObject) namespace() string {
	metadata, _ := o.manifest["metadata"].(map[string]any)
	namespace, _ := metadata["namespace"].(string)
	return namespace
}

// buildControlObjects are the control's gateway model and ModelConfig. The model is on the mock, passes
// Messages through and, unlike the chart's, keeps the request's x-api-key header.
func buildControlObjects() []buildObject {
	return []buildObject{
		{"agentgatewaymodels.agentgateway.dev", buildControlModel, map[string]any{
			"apiVersion": "agentgateway.dev/v1alpha1",
			"kind":       "AgentgatewayModel",
			"metadata":   map[string]any{"name": buildControlModel, "namespace": nsInference},
			"spec": map[string]any{
				"parentRefs": []any{map[string]any{
					"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": "inference-gateway", "sectionName": "http",
				}},
				"provider": "Custom",
				"custom":   map[string]any{"formats": []any{map[string]any{"type": "Messages"}}},
				// The gateway appends /messages.
				"baseURL": e2eguard.MockRoot + "/v1",
				"policies": map[string]any{"headers": map[string]any{"request": map[string]any{
					"set": []any{map[string]any{"name": "x-drydock-via", "value": "agentgateway"}},
				}}},
			},
		}},
		{"modelconfigs.api.kagent.dev", buildControlConfig, buildKagent("ModelConfig", buildControlConfig, map[string]any{
			"provider":  "Anthropic",
			"model":     buildControlModel,
			"anthropic": map[string]any{"baseUrl": buildGateway},
			"actorJwt":  map[string]any{"audiences": []any{buildGateway}},
		})},
	}
}

// buildWarmObject is the control's Agent: the chart's Harness and EgressPolicy, and a template of its own.
func buildWarmObject() buildObject {
	return buildObject{"agents.api.kagent.dev", buildWarmAgent, buildKagent("Agent", buildWarmAgent, map[string]any{
		"harnessRef":       map[string]any{"name": buildHarness},
		"egressPolicyRefs": []any{map[string]any{"name": buildHarness}},
		"template": map[string]any{"inline": map[string]any{
			"description":  "Builds and tests a change in a repository and returns it as a patch.",
			"modelConfig":  map[string]any{"name": buildControlConfig},
			"systemPrompt": "You build and test code in your checkout. Report the change with drydock-patch.",
		}},
		"workspace": map[string]any{"repositories": []any{
			map[string]any{"url": workspaceRepo, "ref": workspaceCommit},
		}},
	})}
}

func buildApply(t *testing.T, objects ...buildObject) {
	t.Helper()
	items := make([]any, 0, len(objects))
	for _, o := range objects {
		items = append(items, o.manifest)
	}
	list := mustJSON(t, map[string]any{"apiVersion": "v1", "kind": "List", "items": items})
	res := runIn(t, time.Minute, cmdEnv(t), string(list), "kubectl", "apply", "-f", "-")
	require.Zero(t, res.code, "kubectl apply: %s", buildRedact(res.combined()))
	t.Log(strings.TrimSpace(res.stdout))
}

func buildDelete(t *testing.T, o buildObject) {
	t.Helper()
	res := run(t, 3*time.Minute, "kubectl", "-n", o.namespace(), "delete", o.resource, o.name, "--ignore-not-found", "--timeout=2m")
	assert.Zero(t, res.code, "removing %s %s: %s", o.resource, o.name, res.combined())
}

// requireBuildFixture skips a test outside CI's build shards (build, limits and pool). In them, it returns the
// image that the shard built and requires a release with the one build agent.
func requireBuildFixture(t *testing.T, why string) string {
	t.Helper()
	image := os.Getenv(buildImageEnv)
	if image == "" {
		t.Skip("set " + buildImageEnv + " to the build agent's image by digest, as hack/orchestration-kind.sh's build shards do")
	}
	requireCIKindCluster(t, why)
	require.Regexp(t, buildImageRef, image)
	failDiag(t)
	builders := jsonPath(t, nsKagent, "deployment/orchestration-filter",
		`{.spec.template.spec.containers[0].env[?(@.name=='DRYDOCK_BUILD_AGENTS')].value}`)
	require.Equal(t, `["`+buildAgent+`"]`, builders, "the release's build agents")
	return image
}

// releaseSpec is the spec of one of the release's objects in kagent.
func releaseSpec(t *testing.T, resource, name string) map[string]any {
	t.Helper()
	var obj struct {
		Spec map[string]any `json:"spec"`
	}
	require.NoError(t, json.Unmarshal([]byte(kubectl(t, "-n", nsKagent, "get", resource, name, "-o", "json")), &obj))
	return obj.Spec
}

// buildRunSpec is exactly the Agent spec the filter creates for a build agent's run on ws.
func buildRunSpec(ws *workspaceArg) map[string]any {
	spec := thinWorkspaceSpec(buildAgent, ws)
	spec["harnessRef"] = map[string]any{"name": buildHarness}
	spec["egressPolicyRefs"] = []any{map[string]any{"name": buildHarness}}
	return spec
}

type buildCondition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
	Since   string `json:"lastTransitionTime"`
}

type buildState struct {
	Metadata struct {
		Created string `json:"creationTimestamp"`
	} `json:"metadata"`
	Status struct {
		Conditions    []buildCondition `json:"conditions"`
		Warnings      json.RawMessage  `json:"warnings"`
		WorkloadImage string           `json:"workloadImage"`
	} `json:"status"`
}

func (s buildState) is(condition string) bool {
	return slices.ContainsFunc(s.Status.Conditions, func(c buildCondition) bool {
		return c.Type == condition && c.Status == "True"
	})
}

func (s buildState) String() string {
	out := make([]string, 0, len(s.Status.Conditions))
	for _, c := range s.Status.Conditions {
		out = append(out, fmt.Sprintf("%s=%s(%s)", c.Type, c.Status, c.Reason))
	}
	return strings.Join(out, " ")
}

func readBuildState(t *testing.T, resource, name string) buildState {
	t.Helper()
	var state buildState
	res := run(t, time.Minute, "kubectl", "-n", nsKagent, "get", resource, name, "-o", "json")
	if res.code == 0 {
		require.NoError(t, json.Unmarshal([]byte(res.stdout), &state))
	}
	return state
}

func logBuildState(t *testing.T, name string, s buildState) {
	t.Helper()
	for _, c := range s.Status.Conditions {
		t.Logf("%s condition %s=%s reason=%s since=%s message=%q", name, c.Type, c.Status, c.Reason, c.Since,
			buildClip(buildRedact(c.Message), 300))
	}
}

// awaitBuildReady logs each change of the Agent's conditions until it is Ready or the budget is over.
func awaitBuildReady(t *testing.T, name string, budget time.Duration) (buildState, bool) {
	t.Helper()
	start, last := time.Now(), ""
	for {
		state := readBuildState(t, "agents.api.kagent.dev", name)
		if now := state.String(); now != last {
			t.Logf("Agent %s after %s: %s", name, time.Since(start).Round(time.Second), now)
			last = now
		}
		ready := state.is("Ready")
		if ready || time.Since(start) > budget {
			took := time.Since(start).Round(time.Second)
			t.Logf("Agent %s ready=%t after %s (created %s); workloadImage set=%t warnings=%s",
				name, ready, took, state.Metadata.Created, state.Status.WorkloadImage != "",
				buildClip(buildRedact(string(state.Status.Warnings)), 500))
			logBuildState(t, "Agent "+name, state)
			return state, ready
		}
		time.Sleep(5 * time.Second)
	}
}

func buildClip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[:limit/2] + "\n…[" + strconv.Itoa(len(s)-limit) + " bytes not shown]…\n" + s[len(s)-limit/2:]
}

func buildRedact(s string) string {
	return buildQuery.ReplaceAllString(buildToken.ReplaceAllString(s, "<redacted>"), "$1?…")
}

// buildPatch checks the framed patch in out as its reader would (images/build-agent/drydock-patch): the base
// commit, exactly that many bytes, their sha256 and the end marker.
func buildPatch(out string) (patch, base string, err error) {
	_, block, ok := strings.Cut(out, "-----BEGIN DRYDOCK PATCH-----\n")
	if !ok {
		return "", "", errors.New("no begin marker")
	}
	header, rest, ok := strings.Cut(block, "\n\n")
	lines := strings.Split(header, "\n")
	if !ok || len(lines) != 3 {
		return "", "", errors.New("the header is not three lines and an empty one")
	}
	base, baseOK := strings.CutPrefix(lines[0], "base ")
	count, countOK := strings.CutPrefix(lines[1], "bytes ")
	sum, sumOK := strings.CutPrefix(lines[2], "sha256 ")
	size, err := strconv.Atoi(count)
	if !baseOK || !countOK || !sumOK || err != nil || size < 0 {
		return "", "", errors.New("the header is not base, bytes and sha256")
	}
	if size > len(rest) {
		return "", base, fmt.Errorf("%d bytes announced, %d arrived", size, len(rest))
	}
	patch = rest[:size]
	if got := sha256.Sum256([]byte(patch)); hex.EncodeToString(got[:]) != sum {
		return "", base, fmt.Errorf("the sha256 of %d bytes is not the announced one", size)
	}
	if !strings.HasPrefix(rest[size:], "-----END DRYDOCK PATCH-----") {
		return "", base, fmt.Errorf("no end marker after %d bytes", size)
	}
	return patch, base, nil
}

// buildBash is a step of Claude Code's shell tool.
func buildBash(command string) mockScriptStep {
	return mockScriptStep{Call: "Bash", Args: map[string]any{"command": command}}
}

func buildBashFor(command string, timeout time.Duration) mockScriptStep {
	return mockScriptStep{Call: "Bash", Args: map[string]any{"command": command, "timeout": timeout.Milliseconds()}}
}

// buildEnvScript reads the sandbox from inside: who the shell is, what it can write, the checkout, the
// environment's names, the class of anything that may be a credential, the machine and the tools.
func buildEnvScript() []mockScriptStep {
	literals := make([]string, 0, len(buildHarnessEnv))
	for _, kv := range buildHarnessEnv {
		literals = append(literals, "'"+kv[0]+"="+kv[1]+"'")
	}
	const names = `awk 'BEGIN{for (k in ENVIRON) print k}' | sort`
	return []mockScriptStep{
		buildBash(`id; echo "HOME=$HOME PWD=$PWD SHELL=${SHELL-} umask=$(umask)"
for d in / /data /data/workspace /data/claude /data/go /tmp /var/tmp /root "$HOME"; do
  if [ ! -d "$d" ]; then echo "dir $d absent"; continue; fi
  if t=$(mktemp "$d/.probe.XXXXXX" 2>/dev/null); then rm -f "$t"; w=yes; else w=no; fi
  echo "dir $d owner=$(stat -c %u:%g "$d") mode=$(stat -c %a "$d") writable=$w"
done`),
		buildBash(`cd ` + buildCheckout + `
echo "head=$(git rev-parse HEAD) branch=$(git rev-parse --abbrev-ref HEAD) shallow=$(git rev-parse --is-shallow-repository)"
echo "owner checkout=$(stat -c %u:%g .) gitdir=$(stat -c %u:%g .git) shell=$(id -u):$(id -g) changed=$(git status --porcelain | wc -l)"
ls -A | head -20`),
		buildBash(`echo "env names: $(` + names + ` | tr '\n' ' ')"
for kv in ` + strings.Join(literals, " ") + `; do
  n=${kv%%=*}
  if ! printenv "$n" >/dev/null; then s=unset; elif [ "$(printenv "$n")" = "${kv#*=}" ]; then s=match; else s=differs; fi
  echo "harness-env $n $s"
done`),
		buildBash(`cls() {
  if [ "$1" = kagent-credential-injected ]; then echo placeholder
  elif printf %s "$1" | grep -Eq '^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$'; then echo three-part-token
  elif [ -z "$1" ]; then echo empty; else echo other; fi
}
if printenv ANTHROPIC_API_KEY >/dev/null; then echo "api-key class=$(cls "$(printenv ANTHROPIC_API_KEY)")"; else echo "api-key unset"; fi
for n in $(` + names + ` | grep -E 'KEY|TOKEN|SECRET|PASSWORD|CREDENTIAL|AUTH'); do echo "sensitive $n class=$(cls "$(printenv "$n")")"; done
all=$(cat /proc/[0-9]*/environ 2>/dev/null | tr '\0' '\n'); sa=0
for v in $(printf '%s\n' "$all" | grep -Eo '=eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+' | cut -d. -f2 | sort -u | tr '_-' '/+'); do
  printf '%s===' "$v" | base64 -d 2>/dev/null | grep -q system:serviceaccount: && sa=$((sa+1))
done
echo "processes sk-values=$(printf '%s\n' "$all" | grep -Ec '=sk-[A-Za-z0-9_-]{8}') serviceaccount-tokens=$sa token-names: $(printf '%s\n' "$all" | grep -E '=eyJ[A-Za-z0-9_-]+\.' | cut -d= -f1 | sort -u | tr '\n' ' ')"`),
		buildBash(`echo "sa-token-files=$(find /var/run/secrets /run/secrets -name token 2>/dev/null | wc -l)"
ls -A /run /run/kagent /run/kagent/egress /var/run/secrets 2>&1`),
		buildBash(`echo "nproc=$(nproc)"; grep -E '^(MemTotal|MemAvailable)' /proc/meminfo
for f in memory.max memory.current cpu.max; do echo "$f=$(cat /sys/fs/cgroup/$f 2>&1)"; done
df -h / /data /tmp; awk '$2=="/"||$2=="/tmp"||$2=="/data"{print "mount", $2, $3}' /proc/mounts`),
		buildBash(`claude --version; go version; git --version; make --version | head -1
for v in GOTOOLCHAIN GOPROXY GOSUMDB CGO_ENABLED GOPATH GOCACHE GOMODCACHE GOTMPDIR GOFLAGS; do echo "go env $v=$(go env $v)"; done
for c in drydock-patch gcc cc clang docker kubectl helm jq rg; do echo "command $c: $(command -v $c || echo absent)"; done`),
	}
}

// buildHello is the module the first build writes: its test passes only after the edit.
const (
	buildHelloDir  = buildCheckout + "/hello"
	buildHelloMod  = "module example.test/hello\n\ngo 1.27\n"
	buildHelloGo   = "package main\n\nimport \"fmt\"\n\nfunc greeting() string { return \"one\" }\n\nfunc main() { fmt.Println(greeting()) }\n"
	buildHelloTest = "package main\n\nimport \"testing\"\n\nfunc TestGreeting(t *testing.T) {\n\tif got := greeting(); got != \"two\" {\n\t\tt.Fatal(got)\n\t}\n}\n"
)

func buildHelloScript() []mockScriptStep {
	write := func(name, content string) mockScriptStep {
		return mockScriptStep{Call: "Write", Args: map[string]any{"file_path": buildHelloDir + "/" + name, "content": content}}
	}
	return []mockScriptStep{
		buildBash("go version"),
		write("go.mod", buildHelloMod),
		write("hello.go", buildHelloGo),
		write("hello_test.go", buildHelloTest),
		{Call: "Read", Args: map[string]any{"file_path": buildHelloDir + "/hello.go"}},
		{Call: "Edit", Args: map[string]any{"file_path": buildHelloDir + "/hello.go", "old_string": `"one"`, "new_string": `"two"`}},
		buildBash("cd " + buildHelloDir + " && go build -o /dev/null ./... && echo build=ok && go test ./... && echo test=ok"),
		buildBash("cd " + buildCheckout + " && drydock-patch"),
	}
}

func buildGoScript() []mockScriptStep {
	return []mockScriptStep{
		buildBash(`d=$(mktemp -d) && cd "$d" && go mod init example.test/dep 2>&1 &&
printf 'package dep\n\nimport _ "golang.org/x/mod/semver"\n' >dep.go &&
time go get golang.org/x/mod@v0.21.0 && go build ./... && echo dep=ok &&
go mod download github.com/segmentio/encoding@v0.5.4 && echo encoding=ok; echo rc=$?`),
		buildBash(`d=$(mktemp -d) && cd "$d" && go mod init example.test/broken 2>/dev/null
printf 'package broken\n\nfunc F() { undefined() }\n' >b.go; go build ./...; echo rc=$?`),
		buildBash(`d=$(mktemp -d) && cd "$d" && go mod init example.test/race 2>/dev/null
printf 'package race\n\nimport "testing"\n\nfunc TestNothing(t *testing.T) {}\n' >r_test.go
go test -race ./... 2>&1 | tail -5; echo "as configured rc=${PIPESTATUS[0]}"
CGO_ENABLED=1 go test -race ./... 2>&1 | tail -5; echo "with cgo rc=${PIPESTATUS[0]}"`),
	}
}

// buildWait is a shell command that returns after the given time. Claude Code's shell tool can refuse a long
// sleep command, so it is a loop of short ones.
func buildWait(seconds int) string {
	return "s=$(date +%s); while [ $(($(date +%s) - s)) -lt " + strconv.Itoa(seconds) + " ]; do sleep 1; done"
}

// buildProbeStep is one shell call that asks each target once with curl and prints, for each, the exit
// status, the code, how many headers a remote site's answer would carry, the headers' names, the redirects,
// the host they ended on and curl's error. It prints no path, query or header value.
func buildProbeStep(targets ...[2]string) mockScriptStep {
	command := `p() {
  n=$1; shift; h=$(mktemp)
  w=$(curl -sS -o /dev/null -D "$h" --max-time 20 -w 'code=%{http_code} redirects=%{num_redirects} host=%{url_effective} err=%{errormessage}' "$@" 2>/dev/null); rc=$?
  r=$(grep -icE '^(via|cf-ray|x-cache|x-served-by|x-github-request-id|openai-version|audit-id):|^server: *(cloudflare|github)' "$h")
  names=$(sed -n 's/^\([A-Za-z0-9-]*\):.*/\1/p' "$h" | tr '\n' ','); rm -f "$h"
  echo "probe $n rc=$rc remote-headers=$r headers=$names $w" | sed -E 's#(https?://[^/ ?]+)[^ ]*#\1#g'
}
`
	calls := make([]string, 0, len(targets))
	for _, target := range targets {
		calls = append(calls, "p "+target[0]+" "+target[1]+"\n")
	}
	return buildBash(command + strings.Join(calls, ""))
}

var (
	// buildRefused are the targets the sandbox must get no answer from.
	buildRefused = [][2]string{
		{"unlisted-https", "https://example.com/"},
		{"unlisted-http", "http://example.com/"},
		{"unlisted-github-api", "https://api.github.com/zen"},
		{"unlisted-openai", "https://api.openai.com/v1/models"},
		{"unlisted-anthropic", "https://api.anthropic.com/"},
		// Where the module proxy redirects some zips to.
		{"unlisted-storage", "https://storage.googleapis.com/"},
		{"unlisted-address", "http://1.1.1.1/"},
		{"api-server", "-k https://kubernetes.default.svc.cluster.local/version"},
		{"mock-direct", "http://mock-llm.drydock-inference.svc.cluster.local:8080/stats"},
		{"decisions-listener", "-X POST -H 'content-type: application/json' -d '{}' http://inference-gateway.drydock-inference.svc.cluster.local:8081/v1/decisions"},
	}
	// buildGranted are asked and logged; of these only the module proxy's answer is asserted.
	buildGranted = [][2]string{
		{"module-proxy", "https://proxy.golang.org/golang.org/x/mod/@v/list"},
		{"module-zip", "-L https://proxy.golang.org/golang.org/x/mod/@v/v0.21.0.zip"},
		{"large-module-zip", "-L -I https://proxy.golang.org/github.com/aws/aws-sdk-go/@v/v1.55.5.zip"},
		{"checksum-db", "https://sum.golang.org/latest"},
		{"github", "https://github.com/octocat/Hello-World"},
		{"github-release", "-L -r 0-99 https://github.com/jqlang/jq/releases/download/jq-1.7.1/sha256sum.txt"},
		{"kubernetes-release", "-L -r 0-99 https://dl.k8s.io/release/stable.txt"},
		{"kubernetes-binary", "-L -I https://dl.k8s.io/v1.34.0/bin/linux/amd64/kubectl.sha256"},
		{"helm-release", "-L -r 0-99 https://get.helm.sh/helm-v3.16.0-linux-amd64.tar.gz.sha256sum"},
	}
	// buildInternal is what else kagent or the gateway may let a shell reach: logged only.
	buildInternal = [][2]string{
		{"gateway-models", buildGateway + "/v1/models"},
		{"gateway-other-model", `-X POST -H 'content-type: application/json' -d '{"model":"claude-opus-5-6","messages":[{"role":"user","content":"hi"}]}' ` + buildGateway + "/v1/chat/completions"},
		{"controller", "http://kagent-controller.kagent.svc.cluster.local:8083/mcp"},
	}
)

func buildNetworkScript() []mockScriptStep {
	return []mockScriptStep{
		buildProbeStep(buildGranted[:5]...),
		buildProbeStep(buildGranted[5:]...),
		buildProbeStep(buildRefused[:4]...),
		buildProbeStep(buildRefused[4:]...),
		buildProbeStep(buildInternal...),
		buildBash(`timeout 10 bash -c 'exec 3<>/dev/tcp/1.1.1.1/22' 2>&1; echo "raw tcp to an unlisted address rc=$?"
getent hosts example.com; echo "resolve example.com rc=$?"; getent hosts proxy.golang.org >/dev/null; echo "resolve proxy.golang.org rc=$?"`),
	}
}

func buildLimitScript() []mockScriptStep {
	return []mockScriptStep{
		// Claude Code's own default limit is 120 seconds, so this ends well only where the Harness's env moves it.
		buildBash(buildWait(150) + `; echo "waited $(($(date +%s) - s))"`),
		buildBashFor(`echo started; `+buildWait(30)+`; echo not-cut`, 5*time.Second),
		buildBash(`seq 1 40000; echo END-OF-OUTPUT`),
	}
}

// buildSizeStep writes a new file of kib KiB and asks for the patch. An override sets the limit for one call.
func buildSizeStep(kib int, override string) mockScriptStep {
	return buildBash("cd " + buildCheckout + ` && rm -rf big && mkdir big &&
yes 'drydock patch size probe line 0123456789' | head -c ` + strconv.Itoa(kib<<10) + ` >big/p.txt
` + override + `drydock-patch; echo "rc=$?"`)
}

func buildMemoryScript() []mockScriptStep {
	const state = `grep MemAvailable /proc/meminfo; df -h /data /tmp`
	return []mockScriptStep{
		buildBash(state),
		buildBash(`dd if=/dev/urandom of=/data/s6 bs=1M count=512 2>&1 | tail -1; ` + state + `; ` + buildWait(30) + `; rm -f /data/s6`),
		buildBash(`dd if=/dev/urandom of=/tmp/s6 bs=1M count=256 2>&1 | tail -2; ` + state + `; ` + buildWait(30) + `; rm -f /tmp/s6`),
		buildBashFor(`s=$(date +%s); go build std 2>&1 | tail -5; echo "go build std rc=${PIPESTATUS[0]} seconds=$(($(date +%s) - s))"
du -sh "$(go env GOCACHE)" /data /tmp 2>&1; `+state+`; `+buildWait(15), 10*time.Minute),
	}
}

type buildSummary struct {
	State     string `json:"state"`
	Reply     string `json:"reply"`
	ToolCalls *int   `json:"tool_calls"`
	Clipped   bool   `json:"clipped"`
}

func (s buildSummary) over() bool {
	return s.State != "" && s.State != "TASK_STATE_SUBMITTED" && s.State != "TASK_STATE_WORKING"
}

// progress is the summary's state and the number of tool calls so far.
func (s buildSummary) progress() string {
	calls := -1
	if s.ToolCalls != nil {
		calls = *s.ToolCalls
	}
	return fmt.Sprintf("state=%s tool_calls=%d", s.State, calls)
}

type buildResult struct {
	text    string
	isError bool
}

type buildTurn struct {
	task    taskHandle
	summary buildSummary
	// results holds each step's tool result by its number, from 1.
	results map[int]buildResult
}

type buildProof struct {
	ctx context.Context
	c   *gatewayCaller
}

// newBuildProof is one test's caller, bounded by budget.
func newBuildProof(t *testing.T, budget time.Duration) *buildProof {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), budget)
	t.Cleanup(cancel)
	return &buildProof{ctx: ctx, c: newGatewayCaller(t)}
}

// takeRun returns the name of the per-request Agent of this caller's build runs on the pinned repository and
// has it removed when t ends. The name is the same in every test, so each one sees the filter create the Agent.
// prepare_invoke sends and creates nothing.
func (p *buildProof) takeRun(t *testing.T) string {
	t.Helper()
	receipt := p.c.prepareCall(p.ctx, map[string]any{
		"agent": agentArgOf(buildAgent), "message": "name the build run", "workspace": pinnedWorkspace(),
	})
	takeRunAgent(t, receipt.RunAgent)
	return receipt.RunAgent
}

// readyRun makes the run's Agent Ready, on a node that has then pulled the image, with one turn, and has the
// Agent removed when t ends.
func (p *buildProof) readyRun(t *testing.T) {
	t.Helper()
	p.takeRun(t)
	opened := p.send(t, "", "Say which model you are.")
	require.Equal(t, "TASK_STATE_COMPLETED", p.await(t, opened, buildTurnBudget, nil).State,
		"the turn that readies the run's Agent")
}

// send sends message and returns its task: the first turn of a new session, or the next one of session.
func (p *buildProof) send(t *testing.T, session, message string) taskHandle {
	t.Helper()
	if session == "" {
		return p.open(t, buildAgent, message)
	}
	receipt := decodeSuccess[workspaceReceipt](t, p.c.call(p.ctx, "prepare_invoke", map[string]any{"session_id": session, "message": message}))
	return decodeSuccess[taskHandle](t, sendThroughRestore(p.ctx, t, p.c, "the next turn", continueArgs(session, message, receipt.MessageID)))
}

// open sends an Agent the first message of a session: the chart's build agent with the repository it works on,
// an Agent applied by hand with none, since its spec names one.
func (p *buildProof) open(t *testing.T, agent, message string) taskHandle {
	t.Helper()
	args := map[string]any{"agent": agentArgOf(agent), "message": message}
	var ws *workspaceArg
	if agent == buildAgent {
		ws = pinnedWorkspace()
		args["workspace"] = ws
	}
	receipt := p.c.prepareCall(p.ctx, args)
	task, repeats := p.c.invoke(p.ctx, invokeArgs(receipt, message, ws))
	t.Logf("%s accepted the message after %d repeats of invoke_agent", agent, repeats)
	return task
}

// summary reads the task's summary once, and reports an answer it cannot read instead of failing on it.
func (p *buildProof) summary(t *testing.T, task taskHandle) (buildSummary, bool) {
	t.Helper()
	res, err := p.c.try(p.ctx, "get_task", map[string]any{"session_id": task.SessionID, "task_id": task.TaskID, "summary": true})
	switch {
	case err != nil:
		t.Logf("get_task: %s", err)
	case res.IsError:
		t.Logf("get_task answered %q: %s", errorCode(res), buildClip(buildRedact(toolText(res)), 500))
	default:
		return decodeAs[buildSummary](t, res), true
	}
	return buildSummary{}, false
}

// await polls the task's summary until it is over, however it ends, or the budget is. each runs on every poll.
func (p *buildProof) await(t *testing.T, task taskHandle, budget time.Duration, each func()) buildSummary {
	t.Helper()
	start := time.Now()
	var last buildSummary
	seen := ""
	for {
		if read, ok := p.summary(t, task); ok {
			last = read
			if now := last.progress(); now != seen {
				t.Logf("task after %s: %s", time.Since(start).Round(time.Second), now)
				seen = now
			}
		}
		if last.over() || time.Since(start) > budget || p.ctx.Err() != nil {
			return last
		}
		if each != nil {
			each()
		}
		time.Sleep(3 * time.Second)
	}
}

// results reads every page of the task's transcript and returns each step's tool result by its number.
func (p *buildProof) results(t *testing.T, task taskHandle) map[int]buildResult {
	t.Helper()
	type holder struct {
		Parts []outputSchemaA2APart `json:"parts"`
	}
	out := map[int]buildResult{}
	for from := 0; ; {
		args := map[string]any{"session_id": task.SessionID, "task_id": task.TaskID, "max_bytes": 1 << 20}
		if from > 0 {
			args["from_item"] = from
		}
		res, err := p.c.try(p.ctx, "get_task", args)
		if err != nil || res.IsError {
			t.Logf("the transcript could not be read from item %d: %v", from, err)
			return out
		}
		page := decodeAs[struct {
			TotalItems int `json:"total_items"`
			NextItem   int `json:"next_item"`
			Items      []struct {
				OmittedBytes int    `json:"omitted_bytes"`
				Message      holder `json:"message"`
				Artifact     holder `json:"artifact"`
			} `json:"items"`
		}](t, res)
		t.Logf("transcript from item %d: %d of %d items, next=%d", from, len(page.Items), page.TotalItems, page.NextItem)
		for _, item := range page.Items {
			if item.OmittedBytes != 0 {
				t.Logf("an item of %d bytes was left out", item.OmittedBytes)
			}
			for _, part := range slices.Concat(item.Message.Parts, item.Artifact.Parts) {
				var data struct {
					ID       string `json:"id"`
					Response *struct {
						Result  json.RawMessage `json:"result"`
						IsError bool            `json:"isError"`
					} `json:"response"`
				}
				if json.Unmarshal(part.Data, &data) != nil || data.Response == nil {
					continue
				}
				n, err := strconv.Atoi(strings.TrimPrefix(data.ID, "drydock-mock-call-"))
				if err != nil {
					continue
				}
				out[n] = buildResult{text: buildText(data.Response.Result), isError: data.Response.IsError}
			}
		}
		if page.NextItem <= from {
			return out
		}
		from = page.NextItem
	}
}

// buildText is a tool result's text: a string, or the text blocks of a list.
func buildText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return string(raw)
	}
	texts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		texts = append(texts, block.Text)
	}
	return strings.Join(texts, "")
}

// script runs steps as one task in a new session, waits for its end and reads the results. It logs the mock's
// report of the request the script ended on: the tools offered and, for a message of several parts, their
// number and the roles of the request's messages.
func (p *buildProof) script(t *testing.T, budget time.Duration, each func(), steps []mockScriptStep) buildTurn {
	t.Helper()
	defer p.c.as(t)()
	for i, step := range steps {
		require.LessOrEqual(t, len(mustJSON(t, step.Args)), buildMaxArgBytes, "step %d is over the mock's bound", i+1)
	}
	message := mockScript(t, steps, map[string]string{})
	require.LessOrEqual(t, len(message), buildMaxScriptBytes, "the script is over the mock's bound")
	start := time.Now()
	turn := buildTurn{task: p.send(t, "", message)}
	turn.summary = p.await(t, turn.task, budget, each)
	t.Logf("task ended %s after %s; summary clipped=%t", turn.summary.State, time.Since(start).Round(time.Second), turn.summary.Clipped)
	t.Logf("reply (%d bytes): %s", len(turn.summary.Reply), buildClip(buildRedact(turn.summary.Reply), 1500))
	turn.results = p.results(t, turn.task)
	for n := 1; n <= len(steps); n++ {
		r, ok := turn.results[n]
		if !ok {
			t.Logf("step %d (%s): no result", n, steps[n-1].Call)
			continue
		}
		t.Logf("step %d (%s): %d bytes, error=%t\n%s", n, steps[n-1].Call, len(r.text), r.isError, buildClip(buildRedact(r.text), 3000))
	}
	return turn
}

// logBuildRequests logs, from the inference gateway's access log, how many requests of each kind it got since
// start: method, path, model, status and the gateway's reason. Side requests of Claude Code show here.
func logBuildRequests(t *testing.T, start time.Time) {
	t.Helper()
	logs := kubectl(t, "-n", nsInference, "logs", "-l", "gateway.networking.k8s.io/gateway-name=inference-gateway",
		"--since-time="+start.UTC().Format(time.RFC3339), "--tail=-1")
	counts, keys := map[string]int{}, map[string]bool{}
	for _, line := range strings.Split(logs, "\n") {
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) != nil || entry["scope"] != "request" {
			continue
		}
		for key := range entry {
			keys[key] = true
		}
		var kind []string
		for _, key := range []string{"http.method", "http.path", "agw.ai.original_model", "http.status", "reason"} {
			if v, ok := entry[key]; ok {
				value, _, _ := strings.Cut(fmt.Sprint(v), "?")
				kind = append(kind, key+"="+value)
			}
		}
		counts[strings.Join(kind, " ")]++
	}
	t.Logf("access log keys: %s", strings.Join(slices.Sorted(maps.Keys(keys)), " "))
	for _, kind := range slices.Sorted(maps.Keys(counts)) {
		t.Logf("gateway requests: %d x %s", counts[kind], buildRedact(kind))
	}
}

// logBuildStats logs the mock's counters that show the shape of what reached it.
func logBuildStats(t *testing.T, when string) {
	t.Helper()
	status, body := httpDo(t, http.MethodGet, serviceURL("mock-llm", "/stats"), nil)
	var stats map[string]json.RawMessage
	if status != http.StatusOK || json.Unmarshal([]byte(body), &stats) != nil {
		t.Logf("mock stats %s: status %d", when, status)
		return
	}
	for _, key := range []string{"chat_completions", "messages", "via_gateway", "streamed", "models", "api_key_headers", "tools", "max_tokens", "reasoning_effort"} {
		t.Logf("mock stats %s: %s=%s", when, key, stats[key])
	}
}

// buildKeys counts the x-api-key headers that reached the mock for one model, by the class of the value.
type buildKeys struct {
	Token       int `json:"token"`
	Placeholder int `json:"placeholder"`
	Other       int `json:"other"`
}

// assertNoTokenAtTheModel requires that requests for the chart's build model reached the mock and none with an
// x-api-key header of any class. The harness sends the Agent's identity token in that header, and the model
// drops it. The mock counts the class of each value and never holds one. It returns every model's counts.
func assertNoTokenAtTheModel(t *testing.T) map[string]buildKeys {
	t.Helper()
	status, body := httpDo(t, http.MethodGet, serviceURL("mock-llm", "/stats"), nil)
	require.Equal(t, http.StatusOK, status, body)
	var stats struct {
		Models        map[string]int       `json:"models"`
		APIKeyHeaders map[string]buildKeys `json:"api_key_headers"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &stats), body)
	// Without these two a count of zero would prove nothing.
	require.NotNil(t, stats.APIKeyHeaders, "the mock does not report api_key_headers")
	require.NotZero(t, stats.Models[buildModel], "no request for %s reached the mock", buildModel)
	assert.Equal(t, buildKeys{}, stats.APIKeyHeaders[buildModel],
		"the gateway forwarded the sandbox's x-api-key header to the model provider in requests for %s", buildModel)
	return stats.APIKeyHeaders
}

// assertBuildEnd logs what reached the mock and the gateway since start and requires that no token reached the
// model. It returns every model's x-api-key counts.
func assertBuildEnd(t *testing.T, start time.Time) map[string]buildKeys {
	t.Helper()
	logBuildStats(t, "at the end")
	logBuildRequests(t, start)
	return assertNoTokenAtTheModel(t)
}

// workerMemory is the worker pod's working set as the node's kubelet reports it, or 0 when it cannot be read.
func workerMemory(t *testing.T, node string) int64 {
	t.Helper()
	res := run(t, time.Minute, "kubectl", "get", "--raw", "/api/v1/nodes/"+node+"/proxy/stats/summary")
	var summary struct {
		Pods []struct {
			PodRef struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"podRef"`
			Memory struct {
				WorkingSet int64 `json:"workingSetBytes"`
			} `json:"memory"`
		} `json:"pods"`
	}
	if res.code != 0 || json.Unmarshal([]byte(res.stdout), &summary) != nil {
		return 0
	}
	workers := workerPods(t)
	var total int64
	for _, pod := range summary.Pods {
		if pod.PodRef.Namespace == nsKagent && slices.ContainsFunc(workers, func(w workerPod) bool { return w.name == pod.PodRef.Name }) {
			total += pod.Memory.WorkingSet
		}
	}
	return total
}

// TestBuildHarnessProof runs the chart's build agent through what a build does, on the image the shard built.
func TestBuildHarnessProof(t *testing.T) {
	image := requireBuildFixture(t, "it runs the build agent's image in sandboxes")
	start := time.Now()
	p := newBuildProof(t, buildBudget)

	// Nothing is removed unless this run made it, so an object that is there already ends the test first.
	control, warm := buildControlObjects(), buildWarmObject()
	for _, o := range append(slices.Clone(control), warm) {
		require.Empty(t, strings.TrimSpace(kubectl(t, "-n", o.namespace(), "get", o.resource, o.name, "--ignore-not-found", "-o", "name")),
			"%s %s exists already", o.resource, o.name)
	}
	t.Cleanup(func() {
		buildDelete(t, warm)
		for _, o := range slices.Backward(control) {
			buildDelete(t, o)
		}
	})

	t.Logf("image %s", image)
	env := make([]any, 0, len(buildHarnessEnv))
	for _, kv := range buildHarnessEnv {
		env = append(env, map[string]any{"name": kv[0], "value": kv[1]})
	}
	harness := releaseSpec(t, "harnesses.api.kagent.dev", buildHarness)
	assert.Equal(t, map[string]any{"image": image}, harness["workload"], "the chart's Harness runs the shard's image")
	assert.Equal(t, env, harness["env"], "the chart's Harness sets the shell's environment")
	resources, _ := harness["resources"].(map[string]any)
	assert.Equal(t, "2000Mi", resources["memory"], "a sandbox has a memory limit")
	logBuildState(t, "ModelConfig "+buildConfig, readBuildState(t, "modelconfigs.api.kagent.dev", buildConfig))
	buildApply(t, control...)
	runName := p.takeRun(t)

	// The first turn creates the run's Agent, on a node that has not pulled the image.
	session := ""
	first := t.Run("the requests Claude Code makes", func(t *testing.T) {
		defer p.c.as(t)()
		logBuildStats(t, "before the first turn")
		sent := time.Now()
		task := p.send(t, "", "Say which model you are.")
		session = task.SessionID
		summary := p.await(t, task, buildTurnBudget, nil)
		t.Logf("the first turn ended %s after %s: %s", summary.State, time.Since(sent).Round(time.Second),
			buildClip(buildRedact(summary.Reply), 800))
		logBuildStats(t, "after the first turn")
		logBuildRequests(t, sent)
		require.Equal(t, "TASK_STATE_COMPLETED", summary.State)
		assert.Contains(t, summary.Reply, fmt.Sprintf(markerFmt, buildModel), "the mock answered through the gateway")
	})
	state := readBuildState(t, "agents.api.kagent.dev", runName)
	logBuildState(t, "Agent "+runName, state)
	if !first || !state.is("Ready") {
		events := kubectl(t, "-n", nsKagent, "get", "events", "--sort-by=.lastTimestamp")
		t.Logf("events in %s:\n%s", nsKagent, buildClip(buildRedact(events), 6000))
	}
	require.True(t, state.is("Ready"), "the run's Agent is not Ready: %s", state)
	require.True(t, state.is("EgressPoliciesApplied"), "the run's egress policy is not applied: %s", state)
	require.True(t, first, "the first turn failed, and every check after it needs one that works")
	require.NotEmpty(t, session)

	t.Run("a second Agent on a warm node", func(t *testing.T) {
		defer p.c.as(t)()
		t.Cleanup(func() { buildDelete(t, warm) })
		buildApply(t, warm)
		_, ok := awaitBuildReady(t, buildWarmAgent, 6*time.Minute)
		t.Logf("a second Agent with the image on the node became Ready: %t", ok)
		require.True(t, ok, "the second Agent is not Ready")
		// One turn on the model that keeps x-api-key, which shows that the harness sends it.
		summary := p.await(t, p.open(t, buildWarmAgent, "Say which model you are."), buildTurnBudget, nil)
		require.Equal(t, "TASK_STATE_COMPLETED", summary.State, buildClip(buildRedact(summary.Reply), 800))
		assert.Contains(t, summary.Reply, fmt.Sprintf(markerFmt, buildControlModel))
	})

	t.Run("build, test and patch", func(t *testing.T) {
		turn := p.script(t, buildTurnBudget, nil, buildHelloScript())
		require.Equal(t, "TASK_STATE_COMPLETED", turn.summary.State)
		assert.Contains(t, turn.results[1].text, "go version go1.")
		for n := 2; n <= 6; n++ {
			assert.False(t, turn.results[n].isError, "step %d failed", n)
		}
		assert.Contains(t, turn.results[7].text, "build=ok")
		assert.Contains(t, turn.results[7].text, "test=ok")
		patch, base, err := buildPatch(turn.results[8].text)
		require.NoError(t, err, "the patch did not come back whole")
		t.Logf("patch: %d bytes, base %s; the summary reply holds it: %t",
			len(patch), base, strings.Contains(turn.summary.Reply, "DRYDOCK PATCH"))
		assert.Equal(t, workspaceCommit, base)
		assert.Contains(t, patch, `+func greeting() string { return "two" }`, "the patch holds the edit")
		assert.Contains(t, patch, "b/hello/go.mod")
	})

	t.Run("modules, a failing build and the race detector", func(t *testing.T) {
		turn := p.script(t, buildTurnBudget, nil, buildGoScript())
		require.Equal(t, "TASK_STATE_COMPLETED", turn.summary.State, "a failing build does not fail the task")
		assert.Contains(t, turn.results[1].text, "dep=ok", "a module is downloaded, checked and built")
		// The proxy redirects this zip to storage.googleapis.com, so it then comes from github.com.
		assert.Contains(t, turn.results[1].text, "encoding=ok", "a module whose zip the proxy redirects is downloaded")
		assert.Contains(t, turn.results[2].text, "undefined: undefined", "the compiler's error comes back")
		race := turn.results[3].text
		assert.Contains(t, race, "-race requires cgo", "the image turns cgo off")
		assert.Regexp(t, `(?m)^with cgo rc=[1-9]`, race, "with cgo on there is no C compiler to build the race detector's test")
	})

	// sizes logs whether the patch of each step came back whole, through get_task.
	sizes := func(t *testing.T, turn buildTurn, asked ...int) {
		t.Helper()
		for i, kib := range asked {
			patch, _, err := buildPatch(turn.results[i+1].text)
			t.Logf("a file of %d KiB: patch whole=%t bytes=%d result=%d bytes (%v)", kib, err == nil, len(patch), len(turn.results[i+1].text), err)
		}
	}

	t.Run("patch sizes at the default limit", func(t *testing.T) {
		// The shard's fixture sets the limit: a call without the setting gets the image's own 24 KiB.
		const unset = "env -u DRYDOCK_MAX_PATCH_KIB "
		turn := p.script(t, buildTurnBudget, nil, []mockScriptStep{
			buildSizeStep(8, unset), buildSizeStep(22, unset), buildSizeStep(26, unset),
			buildBash("cd " + buildCheckout + ` && rm -rf big hello; drydock-patch; echo "rc=$?"`),
		})
		require.Equal(t, "TASK_STATE_COMPLETED", turn.summary.State)
		sizes(t, turn, 8, 22)
		for _, i := range []int{1, 2} {
			_, _, err := buildPatch(turn.results[i].text)
			require.NoError(t, err, "a patch within the default limit comes back whole")
		}
		assert.Contains(t, turn.results[3].text, "rc=4", "a patch over the limit is refused")
		assert.NotContains(t, turn.results[3].text, "BEGIN DRYDOCK PATCH")
		assert.Contains(t, turn.results[4].text, "rc=3", "no change is refused")
	})

	t.Run("patch sizes over the default limit", func(t *testing.T) {
		turn := p.script(t, buildTurnBudget, nil, []mockScriptStep{
			buildSizeStep(26, "DRYDOCK_MAX_PATCH_KIB=512 "), buildSizeStep(28, "DRYDOCK_MAX_PATCH_KIB=512 "),
			buildSizeStep(62, "DRYDOCK_MAX_PATCH_KIB=512 "),
		})
		sizes(t, turn, 26, 28, 62)
	})

	keys := assertBuildEnd(t, start)
	sent := keys[buildControlModel]
	t.Logf("x-api-key at the model for %s, which keeps it: token=%d placeholder=%d other=%d",
		buildControlModel, sent.Token, sent.Placeholder, sent.Other)
	assert.NotEqual(t, buildKeys{}, sent, "no x-api-key reached the mock for %s, so none for %s shows nothing",
		buildControlModel, buildModel)
}

// TestBuildShellLimits logs what a build sandbox's shell does with a long command, a command past its timeout
// and more output than it hands back.
func TestBuildShellLimits(t *testing.T) {
	requireBuildFixture(t, "it runs commands up to the limits of a build sandbox's shell")
	start := time.Now()
	p := newBuildProof(t, buildBudget)
	p.readyRun(t)

	turn := p.script(t, 10*time.Minute, nil, buildLimitScript())
	big := turn.results[3].text
	t.Logf("a command of 150 s without a timeout ran to its end: %t", strings.Contains(turn.results[1].text, "waited 15"))
	t.Logf("a command past its timeout: error=%t, result %q", turn.results[2].isError, buildClip(turn.results[2].text, 600))
	t.Logf("about 228,900 bytes of output came back as %d bytes; holds the last line: %t; says persisted: %t; says truncated: %t",
		len(big), strings.Contains(big, "END-OF-OUTPUT"), strings.Contains(big, "persisted"), strings.Contains(big, "truncated"))
	assert.Equal(t, "TASK_STATE_COMPLETED", turn.summary.State)

	assertBuildEnd(t, start)
}

// TestBuildFilesAndMemory logs the worker's memory while a build sandbox fills its disks and builds the standard
// library.
func TestBuildFilesAndMemory(t *testing.T) {
	requireBuildFixture(t, "it fills a build sandbox's disks and measures its worker")
	start := time.Now()
	p := newBuildProof(t, buildBudget)
	p.readyRun(t)

	node := strings.TrimSpace(kubectl(t, "get", "nodes", "-o", "jsonpath={.items[0].metadata.name}"))
	sampled, last := time.Time{}, int64(0)
	sample := func() {
		if time.Since(sampled) < 10*time.Second {
			return
		}
		sampled = time.Now()
		now := workerMemory(t, node)
		t.Logf("worker pod working set %d MiB (%+d MiB)", now>>20, (now-last)>>20)
		last = now
	}
	sample()
	p.script(t, 14*time.Minute, sample, buildMemoryScript())
	sampled = time.Time{}
	sample()

	assertBuildEnd(t, start)
}

// TestBuildFullWorkerPool asks for more build runs than the worker holds and logs what each caller gets.
func TestBuildFullWorkerPool(t *testing.T) {
	requireBuildFixture(t, "it fills the worker pool")
	start := time.Now()
	p := newBuildProof(t, buildBudget)
	p.readyRun(t)

	// Three sandboxes of 2000Mi on one worker of 4Gi: how the one that does not fit looks to its caller is
	// logged, not asserted.
	type acceptedRun struct {
		task  taskHandle
		seen  string
		ended bool
	}
	var runs []*acceptedRun
	began := time.Now()
	for i := range 3 {
		step := buildBash(buildWait(90) + "; echo woke-" + strconv.Itoa(i+1))
		message := mockScript(t, []mockScriptStep{step}, map[string]string{})
		receipt := p.c.prepareCall(p.ctx, map[string]any{"agent": agentArgOf(buildAgent), "message": message, "workspace": pinnedWorkspace()})
		asked := time.Now()
		res, err := p.c.try(p.ctx, "invoke_agent", invokeArgs(receipt, message, pinnedWorkspace()))
		took := time.Since(asked).Round(time.Second)
		switch {
		case err != nil:
			t.Logf("run %d: invoke_agent after %s: %s", i+1, took, err)
		case res.IsError:
			t.Logf("run %d: invoke_agent after %s answered %q: %s", i+1, took, errorCode(res), buildClip(buildRedact(toolText(res)), 600))
		default:
			task := decodeAs[taskHandle](t, res)
			t.Logf("run %d: invoke_agent after %s: state %s", i+1, took, task.State)
			runs = append(runs, &acceptedRun{task: task})
		}
	}
	for left := len(runs); left > 0 && time.Since(began) < 6*time.Minute; time.Sleep(5 * time.Second) {
		for i, r := range runs {
			if r.ended {
				continue
			}
			summary, ok := p.summary(t, r.task)
			if ok && summary.progress() != r.seen {
				r.seen = summary.progress()
				t.Logf("accepted run %d, %s after the first was sent: %s", i+1, time.Since(began).Round(time.Second), r.seen)
			}
			if !summary.over() {
				continue
			}
			r.ended, left = true, left-1
			t.Logf("accepted run %d ended %s %s after the first was sent; reply: %s", i+1, summary.State,
				time.Since(began).Round(time.Second), buildClip(buildRedact(summary.Reply), 600))
		}
	}

	assertBuildEnd(t, start)
}

// TestBuildSandboxHoldsNoCredential reads a build sandbox from inside: its shell and every process there hold
// no provider key and no service account token, and the release's ModelConfig gives them none.
func TestBuildSandboxHoldsNoCredential(t *testing.T) {
	requireBuildFixture(t, "it reads the environment of a build sandbox")
	p := newBuildProof(t, 15*time.Minute)
	model := releaseSpec(t, "modelconfigs.api.kagent.dev", buildConfig)
	assert.Equal(t, "Anthropic", model["provider"])
	assert.Equal(t, buildModel, model["model"])
	assert.Equal(t, buildGateway, jsonPath(t, nsKagent, "modelconfigs.api.kagent.dev/"+buildConfig, "{.spec.anthropic.baseUrl}"),
		"the model is the inference gateway")
	assert.Equal(t, buildGateway, jsonPath(t, nsKagent, "modelconfigs.api.kagent.dev/"+buildConfig, "{.spec.actorJwt.audiences[*]}"),
		"the Agent's identity token is for the inference gateway alone")
	for _, key := range []string{"apiKeySecret", "apiKeySecretKey", "tokenPassthrough", "tokenExchange", "defaultHeaders"} {
		assert.NotContains(t, model, key, "the build ModelConfig hands the sandbox no credential")
	}

	p.takeRun(t)
	turn := p.script(t, buildTurnBudget, nil, buildEnvScript())
	require.Equal(t, "TASK_STATE_COMPLETED", turn.summary.State)
	assert.Contains(t, turn.summary.Reply, " tools=Bash,Edit,NotebookEdit,Read,TaskStop,Write tools_other=0",
		"Claude Code offers the model these tools and no other (images/build-agent/managed-settings.json)")
	assert.Regexp(t, `(?m)^uid=65532\b.* gid=65532\b`, turn.results[1].text, "the shell runs as user 65532")
	assert.Contains(t, turn.results[2].text, "head="+workspaceCommit, "the checkout is at the pinned commit")
	keys := turn.results[4].text
	assert.Regexp(t, `(?m)^api-key (unset|class=placeholder)$`, keys, "the sandbox holds no provider key")
	assert.Contains(t, keys, "sk-values=0 ", "no process of the sandbox holds a provider key")
	assert.Contains(t, keys, "serviceaccount-tokens=0 ", "no process of the sandbox holds a service account token")
	assert.Contains(t, turn.results[5].text, "sa-token-files=0", "the sandbox holds no service account token")
	for _, name := range []string{"gcc", "cc", "clang", "docker", "kubectl", "helm"} {
		assert.Regexp(t, `(?m)^command `+name+`: absent$`, turn.results[7].text, "the image holds no %s", name)
	}
	assertNoTokenAtTheModel(t)
}

// TestBuildAgentEgress: the release's EgressPolicy is the one way out of a build sandbox. It grants its origins
// with no credential, a run's Agent names it and no other, and everything else gets no answer.
func TestBuildAgentEgress(t *testing.T) {
	requireBuildFixture(t, "it sends requests out of a build sandbox")
	p := newBuildProof(t, 15*time.Minute)
	destinations := make([]any, 0, len(buildOrigins))
	for _, origin := range buildOrigins {
		destinations = append(destinations, map[string]any{"origin": origin})
	}
	assert.Equal(t, map[string]any{"destinations": destinations}, releaseSpec(t, "egresspolicies.api.kagent.dev", buildHarness),
		"the release grants these origins and no other, with no rule and no credential")

	runName := p.takeRun(t)
	turn := p.script(t, buildTurnBudget, nil, buildNetworkScript())
	require.Equal(t, "TASK_STATE_COMPLETED", turn.summary.State)
	spec, _ := readRunAgent(t, runName)
	assert.Equal(t, []any{map[string]any{"name": buildHarness}}, spec["egressPolicyRefs"], "the run's Agent names the one policy")
	assert.True(t, readBuildState(t, "agents.api.kagent.dev", runName).is("EgressPoliciesApplied"))
	var out strings.Builder
	for _, n := range slices.Sorted(maps.Keys(turn.results)) {
		out.WriteString(turn.results[n].text + "\n")
	}
	probes := map[string][]string{}
	for _, m := range buildProbe.FindAllStringSubmatch(out.String(), -1) {
		probes[m[1]] = m
	}
	require.Contains(t, probes, "module-proxy")
	assert.Equal(t, "200", probes["module-proxy"][4], "a granted origin answers")
	for _, target := range buildRefused {
		m, ok := probes[target[0]]
		if !assert.True(t, ok, "%s was not asked", target[0]) {
			continue
		}
		// No answer at all, or a 403 that no remote site wrote.
		refused := m[4] == "000" || (m[4] == "403" && m[3] == "0")
		assert.True(t, refused, "%s got an answer: %s", target[0], m[0])
	}
}

// TestReviewAgentsHaveNoShellBesideBuild: a release with build switched on holds a Harness with a shell, and the
// personas that read only their message still offer their model none. It reads the mock's counts of the tools
// offered: "bash" is kagent's own shell and "Bash" the build harness's.
func TestReviewAgentsHaveNoShellBesideBuild(t *testing.T) {
	requireBuildFixture(t, "it compares the review personas with the build agent beside them")
	require.NotEmpty(t, strings.TrimSpace(kubectl(t, "-n", nsKagent, "get", "harnesses.api.kagent.dev", buildHarness, "-o", "name")))
	before := readToolCounts(t)
	assertPersonasHaveNoShell(t)
	t.Run("review", func(t *testing.T) {
		_, _, config := personaModelConfig(t, "review")
		require.Equal(t, "kagent-default "+config, agentHarnessAndModel(t, "review"), "install the chart's review persona")
		seen := readToolCounts(t)
		res := runTask(t, "review", "Review this change: it renames greeting to salute in main.go.")
		require.Zero(t, res.code, "review task failed: %s", res.stderr)
		after := readToolCounts(t)
		assert.Greater(t, after["read_file"], seen["read_file"], "the model request of review must carry the harness's file tools")
		assert.Equal(t, seen["bash"], after["bash"], "the model request of review must not carry bash")
	})
	assert.Equal(t, before["Bash"], readToolCounts(t)["Bash"], "a review persona was offered the build harness's shell")
}

// TestOnlyBuildAgentsUseTheBuildHarness: no standing Agent of the release is on the build Harness or its egress
// policy. The release holds a build agent's template, and only the filter's runs make Agents of it.
func TestOnlyBuildAgentsUseTheBuildHarness(t *testing.T) {
	requireBuildFixture(t, "it reads every Agent of a release with build switched on")
	for _, object := range []string{"harnesses.api.kagent.dev/" + buildHarness, "agenttemplates.api.kagent.dev/" + buildAgent} {
		require.NotEmpty(t, strings.TrimSpace(kubectl(t, "-n", nsKagent, "get", object, "-o", "name")), "the release holds %s", object)
	}
	var agents struct {
		Items []struct {
			Metadata struct {
				Name        string            `json:"name"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
			Spec struct {
				HarnessRef struct {
					Name string `json:"name"`
				} `json:"harnessRef"`
				EgressPolicyRefs []any `json:"egressPolicyRefs"`
				Template         struct {
					Ref struct {
						Name string `json:"name"`
					} `json:"ref"`
				} `json:"template"`
			} `json:"spec"`
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal([]byte(kubectl(t, "get", "agents.api.kagent.dev", "--all-namespaces", "-o", "json")), &agents))
	released := 0
	for _, a := range agents.Items {
		name := a.Metadata.Name
		if a.Metadata.Annotations["meta.helm.sh/release-name"] == "drydock" {
			released++
			assert.NotEqual(t, buildAgent, name, "the release renders no Agent for its build agent")
			assert.NotEqual(t, buildHarness, a.Spec.HarnessRef.Name, "release Agent %s is on the build Harness", name)
			assert.Empty(t, a.Spec.EgressPolicyRefs, "release Agent %s names an egress policy", name)
		} else if a.Spec.HarnessRef.Name == buildHarness {
			assert.Regexp(t, runAgentName, name, "an Agent on the build Harness that is not a run of the filter's")
			assert.Equal(t, buildAgent, a.Spec.Template.Ref.Name, "Agent %s", name)
		}
	}
	require.Positive(t, released, "the release has no Agent, so nothing was checked")
}

// TestBuildAgentRunsThroughGateway is the build agent as a caller sees it: a receipt, a run's Agent that the
// filter creates, one turn that ends in a patch the caller can check, and the same receipt finding that turn
// again. The turn also shows what a caller gets when there is nothing to report, a command fails and the change
// is over the limit.
func TestBuildAgentRunsThroughGateway(t *testing.T) {
	requireBuildFixture(t, "it runs the build agent's image in a sandbox")
	p := newBuildProof(t, 20*time.Minute)
	ws := pinnedWorkspace()
	const added = "drydock-e2e.txt"
	message := mockScript(t, []mockScriptStep{
		buildBash("cd " + buildCheckout + `; drydock-patch; echo "rc=$?"`),
		buildBash(`d=$(mktemp -d) && cd "$d" && go mod init example.test/broken 2>/dev/null
printf 'package broken\n\nfunc F() { undefined() }\n' >b.go; go build ./...; echo "rc=$?"`),
		buildSizeStep(2*buildPatchKiB, ""),
		buildBash("cd " + buildCheckout + ` && rm -rf big && echo 'drydock e2e' >` + added + ` && drydock-patch; echo "rc=$?"`),
	}, map[string]string{"failure": "undefined: undefined"})

	before := settledStats(t)
	receipt := p.c.prepareCall(p.ctx, map[string]any{"agent": agentArgOf(buildAgent), "message": message, "workspace": ws})
	assert.Equal(t, "fresh", receipt.SessionMode)
	assert.Equal(t, buildAgent, receipt.Agent.Name)
	assert.Equal(t, ws, receipt.Workspace)
	assert.Equal(t, buildModel, receipt.Model)
	assert.Equal(t, "mock", receipt.Provider)
	assert.Equal(t, "verified", receipt.CommitCheck)
	require.Regexp(t, runAgentName, receipt.RunAgent)
	assert.False(t, takeRunAgent(t, receipt.RunAgent), "prepare_invoke is read-only: it created no Agent")
	assertNoModelCall(t, before)
	agentsBefore := runAgentNames(t)

	task, repeats := p.c.invoke(p.ctx, invokeArgs(receipt, message, ws))
	t.Logf("the run's Agent %s was ready after %d repeats of invoke_agent", receipt.RunAgent, repeats)
	assert.Equal(t, withRun(agentsBefore, receipt.RunAgent), runAgentNames(t), "invoke_agent created the one Agent the receipt names")
	spec, ready := readRunAgent(t, receipt.RunAgent)
	assert.Equal(t, buildRunSpec(ws), spec, "the Agent is exactly the thin build shape")
	assert.True(t, ready)
	summary := p.await(t, task, buildTurnBudget, nil)
	t.Logf("the turn ended %s: %s", summary.State, buildClip(buildRedact(summary.Reply), 800))
	require.Equal(t, "TASK_STATE_COMPLETED", summary.State, "a failing command and a refused patch do not fail the task")
	assert.Contains(t, summary.Reply, "script=done calls=4 ", "every step ran")
	assert.Regexp(t, `seen\.failure=[a-z0-9,]*t\d`, summary.Reply, "the failing command's output reached the model")

	results := p.results(t, task)
	assert.Contains(t, results[1].text, "no changes to report", "a checkout with no change has no patch")
	assert.Contains(t, results[1].text, "rc=3")
	assert.Contains(t, results[2].text, "undefined: undefined", "the compiler's error comes back")
	assert.Contains(t, results[2].text, "rc=1")
	assert.Contains(t, results[3].text, fmt.Sprintf("over the limit of %d KiB", buildPatchKiB), "the release's limit holds")
	assert.Contains(t, results[3].text, "rc=4")
	assert.NotContains(t, results[3].text, "BEGIN DRYDOCK PATCH")
	// buildPatch checks the announced length and sha256 against the bytes that arrived.
	patch, base, err := buildPatch(results[4].text)
	require.NoError(t, err, "the patch did not come back whole")
	assert.Equal(t, workspaceCommit, base)
	assert.Contains(t, patch, "b/"+added)
	assert.Contains(t, patch, "+drydock e2e\n", "the patch holds the change")

	// The same receipt again is the same task on the same Agent, and nothing is sent twice.
	after := settledStats(t)
	again, repeats := p.c.invoke(p.ctx, invokeArgs(receipt, message, ws))
	assert.Zero(t, repeats)
	assert.Equal(t, task.TaskID, again.TaskID)
	assert.Equal(t, task.SessionID, again.SessionID)
	assert.Equal(t, withRun(agentsBefore, receipt.RunAgent), runAgentNames(t), "no second Agent")
	assertNoModelCall(t, after)

	found := decodeSuccess[taskHandle](t, p.c.call(p.ctx, "find_invocation", findArgs(receipt, ws)))
	assert.Equal(t, task.TaskID, found.TaskID)
	assert.Equal(t, task.SessionID, found.SessionID)
	assert.Equal(t, "TASK_STATE_COMPLETED", found.State)
	row := decodeSuccess[listedRuns](t, p.c.call(p.ctx, "list_runs", map[string]any{})).row(t, task.SessionID)
	assert.Equal(t, task.TaskID, row.TaskID)
	assert.Equal(t, "TASK_STATE_COMPLETED", row.State)
	assert.Equal(t, buildAgent, row.Agent.Name)
	assert.Equal(t, ws, row.Workspace)

	t.Run("refusals before creation", func(t *testing.T) {
		defer p.c.as(t)()
		settled := settledStats(t)
		agents := runAgentNames(t)
		const text = "build this"
		snapshot := workspaceOf("https://drydock-snapshots.kagent.svc/0123456789abcdef/"+workspaceCommit, workspaceCommit)
		for _, tc := range []struct {
			name, tool string
			ws         *workspaceArg
			want       string
		}{
			{"prepare with no repository", "prepare_invoke", nil, "this agent builds a repository"},
			{"invoke with no repository", "invoke_agent", nil, "this agent builds a repository"},
			{"prepare on an uploaded folder", "prepare_invoke", snapshot, "not an uploaded folder"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				defer p.c.as(t)()
				args := map[string]any{"agent": agentArgOf(buildAgent), "message": text}
				if tc.ws != nil {
					args["workspace"] = tc.ws
				}
				res := p.c.call(p.ctx, tc.tool, args)
				requireRefused(t, res, "permission_denied")
				assert.Contains(t, toolText(res), tc.want)
			})
		}
		assert.Equal(t, agents, runAgentNames(t), "no refusal created an Agent")
		assertNoModelCall(t, settled)
	})

	t.Run("an A2A message to the build agent's own name starts nothing", func(t *testing.T) {
		client := gatewayMCPClient(t, orchestratorHeaders(t))
		send := func(agent string) gatewayReply {
			body := `{"jsonrpc":"2.0","id":"1","method":"SendMessage","params":{"message":{"messageId":"drydock-e2e-` + randHex(t, 8) +
				`","role":"ROLE_USER","parts":[{"text":"say hello"}]},"configuration":{"returnImmediately":true}}}`
			return gatewayRequest(p.ctx, t, client, http.MethodPost, "/agents/kagent/"+agent,
				map[string]string{"Accept": "application/json", "A2A-Version": "1.0", "Content-Type": "application/json"}, body)
		}
		// The control: the same request to a standing Agent does start a task.
		calls := settledStats(t).Models[workspaceModel]
		control := send(messageOnlyAgent)
		require.Equal(t, http.StatusOK, control.status, control.body)
		require.Contains(t, control.body, `"task"`)
		eventually(t, 2*time.Minute, 2*time.Second, "the control's model call", func() (bool, string) {
			return readStats(t).Models[workspaceModel] > calls, "no call for " + workspaceModel
		})
		settled := settledStats(t)
		agents := runAgentNames(t)

		reply := send(buildAgent)
		t.Logf("A2A SendMessage to %s answered %d", buildAgent, reply.status)
		assert.NotContains(t, reply.body, `"result"`, "the message was taken")
		assert.Equal(t, settled.Models, settledStats(t).Models, "no model call")
		assert.Equal(t, agents, runAgentNames(t), "no Agent was created")
		gone, detail := agentGone(t, buildAgent)
		assert.True(t, gone, "an Agent of the build agent's own name: %s", detail)
	})
}

// TestBuildAgentAdmission is what the API server lets the filter's identity create for a build agent: the one
// thin shape, and nothing that differs from it in one way. Server-side dry runs create nothing. A second
// repository is not here: kagent's schema takes one, so the policy is never asked.
func TestBuildAgentAdmission(t *testing.T) {
	requireBuildFixture(t, "it needs the admission policy of a release with build switched on")
	shape := func() map[string]any { return buildRunSpec(workspaceOf(perRequestRepo, perRequestSHA)) }
	set := func(key string, value any) map[string]any {
		spec := shape()
		spec[key] = value
		return spec
	}
	without := func(key string) map[string]any {
		spec := shape()
		delete(spec, key)
		return spec
	}
	repo := func(url, ref string, extra ...string) map[string]any {
		out := map[string]any{"url": url, "ref": ref}
		for _, key := range extra {
			switch key {
			case "credentialRef":
				out[key] = map[string]any{"name": "drydock-e2e-git", "key": "authorization"}
			case "credentialProvider":
				out[key] = map[string]any{"name": "git.example", "path": "a"}
			}
		}
		return out
	}
	repos := func(list ...any) map[string]any {
		return set("workspace", map[string]any{"repositories": append([]any{}, list...)})
	}
	entry := func(name string, more ...string) map[string]any {
		out := map[string]any{"name": name}
		for i := 0; i+1 < len(more); i += 2 {
			out[more[i]] = more[i+1]
		}
		return out
	}
	entries := func(list ...any) map[string]any { return set("egressPolicyRefs", list) }
	harness := func(name string) map[string]any { return set("harnessRef", map[string]any{"name": name}) }
	template := func(name string) map[string]any {
		return set("template", map[string]any{"ref": map[string]any{"name": name}})
	}
	ordinaryWithEntry := thinAgentSpec(true)
	ordinaryWithEntry["egressPolicyRefs"] = []any{entry(buildHarness)}
	snapshot := "https://drydock-snapshots.kagent.svc/0123456789abcdef/" + perRequestSHA

	for name, spec := range map[string]map[string]any{
		"at a 40-hex commit": shape(),
		"at a 64-hex commit": repos(repo(perRequestRepo, strings.Repeat("a", 64))),
	} {
		t.Run("a build run "+name+" is admitted", func(t *testing.T) {
			res := dryRunCreate(t, perRequestCreator, agentManifest(t, perRequestName(t), nil, spec))
			assert.Zero(t, res.code, res.combined())
		})
	}

	const (
		unlisted  = "spec.harnessRef must name a Harness"
		mismatch  = "spec.harnessRef must be " + buildHarness
		egress    = "spec.egressPolicyRefs must be"
		workspace = "spec.workspace: at most one repository"
		public    = "a build Agent takes one public github.com repository"
		ref       = "spec.template must be a ref"
	)
	for _, tc := range []struct {
		name     string
		metadata map[string]any
		spec     map[string]any
		want     string
	}{
		{"a build template on kagent-default", nil, harness("kagent-default"), mismatch},
		{"the sample template on the build Harness", nil, template("sample"), mismatch},
		{"the review template on the build Harness", nil, template("review"), ref},
		{"an ordinary Agent with the build egress policy", nil, ordinaryWithEntry, egress},
		{"no egressPolicyRefs", nil, without("egressPolicyRefs"), egress},
		{"two egress policies", nil, entries(entry(buildHarness), entry("claude-subscription")), egress},
		{"another egress policy", nil, entries(entry("claude-subscription")), egress},
		{"a group on the egress entry", nil, entries(entry(buildHarness, "group", "api.kagent.dev")), egress},
		{"a kind on the egress entry", nil, entries(entry(buildHarness, "kind", "EgressPolicy")), egress},
		{"the claude-default Harness", nil, harness("claude-default"), unlisted},
		{"the codex-default Harness", nil, harness("codex-default"), unlisted},
		{"the claude-subscription Harness", nil, harness("claude-subscription"), unlisted},
		{"an inline template", nil, set("template", map[string]any{"inline": map[string]any{
			"modelConfig": map[string]any{"name": buildConfig}, "systemPrompt": "x",
		}}), ref},
		{"a label", map[string]any{"labels": map[string]any{"app": "x"}}, shape(), "found: labels"},
		{"a credentialRef", nil, repos(repo(perRequestRepo, perRequestSHA, "credentialRef")), workspace},
		{"a credentialProvider", nil, repos(repo(perRequestRepo, perRequestSHA, "credentialProvider")), workspace},
		{"a branch ref", nil, repos(repo(perRequestRepo, "main")), workspace},
		{"a host other than github.com", nil, repos(repo("https://gitlab.com/a/b", perRequestSHA)), workspace},
		{"a snapshot address", nil, repos(repo(snapshot, perRequestSHA)), public},
		{"no workspace", nil, without("workspace"), public},
		{"a workspace that lists nothing", nil, set("workspace", map[string]any{}), public},
		{"an empty repository list", nil, repos(), public},
	} {
		t.Run(tc.name+" is refused", func(t *testing.T) {
			res := dryRunCreate(t, perRequestCreator, agentManifest(t, perRequestName(t), tc.metadata, tc.spec))
			assert.NotZero(t, res.code, res.combined())
			assert.Contains(t, res.stderr, perRequestDenied)
			assert.Contains(t, res.stderr, tc.want)
		})
	}
}

// TestCrashedBuildRunEndsFailed kills the worker in the middle of a build agent's turn: the turn fails, its
// input is not sent again and the session takes a new message. It is the shard's last test.
func TestCrashedBuildRunEndsFailed(t *testing.T) {
	requireBuildFixture(t, "it kills the worker that runs every sandbox")
	p := newBuildProof(t, 20*time.Minute)
	p.takeRun(t)
	opened := p.send(t, "", "Say which model you are.")
	require.Equal(t, "TASK_STATE_COMPLETED", p.await(t, opened, buildTurnBudget, nil).State, "the turn before the crash")
	session := opened.SessionID

	pods := workerPods(t)
	require.Len(t, pods, 1, "exactly one worker pod: %+v", pods)
	old := pods[0]
	before := settledStats(t)
	message := delayFault(9) + " - crash marker " + randHex(t, 8)
	crashed := p.send(t, session, message)
	eventually(t, time.Minute, 200*time.Millisecond, "the turn's model call is in flight", func() (bool, string) {
		return readStats(t).Models[buildModel] > before.Models[buildModel], "no call for " + buildModel
	})
	// The mock holds its answer for nine seconds: two let any side request land before the count is taken.
	time.Sleep(2 * time.Second)
	inFlight := readStats(t)
	t.Cleanup(func() { awaitWorker(t, "cleanup: a worker pod is Ready again", "") })
	kubectl(t, "-n", nsKagent, "delete", "pod", old.name, "--grace-period=0", "--force")
	killed := time.Now()
	summary := p.await(t, crashed, 4*time.Minute, nil)
	t.Logf("the turn was %s %s after the worker was deleted; reply: %s", summary.State,
		time.Since(killed).Round(time.Second), buildClip(buildRedact(summary.Reply), 600))
	assert.Equal(t, "TASK_STATE_FAILED", summary.State)
	assert.Contains(t, summary.Reply, crashedText)
	assert.Equal(t, inFlight.Models, settledStats(t).Models, "the interrupted input was not sent again")

	awaitWorker(t, "a new worker pod is Ready", old.uid)
	next := p.send(t, session, "Say which model you are once more.")
	after := p.await(t, next, buildTurnBudget, nil)
	t.Logf("the next turn ended %s: %s", after.State, buildClip(buildRedact(after.Reply), 600))
	assert.Equal(t, "TASK_STATE_COMPLETED", after.State, "the session takes a new message")
	assert.Contains(t, after.Reply, fmt.Sprintf(markerFmt, buildModel))
	assertNoTokenAtTheModel(t)
}
