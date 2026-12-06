package profiles_test

import (
	"bytes"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const secretValue = "sk-test-SECRETVALUE-0123456789"

// kubectlStub records each call's argv (one line per call, in kubectl.argv and in the shared
// all.argv) and its stdin (stdin.create, stdin.apply or stdin.<pid>), then answers the few queries
// profile.sh makes. Both ends of the secret pipeline run at once, so the stdin file is named by the
// call's kind, not by a shared counter. STUB_MISSING_CRD lists CRD names that `get crd` reports as
// absent; STUB_WAIT_FAIL makes the agent Ready wait fail.
const kubectlStub = `#!/usr/bin/env bash
printf '%s\n' "$*" >> "$STUB_DIR/kubectl.argv"
printf 'kubectl %s\n' "$*" >> "$STUB_DIR/all.argv"
case "$*" in
  "get crd "*)
    case " ${STUB_MISSING_CRD-} " in *" $3 "*) exit 1 ;; esac
    exit 0 ;;
  *"wait --for=condition=Ready agent/sample"*)
    [ -z "${STUB_WAIT_FAIL-}" ] || exit 1
    exit 0 ;;
esac
case "$*" in
  *"create secret generic"*) name=create ;;
  *"apply --server-side -f -"*) name=apply ;;
  *) name=$$ ;;
esac
cat > "$STUB_DIR/stdin.$name"
case "$*" in
  *"create secret generic"*) echo "stub-secret-yaml" ;;
  *"jsonpath={.spec.ports"*) echo "${STUB_SVC_PORTS-8080}" ;;
  *"conditions[?"*) echo True ;;
esac
exit 0
`

// helmStub records its argv (helm.argv and the shared all.argv). STUB_HELM_FAIL makes it fail.
const helmStub = `#!/usr/bin/env bash
printf '%s\n' "$*" >> "$STUB_DIR/helm.argv"
printf 'helm %s\n' "$*" >> "$STUB_DIR/all.argv"
[ -z "${STUB_HELM_FAIL-}" ] || exit 1
exit 0
`

// stubbedTools are the project tools the scripts look for. They reach a test only as stubs: a
// runner image that ships a real kubectl or helm would otherwise run it, or hide a "missing" case.
var stubbedTools = map[string]bool{"kubectl": true, "helm": true}

// systemBin returns a directory of symlinks to the host's /usr/bin and /bin executables except the
// stubbedTools, so coreutils and bash work and no real kubectl or helm can leak in.
func systemBin(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, src := range []string{"/usr/bin", "/bin"} {
		entries, err := os.ReadDir(src)
		require.NoError(t, err)
		for _, e := range entries {
			name := e.Name()
			if stubbedTools[name] {
				continue
			}
			if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
				continue
			}
			require.NoError(t, os.Symlink(filepath.Join(src, name), filepath.Join(dir, name)))
		}
	}
	return dir
}

// repoRoot is the repository root; tests run with the package directory as cwd.
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("..")
	require.NoError(t, err)
	return root
}

// copyFile copies src to dst, making dst executable when it is a shell script.
func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src) //nolint:gosec // paths are repo files chosen by the tests
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(dst), 0o750))
	mode := os.FileMode(0o600)
	if strings.HasSuffix(src, ".sh") {
		mode = 0o700
	}
	require.NoError(t, os.WriteFile(dst, data, mode)) //nolint:gosec // temp dir; scripts must be executable
}

// sandbox is a throwaway repo root holding the real scripts, so lib.sh derives ROOT from it and no
// real .bin/kubectl or .bin/helm can shadow the stubs.
type sandbox struct {
	root    string
	stubDir string
	sys     string
}

func newSandbox(t *testing.T) *sandbox {
	t.Helper()
	repo := repoRoot(t)
	root := t.TempDir()
	for _, f := range []string{"hack/lib.sh", "hack/profile.sh", "install/versions.env"} {
		copyFile(t, filepath.Join(repo, f), filepath.Join(root, f))
	}
	walkErr := filepath.WalkDir(filepath.Join(repo, "profiles", "secrets"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, relErr := filepath.Rel(repo, path)
		if relErr != nil {
			return relErr
		}
		copyFile(t, path, filepath.Join(root, rel))
		return nil
	})
	require.NoError(t, walkErr)
	stubDir := t.TempDir()
	stubBin := filepath.Join(stubDir, "bin")
	require.NoError(t, os.MkdirAll(stubBin, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(stubBin, "kubectl"), []byte(kubectlStub), 0o700)) //nolint:gosec // stub must be executable
	require.NoError(t, os.WriteFile(filepath.Join(stubBin, "helm"), []byte(helmStub), 0o700))       //nolint:gosec // stub must be executable
	return &sandbox{root: root, stubDir: stubDir, sys: systemBin(t)}
}

type result struct {
	exit   int
	output string
}

// run executes a script from the sandbox with the stub kubectl and helm first on PATH.
// The environment is built from scratch, so ANTHROPIC_API_KEY is only set when
// the test passes it in env.
func (s *sandbox) run(t *testing.T, script string, env []string, args ...string) result {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "bash", append([]string{filepath.Join(s.root, script)}, args...)...) //nolint:gosec // fixed shell, scripts under test
	cmd.Env = []string{
		"PATH=" + filepath.Join(s.stubDir, "bin") + string(os.PathListSeparator) + s.sys,
		"HOME=" + s.stubDir,
		"STUB_DIR=" + s.stubDir,
	}
	cmd.Env = append(cmd.Env, env...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	res := result{output: out.String()}
	if err != nil {
		var exitErr *exec.ExitError
		require.ErrorAs(t, err, &exitErr, "script did not start")
		res.exit = exitErr.ExitCode()
	}
	return res
}

// calls returns the recorded kubectl argv lines.
func (s *sandbox) calls(t *testing.T) []string {
	t.Helper()
	return s.recorded(t, "kubectl.argv")
}

// helmCalls returns the recorded helm argv lines.
func (s *sandbox) helmCalls(t *testing.T) []string {
	t.Helper()
	return s.recorded(t, "helm.argv")
}

// allCalls returns every kubectl and helm call in the order they ran, prefixed with the tool.
func (s *sandbox) allCalls(t *testing.T) []string {
	t.Helper()
	return s.recorded(t, "all.argv")
}

func (s *sandbox) recorded(t *testing.T, file string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.stubDir, file)) //nolint:gosec // temp dir
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}

func (s *sandbox) stdin(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.stubDir, "stdin."+name)) //nolint:gosec // temp dir
	require.NoError(t, err)
	return string(data)
}

func TestPutSecret(t *testing.T) {
	const script = "profiles/secrets/k8s/put-secret.sh"
	tests := []struct {
		name      string
		env       []string
		args      []string
		wantExit  int
		wantCalls int
		wantOut   string
	}{
		{
			name:      "value set",
			env:       []string{"MY_KEY=" + secretValue},
			args:      []string{"ns1", "my-secret", "Authorization", "MY_KEY"},
			wantCalls: 2,
		},
		{
			name:     "variable unset",
			args:     []string{"ns1", "my-secret", "Authorization", "MY_KEY"},
			wantExit: 1,
			wantOut:  "MY_KEY",
		},
		{
			name:     "variable empty",
			env:      []string{"MY_KEY="},
			args:     []string{"ns1", "my-secret", "Authorization", "MY_KEY"},
			wantExit: 1,
			wantOut:  "MY_KEY",
		},
		{
			name:     "wrong argument count",
			env:      []string{"MY_KEY=" + secretValue},
			args:     []string{"ns1", "my-secret"},
			wantExit: 2,
			wantOut:  "usage",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSandbox(t)
			res := s.run(t, script, tt.env, tt.args...)
			calls := s.calls(t)
			assert.Equal(t, tt.wantExit, res.exit, res.output)
			assert.Len(t, calls, tt.wantCalls)
			assert.Contains(t, res.output, tt.wantOut)
			assert.NotContains(t, res.output, secretValue)
			for _, c := range calls {
				assert.NotContains(t, c, secretValue, "value must never be in argv")
			}
			if tt.wantCalls == 0 {
				return
			}
			assert.Equal(t, secretValue, s.stdin(t, "create"), "value reaches kubectl through stdin")
			assert.Equal(t, "stub-secret-yaml\n", s.stdin(t, "apply"))
			assert.Contains(t, calls, "apply --server-side -f -")
			create := strings.Join(calls, "\n")
			assert.Contains(t, create, "-n ns1 create secret generic my-secret")
			assert.Contains(t, create, "--from-file=Authorization=/dev/stdin")
			assert.Contains(t, create, "--dry-run=client")
		})
	}
}

// profileCRDs are the CRDs profile.sh requires before it calls Helm.
var profileCRDs = []string{
	"gateways.gateway.networking.k8s.io",
	"agentgatewaymodels.agentgateway.dev",
	"modelconfigs.api.kagent.dev",
	"agents.api.kagent.dev",
}

// helmArgv is the exact `helm upgrade --install` command the plan's D8 specifies, as the stub sees it.
func helmArgv(s *sandbox, profile string) string {
	chart := filepath.Join(s.root, "charts", "drydock")
	return "upgrade --install drydock " + chart + " --namespace drydock-inference" +
		" --server-side=true --force-conflicts --reset-then-reuse-values" +
		" -f " + filepath.Join(chart, "profiles", profile+".yaml")
}

func TestProfileScript(t *testing.T) {
	const script = "hack/profile.sh"
	tests := []struct {
		name      string
		env       []string
		args      []string
		wantExit  int
		wantOut   string
		wantCalls bool // kubectl is called
		wantHelm  bool // helm is called
		check     func(t *testing.T, s *sandbox, calls []string)
	}{
		{
			name:      "mock installs the chart with the mock overlay",
			args:      []string{"mock"},
			wantCalls: true,
			wantHelm:  true,
			check: func(t *testing.T, s *sandbox, calls []string) {
				t.Helper()
				assert.Equal(t, []string{helmArgv(s, "mock")}, s.helmCalls(t))
				for _, crd := range profileCRDs {
					assert.Contains(t, calls, "get crd "+crd)
				}
				assert.Contains(t, s.stdin(t, "apply"), "kind: Namespace")
				assert.Contains(t, s.stdin(t, "apply"), "name: drydock-inference")
				joined := strings.Join(calls, "\n")
				assert.NotContains(t, joined, "create secret", "mock profile must not create a secret")
				assert.Contains(t, joined, "rollout status deployment/mock-llm", "mock-llm rollout awaited")
				assert.Contains(t, joined, "-n kagent wait --for=condition=Ready agent/sample --timeout=10m")
				assert.Equal(t, "kubectl -n kagent wait --for=condition=Ready agent/sample --timeout=10m",
					s.allCalls(t)[len(s.allCalls(t))-1], "the agent wait is last")
				assert.NotContains(t, joined, "-f "+filepath.Join(s.root, "profiles"), "no manifest directory is applied")
			},
		},
		{
			name:      "anthropic stores the key, then installs the chart with the anthropic overlay",
			env:       []string{"ANTHROPIC_API_KEY=" + secretValue},
			args:      []string{"anthropic"},
			wantCalls: true,
			wantHelm:  true,
			check: func(t *testing.T, s *sandbox, calls []string) {
				t.Helper()
				assert.Equal(t, []string{helmArgv(s, "anthropic")}, s.helmCalls(t))
				joined := strings.Join(calls, "\n")
				assert.Contains(t, joined, "create secret generic anthropic-api-key")
				assert.NotContains(t, joined, "mock-llm", "anthropic profile has no mock-llm")
				secretAt, helmAt := -1, -1
				for i, c := range s.allCalls(t) {
					if strings.Contains(c, "create secret generic anthropic-api-key") {
						secretAt = i
					}
					if strings.HasPrefix(c, "helm ") {
						helmAt = i
					}
				}
				assert.GreaterOrEqual(t, secretAt, 0, "secret created")
				assert.Greater(t, helmAt, secretAt, "the Secret exists before Helm creates the models that reference it")
				assert.Equal(t, secretValue, s.stdin(t, "create"), "the key reaches kubectl through stdin")
			},
		},
		{
			name:     "anthropic without key fails before any cluster call",
			args:     []string{"anthropic"},
			wantExit: 1,
			wantOut:  "ANTHROPIC_API_KEY",
		},
		{
			name:     "anthropic with empty key fails before any cluster call",
			env:      []string{"ANTHROPIC_API_KEY="},
			args:     []string{"anthropic"},
			wantExit: 1,
			wantOut:  "ANTHROPIC_API_KEY",
		},
		{
			name:     "unknown profile",
			env:      []string{"ANTHROPIC_API_KEY=" + secretValue},
			args:     []string{"bogus"},
			wantExit: 2,
			wantOut:  "usage",
		},
		{
			name:     "no profile",
			wantExit: 2,
			wantOut:  "usage",
		},
		{
			name:     "too many arguments",
			args:     []string{"mock", "anthropic"},
			wantExit: 2,
			wantOut:  "usage",
		},
		{
			name:      "gateway service without port 8080",
			env:       []string{"STUB_SVC_PORTS=15021"},
			args:      []string{"mock"},
			wantExit:  1,
			wantOut:   "8080",
			wantCalls: true,
			wantHelm:  true,
		},
		{
			name:      "helm fails",
			env:       []string{"STUB_HELM_FAIL=1"},
			args:      []string{"mock"},
			wantExit:  1,
			wantOut:   "helm upgrade failed",
			wantCalls: true,
			wantHelm:  true,
			check: func(t *testing.T, _ *sandbox, calls []string) {
				t.Helper()
				assert.NotContains(t, strings.Join(calls, "\n"), "rollout status", "nothing is awaited after a failed install")
			},
		},
		{
			name:      "agent never becomes ready",
			env:       []string{"STUB_WAIT_FAIL=1"},
			args:      []string{"mock"},
			wantExit:  1,
			wantCalls: true,
			wantHelm:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSandbox(t)
			res := s.run(t, script, tt.env, tt.args...)
			calls := s.calls(t)
			assert.Equal(t, tt.wantExit, res.exit, res.output)
			assert.Contains(t, res.output, tt.wantOut)
			assert.NotContains(t, res.output, secretValue)
			if tt.wantExit != 0 {
				assert.NotContains(t, res.output, " ready", "no ready line after a failure")
			} else {
				assert.Contains(t, res.output, "profile "+tt.args[0]+" ready")
			}
			if tt.wantCalls {
				assert.NotEmpty(t, calls)
			} else {
				assert.Empty(t, calls, "kubectl must not be called")
			}
			if tt.wantHelm {
				assert.NotEmpty(t, s.helmCalls(t))
			} else {
				assert.Empty(t, s.helmCalls(t), "helm must not be called")
			}
			for _, c := range s.allCalls(t) {
				assert.NotContains(t, c, secretValue, "value must never be in argv")
				assert.NotContains(t, c, "--take-ownership", "adoption is a manual migration step, never a script default")
				if strings.HasPrefix(c, "helm ") {
					assert.NotContains(t, c, "--set", "values come from the overlay, never from the command line")
				}
			}
			if tt.check != nil {
				tt.check(t, s, calls)
			}
		})
	}
}

// TestProfileScriptCRDPreflight checks that a missing CRD stops the script before it changes
// anything, names the CRD and says what to run.
func TestProfileScriptCRDPreflight(t *testing.T) {
	tests := []struct {
		name    string
		missing []string
	}{
		{"gateway api", profileCRDs[:1]},
		{"agentgateway", profileCRDs[1:2]},
		{"kagent model configs", profileCRDs[2:3]},
		{"kagent agents", profileCRDs[3:]},
		{"all of them", profileCRDs},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSandbox(t)
			res := s.run(t, "hack/profile.sh", []string{"STUB_MISSING_CRD=" + strings.Join(tt.missing, " ")}, "mock")
			assert.Equal(t, 1, res.exit, res.output)
			assert.Contains(t, res.output, "missing CRDs:")
			assert.Contains(t, res.output, "run make install and make gateway first")
			for _, crd := range tt.missing {
				assert.Contains(t, res.output, crd)
			}
			assert.Empty(t, s.helmCalls(t), "helm must not run without its CRDs")
			for _, c := range s.calls(t) {
				assert.True(t, strings.HasPrefix(c, "get crd "), "only the preflight reaches the cluster, got %q", c)
			}
		})
	}
}

// TestProfileScriptNeedsHelm uses a PATH with kubectl but no helm.
func TestProfileScriptNeedsHelm(t *testing.T) {
	s := newSandbox(t)
	require.NoError(t, os.Remove(filepath.Join(s.stubDir, "bin", "helm")))
	res := s.run(t, "hack/profile.sh", nil, "mock")
	assert.Equal(t, 1, res.exit, res.output)
	assert.Contains(t, res.output, "helm not found")
	assert.Empty(t, s.calls(t), "kubectl must not be called without helm")
}

var (
	modelNames = []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"}
	dateSuffix = regexp.MustCompile(`claude-(opus|sonnet|haiku)-5-5-[0-9]`)
	modelName  = regexp.MustCompile(`(?m)^kind: AgentgatewayModel\nmetadata:\n {2}name: (\S+)$`)
)

// TestDeadModelManifest checks the allow-list shape of the e2e dead-backend fixture, the one model
// manifest left outside the chart (the chart's own are covered by charts/charts_test.go): exactly
// the three model IDs, each once, never with a date suffix, and pinning nothing.
func TestDeadModelManifest(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "test", "e2e", "testdata", "dead", "models.yaml"))
	require.NoError(t, err)
	text := string(data)
	var got []string
	for _, m := range modelName.FindAllStringSubmatch(text, -1) {
		got = append(got, m[1])
	}
	assert.ElementsMatch(t, modelNames, got)
	assert.Equal(t, 3, strings.Count(text, "kind: AgentgatewayModel"))
	assert.False(t, dateSuffix.MatchString(text), "no date suffix on model IDs")
	assert.NotContains(t, text, "\n  match:")
	assert.NotContains(t, text, "visibility:")
	assert.NotContains(t, text, "transformations:")
}

func TestModelRegexps(t *testing.T) {
	assert.True(t, dateSuffix.MatchString("model: "+modelNames[0]+"-2026"))
	assert.False(t, dateSuffix.MatchString("model: claude-opus-5-5"))
	assert.Empty(t, modelName.FindAllStringSubmatch("kind: AgentgatewayModel\nmetadata:\n  namespace: x\n", -1))
}
