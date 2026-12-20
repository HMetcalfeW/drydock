package profiles_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const secretValue = "sk-test-SECRETVALUE-0123456789"

// kubectlStub records each call's argv (one line per call, in kubectl.argv and in the shared
// all.argv) and its stdin, appended to stdin.create, stdin.apply or stdin.<pid> (one `apply` per Namespace
// and per Secret, so appending keeps both), then answers the few queries
// profile.sh makes. Both ends of the secret pipeline run at once, so the stdin file is named by the
// call's kind, not by a shared counter. A `create secret generic NAME` also appends its stdin to
// stdin.create.NAME, so a run that stores two Secrets shows which value reached which; STUB_SECRET_FAIL
// names a Secret whose `create` fails (after it read its stdin). STUB_MISSING_CRD lists CRD names that `get crd` reports as
// absent; STUB_WAIT_FAIL makes the agent Ready wait fail; STUB_GW_PROGRAMMED_FIRST overrides the
// first `get gateway inference-gateway` reply before subsequent calls return STUB_GW_PROGRAMMED
// (default "1 True 1"); STUB_SVC_TYPE, STUB_SVC_PORTS and STUB_SVC_EXTERNAL_IPS set the fields of
// the combined `get svc inference-gateway` jsonpath reply; STUB_SVC_FAIL makes that Service lookup
// fail. STUB_OPENROUTER_MODELS lists (separated by spaces, one per output line) the AgentgatewayModels the
// cluster reports with provider Openrouter at the first such query, and STUB_MODELS_FAIL makes every one
// fail. Each later query (profile.sh asks again after Helm, to see that the models are gone) reports
// STUB_OPENROUTER_MODELS_AFTER, empty by default, and STUB_MODELS_FAIL_AFTER makes only those fail.
// profile.sh asks a second question, for the models that read the Secret openrouter-api-key whatever their
// provider (a decision model is provider Custom): STUB_SECRET_MODELS and STUB_SECRET_MODELS_AFTER answer it
// the same way, each question counting its own asks. A third question asks for the models with provider
// Custom (every decision model, whatever Secret it reads): STUB_CUSTOM_MODELS and STUB_CUSTOM_MODELS_AFTER.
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
  *"get agentgatewaymodel -o jsonpath={range"*)
    [ -z "${STUB_MODELS_FAIL-}" ] || exit 1
    kind=provider
    case "$*" in *"secretRef.name"*) kind=secret ;; *'"Custom"'*) kind=custom ;; esac
    asked=0
    [ ! -f "$STUB_DIR/models.asked.$kind" ] || read -r asked < "$STUB_DIR/models.asked.$kind"
    echo $((asked + 1)) > "$STUB_DIR/models.asked.$kind"
    case "$kind" in
      secret)
        list="${STUB_SECRET_MODELS-}"
        after="${STUB_SECRET_MODELS_AFTER-}" ;;
      custom)
        list="${STUB_CUSTOM_MODELS-}"
        after="${STUB_CUSTOM_MODELS_AFTER-}" ;;
      *)
        list="${STUB_OPENROUTER_MODELS-}"
        after="${STUB_OPENROUTER_MODELS_AFTER-}" ;;
    esac
    if [ "$asked" -ge 1 ]; then
      [ -z "${STUB_MODELS_FAIL_AFTER-}" ] || exit 1
      list="$after"
    fi
    set -f
    for m in $list; do printf '%s\n' "$m"; done
    exit 0 ;;
esac
secret=""
case "$*" in
  *"create secret generic"*)
    name=create
    all="$*"
    secret="${all#*create secret generic }"
    secret="${secret%% *}" ;;
  *"apply --server-side -f -"*) name=apply ;;
  *) name=$$ ;;
esac
if [ -n "$secret" ]; then
  tee -a "$STUB_DIR/stdin.create.$secret" >> "$STUB_DIR/stdin.$name"
else
  cat >> "$STUB_DIR/stdin.$name"
fi
case "$*" in
  *"create secret generic"*)
    [ "${STUB_SECRET_FAIL-}" != "$secret" ] || exit 1
    echo "stub-secret-yaml" ;;
  *"get gateway inference-gateway"*)
    if [ -n "${STUB_GW_PROGRAMMED_FIRST+x}" ] && [ ! -e "$STUB_DIR/gw.calls" ]; then
      : > "$STUB_DIR/gw.calls"
      printf '%s\n' "$STUB_GW_PROGRAMMED_FIRST"
    else
      printf '%s\n' "${STUB_GW_PROGRAMMED-1 True 1}"
    fi ;;
  *"get svc inference-gateway -o jsonpath="*)
    [ -z "${STUB_SVC_FAIL-}" ] || exit 1
    printf '%s\n%s\n%s\nEND\n' "${STUB_SVC_TYPE-ClusterIP}" "${STUB_SVC_PORTS-8080}" "${STUB_SVC_EXTERNAL_IPS-}" ;;
  *"conditions[?"*) echo True ;;
esac
exit 0
`

// helmStub records its argv (helm.argv and the shared all.argv). STUB_HELM_FAIL makes it fail.
// `get values drydock -n drydock-inference --all -o json`, the read of the release's values that a selection
// without openrouter makes before Helm, is recorded apart (helm.get.argv, and all.argv as helm-get-values, so
// the one-upgrade assertions and the order of the upgrade among the other calls stay as they were) and answered
// the way a release does: STUB_RELEASE_VALUES is the JSON it prints (by default the chart's defaults, which
// hold three claude-* models and the mock provider), STUB_RELEASE_ABSENT is a release that does not exist yet
// (Helm's "release: not found" on stderr, exit 1), and STUB_RELEASE_FAIL is any other failure, whose stderr
// carries a canary that no output may show. STUB_RELEASE_STDERR, when set (even to the empty string), is the
// whole stderr of a failed read, printed as is, exit 1. Any other arguments fail.
const helmStub = `#!/usr/bin/env bash
case "$*" in
  "get values "*)
    printf '%s\n' "$*" >> "$STUB_DIR/helm.get.argv"
    printf 'helm-get-values %s\n' "$*" >> "$STUB_DIR/all.argv"
    [ "$*" = "get values drydock -n drydock-inference --all -o json" ] || exit 1
    [ -z "${STUB_RELEASE_FAIL-}" ] || { echo "Error: Kubernetes cluster unreachable: RELEASE-ERROR-CANARY" >&2; exit 1; }
    [ -z "${STUB_RELEASE_STDERR+x}" ] || { printf '%s' "$STUB_RELEASE_STDERR" >&2; exit 1; }
    [ -z "${STUB_RELEASE_ABSENT-}" ] || { echo "Error: release: not found" >&2; exit 1; }
    default='{"providers":{"mock":{"type":"mock"}},"models":{"claude-opus-5-5":{"provider":"mock"},"claude-sonnet-5-5":{"provider":"mock"},"claude-haiku-5-5":{"provider":"mock"}}}'
    printf '%s\n' "${STUB_RELEASE_VALUES-$default}"
    exit 0 ;;
esac
printf '%s\n' "$*" >> "$STUB_DIR/helm.argv"
printf 'helm %s\n' "$*" >> "$STUB_DIR/all.argv"
[ -z "${STUB_HELM_FAIL-}" ] || exit 1
exit 0
`

// stubbedTools are kept out of systemBin. kubectl and helm reach a test only as stubs: a runner image
// that ships a real one would otherwise run it, or hide a "missing" case. git is re-added below as
// the binary LookPath resolves.
var stubbedTools = map[string]bool{"kubectl": true, "helm": true, "git": true}

var sharedSystemBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "drydock-profiles-sysbin-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create shared systemBin: %v\n", err)
		os.Exit(1)
	}
	if err := populateSystemBin(dir); err != nil {
		_ = os.RemoveAll(dir)
		fmt.Fprintf(os.Stderr, "populate shared systemBin: %v\n", err)
		os.Exit(1)
	}
	// Make the shared directory read-only and owner-private so any test that tries to mutate it fails immediately.
	if err := os.Chmod(dir, 0o500); err != nil { //nolint:gosec // owner-only read+traverse directory of system binary symlinks
		_ = os.RemoveAll(dir)
		fmt.Fprintf(os.Stderr, "chmod shared systemBin: %v\n", err)
		os.Exit(1)
	}
	sharedSystemBin = dir
	code := m.Run()
	_ = os.Chmod(dir, 0o700) //nolint:gosec // restore write bit to remove temp directory
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func populateSystemBin(dir string) error {
	for _, src := range []string{"/usr/bin", "/bin"} {
		entries, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, e := range entries {
			name := e.Name()
			if stubbedTools[name] {
				continue
			}
			if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
				continue
			}
			if err := os.Symlink(filepath.Join(src, name), filepath.Join(dir, name)); err != nil {
				return fmt.Errorf("symlink %s: %w", name, err)
			}
		}
	}
	// profile.sh checks charts/drydock with git, which is excluded above so LookPath resolves the real binary.
	if gitBin, err := exec.LookPath("git"); err == nil {
		if err := os.Symlink(gitBin, filepath.Join(dir, "git")); err != nil {
			return fmt.Errorf("symlink git: %w", err)
		}
	}
	return nil
}

// systemBin returns the shared read-only directory of symlinks to the host's /usr/bin and /bin
// executables except stubbedTools (plus the resolved git), so coreutils and bash work and no real
// kubectl or helm can leak in.
func systemBin(t *testing.T) string {
	t.Helper()
	require.NotEmpty(t, sharedSystemBin, "shared systemBin not initialised")
	return sharedSystemBin
}

// mutableSystemBin returns a per-test copy of systemBin for tests that remove an entry from it.
func mutableSystemBin(t *testing.T) string {
	t.Helper()
	dir := plainTempDir(t)
	require.NoError(t, populateSystemBin(dir))
	return dir
}

// useMutableSystemBin replaces s.sys with a per-test directory and updates the sandbox's lib.sh
// SYSTEM_PATH so tests that remove a system binary do not mutate the shared directory.
func (s *sandbox) useMutableSystemBin(t *testing.T) {
	t.Helper()
	old := s.sys
	s.sys = mutableSystemBin(t)
	lib := filepath.Join(s.root, "hack", "lib.sh")
	data, err := os.ReadFile(lib) //nolint:gosec // the sandbox's own file
	require.NoError(t, err)
	updated := strings.Replace(string(data), `SYSTEM_PATH="`+old+`"`, `SYSTEM_PATH="`+s.sys+`"`, 1)
	require.NotEqual(t, string(data), updated, "SYSTEM_PATH seam not found in sandbox lib.sh")
	require.NoError(t, os.WriteFile(lib, []byte(updated), 0o600)) //nolint:gosec // the sandbox's own file
}

// plainTempDir is t.TempDir without the test's name in the path. The name of a subtest can hold a comma
// (bedrock,openrouter), and a path with a comma is refused as a deployment file: Helm's -f would split it.
func plainTempDir(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "dd")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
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
	home    string // the "real" home directory passwd_home reports
}

func newSandbox(t *testing.T) *sandbox {
	t.Helper()
	repo := repoRoot(t)
	// ROOT is the physical path (lib.sh resolves symlinks, and on macOS the temp directory is one).
	root, rootErr := filepath.EvalSymlinks(plainTempDir(t))
	require.NoError(t, rootErr)
	for _, f := range []string{"hack/lib.sh", "hack/existing-admin.sh", "hack/profile.sh", "install/versions.env"} {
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
	stubDir := plainTempDir(t)
	s := &sandbox{root: root, stubDir: stubDir, sys: systemBin(t)}
	// The scripts look system tools up in SYSTEM_PATH only. The sandbox's lib.sh names the host's basic
	// utilities (without kubectl, helm and docker) instead of /usr/bin:/bin:/usr/sbin:/sbin, keeps the
	// host's docker directories out, and exports the variables a test passes to the stubs after the
	// script re-executed under env -i (see run): the differences from the real file.
	lib := filepath.Join(root, "hack", "lib.sh")
	data, err := os.ReadFile(lib)
	require.NoError(t, err)
	const systemPath = `SYSTEM_PATH="/usr/bin:/bin:/usr/sbin:/sbin"`
	const dockerDirs = `DOCKER_DIRS="/usr/local/bin:/opt/homebrew/bin"`
	const afterRoot = "export ROOT\n"
	for _, seam := range []string{systemPath, dockerDirs, afterRoot} {
		require.Contains(t, string(data), seam)
	}
	patched := strings.Replace(string(data), systemPath, `SYSTEM_PATH="`+s.sys+`"`, 1)
	patched = strings.Replace(patched, dockerDirs, `DOCKER_DIRS="`+filepath.Join(root, "no-docker")+`"`, 1)
	patched = strings.Replace(patched, afterRoot, afterRoot+`[ ! -f "$ROOT/.test-env" ] || { set -a; . "$ROOT/.test-env"; set +a; }`+"\n", 1)
	// The user's own home directory and the Docker socket are the sandbox's, not the host's.
	home, homeErr := filepath.EvalSymlinks(plainTempDir(t))
	require.NoError(t, homeErr)
	s.home = home
	patched += "\npasswd_home() { printf '%s\\n' '" + home + "'; }\ndocker_socket_candidates() { printf '%s\\n' '" + dockerSocket(t) + "'; }\n"
	// The sandbox runs as CI does (the secrets come from the environment, GITHUB_ACTIONS=true on Linux).
	patched += "keyring_platform() { printf linux; }\n"
	require.NoError(t, os.WriteFile(lib, []byte(patched), 0o600)) //nolint:gosec // the sandbox's own file
	s.setTool(t, "kubectl", kubectlStub)
	s.setTool(t, "helm", helmStub)
	s.setTool(t, "kind", kindStub)
	// jq is the one real tool: profile.sh reads the release's values with it, and what the test checks is
	// what jq makes of them. It is registered under the sandbox's own hashes, as the stubs are.
	s.setTool(t, "jq", realJQ(t))
	// profile.sh checks charts/drydock with git; initialise the sandbox root as a git repository.
	if gitBin, lookErr := exec.LookPath("git"); lookErr == nil {
		out, initErr := exec.CommandContext(t.Context(), gitBin, "-C", root, "init", "-q").CombinedOutput() //nolint:gosec // fixed tool, sandbox directory
		require.NoError(t, initErr, string(out))
	}
	return s
}

var (
	jqOnce  sync.Once
	jqBytes []byte
	jqErr   error
)

// realJQ is the content of the repository's pinned .bin/jq (make tools installs it; the tests need it as
// make test does for helm).
func realJQ(t *testing.T) string {
	t.Helper()
	jqOnce.Do(func() {
		jqBytes, jqErr = os.ReadFile(filepath.Join(repoRoot(t), ".bin", "jq"))
	})
	require.NoError(t, jqErr, "the tests run the pinned jq: run make tools")
	return string(jqBytes)
}

// dockerSocket listens on a Unix socket for the length of the test and returns its path, which is short
// enough for the 104 byte limit of macOS (t.TempDir paths are not).
func dockerSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "dd")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "d.sock")
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	return path
}

// kindStub prints the one kubeconfig the scripts accept: a cluster on the loopback address.
const kindStub = `#!/bin/sh
cat <<'KUBECONFIG_EOF'
apiVersion: v1
kind: Config
clusters:
- cluster:
    certificate-authority-data: AAAA
    server: https://127.0.0.1:34567
  name: kind-drydock
users:
- name: kind-drydock
  user:
    client-certificate-data: AAAA
    client-key-data: AAAA
KUBECONFIG_EOF
`

// unmirrored are the variables run never hands to the stubs: the ones the scripts must withhold or
// replace, so a test sees what the script itself passes on.
func unmirrored(name string) bool {
	switch name {
	case "PATH", "HOME", "CDPATH", "GLOBIGNORE", "DEVELOPER_DIR", "SDKROOT", "BASH_ENV", "ENV", "SHELLOPTS", "BASHOPTS", "TMPDIR",
		"ANTHROPIC_API_KEY", "OPENROUTER_API_KEY", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_CREDENTIAL_EXPIRATION", "KUBECONFIG", "GITHUB_ACTIONS",
		"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "HELM_KUBEAPISERVER", "HELM_KUBETOKEN",
		"DRYDOCK_PLATFORM", "DRYDOCK_KUBECONFIG", "DRYDOCK_DISPOSABLE_TRUST_FILE", "DRYDOCK_DISPOSABLE_TRUST_SHA256", "DRYDOCK_KAGENT_CONFIG", "DRYDOCK_EXISTING_ADMIN_RECIPE":
		return true
	}
	return name == "_DRYDOCK_CLEAN" || strings.HasPrefix(name, "BASH_FUNC_") || strings.HasPrefix(name, "GIT_")
}

// writeTestEnv exports the other variables to the stubs. The scripts drop all but their documented
// variables when they re-execute under env -i, and a stub a test steers with a variable (a failure
// switch) would not see it otherwise.
func (s *sandbox) writeTestEnv(t *testing.T, env []string) {
	t.Helper()
	var b strings.Builder
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if unmirrored(name) {
			continue
		}
		b.WriteString("export " + name + "='" + strings.ReplaceAll(value, "'", `'\''`) + "'\n")
	}
	require.NoError(t, os.WriteFile(filepath.Join(s.root, ".test-env"), []byte(b.String()), 0o600))
}

// setTool writes the stub .bin/NAME and tracks its sha256 for this platform in the sandbox's
// install/binaries.sha256, the way make tools does for the real binary: what trusted_tool accepts.
func (s *sandbox) setTool(t *testing.T, name, content string) {
	t.Helper()
	bin := filepath.Join(s.root, ".bin")
	require.NoError(t, os.MkdirAll(bin, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(content), 0o700)) //nolint:gosec // stub must be executable
	sum := sha256.Sum256([]byte(content))
	path := filepath.Join(s.root, "install", "binaries.sha256")
	key := runtime.GOOS + "-" + runtime.GOARCH + "/" + name
	var lines []string
	if old, err := os.ReadFile(path); err == nil { //nolint:gosec // the sandbox's own file
		for _, line := range strings.Split(strings.TrimRight(string(old), "\n"), "\n") {
			if fields := strings.Fields(line); len(fields) < 2 || fields[1] != key {
				lines = append(lines, line)
			}
		}
	}
	lines = append(lines, hex.EncodeToString(sum[:])+"  "+key+"  sandbox")
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)) //nolint:gosec // the sandbox's own file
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
		// The caller's PATH starts at .bin, as make's does; the scripts replace it.
		"PATH=" + filepath.Join(s.root, ".bin") + string(os.PathListSeparator) + s.sys,
		"HOME=" + s.stubDir,
		"STUB_DIR=" + s.stubDir,
		"GITHUB_ACTIONS=true",
	}
	cmd.Env = append(cmd.Env, env...)
	s.writeTestEnv(t, cmd.Env)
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
	t.Parallel()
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
			wantExit: 2,
			wantOut:  "MY_KEY",
		},
		{
			name:     "variable empty",
			env:      []string{"MY_KEY="},
			args:     []string{"ns1", "my-secret", "Authorization", "MY_KEY"},
			wantExit: 2,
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
			t.Parallel()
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

// usageLine is what profile.sh prints on a wrong argument.
const usageLine = "usage: profile.sh mock|anthropic|bedrock|openrouter|anthropic,openrouter|bedrock,openrouter"

// profileCRDs are the CRDs profile.sh requires before it calls Helm.
var profileCRDs = []string{
	"gateways.gateway.networking.k8s.io",
	"agentgatewaymodels.agentgateway.dev",
	"agentgatewayparameters.agentgateway.dev",
	"modelconfigs.api.kagent.dev",
	"agents.api.kagent.dev",
}

// helmArgv is the exact `helm upgrade --install` command `make profile` must run, as the stub sees it.
func helmArgv(s *sandbox, profile string) string {
	chart := filepath.Join(s.root, "charts", "drydock")
	return "upgrade --install drydock " + chart + " --namespace drydock-inference" +
		" --server-side=true --force-conflicts --reset-then-reuse-values" +
		" -f " + filepath.Join(chart, "profiles", profile+".yaml")
}

func TestProfileScript(t *testing.T) {
	t.Parallel()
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
				assert.Contains(t, calls, `-n drydock-inference get svc inference-gateway -o jsonpath={.spec.type}{"\n"}{.spec.ports[*].port}{"\n"}{.spec.externalIPs[*]}{"\n"}END`)
				gwAt, svcAt := -1, -1
				for i, c := range calls {
					if gwAt < 0 && strings.HasPrefix(c, "-n drydock-inference get gateway inference-gateway -o jsonpath=") {
						gwAt = i
					}
					if svcAt < 0 && strings.HasPrefix(c, "-n drydock-inference get svc inference-gateway ") {
						svcAt = i
					}
				}
				assert.GreaterOrEqual(t, gwAt, 0, "gateway Programmed checked")
				assert.Greater(t, svcAt, gwAt, "gateway Programmed checked before inspecting svc/inference-gateway")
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
				assert.Equal(t, []string{helmArgv(s, "anthropic") + noDecisionModel}, s.helmCalls(t))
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
			wantExit: 2,
			wantOut:  "ANTHROPIC_API_KEY",
		},
		{
			name:     "anthropic with empty key fails before any cluster call",
			env:      []string{"ANTHROPIC_API_KEY="},
			args:     []string{"anthropic"},
			wantExit: 2,
			wantOut:  "ANTHROPIC_API_KEY",
		},
		{
			name:     "openrouter without key fails before any cluster call",
			args:     []string{"openrouter"},
			wantExit: 2,
			wantOut:  "OPENROUTER_API_KEY is required (unset or empty)",
		},
		{
			name:     "openrouter with empty key fails before any cluster call",
			env:      []string{"OPENROUTER_API_KEY="},
			args:     []string{"openrouter"},
			wantExit: 2,
			wantOut:  "OPENROUTER_API_KEY is required (unset or empty)",
		},
		{
			name:     "openrouter is not started by the other keys",
			env:      []string{"ANTHROPIC_API_KEY=" + secretValue},
			args:     []string{"openrouter"},
			wantExit: 2,
			wantOut:  "OPENROUTER_API_KEY",
		},
		{
			name:     "unknown profile",
			env:      []string{"ANTHROPIC_API_KEY=" + secretValue},
			args:     []string{"bogus"},
			wantExit: 2,
			wantOut:  usageLine,
		},
		{
			name:     "no profile",
			wantExit: 2,
			wantOut:  usageLine,
		},
		{
			name:     "too many arguments",
			args:     []string{"mock", "anthropic"},
			wantExit: 2,
			wantOut:  usageLine,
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
			name:      "gateway service is LoadBalancer instead of ClusterIP",
			env:       []string{"STUB_SVC_TYPE=LoadBalancer"},
			args:      []string{"mock"},
			wantExit:  1,
			wantOut:   "svc/inference-gateway must be type ClusterIP (got: LoadBalancer)",
			wantCalls: true,
			wantHelm:  true,
			check: func(t *testing.T, _ *sandbox, calls []string) {
				t.Helper()
				assert.Contains(t, calls, "-n drydock-inference get svc")
				assert.NotContains(t, strings.Join(calls, "\n"), "wait --for=condition=Ready", "stops before waiting on the agent")
			},
		},
		{
			name:      "gateway service type is empty",
			env:       []string{"STUB_SVC_TYPE="},
			args:      []string{"mock"},
			wantExit:  1,
			wantOut:   "svc/inference-gateway must be type ClusterIP (got: none)",
			wantCalls: true,
			wantHelm:  true,
			check: func(t *testing.T, _ *sandbox, calls []string) {
				t.Helper()
				assert.Contains(t, calls, "-n drydock-inference get svc")
				assert.NotContains(t, strings.Join(calls, "\n"), "wait --for=condition=Ready", "stops before waiting on the agent")
			},
		},
		{
			name:      "gateway service sets externalIPs",
			env:       []string{"STUB_SVC_EXTERNAL_IPS=203.0.113.10"},
			args:      []string{"mock"},
			wantExit:  1,
			wantOut:   "svc/inference-gateway must not set externalIPs (got: 203.0.113.10)",
			wantCalls: true,
			wantHelm:  true,
			check: func(t *testing.T, _ *sandbox, calls []string) {
				t.Helper()
				assert.Contains(t, calls, "-n drydock-inference get svc")
				assert.NotContains(t, strings.Join(calls, "\n"), "wait --for=condition=Ready", "stops before waiting on the agent")
			},
		},
		{
			name:      "gateway service lookup fails",
			env:       []string{"STUB_SVC_FAIL=1"},
			args:      []string{"mock"},
			wantExit:  1,
			wantOut:   "failed to read svc/inference-gateway",
			wantCalls: true,
			wantHelm:  true,
			check: func(t *testing.T, _ *sandbox, calls []string) {
				t.Helper()
				assert.Contains(t, calls, "-n drydock-inference get svc")
				assert.NotContains(t, strings.Join(calls, "\n"), "wait --for=condition=Ready", "stops before waiting on the agent")
			},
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
			t.Parallel()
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
					assert.NotContains(t, strings.ReplaceAll(c, noDecisionModel, ""), "--set", "values come from the overlay, never from the command line, but for the one null that removes the decision model")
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
	t.Parallel()
	tests := []struct {
		name    string
		missing []string
	}{
		{"gateway api", profileCRDs[:1]},
		{"agentgateway", profileCRDs[1:2]},
		{"agentgateway parameters", profileCRDs[2:3]},
		{"kagent model configs", profileCRDs[3:4]},
		{"kagent agents", profileCRDs[4:5]},
		{"all of them", profileCRDs},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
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

// TestProfileScriptGatewayProgrammedWait checks that profile.sh keeps polling until
// gateway/inference-gateway reports a single Programmed=True at its current generation, and only
// then inspects svc/inference-gateway.
func TestProfileScriptGatewayProgrammedWait(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		first string
	}{
		{"stale generation", "2 True 1"},
		{"Programmed false", "1 False 1"},
		{"missing observedGeneration", "1 True"},
		{"no status", "1"},
		{"doubled condition", "1 True True 1 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			res := s.run(t, "hack/profile.sh", []string{"STUB_GW_PROGRAMMED_FIRST=" + tt.first}, "mock")
			require.Equal(t, 0, res.exit, res.output)
			var gwCalls []int
			svcAt := -1
			for i, c := range s.calls(t) {
				if strings.HasPrefix(c, "-n drydock-inference get gateway inference-gateway -o jsonpath=") {
					gwCalls = append(gwCalls, i)
				}
				if svcAt < 0 && strings.HasPrefix(c, "-n drydock-inference get svc inference-gateway ") {
					svcAt = i
				}
			}
			require.GreaterOrEqual(t, len(gwCalls), 2, "must poll gateway Programmed again after %q", tt.first)
			assert.Greater(t, svcAt, gwCalls[1], "svc/inference-gateway must be inspected only after the second gateway poll")
		})
	}
}

// TestProfileScriptNeedsHelm uses a PATH with kubectl but no helm.
func TestProfileScriptNeedsHelm(t *testing.T) {
	t.Parallel()
	s := newSandbox(t)
	require.NoError(t, os.Remove(filepath.Join(s.root, ".bin", "helm")))
	res := s.run(t, "hack/profile.sh", nil, "mock")
	assert.Equal(t, 1, res.exit, res.output)
	assert.Contains(t, res.output, "helm is missing from .bin")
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
	t.Parallel()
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
	t.Parallel()
	assert.True(t, dateSuffix.MatchString("model: "+modelNames[0]+"-2026"))
	assert.False(t, dateSuffix.MatchString("model: claude-opus-5-5"))
	assert.Empty(t, modelName.FindAllStringSubmatch("kind: AgentgatewayModel\nmetadata:\n  namespace: x\n", -1))
}

// --- the bedrock profile and put-aws-secret.sh ---------------------------------------------------

// The AWS values are canaries: they must reach kubectl only on stdin, base64 encoded, and appear in no
// argument, no output line and no file.
const (
	canaryAccessKey = "canary-access-key-0001"
	canarySecretKey = "canary-secret-key-0002"
	canaryToken     = "canary-session-token-0003"
)

func awsEnv(extra ...string) []string {
	return append([]string{
		"AWS_ACCESS_KEY_ID=" + canaryAccessKey,
		"AWS_SECRET_ACCESS_KEY=" + canarySecretKey,
		"AWS_SESSION_TOKEN=" + canaryToken,
	}, extra...)
}

func b64(v string) string { return base64.StdEncoding.EncodeToString([]byte(v)) }

// withTmp points TMPDIR at a directory the test inspects afterwards, so a here-document or mktemp
// file holding a value would be found.
func (s *sandbox) withTmp(t *testing.T, env []string) []string {
	t.Helper()
	tmp := filepath.Join(s.stubDir, "tmp")
	require.NoError(t, os.MkdirAll(tmp, 0o750))
	return append(env, "TMPDIR="+tmp)
}

// assertNoCanary fails when any canary is in a recorded argv, in the output or in a file other than
// the stub's own stdin record (which holds base64 only).
func (s *sandbox) assertNoCanary(t *testing.T, output string) {
	t.Helper()
	canaries := []string{canaryAccessKey, canarySecretKey, canaryToken}
	for _, c := range canaries {
		assert.NotContains(t, output, c)
		assert.NotContains(t, output, b64(c))
		for _, line := range s.allCalls(t) {
			assert.NotContains(t, line, c, "a value must never be in argv")
			assert.NotContains(t, line, b64(c), "a value must never be in argv")
		}
	}
	for _, dir := range []string{s.stubDir, s.root} {
		require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, readErr := os.ReadFile(path) //nolint:gosec // temp dir
			if readErr != nil {
				return readErr
			}
			for _, c := range canaries {
				assert.NotContains(t, string(data), c, "plain value in file %s", path)
			}
			return nil
		}))
	}
}

// assertNoneLeft fails when any needle is in a file under the sandbox's root, the stub directory (which holds
// the TMPDIR a test gives the script through withTmp) or the user's home, other than .test-env: that file is
// the test's own input to the stubs (the answer the stub helm gives), not something the script wrote.
func (s *sandbox) assertNoneLeft(t *testing.T, needles []string) {
	t.Helper()
	for _, dir := range []string{s.root, s.stubDir, s.home} {
		require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || path == filepath.Join(s.root, ".test-env") {
				return err
			}
			data, readErr := os.ReadFile(path) //nolint:gosec // temp dir
			if readErr != nil {
				return readErr
			}
			for _, needle := range needles {
				assert.NotContains(t, string(data), needle, "the release's values are in file %s", path)
			}
			return nil
		}))
	}
}

func TestPutAWSSecret(t *testing.T) {
	t.Parallel()
	const script = "profiles/secrets/k8s/put-aws-secret.sh"
	const expiry = "2031-01-02T03:04:05Z"
	longToken := strings.Repeat("canary-long-token-", 40) // base64 of this wraps at 76 columns on Linux
	t.Run("stores the three keys through stdin only", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		env := s.withTmp(t, awsEnv())
		res := s.run(t, script, env, "drydock-inference", "bedrock-credentials")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{"apply --server-side -f -"}, s.calls(t))
		manifest := s.stdin(t, "apply")
		assert.Equal(t, "apiVersion: v1\nkind: Secret\nmetadata:\n  name: bedrock-credentials\n  namespace: drydock-inference\n"+
			"type: Opaque\ndata:\n  accessKey: "+b64(canaryAccessKey)+"\n  secretKey: "+b64(canarySecretKey)+
			"\n  sessionToken: "+b64(canaryToken)+"\n", manifest)
		assert.NotContains(t, manifest, "annotations", "no expiry, no annotation")
		s.assertNoCanary(t, res.output)
	})
	t.Run("a long value is one unwrapped line", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		env := []string{
			"AWS_ACCESS_KEY_ID=" + canaryAccessKey, "AWS_SECRET_ACCESS_KEY=" + canarySecretKey,
			"AWS_SESSION_TOKEN=" + longToken,
		}
		res := s.run(t, script, env, "ns", "name")
		require.Equal(t, 0, res.exit, res.output)
		assert.Contains(t, s.stdin(t, "apply"), "  sessionToken: "+b64(longToken)+"\n")
		assert.NotContains(t, res.output, longToken)
	})
	t.Run("an expiry is logged and recorded as an annotation", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, awsEnv("AWS_CREDENTIAL_EXPIRATION="+expiry), "drydock-inference", "bedrock-credentials")
		require.Equal(t, 0, res.exit, res.output)
		assert.Contains(t, res.output, "credentials expire at "+expiry)
		assert.Contains(t, s.stdin(t, "apply"),
			"metadata:\n  name: bedrock-credentials\n  namespace: drydock-inference\n  annotations:\n"+
				"    drydock.hmetcalfew.github.io/credentials-expire-at: \""+expiry+"\"\ntype: Opaque\n")
		s.assertNoCanary(t, res.output)
	})

	tests := []struct {
		name     string
		env      []string
		args     []string
		wantExit int
		wantOut  string
	}{
		{"no arguments", awsEnv(), nil, 2, "usage"},
		{"one argument", awsEnv(), []string{"ns"}, 2, "usage"},
		{"three arguments", awsEnv(), []string{"ns", "name", "extra"}, 2, "usage"},
		{"access key unset", []string{"AWS_SECRET_ACCESS_KEY=" + canarySecretKey, "AWS_SESSION_TOKEN=" + canaryToken},
			[]string{"ns", "name"}, 2, "AWS_ACCESS_KEY_ID"},
		{"access key empty", awsEnv("AWS_ACCESS_KEY_ID="), []string{"ns", "name"}, 2, "AWS_ACCESS_KEY_ID"},
		{"secret key unset", []string{"AWS_ACCESS_KEY_ID=" + canaryAccessKey, "AWS_SESSION_TOKEN=" + canaryToken},
			[]string{"ns", "name"}, 2, "AWS_SECRET_ACCESS_KEY"},
		{"session token unset is refused as a long-lived key", []string{"AWS_ACCESS_KEY_ID=" + canaryAccessKey, "AWS_SECRET_ACCESS_KEY=" + canarySecretKey},
			[]string{"ns", "name"}, 2, "AWS_SESSION_TOKEN is required: drydock accepts only temporary credentials"},
		{"session token empty", awsEnv("AWS_SESSION_TOKEN="), []string{"ns", "name"}, 2, "AWS_SESSION_TOKEN is required"},
		{"expiry that is not a time", awsEnv("AWS_CREDENTIAL_EXPIRATION=\"; rm -rf /"), []string{"ns", "name"}, 1, "not an ISO 8601 time"},
		{"namespace that is not a DNS name", awsEnv(), []string{"Not_Valid", "name"}, 1, "invalid namespace"},
		{"name that is not a DNS name", awsEnv(), []string{"ns", "a: b"}, 1, "invalid Secret name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			res := s.run(t, script, tt.env, tt.args...)
			assert.Equal(t, tt.wantExit, res.exit, res.output)
			assert.Contains(t, res.output, tt.wantOut)
			assert.Empty(t, s.calls(t), "kubectl must not be called")
			s.assertNoCanary(t, res.output)
		})
	}
	t.Run("kubectl missing", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		require.NoError(t, os.Remove(filepath.Join(s.root, ".bin", "kubectl")))
		res := s.run(t, script, awsEnv(), "ns", "name")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "kubectl is missing from .bin")
	})
	t.Run("kubectl failing fails the script", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		s.setTool(t, "kubectl", "#!/bin/sh\ncat >/dev/null\nexit 1\n")
		res := s.run(t, script, awsEnv(), "ns", "name")
		assert.NotEqual(t, 0, res.exit)
		s.assertNoCanary(t, res.output)
	})
}

// privateValues writes a values file in a directory outside the sandbox root and returns its path.
func privateValues(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(plainTempDir(t)) // the script resolves symlinks (macOS temp is one)
	require.NoError(t, err)
	path := filepath.Join(dir, "drydock", "values.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte("providers: {}\n"), 0o600))
	return path
}

// noDecisionModel is what anthropic and bedrock alone add to Helm's argv: no file of theirs names the
// decision model, so orchestration.decisionModel is nulled for the release values that may still hold it.
const noDecisionModel = " --set orchestration.decisionModel=null"

// foreignFile returns a regular file outside the repository and every git work tree that belongs to
// another user, never a link: root's hosts file, which reaches the script's owner check with no root. The
// first of macOS's real path (/etc is a link there) and Linux's that qualifies is used; where neither does,
// for example when the tests run as root, the test is skipped.
func foreignFile(t *testing.T) string {
	t.Helper()
	for _, path := range []string{"/private/etc/hosts", "/etc/hosts"} {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
			return path
		}
	}
	t.Skip("no regular file owned by another user at /private/etc/hosts or /etc/hosts (the tests run as root?)")
	return ""
}

// firstContentLine returns the first line of the file that is neither blank nor a comment, which a run that
// printed or read the file would show. It fails the test when the file has none, so the check is never empty.
func firstContentLine(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // a path the test chose
	require.NoError(t, err)
	for _, line := range strings.Split(string(data), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			return line
		}
	}
	require.Fail(t, "the file has no line to look for in the output", path)
	return ""
}

func bedrockHelmArgv(s *sandbox, private string) string {
	return helmArgv(s, "bedrock") + " -f " + private + noDecisionModel
}

func TestProfileScriptBedrock(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	t.Run("stores the Secret, then installs with the profile and the private file in that order", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		private := privateValues(t)
		env := s.withTmp(t, awsEnv("DRYDOCK_VALUES="+private))
		res := s.run(t, script, env, "bedrock")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{bedrockHelmArgv(s, private)}, s.helmCalls(t))
		assert.Contains(t, s.helmCalls(t)[0], " --reset-then-reuse-values ", "subscription mode's values survive a bedrock install")
		assert.NotContains(t, s.helmCalls(t)[0], "--reset-values")

		all := s.allCalls(t)
		applies, helmAt := 0, -1
		secretAt := -1
		for i, c := range all {
			switch {
			case c == "kubectl apply --server-side -f -":
				applies++
				if applies == 2 {
					secretAt = i
				}
			case strings.HasPrefix(c, "helm "):
				helmAt = i
			}
		}
		assert.Equal(t, 2, applies, "the Namespace, then the Secret")
		assert.Greater(t, helmAt, secretAt, "the Secret exists before Helm creates the models that reference it")
		assert.Positive(t, secretAt)
		manifest := s.stdin(t, "apply")
		assert.Contains(t, manifest, "name: bedrock-credentials")
		assert.Contains(t, manifest, "namespace: drydock-inference")
		assert.Contains(t, manifest, "  accessKey: "+b64(canaryAccessKey)+"\n")
		assert.Contains(t, manifest, "  secretKey: "+b64(canarySecretKey)+"\n")
		assert.Contains(t, manifest, "  sessionToken: "+b64(canaryToken)+"\n")
		assert.NotContains(t, strings.Join(s.calls(t), "\n"), "rollout status deployment/mock-llm")
		assert.Equal(t, "kubectl -n kagent wait --for=condition=Ready agent/sample --timeout=10m", all[len(all)-1])
		assert.Contains(t, res.output, "profile bedrock ready")
		assert.Contains(t, res.output, "billed to the AWS account")
		s.assertNoCanary(t, res.output)
		for _, c := range all {
			if strings.HasPrefix(c, "helm ") {
				assert.NotContains(t, strings.ReplaceAll(c, noDecisionModel, ""), "--set")
			}
		}
	})
	t.Run("the private file is found by the documented search order", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		callerHome := filepath.Join(s.stubDir, ".config", "drydock", "values.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(callerHome), 0o750))
		require.NoError(t, os.WriteFile(callerHome, []byte("providers: {}\n"), 0o600))
		home := filepath.Join(s.home, ".config", "drydock", "values.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(home), 0o750))
		require.NoError(t, os.WriteFile(home, []byte("providers: {}\n"), 0o600))
		xdg := privateValues(t)
		explicit := privateValues(t)

		// The default path is under the home directory from the password database (the sandbox's), never
		// under the caller's HOME (here the stub directory, which holds a values file the script must not
		// use) and never under XDG_CONFIG_HOME.
		res := s.run(t, script, awsEnv("XDG_CONFIG_HOME="+filepath.Dir(filepath.Dir(xdg))), "bedrock")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{bedrockHelmArgv(s, home)}, s.helmCalls(t), "the fixed path: neither HOME nor XDG_CONFIG_HOME moves it")

		require.NoError(t, os.Remove(filepath.Join(s.stubDir, "helm.argv")))
		res = s.run(t, script, awsEnv("XDG_CONFIG_HOME="+filepath.Dir(filepath.Dir(xdg)), "DRYDOCK_VALUES="+explicit), "bedrock")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{bedrockHelmArgv(s, explicit)}, s.helmCalls(t), "DRYDOCK_VALUES wins")
	})

	refusals := []struct {
		name    string
		env     func(t *testing.T, s *sandbox) []string
		wantOut string
	}{
		{"no private file at the default path", func(*testing.T, *sandbox) []string { return awsEnv() }, "docs/bedrock.md"},
		{"DRYDOCK_VALUES names a missing file", func(t *testing.T, _ *sandbox) []string {
			t.Helper()
			return awsEnv("DRYDOCK_VALUES=" + filepath.Join(plainTempDir(t), "absent.yaml"))
		}, "absent.yaml does not exist"},
		{"a private file inside the repository", func(t *testing.T, s *sandbox) []string {
			t.Helper()
			path := filepath.Join(s.root, "values.yaml")
			require.NoError(t, os.WriteFile(path, []byte("providers: {}\n"), 0o600))
			return awsEnv("DRYDOCK_VALUES=" + path)
		}, "is inside the repository"},
		{"a private file in a subdirectory of the repository", func(t *testing.T, s *sandbox) []string {
			t.Helper()
			path := filepath.Join(s.root, "deep", "er", "values.yaml")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
			require.NoError(t, os.WriteFile(path, []byte("providers: {}\n"), 0o600))
			return awsEnv("DRYDOCK_VALUES=" + path)
		}, "is inside the repository"},
		{"a private file reached through a relative path", func(t *testing.T, s *sandbox) []string {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(s.root, "values.yaml"), []byte("providers: {}\n"), 0o600))
			return awsEnv("DRYDOCK_VALUES=" + filepath.Join(s.root, "hack", "..", "values.yaml"))
		}, "is inside the repository"},
		{"a symlink outside that points at a file inside", func(t *testing.T, s *sandbox) []string {
			t.Helper()
			inside := filepath.Join(s.root, "values.yaml")
			require.NoError(t, os.WriteFile(inside, []byte("providers: {}\n"), 0o600))
			link := filepath.Join(plainTempDir(t), "values.yaml")
			require.NoError(t, os.Symlink(inside, link))
			return awsEnv("DRYDOCK_VALUES=" + link)
		}, "resolves to"},
		{"a relative symlink outside that points at a file inside", func(t *testing.T, s *sandbox) []string {
			t.Helper()
			inside := filepath.Join(s.root, "values.yaml")
			require.NoError(t, os.WriteFile(inside, []byte("providers: {}\n"), 0o600))
			dir, err := filepath.EvalSymlinks(plainTempDir(t))
			require.NoError(t, err)
			rel, err := filepath.Rel(dir, inside)
			require.NoError(t, err)
			require.NoError(t, os.Symlink(rel, filepath.Join(dir, "values.yaml")))
			return awsEnv("DRYDOCK_VALUES=" + filepath.Join(dir, "values.yaml"))
		}, "resolves to"},
		{"a directory symlink that points into the repository", func(t *testing.T, s *sandbox) []string {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(s.root, "values.yaml"), []byte("providers: {}\n"), 0o600))
			dir := plainTempDir(t)
			require.NoError(t, os.Symlink(s.root, filepath.Join(dir, "repo")))
			return awsEnv("DRYDOCK_VALUES=" + filepath.Join(dir, "repo", "values.yaml"))
		}, "is inside the repository"},
		{"a lowercased spelling of a path inside the repository", func(t *testing.T, s *sandbox) []string {
			t.Helper()
			inside := filepath.Join(s.root, "values.yaml")
			require.NoError(t, os.WriteFile(inside, []byte("providers: {}\n"), 0o600))
			lower := strings.ToLower(inside)
			if _, err := os.Stat(lower); err != nil {
				t.Skip("the file system is case sensitive: a lowercased path is a different path")
			}
			return awsEnv("DRYDOCK_VALUES=" + lower)
		}, "is inside the repository"},
		{"a symlink outside that points at a lowercased path inside", func(t *testing.T, s *sandbox) []string {
			t.Helper()
			inside := filepath.Join(s.root, "values.yaml")
			require.NoError(t, os.WriteFile(inside, []byte("providers: {}\n"), 0o600))
			lower := strings.ToLower(inside)
			if _, err := os.Stat(lower); err != nil {
				t.Skip("the file system is case sensitive: a lowercased path is a different path")
			}
			link := filepath.Join(plainTempDir(t), "values.yaml")
			require.NoError(t, os.Symlink(lower, link))
			return awsEnv("DRYDOCK_VALUES=" + link)
		}, "resolves to"},
		{"a symlink in the repository that points outside", func(t *testing.T, s *sandbox) []string {
			t.Helper()
			link := filepath.Join(s.root, "values.yaml")
			require.NoError(t, os.Symlink(privateValues(t), link))
			return awsEnv("DRYDOCK_VALUES=" + link)
		}, "is inside the repository"},
		{"access key missing", func(t *testing.T, _ *sandbox) []string {
			t.Helper()
			return []string{"DRYDOCK_VALUES=" + privateValues(t), "AWS_SECRET_ACCESS_KEY=" + canarySecretKey, "AWS_SESSION_TOKEN=" + canaryToken}
		}, "AWS_ACCESS_KEY_ID"},
		{"secret key missing", func(t *testing.T, _ *sandbox) []string {
			t.Helper()
			return []string{"DRYDOCK_VALUES=" + privateValues(t), "AWS_ACCESS_KEY_ID=" + canaryAccessKey, "AWS_SESSION_TOKEN=" + canaryToken}
		}, "AWS_SECRET_ACCESS_KEY"},
		{"session token missing", func(t *testing.T, _ *sandbox) []string {
			t.Helper()
			return []string{"DRYDOCK_VALUES=" + privateValues(t), "AWS_ACCESS_KEY_ID=" + canaryAccessKey, "AWS_SECRET_ACCESS_KEY=" + canarySecretKey}
		}, "AWS_SESSION_TOKEN is required: drydock accepts only temporary credentials"},
		{"session token empty", func(t *testing.T, _ *sandbox) []string {
			t.Helper()
			return awsEnv("DRYDOCK_VALUES="+privateValues(t), "AWS_SESSION_TOKEN=")
		}, "AWS_SESSION_TOKEN is required"},
	}
	for _, tt := range refusals {
		t.Run("refuses: "+tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			res := s.run(t, script, tt.env(t, s), "bedrock")
			wantExit := 1
			if strings.HasPrefix(tt.wantOut, "AWS_") {
				wantExit = 2 // an AWS variable missing from the CI environment
			}
			assert.Equal(t, wantExit, res.exit, res.output)
			assert.Contains(t, res.output, tt.wantOut)
			assert.Empty(t, s.allCalls(t), "no kubectl or helm call before the checks pass")
			assert.NotContains(t, res.output, " ready")
			s.assertNoCanary(t, res.output)
		})
	}
	t.Run("refuses a file inside any git work tree, not only this checkout", func(t *testing.T) {
		t.Parallel()
		gitBin, err := exec.LookPath("git")
		if err != nil {
			t.Skip("git is not installed")
		}
		git := func(t *testing.T, dir string, args ...string) {
			t.Helper()
			argv := append([]string{"-C", dir, "-c", "user.email=t@example.test", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)
			cmd := exec.CommandContext(t.Context(), gitBin, argv...) //nolint:gosec // test fixture repositories
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))
		}
		write := func(t *testing.T, dir string) string {
			t.Helper()
			require.NoError(t, os.MkdirAll(dir, 0o750))
			path := filepath.Join(dir, "values.yaml")
			require.NoError(t, os.WriteFile(path, []byte("providers: {}\n"), 0o600))
			return path
		}
		tests := []struct {
			name  string
			setup func(t *testing.T) (values, topLevel string)
		}{
			{"an unrelated repository", func(t *testing.T) (string, string) {
				t.Helper()
				dir := plainTempDir(t)
				git(t, dir, "init", "-q")
				return write(t, filepath.Join(dir, "sub")), dir
			}},
			{"another worktree of a repository", func(t *testing.T) (string, string) {
				t.Helper()
				main := plainTempDir(t)
				git(t, main, "init", "-q")
				git(t, main, "commit", "-q", "--allow-empty", "-m", "init")
				other := filepath.Join(plainTempDir(t), "wt")
				git(t, main, "worktree", "add", "-q", "-b", "other", other)
				return write(t, other), other
			}},
			{"a symlink outside every repository that points into one", func(t *testing.T) (string, string) {
				t.Helper()
				dir := plainTempDir(t)
				git(t, dir, "init", "-q")
				link := filepath.Join(plainTempDir(t), "values.yaml")
				require.NoError(t, os.Symlink(write(t, dir), link))
				return link, dir
			}},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				values, top := tt.setup(t)
				res := s.run(t, script, awsEnv("DRYDOCK_VALUES="+values), "bedrock")
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, "is inside the git work tree")
				if resolved, evalErr := filepath.EvalSymlinks(top); evalErr == nil {
					assert.Contains(t, res.output, resolved)
				}
				assert.Empty(t, s.allCalls(t), "no kubectl or helm call")
				s.assertNoCanary(t, res.output)
			})
		}
	})
	t.Run("git's own environment cannot change the answer", func(t *testing.T) {
		t.Parallel()
		gitBin, err := exec.LookPath("git")
		if err != nil {
			t.Skip("git is not installed")
		}
		repo := plainTempDir(t)
		initCmd := exec.CommandContext(t.Context(), gitBin, "-C", repo, "init", "-q") //nolint:gosec // test fixture repository
		out, err := initCmd.CombinedOutput()
		require.NoError(t, err, string(out))
		// In a subdirectory, so that a ceiling at the repository root would hide the work tree.
		inRepo := filepath.Join(repo, "sub", "values.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(inRepo), 0o750))
		require.NoError(t, os.WriteFile(inRepo, []byte("providers: {}\n"), 0o600))
		plain := privateValues(t)
		vars := map[string]string{
			"GIT_DIR":                         filepath.Join(repo, ".git"),
			"GIT_WORK_TREE":                   repo,
			"GIT_COMMON_DIR":                  filepath.Join(repo, ".git"),
			"GIT_CEILING_DIRECTORIES":         repo,
			"GIT_DISCOVERY_ACROSS_FILESYSTEM": "0",
			"GIT_INDEX_FILE":                  filepath.Join(repo, "no-index"),
			"GIT_OBJECT_DIRECTORY":            filepath.Join(repo, "no-objects"),
			"GIT_NAMESPACE":                   "n",
		}
		for name, value := range vars {
			t.Run(name+" does not hide a work tree", func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				res := s.run(t, script, awsEnv("DRYDOCK_VALUES="+inRepo, name+"="+value), "bedrock")
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, "is inside the git work tree")
				assert.Empty(t, s.allCalls(t))
			})
			t.Run(name+" does not invent one", func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				res := s.run(t, script, awsEnv("DRYDOCK_VALUES="+plain, name+"="+value), "bedrock")
				assert.Equal(t, 0, res.exit, res.output)
			})
		}
	})
	t.Run("git failing for any reason but not-a-repository refuses", func(t *testing.T) {
		t.Parallel()
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git is not installed")
		}
		for name, gitfile := range map[string]string{
			"a gitfile pointing nowhere": "gitdir: /nonexistent/drydock-test\n",
			"a gitfile that is garbage":  "not a gitfile\n",
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				dir := plainTempDir(t)
				require.NoError(t, os.WriteFile(filepath.Join(dir, ".git"), []byte(gitfile), 0o600))
				path := filepath.Join(dir, "values.yaml")
				require.NoError(t, os.WriteFile(path, []byte("providers: {}\n"), 0o600))
				res := s.run(t, script, awsEnv("DRYDOCK_VALUES="+path), "bedrock")
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, "git could not tell whether")
				assert.Contains(t, res.output, "git said: fatal:")
				assert.NotContains(t, res.output, "providers", "the file's contents are never printed")
				assert.Empty(t, s.allCalls(t))
			})
		}
	})
	t.Run("without git it refuses before any tool runs", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		s.useMutableSystemBin(t)
		require.NoError(t, os.Remove(filepath.Join(s.sys, "git")))
		res := s.run(t, script, awsEnv("DRYDOCK_VALUES="+privateValues(t)), "bedrock")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "git not found; it is needed to check that charts/drydock holds only tracked files")
		assert.Empty(t, s.allCalls(t))
	})
	t.Run("a path in the repository is refused", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		inside := filepath.Join(s.root, "values.yaml")
		require.NoError(t, os.WriteFile(inside, []byte("providers: {}\n"), 0o600))
		res := s.run(t, script, awsEnv("DRYDOCK_VALUES="+inside), "bedrock")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "is inside the repository")
		assert.Empty(t, s.allCalls(t))
	})
	t.Run("accepts a file in a directory that is in no git work tree", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		private := privateValues(t)
		res := s.run(t, script, awsEnv("DRYDOCK_VALUES="+private), "bedrock")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{bedrockHelmArgv(s, private)}, s.helmCalls(t))
	})
	t.Run("the refusal names the missing path", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		absent := filepath.Join(plainTempDir(t), "nope.yaml")
		res := s.run(t, script, awsEnv("DRYDOCK_VALUES="+absent), "bedrock")
		assert.Equal(t, 1, res.exit)
		assert.Contains(t, res.output, absent)
	})
	t.Run("helm failing stops before any wait and leaks no value", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		env := s.withTmp(t, awsEnv("DRYDOCK_VALUES="+privateValues(t), "STUB_HELM_FAIL=1"))
		res := s.run(t, script, env, "bedrock")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "helm upgrade failed")
		assert.NotContains(t, strings.Join(s.calls(t), "\n"), "rollout status")
		assert.NotContains(t, res.output, " ready")
		s.assertNoCanary(t, res.output)
	})
	t.Run("mock and anthropic read DRYDOCK_VALUES as a second -f, and refuse a missing file", func(t *testing.T) {
		t.Parallel()
		for _, profile := range []string{"mock", "anthropic"} {
			t.Run(profile, func(t *testing.T) {
				t.Parallel()
				values := privateValues(t)
				s := newSandbox(t)
				res := s.run(t, script, []string{"DRYDOCK_VALUES=" + values, "ANTHROPIC_API_KEY=" + secretValue}, profile)
				require.Equal(t, 0, res.exit, res.output)
				want := helmArgv(s, profile) + " -f " + values
				if profile == "anthropic" {
					want += noDecisionModel
				}
				assert.Equal(t, []string{want}, s.helmCalls(t), "the profile file, then the deployment file")
				assert.NotContains(t, strings.Join(s.calls(t), "\n"), "bedrock-credentials", "no AWS Secret")

				absent := filepath.Join(plainTempDir(t), "absent.yaml")
				s = newSandbox(t)
				res = s.run(t, script, []string{"DRYDOCK_VALUES=" + absent, "ANTHROPIC_API_KEY=" + secretValue}, profile)
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, absent+" does not exist")
				assert.Empty(t, s.helmCalls(t), "nothing is installed")
			})
		}
	})
	t.Run("the other profiles do not read the AWS variables", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, awsEnv(), "mock")
		require.Equal(t, 0, res.exit, res.output)
		assert.NotContains(t, strings.Join(s.calls(t), "\n"), "bedrock-credentials")
	})
}

// --- the openrouter profile ----------------------------------------------------------------------------

// providerQuery is the one question profile.sh asks the cluster about OpenRouter, as the stub records it.
const providerQuery = `-n drydock-inference get agentgatewaymodel -o jsonpath={range .items[?(@.spec.provider=="Openrouter")]}{.metadata.name}{"\n"}{end}`

// secretQuery is the other one: the models that read the OpenRouter Secret, whatever their provider.
const secretQuery = `-n drydock-inference get agentgatewaymodel -o jsonpath={range .items[?(@.spec.policies.auth.secretRef.name=="openrouter-api-key")]}{.metadata.name}{"\n"}{end}` //nolint:gosec // a kubectl query naming a Secret, not a credential

// customQuery is the third: every model with provider Custom, which is a decision model whatever Secret it reads.
const customQuery = `-n drydock-inference get agentgatewaymodel -o jsonpath={range .items[?(@.spec.provider=="Custom")]}{.metadata.name}{"\n"}{end}`

// agentWait is the last command of every install.
const agentWait = "kubectl -n kagent wait --for=condition=Ready agent/sample --timeout=10m"

const openrouterReady = "profile openrouter ready; requests to its OpenRouter models are billed to the account whose key you stored"

// conditionCall is the recorded kubectl line that reads one condition of one AgentgatewayModel.
func conditionCall(model, condition string) string {
	return "-n drydock-inference get agentgatewaymodel " + model + " -o jsonpath={.status.parents[*].conditions[?(@.type=='" + condition + "')].status}"
}

// openrouterEnv is a run of the openrouter profile: the key, and the OpenRouter models (separated by
// spaces) the stub cluster reports.
func openrouterEnv(models string, extra ...string) []string {
	return append([]string{"OPENROUTER_API_KEY=" + secretValue, "STUB_OPENROUTER_MODELS=" + models}, extra...)
}

func indexOf(lines []string, want string) int {
	for i, line := range lines {
		if line == want {
			return i
		}
	}
	return -1
}

func indexContaining(lines []string, want string) int {
	for i, line := range lines {
		if strings.Contains(line, want) {
			return i
		}
	}
	return -1
}

func indexPrefix(lines []string, want string) int {
	for i, line := range lines {
		if strings.HasPrefix(line, want) {
			return i
		}
	}
	return -1
}

func TestProfileScriptOpenRouter(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	aliases := []string{"deepseek-v4-1-flash", "glm-5-3-flash"}

	t.Run("stores the key, installs the profile and awaits every model the cluster reports", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, openrouterEnv(strings.Join(aliases, " ")), "openrouter")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{helmArgv(s, "openrouter")}, s.helmCalls(t), "one -f, no --set: nothing to remove, no overlay")
		assert.NotContains(t, s.helmCalls(t)[0], "--set")

		all := s.allCalls(t)
		secretAt := indexContaining(all, "create secret generic openrouter-api-key")
		helmAt := indexPrefix(all, "helm ")
		queryAt := indexOf(all, "kubectl "+providerQuery)
		require.GreaterOrEqual(t, secretAt, 0, "the Secret is created")
		assert.Contains(t, all[secretAt], "--from-file=Authorization=/dev/stdin", "under the key Authorization")
		assert.Greater(t, helmAt, secretAt, "the Secret exists before Helm creates the models that reference it")
		assert.Greater(t, queryAt, helmAt, "the cluster is asked for the OpenRouter models after Helm applied them")
		assert.Equal(t, 1, strings.Count(strings.Join(all, "\n"), providerQuery), "asked once")
		assert.Equal(t, secretValue, s.stdin(t, "create"), "the key reaches kubectl through stdin")
		assert.NotContains(t, strings.Join(all, "\n"), "anthropic-api-key")
		assert.NotContains(t, strings.Join(all, "\n"), "bedrock-credentials")

		assert.Contains(t, s.calls(t), "-n drydock-inference rollout status deployment/mock-llm --timeout=300s", "the claude-* names are the mock's")
		waitDone := -1
		for _, model := range append(slices.Clone(modelNames), aliases...) {
			for _, cond := range []string{"Accepted", "ResolvedRefs"} {
				at := indexOf(all, "kubectl "+conditionCall(model, cond))
				assert.Greater(t, at, queryAt, "%s %s is awaited after the question", model, cond)
				waitDone = max(waitDone, at)
			}
		}
		assert.Equal(t, agentWait, all[len(all)-1], "the agent wait is last")
		assert.Less(t, waitDone, len(all)-1, "every model is ready before the agent wait")
		assert.Contains(t, res.output, openrouterReady)
		assert.NotContains(t, res.output, secretValue)
		for _, c := range all {
			assert.NotContains(t, c, secretValue, "the value is never in argv")
		}
	})

	t.Run("a model the cluster reports under a claude-* name is awaited once", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, openrouterEnv("claude-opus-5-5 "+aliases[0]), "openrouter")
		require.Equal(t, 0, res.exit, res.output)
		joined := strings.Join(s.calls(t), "\n")
		assert.Equal(t, 1, strings.Count(joined, conditionCall("claude-opus-5-5", "Accepted")))
		assert.Equal(t, 1, strings.Count(joined, conditionCall(aliases[0], "Accepted")))
	})

	t.Run("no OpenRouter model after the upgrade is an error before the agent wait", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, openrouterEnv(""), "openrouter")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "the openrouter profile installed no OpenRouter model")
		assert.NotEmpty(t, s.helmCalls(t), "the install ran: the profile file or the overlay is what left no model")
		joined := strings.Join(s.calls(t), "\n")
		assert.NotContains(t, joined, "wait --for=condition=Ready", "stops before the agent wait")
		assert.NotContains(t, joined, "rollout status")
		assert.NotContains(t, res.output, " ready")
		assert.NotContains(t, res.output, secretValue)
	})

	t.Run("a failed question after the upgrade is an error before the agent wait", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, openrouterEnv(aliases[0], "STUB_MODELS_FAIL=1"), "openrouter")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "could not list the AgentgatewayModels")
		assert.NotContains(t, strings.Join(s.calls(t), "\n"), "wait --for=condition=Ready")
		assert.NotContains(t, res.output, " ready")
	})

	t.Run("a failed install stops before the question", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, openrouterEnv(aliases[0], "STUB_HELM_FAIL=1"), "openrouter")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "helm upgrade failed")
		assert.NotContains(t, strings.Join(s.calls(t), "\n"), providerQuery)
	})

	t.Run("an agent that never becomes ready fails the run, with no ready line", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, openrouterEnv(aliases[0], "STUB_WAIT_FAIL=1"), "openrouter")
		assert.Equal(t, 1, res.exit, res.output)
		assert.NotContains(t, res.output, openrouterReady)
	})

	t.Run("the other profiles' keys are not read and their Secrets are not made", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		env := openrouterEnv(aliases[0], "ANTHROPIC_API_KEY="+secretValue)
		res := s.run(t, script, append(env, awsEnv()...), "openrouter")
		require.Equal(t, 0, res.exit, res.output)
		joined := strings.Join(s.calls(t), "\n")
		assert.NotContains(t, joined, "anthropic-api-key")
		assert.NotContains(t, joined, "bedrock-credentials")
		assert.Equal(t, 1, strings.Count(joined, "create secret generic"), "only the OpenRouter Secret")
	})
}

// TestProfileScriptOpenRouterOverlay: the private values file is optional for openrouter, explicit only,
// and checked like bedrock's.
func TestProfileScriptOpenRouterOverlay(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	const models = "deepseek-v4-1-flash"

	t.Run("DRYDOCK_VALUES is a second -f, by its physical path", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		private := privateValues(t)
		link := filepath.Join(plainTempDir(t), "link")
		require.NoError(t, os.Symlink(filepath.Dir(private), link))
		res := s.run(t, script, openrouterEnv(models, "DRYDOCK_VALUES="+filepath.Join(link, "values.yaml")), "openrouter")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{helmArgv(s, "openrouter") + " -f " + private}, s.helmCalls(t), "the profile first, the resolved overlay second")
		assert.Contains(t, res.output, openrouterReady)
	})

	t.Run("no DRYDOCK_VALUES reads nothing, whatever sits at the default path", func(t *testing.T) {
		t.Parallel()
		for _, values := range []string{"unset", "empty"} {
			t.Run(values, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				for _, dir := range []string{s.home, s.stubDir} {
					path := filepath.Join(dir, ".config", "drydock", "values.yaml")
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
					require.NoError(t, os.WriteFile(path, []byte("providers: {}\n"), 0o600))
				}
				env := openrouterEnv(models, "XDG_CONFIG_HOME="+filepath.Join(s.home, ".config"))
				if values == "empty" {
					env = append(env, "DRYDOCK_VALUES=")
				}
				res := s.run(t, script, env, "openrouter")
				require.Equal(t, 0, res.exit, res.output)
				assert.Equal(t, []string{helmArgv(s, "openrouter")}, s.helmCalls(t), "one -f: a bedrock file is never merged into this profile")
			})
		}
	})

	refusals := []struct {
		name     string
		values   func(t *testing.T, s *sandbox) string
		wantExit int
		wantOut  string
	}{
		{"a missing file", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			return filepath.Join(plainTempDir(t), "absent.yaml")
		}, 1, "absent.yaml does not exist"},
		{"a relative path", func(*testing.T, *sandbox) string { return "values.yaml" }, 2, "must be an absolute path"},
		{"a file inside the repository that git does not track", func(t *testing.T, s *sandbox) string {
			t.Helper()
			path := filepath.Join(s.root, "values.yaml")
			require.NoError(t, os.WriteFile(path, []byte("providers: {}\n"), 0o600))
			return path
		}, 1, "git does not track it"},
		{"a symlink outside that points into the repository", func(t *testing.T, s *sandbox) string {
			t.Helper()
			inside := filepath.Join(s.root, "values.yaml")
			require.NoError(t, os.WriteFile(inside, []byte("providers: {}\n"), 0o600))
			link := filepath.Join(plainTempDir(t), "values.yaml")
			require.NoError(t, os.Symlink(inside, link))
			return link
		}, 1, "is a symbolic link"},
		{"a symlink that points outside", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			link := filepath.Join(plainTempDir(t), "values.yaml")
			require.NoError(t, os.Symlink(privateValues(t), link))
			return link
		}, 1, "is a symbolic link"},
		{"a file others can write", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			path := privateValues(t)
			require.NoError(t, os.Chmod(path, 0o666)) //nolint:gosec // made unsafe on purpose
			return path
		}, 1, "is writable by its group or by others"},
		{"a file inside another git work tree that git does not track", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			gitBin, err := exec.LookPath("git")
			if err != nil {
				t.Skip("git is not installed")
			}
			dir := plainTempDir(t)
			out, initErr := exec.CommandContext(t.Context(), gitBin, "-C", dir, "init", "-q").CombinedOutput() //nolint:gosec // fixed tool, fixture directory
			require.NoError(t, initErr, string(out))
			path := filepath.Join(dir, "sub", "values.yaml")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
			require.NoError(t, os.WriteFile(path, []byte("providers: {}\n"), 0o600))
			return path
		}, 1, "git does not track it"},
	}
	for _, tt := range refusals {
		t.Run("refuses "+tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			res := s.run(t, script, openrouterEnv(models, "DRYDOCK_VALUES="+tt.values(t, s)), "openrouter")
			assert.Equal(t, tt.wantExit, res.exit, res.output)
			assert.Contains(t, res.output, tt.wantOut)
			assert.Contains(t, res.output, "docs/openrouter.md", "the message points to this profile's document")
			assert.NotContains(t, res.output, "docs/bedrock.md")
			assert.Empty(t, s.allCalls(t), "no kubectl or helm call before the checks pass")
			assert.NotContains(t, res.output, secretValue)
			assert.NotContains(t, res.output, " ready")
		})
	}
}

// TestProfileScriptBedrockMessagesCiteTheirOwnDocument: the checks bedrock and openrouter share name the
// document of the profile that failed.
func TestProfileScriptBedrockMessagesCiteTheirOwnDocument(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		values  func(t *testing.T, s *sandbox) string
		wantOut string
	}{
		{"a missing file", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			return filepath.Join(plainTempDir(t), "absent.yaml")
		}, "absent.yaml does not exist"},
		{"a relative path", func(*testing.T, *sandbox) string { return "values.yaml" }, "must be an absolute path"},
		{"a file inside the repository", func(t *testing.T, s *sandbox) string {
			t.Helper()
			path := filepath.Join(s.root, "values.yaml")
			require.NoError(t, os.WriteFile(path, []byte("providers: {}\n"), 0o600))
			return path
		}, "is inside the repository"},
		{"a file others can write", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			path := privateValues(t)
			require.NoError(t, os.Chmod(path, 0o666)) //nolint:gosec // made unsafe on purpose
			return path
		}, "is writable by its group or by others"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			res := s.run(t, "hack/profile.sh", awsEnv("DRYDOCK_VALUES="+tt.values(t, s)), "bedrock")
			assert.NotEqual(t, 0, res.exit, res.output)
			assert.Contains(t, res.output, tt.wantOut)
			assert.Contains(t, res.output, "docs/bedrock.md")
			assert.NotContains(t, res.output, "docs/openrouter.md")
			assert.Empty(t, s.allCalls(t))
		})
	}
}

// TestProfileScriptPrivateValuesWithoutGit: with no git on the PATH only the check that the private values
// file is outside every git work tree is skipped. The file must still be yours, not a link and not writable
// by its group or by others. The order matters. Bedrock's file is judged before the chart-files check, so a
// bad file is refused, and a file that passes is let through with a warning and the run then stops at the
// chart-files check, which needs git too: that later message is how the test sees the file was accepted.
// Every other selection's file is judged right after the selection is known, also before the chart-files
// check: the integrity checks refuse a bad file, and a good one cannot be placed without git, which says so.
// A file another user owns is refused the same way; it is
// root's hosts file, which needs no root to reach the owner check, and the rows skip where no such file
// exists (the tests run as root).
func TestProfileScriptPrivateValuesWithoutGit(t *testing.T) {
	t.Parallel()
	const (
		script     = "hack/profile.sh"
		models     = "deepseek-v4-1-flash"
		ownership  = "it must be yours, not a link, not writable by others"
		chartCheck = "git not found; it is needed to check that charts/drydock holds only tracked files"
		warning    = "warning: git not found, so only the check that the private values file is outside every git work tree was skipped (the repository and ownership checks ran)"
	)
	tests := []struct {
		name    string
		profile string
		withGit bool
		values  func(t *testing.T) string
		problem string // what the refusal says; empty when the file is accepted or, for openrouter with no git, not reached
	}{
		{"bedrock: a file its group can write", "bedrock", false, func(t *testing.T) string {
			t.Helper()
			path := privateValues(t)
			require.NoError(t, os.Chmod(path, 0o660)) //nolint:gosec // made unsafe on purpose
			return path
		}, "is writable by its group or by others"},
		{"bedrock: a file others can write", "bedrock", false, func(t *testing.T) string {
			t.Helper()
			path := privateValues(t)
			require.NoError(t, os.Chmod(path, 0o606)) //nolint:gosec // made unsafe on purpose
			return path
		}, "is writable by its group or by others"},
		{"bedrock: a symlink to a file that is fine", "bedrock", false, func(t *testing.T) string {
			t.Helper()
			link := filepath.Join(plainTempDir(t), "values.yaml")
			require.NoError(t, os.Symlink(privateValues(t), link))
			return link
		}, "is a symbolic link"},
		{"openrouter: a file its group can write is refused before git is needed", "openrouter", false, func(t *testing.T) string {
			t.Helper()
			path := privateValues(t)
			require.NoError(t, os.Chmod(path, 0o660)) //nolint:gosec // made unsafe on purpose
			return path
		}, "is writable by its group or by others"},
		{"bedrock: a file another user owns", "bedrock", false, foreignFile, "is not owned by you"},
		{"bedrock with git: a file another user owns", "bedrock", true, foreignFile, "is not owned by you"},
		{"openrouter with git: a file another user owns", "openrouter", true, foreignFile, "is not owned by you"},
		{"bedrock: a file that is yours, private and outside the repository", "bedrock", false, privateValues, ""},
		{"openrouter: a file that is yours cannot be placed without git", "openrouter", false, privateValues, ""},
		{"bedrock with git: the same file passes with no warning", "bedrock", true, privateValues, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			if !tt.withGit {
				s.useMutableSystemBin(t)
				require.NoError(t, os.Remove(filepath.Join(s.sys, "git")))
			}
			values := tt.values(t)
			env, doc := awsEnv("DRYDOCK_VALUES="+values), "docs/bedrock.md"
			if tt.profile == "openrouter" {
				env, doc = openrouterEnv(models, "DRYDOCK_VALUES="+values), "docs/openrouter.md"
			}
			res := s.run(t, script, env, tt.profile)
			// Bedrock's file is judged before check_chart_files, OpenRouter's after it and after the key
			// check. With no git, check_chart_files dies before any kubectl or helm call, so the
			// empty-calls assertions cannot fail in that mode. What proves the outcome is the message: a
			// bedrock refusal, or the chart-files message alone (openrouter, whatever the file), or the
			// warning with the chart-files message (a bedrock file that passes).
			switch {
			case tt.profile == "openrouter" && !tt.withGit && tt.problem == "":
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, "git not found; it is needed to check that a deployment file inside a git work tree is tracked", "the file passed its own checks; without git it cannot be placed")
				assert.NotContains(t, res.output, chartCheck, "the file is judged before the chart-files check")
				assert.NotContains(t, res.output, warning, "a file that cannot be placed is not accepted with a warning")
				assert.NotContains(t, res.output, ownership)
				assert.Empty(t, s.allCalls(t), "no kubectl or helm call")
			case tt.problem != "":
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, "private values file "+values+" "+tt.problem)
				assert.Contains(t, res.output, ownership)
				assert.Contains(t, res.output, doc)
				assert.NotContains(t, res.output, warning, "a refused file is not reported as accepted with a warning")
				assert.NotContains(t, res.output, chartCheck, "refused before the run reaches the chart-files check")
				assert.Empty(t, s.allCalls(t), "no kubectl or helm call (it can fail only with git: with no git the chart-files check stops the run first)")
			case tt.withGit:
				assert.Equal(t, 0, res.exit, res.output)
				assert.NotContains(t, res.output, "git not found")
			default:
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, warning)
				assert.Contains(t, res.output, chartCheck, "the private file passed; the chart-files check is what stopped the run")
				assert.NotContains(t, res.output, ownership)
				assert.Empty(t, s.allCalls(t), "no kubectl or helm call (it cannot fail with no git: the chart-files check stops the run first)")
			}
			assert.NotContains(t, res.output, "providers", "the file's contents are never printed")
			assert.NotContains(t, res.output, firstContentLine(t, values), "the file's contents are never printed")
		})
	}
}

// TestProfileScriptRemovesOpenRouterModels: every selection without openrouter nulls the OpenRouter
// models a former run left in the release, because --reset-then-reuse-values would keep them and they
// bill a live key. The names come from the cluster, so each is checked before it reaches Helm's argv.
// The null removes only a key the reused release values hold, so the cluster is asked again after Helm
// and a model that is still there fails the run.
func TestProfileScriptRemovesOpenRouterModels(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	// Each profile with its own environment, and the arguments Helm gets before the removals.
	profiles := []struct {
		name  string
		setup func(t *testing.T, s *sandbox) (env []string, base string)
	}{
		{"mock", func(_ *testing.T, s *sandbox) ([]string, string) { return nil, helmArgv(s, "mock") }},
		{"anthropic", func(_ *testing.T, s *sandbox) ([]string, string) {
			return []string{"ANTHROPIC_API_KEY=" + secretValue}, helmArgv(s, "anthropic") + noDecisionModel
		}},
		{"bedrock", func(t *testing.T, s *sandbox) ([]string, string) {
			t.Helper()
			private := privateValues(t)
			return awsEnv("DRYDOCK_VALUES=" + private), bedrockHelmArgv(s, private)
		}},
	}
	longName := strings.Repeat("a", 63)
	for _, p := range profiles {
		t.Run(p.name+": each OpenRouter model is nulled, in the order the cluster gave them", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			env, base := p.setup(t, s)
			res := s.run(t, script, append(env, "STUB_OPENROUTER_MODELS=deepseek-v4-1-flash glm-5-3-flash "+longName), p.name)
			require.Equal(t, 0, res.exit, res.output)
			assert.Equal(t, []string{base + " --set models.deepseek-v4-1-flash=null --set models.glm-5-3-flash=null --set models." + longName + "=null"}, s.helmCalls(t))
			assert.Contains(t, res.output, "removing the OpenRouter and decision models an earlier profile left installed: deepseek-v4-1-flash glm-5-3-flash "+longName)
			assert.Equal(t, 1, strings.Count(res.output, "removing the OpenRouter and decision models"), "one log line")

			all := s.allCalls(t)
			queryAt := indexOf(all, "kubectl "+providerQuery)
			applyAt := indexOf(all, "kubectl apply --server-side -f -")
			helmAt := indexPrefix(all, "helm ")
			require.GreaterOrEqual(t, queryAt, 0)
			assert.Less(t, queryAt, applyAt, "asked before the cluster is changed")
			assert.Less(t, applyAt, helmAt)
			assert.Equal(t, 2, strings.Count(strings.Join(all, "\n"), providerQuery), "asked before Helm, and again after it")
			assert.Greater(t, slices.Index(all[helmAt+1:], "kubectl "+providerQuery), -1, "the second question comes after Helm")
			assert.Contains(t, res.output, "profile "+p.name+" ready")
		})
		t.Run(p.name+": the claude-* names are skipped, and with nothing else Helm gets no --set", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			env, base := p.setup(t, s)
			res := s.run(t, script, append(env, "STUB_OPENROUTER_MODELS=claude-opus-5-5 glm-5-3-flash claude-haiku-5-5 claude-sonnet-5-5"), p.name)
			require.Equal(t, 0, res.exit, res.output)
			assert.Equal(t, []string{base + " --set models.glm-5-3-flash=null"}, s.helmCalls(t))
			assert.NotContains(t, res.output, "claude-opus-5-5")

			s = newSandbox(t)
			env, base = p.setup(t, s)
			res = s.run(t, script, append(env, "STUB_OPENROUTER_MODELS=claude-opus-5-5 claude-sonnet-5-5 claude-haiku-5-5"), p.name)
			require.Equal(t, 0, res.exit, res.output)
			assert.Equal(t, []string{base}, s.helmCalls(t), "byte for byte what it is with no OpenRouter model")
			assert.NotContains(t, res.output, "removing the OpenRouter and decision models")
		})
		t.Run(p.name+": no OpenRouter model leaves the arguments as they were", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			env, base := p.setup(t, s)
			res := s.run(t, script, env, p.name)
			require.Equal(t, 0, res.exit, res.output)
			assert.Equal(t, []string{base}, s.helmCalls(t))
			assert.NotContains(t, res.output, "removing the OpenRouter and decision models")
		})
		t.Run(p.name+": a name that is not a model key stops everything before any change", func(t *testing.T) {
			for _, bad := range []string{"Bad_Name", "a,b=c", strings.Repeat("a", 64), "a.b", "-x", "x-", "good-one Bad_Name", "a[0]"} {
				t.Run(bad, func(t *testing.T) {
					t.Parallel()
					s := newSandbox(t)
					env, _ := p.setup(t, s)
					res := s.run(t, script, append(env, "STUB_OPENROUTER_MODELS="+bad), p.name)
					assert.Equal(t, 1, res.exit, res.output)
					assert.Contains(t, res.output, "not a model key")
					assert.Empty(t, s.helmCalls(t), "helm must not be called")
					for _, c := range s.calls(t) {
						assert.True(t, strings.HasPrefix(c, "get crd ") || c == providerQuery || c == secretQuery || c == customQuery, "nothing but the preflight and the questions reached the cluster, got %q", c)
					}
					assert.NotContains(t, res.output, " ready")
				})
			}
		})
		t.Run(p.name+": an OpenRouter model still installed after the upgrade fails the run", func(t *testing.T) {
			// A model a failed openrouter upgrade left, or one applied out of band, is in no reused value, so
			// the null does nothing: it is there before the upgrade (or only after) and after it.
			for _, tc := range []struct {
				name, before, after string
				wantNames           []string
			}{
				{"the model that was nulled", "glm-5-3-flash", "glm-5-3-flash", []string{"glm-5-3-flash"}},
				{"one the first question did not see", "", "deepseek-v4-1-flash", []string{"deepseek-v4-1-flash"}},
				{"two, one of them a claude-* name", "glm-5-3-flash", "glm-5-3-flash claude-opus-5-5", []string{"glm-5-3-flash", "claude-opus-5-5"}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					s := newSandbox(t)
					env, _ := p.setup(t, s)
					res := s.run(t, script, append(env, "STUB_OPENROUTER_MODELS="+tc.before, "STUB_OPENROUTER_MODELS_AFTER="+tc.after), p.name)
					assert.Equal(t, 1, res.exit, res.output)
					assert.Contains(t, res.output, "are still installed after the upgrade")
					for _, name := range tc.wantNames {
						assert.Contains(t, res.output, name)
					}
					assert.Contains(t, res.output, "kubectl -n drydock-inference delete agentgatewaymodel "+strings.Join(tc.wantNames, " "))
					assert.Contains(t, res.output, "the Secret openrouter-api-key also still exists: kubectl -n drydock-inference delete secret openrouter-api-key")
					assert.NotEmpty(t, s.helmCalls(t), "the upgrade ran; the check is what fails")
					assert.NotContains(t, res.output, " ready", "no ready line")
					joined := strings.Join(s.calls(t), "\n")
					assert.NotContains(t, joined, "wait --for=condition=Ready", "stops before the waits")
					assert.NotContains(t, joined, "rollout status")
				})
			}
		})
		t.Run(p.name+": a failed question after the upgrade fails the run", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			env, _ := p.setup(t, s)
			res := s.run(t, script, append(env, "STUB_OPENROUTER_MODELS=glm-5-3-flash", "STUB_MODELS_FAIL_AFTER=1"), p.name)
			assert.Equal(t, 1, res.exit, res.output)
			assert.Contains(t, res.output, "could not list the AgentgatewayModels in drydock-inference to check that the OpenRouter models are gone")
			assert.NotEmpty(t, s.helmCalls(t), "the first question and the upgrade ran")
			assert.NotContains(t, res.output, " ready")
			assert.NotContains(t, strings.Join(s.calls(t), "\n"), "wait --for=condition=Ready")
		})
		t.Run(p.name+": a second question that finds nothing leaves the run unchanged", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			env, _ := p.setup(t, s)
			res := s.run(t, script, append(env, "STUB_OPENROUTER_MODELS=glm-5-3-flash", "STUB_OPENROUTER_MODELS_AFTER="), p.name)
			require.Equal(t, 0, res.exit, res.output)
			assert.Contains(t, res.output, "profile "+p.name+" ready")
			assert.Equal(t, agentWait, s.allCalls(t)[len(s.allCalls(t))-1], "the agent wait is last")
		})
		t.Run(p.name+": a failed question stops everything before any change", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			env, _ := p.setup(t, s)
			res := s.run(t, script, append(env, "STUB_OPENROUTER_MODELS=glm-5-3-flash", "STUB_MODELS_FAIL=1"), p.name)
			assert.Equal(t, 1, res.exit, res.output)
			assert.Contains(t, res.output, "could not list the AgentgatewayModels")
			assert.Empty(t, s.helmCalls(t))
			assert.NotContains(t, strings.Join(s.calls(t), "\n"), "apply --server-side")
			assert.NotContains(t, strings.Join(s.calls(t), "\n"), "create secret", "no Secret is written for a run that cannot start")
		})
	}
}

// TestPutSecretStoresTheOpenRouterKey: put-secret.sh is generic; the OpenRouter key goes through it like
// the Anthropic one, on stdin.
func TestPutSecretStoresTheOpenRouterKey(t *testing.T) {
	t.Parallel()
	s := newSandbox(t)
	res := s.run(t, "profiles/secrets/k8s/put-secret.sh", []string{"OPENROUTER_API_KEY=" + secretValue},
		"drydock-inference", "openrouter-api-key", "Authorization", "OPENROUTER_API_KEY")
	require.Equal(t, 0, res.exit, res.output)
	assert.Equal(t, secretValue, s.stdin(t, "create"))
	assert.Contains(t, strings.Join(s.calls(t), "\n"), "-n drydock-inference create secret generic openrouter-api-key --from-file=Authorization=/dev/stdin")
	assert.NotContains(t, res.output, secretValue)
	for _, c := range s.allCalls(t) {
		assert.NotContains(t, c, secretValue)
	}
}

// trackProfile writes the sandbox's charts/drydock/profiles/NAME.yaml and stages it, so the script's check
// that charts/drydock holds only tracked files passes. A sandbox otherwise has no chart.
func (s *sandbox) trackProfile(t *testing.T, name, content string) {
	t.Helper()
	path := filepath.Join(s.root, "charts", "drydock", "profiles", name+".yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600)) //nolint:gosec // a file in the sandbox's own temp directory
	gitBin, err := exec.LookPath("git")
	require.NoError(t, err, "the script needs git too")
	out, err := exec.CommandContext(t.Context(), gitBin, "-C", s.root, "add", "--", path).CombinedOutput() //nolint:gosec // fixed tool, sandbox directory
	require.NoError(t, err, string(out))
}

// realProfile stages the repository's own profile file in the sandbox, as it stands.
func (s *sandbox) realProfile(t *testing.T, name string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "charts", "drydock", "profiles", name+".yaml")) //nolint:gosec // repo file
	require.NoError(t, err)
	s.trackProfile(t, name, string(data))
}

// TestProfileScriptDecisionModel: the decision model jev-1-14 is provider Custom, so the questions that
// find OpenRouter models also ask for the Secret. A profile that declares the model itself repoints it; one
// that does not removes it.
func TestProfileScriptDecisionModel(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	const jev = "jev-1-14"
	profiles := []struct {
		name  string
		setup func(t *testing.T, s *sandbox) (env []string, base string)
	}{
		{"mock", func(_ *testing.T, s *sandbox) ([]string, string) { return nil, helmArgv(s, "mock") }},
		{"anthropic", func(_ *testing.T, s *sandbox) ([]string, string) {
			return []string{"ANTHROPIC_API_KEY=" + secretValue}, helmArgv(s, "anthropic") + noDecisionModel
		}},
		{"bedrock", func(t *testing.T, s *sandbox) ([]string, string) {
			t.Helper()
			private := privateValues(t)
			return awsEnv("DRYDOCK_VALUES=" + private), bedrockHelmArgv(s, private)
		}},
	}

	t.Run("the cluster is asked three questions before Helm and again after, by provider, by Secret and for Custom", func(t *testing.T) {
		t.Parallel()
		for _, p := range profiles {
			s := newSandbox(t)
			s.realProfile(t, p.name)
			env, _ := p.setup(t, s)
			res := s.run(t, script, append(env, "STUB_OPENROUTER_MODELS=glm-5-3-flash", "STUB_SECRET_MODELS=glm-5-3-flash"), p.name)
			require.Equal(t, 0, res.exit, p.name+": "+res.output)
			all := s.allCalls(t)
			joined := strings.Join(all, "\n")
			assert.Equal(t, 2, strings.Count(joined, providerQuery), p.name)
			assert.Equal(t, 2, strings.Count(joined, secretQuery), p.name)
			assert.Equal(t, 2, strings.Count(joined, customQuery), p.name)
			assert.Contains(t, secretQuery, `"openrouter-api-key"`, "the Secret the openrouter profile stores")
			helmAt := indexPrefix(all, "helm ")
			for _, q := range []string{providerQuery, secretQuery, customQuery} {
				assert.Less(t, indexOf(all, "kubectl "+q), helmAt, p.name+": asked before Helm")
				assert.Greater(t, slices.Index(all[helmAt+1:], "kubectl "+q), -1, p.name+": and again after it")
			}
		}
	})

	// undeclaring is a profile file that says nothing about the model.
	const undeclaring = "models:\n  claude-opus-5-5:\n    provider: mock\n"

	t.Run("a decision model only the Secret finds is removed by a profile that does not declare it", func(t *testing.T) {
		t.Parallel()
		for _, p := range profiles {
			t.Run(p.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				s.trackProfile(t, p.name, undeclaring)
				env, base := p.setup(t, s)
				res := s.run(t, script, append(env, "STUB_OPENROUTER_MODELS=", "STUB_SECRET_MODELS="+jev), p.name)
				require.Equal(t, 0, res.exit, res.output)
				assert.Equal(t, []string{base + " --set models." + jev + "=null"}, s.helmCalls(t))
				assert.Contains(t, res.output, "removing the OpenRouter and decision models an earlier profile left installed: "+jev)
			})
		}
	})

	t.Run("a model both questions find is removed once, in the order found", func(t *testing.T) {
		t.Parallel()
		for _, p := range profiles {
			t.Run(p.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				s.trackProfile(t, p.name, undeclaring)
				env, base := p.setup(t, s)
				res := s.run(t, script, append(env,
					"STUB_OPENROUTER_MODELS=deepseek-v4-1-flash glm-5-3-flash",
					"STUB_SECRET_MODELS=glm-5-3-flash "+jev+" deepseek-v4-1-flash"), p.name)
				require.Equal(t, 0, res.exit, res.output)
				assert.Equal(t, []string{base + " --set models.deepseek-v4-1-flash=null --set models.glm-5-3-flash=null --set models." + jev + "=null"}, s.helmCalls(t))
			})
		}
	})

	t.Run("the mock profile repoints the decision model and does not null it", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		s.realProfile(t, "mock")
		res := s.run(t, script, []string{
			"STUB_OPENROUTER_MODELS=deepseek-v4-1-flash", "STUB_SECRET_MODELS=deepseek-v4-1-flash " + jev,
		}, "mock")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{helmArgv(s, "mock") + " --set models.deepseek-v4-1-flash=null"}, s.helmCalls(t),
			"a --set would override the mock profile's own jev-1-14")
		assert.NotContains(t, res.output, "removing the OpenRouter and decision models an earlier profile left installed: deepseek-v4-1-flash "+jev)
		assert.Contains(t, res.output, "profile mock ready")
	})

	// A decision model is served exactly when the selection includes mock or openrouter. The mock file declares
	// it, so the file and not --set decides; the anthropic and bedrock files say nothing of it, so the script
	// removes it with the two nulls, whether the cluster holds it as a mock-backed Custom model (found by the
	// Custom question) or an OpenRouter-backed one (found by the Secret and by the provider).
	t.Run("the mock file declares it, so the file and not --set decides", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		s.realProfile(t, "mock")
		res := s.run(t, script, []string{"STUB_SECRET_MODELS=" + jev, "STUB_CUSTOM_MODELS=" + jev}, "mock")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{helmArgv(s, "mock")}, s.helmCalls(t), "a --set would override the file's own entry")
		assert.NotContains(t, res.output, "removing the OpenRouter and decision models")
	})

	t.Run("anthropic and bedrock alone remove the decision model, with the two nulls", func(t *testing.T) {
		t.Parallel()
		for _, p := range profiles[1:] {
			for _, held := range []struct{ name, env string }{
				{"mock-backed (Custom)", "STUB_CUSTOM_MODELS=" + jev},
				{"OpenRouter-backed (Secret)", "STUB_SECRET_MODELS=" + jev},
				{"OpenRouter-backed (provider, Secret and Custom)", "STUB_OPENROUTER_MODELS=" + jev},
			} {
				t.Run(p.name+" "+held.name, func(t *testing.T) {
					t.Parallel()
					s := newSandbox(t)
					s.realProfile(t, p.name)
					env, base := p.setup(t, s)
					extra := []string{held.env}
					if held.env == "STUB_OPENROUTER_MODELS="+jev {
						extra = append(extra, "STUB_SECRET_MODELS="+jev, "STUB_CUSTOM_MODELS="+jev)
					}
					res := s.run(t, script, append(env, extra...), p.name)
					require.Equal(t, 0, res.exit, res.output)
					assert.Equal(t, []string{base + " --set models." + jev + "=null"}, s.helmCalls(t))
					assert.Contains(t, base, noDecisionModel, "orchestration.decisionModel is nulled with the model")
					assert.Contains(t, res.output, "removing the OpenRouter and decision models an earlier profile left installed: "+jev)
				})
			}
		}
	})

	t.Run("anthropic and bedrock alone null the decision model even when the cluster holds none", func(t *testing.T) {
		t.Parallel()
		for _, p := range profiles[1:] {
			s := newSandbox(t)
			s.realProfile(t, p.name)
			env, base := p.setup(t, s)
			res := s.run(t, script, env, p.name)
			require.Equal(t, 0, res.exit, p.name+": "+res.output)
			assert.Equal(t, []string{base}, s.helmCalls(t), p.name)
			assert.Contains(t, base, noDecisionModel, p.name+": the release values may still name it")
			assert.NotContains(t, res.output, "removing the OpenRouter and decision models", p.name)
		}
	})

	t.Run("the claude backends' files declare neither the decision model nor orchestration", func(t *testing.T) {
		t.Parallel()
		for _, name := range []string{"anthropic", "bedrock"} {
			data, err := os.ReadFile(filepath.Join(repoRoot(t), "charts", "drydock", "profiles", name+".yaml")) //nolint:gosec // repo file
			require.NoError(t, err)
			assert.NotContains(t, string(data), jev, name+": a later file's null would remove the OpenRouter decision model from a combination")
			assert.NotContains(t, string(data), "decisionModel", name)
		}
		for _, name := range []string{"mock", "openrouter"} {
			data, err := os.ReadFile(filepath.Join(repoRoot(t), "charts", "drydock", "profiles", name+".yaml")) //nolint:gosec // repo file
			require.NoError(t, err)
			assert.Contains(t, string(data), "  "+jev+":\n", name)
			assert.Contains(t, string(data), "decisionModel: "+jev, name)
		}
	})

	t.Run("only a key under the top-level models block counts as declared", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name     string
			profile  string
			wantNull bool
		}{
			{"a models key", "models:\n  jev-1-14:\n    provider: mock\n    api: decisions\n", false},
			{"a models key set to null", "models:\n  jev-1-14: null\n", false},
			{"a models key after other keys", "models:\n  claude-opus-5-5:\n    provider: mock\n  jev-1-14:\n    provider: mock\n", false},
			{"a model with a longer name", "models:\n  jev-1-14-extra:\n    provider: mock\n", true},
			{"a model with a shorter name", "models:\n  jev-1:\n    provider: mock\n", true},
			{"a model name that ends the same", "models:\n  big-jev-1-14:\n    provider: mock\n", true},
			{"a key under providers", "providers:\n  openrouter:\n    modelIds:\n      jev-1-14: typesafe/jev-1.14\n", true},
			{"a key under providers at the models indent", "providers:\n  jev-1-14:\n    type: mock\n", true},
			{"a nested key named like the model", "models:\n  other:\n    provider: mock\n    jev-1-14: x\n", true},
			{"a comment", "# models:\n#   jev-1-14:\nmodels: {}\n", true},
			{"a key after the models block", "models:\n  other:\n    provider: mock\nagents:\n  jev-1-14:\n    x: y\n", true},
			{"no models block", "agents: {}\n", true},
			{"an empty file", "", true},
			{"a models key in a file with CRLF line ends", "models:\r\n  jev-1-14:\r\n    provider: mock\r\n", false},
			{"a null models key in a file with CRLF line ends", "models:\r\n  jev-1-14: null\r\n", false},
			{"a models line with a comment", "models: # the models\n  jev-1-14:\n    provider: mock\n", false},
			{"a models line with spaces after the colon", "models:   \n  jev-1-14:\n    provider: mock\n", false},
			{"a models line with spaces and a comment in a CRLF file", "models:  # x\r\n  jev-1-14:\r\n    provider: mock\r\n", false},
			{"an empty flow mapping holds no key", "models: {}   # none\nagents: {}\n", true},
			{"models: with no space before a comment is another key", "models:#x\n  jev-1-14:\n    provider: mock\n", true},
			{"a quoted key outside the models block", "agents:\n  \"jev-1-14\": x\nmodels:\n  other:\n    provider: mock\n", true},
			{"a quoted key nested under a model", "models:\n  other:\n    \"jev-1-14\": x\n", true},
			{"a bare key before a comment and the key", "models:\n  other:\n  # jev-1-14: x\n  jev-1-14:\n    provider: mock\n", false},
			{"a key with spaces before its colon", "models:\n  jev-1-14 : null\n", false},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				s.trackProfile(t, "mock", tt.profile)
				res := s.run(t, script, []string{"STUB_SECRET_MODELS=" + jev}, "mock")
				require.Equal(t, 0, res.exit, res.output)
				want := helmArgv(s, "mock")
				if tt.wantNull {
					want += " --set models." + jev + "=null"
				}
				assert.Equal(t, []string{want}, s.helmCalls(t))
			})
		}
		t.Run("a missing file declares nothing", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			res := s.run(t, script, []string{"STUB_SECRET_MODELS=" + jev}, "mock")
			require.Equal(t, 0, res.exit, res.output)
			assert.Equal(t, []string{helmArgv(s, "mock") + " --set models." + jev + "=null"}, s.helmCalls(t))
		})
	})

	t.Run("a decision model still installed after the upgrade fails every profile but openrouter", func(t *testing.T) {
		t.Parallel()
		for _, p := range profiles {
			t.Run(p.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				s.realProfile(t, p.name)
				env, _ := p.setup(t, s)
				res := s.run(t, script, append(env, "STUB_SECRET_MODELS_AFTER="+jev), p.name)
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, "are still installed after the upgrade")
				assert.Contains(t, res.output, "kubectl -n drydock-inference delete agentgatewaymodel "+jev)
				assert.Contains(t, res.output, "delete secret openrouter-api-key")
				assert.NotContains(t, res.output, " ready")
				assert.NotContains(t, strings.Join(s.calls(t), "\n"), "wait --for=condition=Ready")
			})
		}
	})

	t.Run("a failed Secret question after the upgrade fails the run", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		s.realProfile(t, "anthropic")
		res := s.run(t, script, []string{"ANTHROPIC_API_KEY=" + secretValue, "STUB_SECRET_MODELS=" + jev, "STUB_MODELS_FAIL_AFTER=1"}, "anthropic")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "to check that the OpenRouter models are gone")
		assert.NotContains(t, res.output, " ready")
	})

	t.Run("a decision model name that is not a model key stops everything", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		s.realProfile(t, "anthropic")
		res := s.run(t, script, []string{"ANTHROPIC_API_KEY=" + secretValue, "STUB_SECRET_MODELS=Bad_Name"}, "anthropic")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "not a model key")
		assert.Empty(t, s.helmCalls(t))
	})

	// declaring is a profile file that declares the model.
	const declaring = "models:\n  claude-opus-5-5:\n    provider: mock\n  jev-1-14:\n    provider: mock\n    api: decisions\n"

	t.Run("a decision model only the Custom question finds is nulled when undeclared and skipped when declared", func(t *testing.T) {
		t.Parallel()
		for _, p := range profiles {
			t.Run(p.name+" undeclared", func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				s.trackProfile(t, p.name, undeclaring)
				env, base := p.setup(t, s)
				res := s.run(t, script, append(env, "STUB_CUSTOM_MODELS=other-decisions "+jev), p.name)
				require.Equal(t, 0, res.exit, res.output)
				assert.Equal(t, []string{base + " --set models.other-decisions=null --set models." + jev + "=null"}, s.helmCalls(t))
				assert.Contains(t, res.output, "removing the OpenRouter and decision models an earlier profile left installed: other-decisions "+jev)
			})
			t.Run(p.name+" declared", func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				s.trackProfile(t, p.name, declaring)
				env, base := p.setup(t, s)
				res := s.run(t, script, append(env, "STUB_CUSTOM_MODELS="+jev), p.name)
				require.Equal(t, 0, res.exit, res.output)
				assert.Equal(t, []string{base}, s.helmCalls(t), "the file decides, a --set would override it")
				assert.NotContains(t, res.output, "removing the OpenRouter and decision models")
			})
		}
	})

	t.Run("a model the three questions all find is removed once, in the order found", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		s.trackProfile(t, "anthropic", undeclaring)
		res := s.run(t, script, []string{
			"ANTHROPIC_API_KEY=" + secretValue,
			"STUB_OPENROUTER_MODELS=glm-5-3-flash", "STUB_SECRET_MODELS=" + jev + " glm-5-3-flash",
			"STUB_CUSTOM_MODELS=" + jev + " claude-opus-5-5 renamed-decisions",
		}, "anthropic")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{helmArgv(s, "anthropic") + noDecisionModel + " --set models.glm-5-3-flash=null --set models." + jev + "=null --set models.renamed-decisions=null"}, s.helmCalls(t))
	})

	t.Run("a Custom model whose name is not a model key stops everything", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		s.realProfile(t, "anthropic")
		res := s.run(t, script, []string{"ANTHROPIC_API_KEY=" + secretValue, "STUB_CUSTOM_MODELS=Bad_Name"}, "anthropic")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "not a model key")
		assert.Empty(t, s.helmCalls(t))
	})

	t.Run("after the upgrade an undeclared Custom model is an error, a declared one is awaited", func(t *testing.T) {
		t.Parallel()
		for _, p := range profiles {
			t.Run(p.name+" undeclared", func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				s.trackProfile(t, p.name, undeclaring)
				env, _ := p.setup(t, s)
				res := s.run(t, script, append(env, "STUB_CUSTOM_MODELS_AFTER=renamed-decisions"), p.name)
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, "that the "+p.name+" profile does not declare, or declares as null, are still installed after the upgrade: renamed-decisions")
				assert.Contains(t, res.output, "kubectl -n drydock-inference delete agentgatewaymodel renamed-decisions")
				assert.NotContains(t, res.output, " ready")
				joined := strings.Join(s.calls(t), "\n")
				assert.NotContains(t, joined, "wait --for=condition=Ready")
				assert.NotContains(t, joined, "rollout status")
			})
			t.Run(p.name+" declared", func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				s.trackProfile(t, p.name, declaring)
				env, _ := p.setup(t, s)
				res := s.run(t, script, append(env, "STUB_CUSTOM_MODELS_AFTER="+jev, "STUB_SVC_PORTS=8080 8081"), p.name)
				require.Equal(t, 0, res.exit, res.output)
				all := s.allCalls(t)
				joined := strings.Join(all, "\n")
				for _, cond := range []string{"Accepted", "ResolvedRefs"} {
					assert.Equal(t, 1, strings.Count(joined, conditionCall(jev, cond)), p.name+": the declared decision model is awaited once")
					assert.Less(t, indexOf(all, "kubectl "+customQuery), indexOf(all, "kubectl "+conditionCall(jev, cond)))
				}
				assert.Equal(t, agentWait, all[len(all)-1])
			})
		}
	})

	t.Run("a Custom decision model still installed after the upgrade is an error under a profile that nulls it", func(t *testing.T) {
		t.Parallel()
		for _, name := range []string{"anthropic", "bedrock"} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				s.realProfile(t, name)
				p := profiles[map[string]int{"anthropic": 1, "bedrock": 2}[name]]
				env, _ := p.setup(t, s)
				res := s.run(t, script, append(env, "STUB_CUSTOM_MODELS_AFTER="+jev, "STUB_SVC_PORTS=8080 8081"), name)
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, "that the "+name+" profile does not declare, or declares as null, are still installed after the upgrade: "+jev)
				assert.Contains(t, res.output, "kubectl -n drydock-inference delete agentgatewaymodel "+jev)
				assert.NotContains(t, res.output, " ready")
				joined := strings.Join(s.calls(t), "\n")
				assert.NotContains(t, joined, conditionCall(jev, "Accepted"), "a nulled model is not awaited")
				assert.NotContains(t, joined, "wait --for=condition=Ready")
			})
		}
	})

	t.Run("only a value of exactly null counts as nulled after the upgrade", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name, profile string
			wantExit      int
		}{
			{"null", "models:\n  jev-1-14: null\n", 1},
			{"null with a comment", "models:\n  jev-1-14: null # removed\n", 1},
			{"null with trailing spaces", "models:\n  jev-1-14: null  \n", 1},
			{"a block value", "models:\n  jev-1-14:\n    provider: mock\n    api: decisions\n", 0},
			{"a value that starts with null", "models:\n  jev-1-14: nullable\n", 0},
			{"Null", "models:\n  jev-1-14: Null\n", 1},
			{"NULL", "models:\n  jev-1-14: NULL\n", 1},
			{"a tilde", "models:\n  jev-1-14: ~\n", 1},
			{"a tilde with a comment", "models:\n  jev-1-14: ~ # removed\n", 1},
			{"Null with a comment", "models:\n  jev-1-14: Null # removed\n", 1},
			{"null and a comment after a tab", "models:\n  jev-1-14: null\t# removed\n", 1},
			{"null in a file with CRLF line ends", "models:\r\n  jev-1-14: null\r\n", 1},
			{"null with a comment in a file with CRLF line ends", "models:\r\n  jev-1-14: null # x\r\n", 1},
			{"null under a models line with a comment", "models: # the models\n  jev-1-14: null\n", 1},
			{"null#x is a string", "models:\n  jev-1-14: null#x\n", 0},
			{"a tilde and #x is a string", "models:\n  jev-1-14: ~#x\n", 0},
			{"nUll is a string", "models:\n  jev-1-14: nUll\n", 0},
			{"a quoted null is a string", "models:\n  jev-1-14: \"null\"\n", 0},
			{"an empty value before the next key", "models:\n  jev-1-14:\n  other:\n    provider: mock\n", 1},
			{"an empty value at the end of the file", "models:\n  jev-1-14:\n", 1},
			{"an empty value with a comment at the end of the file", "models:\n  jev-1-14: # removed\n", 1},
			{"an empty value before a comment, a blank line and a top-level key", "models:\n  jev-1-14:\n  # the next one\n\nagents: {}\n", 1},
			{"an empty value in a file with CRLF line ends", "models:\r\n  jev-1-14:\r\n  other: x\r\n", 1},
			{"an empty value with trailing spaces", "models:\n  jev-1-14:   \n  other: x\n", 1},
			{"a bare key above a deeper comment and an indented child", "models:\n  jev-1-14:\n    # about it\n\n    provider: mock\n    api: decisions\n", 0},
			{"a bare key above a sequence at its own indent", "models:\n  jev-1-14:\n  - a\n", 0},
			{"a bare key above a deeper child in a CRLF file", "models:\r\n  jev-1-14:\r\n    provider: mock\r\n", 0},
			{"a flow mapping value", "models:\n  jev-1-14: {provider: mock}\n", 0},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				s.trackProfile(t, "mock", tt.profile)
				res := s.run(t, script, []string{"STUB_CUSTOM_MODELS_AFTER=" + jev, "STUB_SVC_PORTS=8080 8081"}, "mock")
				assert.Equal(t, tt.wantExit, res.exit, res.output)
			})
		}
	})

	t.Run("the mock profile awaits the decision model it declares", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		s.realProfile(t, "mock")
		res := s.run(t, script, []string{"STUB_CUSTOM_MODELS=" + jev, "STUB_CUSTOM_MODELS_AFTER=" + jev, "STUB_SVC_PORTS=8080 8081"}, "mock")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{helmArgv(s, "mock")}, s.helmCalls(t))
		joined := strings.Join(s.calls(t), "\n")
		for _, model := range append(slices.Clone(modelNames), jev) {
			for _, cond := range []string{"Accepted", "ResolvedRefs"} {
				assert.Equal(t, 1, strings.Count(joined, conditionCall(model, cond)), model+" "+cond)
			}
		}
		assert.Contains(t, res.output, "profile mock ready")
	})

	t.Run("a model that bills the key is an error even when the profile declares it", func(t *testing.T) {
		t.Parallel()
		for _, p := range profiles {
			for _, by := range []string{"STUB_SECRET_MODELS_AFTER", "STUB_OPENROUTER_MODELS_AFTER"} {
				t.Run(p.name+" "+by, func(t *testing.T) {
					t.Parallel()
					s := newSandbox(t)
					s.trackProfile(t, p.name, declaring)
					env, _ := p.setup(t, s)
					res := s.run(t, script, append(env, by+"="+jev, "STUB_CUSTOM_MODELS_AFTER="+jev, "STUB_SVC_PORTS=8080 8081"), p.name)
					assert.Equal(t, 1, res.exit, res.output)
					assert.Contains(t, res.output, "bill the OpenRouter key")
					assert.Contains(t, res.output, "are still installed after the upgrade")
					assert.NotContains(t, res.output, " ready")
					assert.NotContains(t, strings.Join(s.calls(t), "\n"), "wait --for=condition=Ready")
				})
			}
		}
	})

	t.Run("svc/inference-gateway must expose 8081 while a Custom model exists", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name, ports, custom string
			wantExit            int
			wantOut             string
		}{
			{"a Custom model and only 8080", "8080", jev, 1, "does not expose port 8081"},
			{"a Custom model and no ports", "", jev, 1, "(ports: none)"},
			{"a Custom model and 8081 as part of another port", "8080 18081", jev, 1, "does not expose port 8081"},
			{"a Custom model and both ports", "8080 8081", jev, 0, ""},
			{"no Custom model and 8080 alone", "8080", "", 0, ""},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				s.realProfile(t, "mock")
				res := s.run(t, script, []string{"STUB_CUSTOM_MODELS_AFTER=" + tt.custom, "STUB_SVC_PORTS=" + tt.ports}, "mock")
				assert.Equal(t, tt.wantExit, res.exit, res.output)
				if tt.wantExit == 0 {
					assert.Contains(t, res.output, "profile mock ready")
					return
				}
				assert.Contains(t, res.output, tt.wantOut)
				assert.NotContains(t, res.output, " ready")
				assert.NotContains(t, strings.Join(s.calls(t), "\n"), "wait --for=condition=Ready")
			})
		}
	})

	t.Run("the openrouter profile also needs 8081 and awaits a Custom model only that question finds", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, openrouterEnv("deepseek-v4-1-flash", "STUB_CUSTOM_MODELS="+jev), "openrouter")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "does not expose port 8081")

		s = newSandbox(t)
		res = s.run(t, script, openrouterEnv("deepseek-v4-1-flash", "STUB_CUSTOM_MODELS="+jev, "STUB_SVC_PORTS=8080 8081"), "openrouter")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{helmArgv(s, "openrouter")}, s.helmCalls(t))
		joined := strings.Join(s.calls(t), "\n")
		for _, cond := range []string{"Accepted", "ResolvedRefs"} {
			assert.Equal(t, 1, strings.Count(joined, conditionCall(jev, cond)))
		}
		assert.Equal(t, 1, strings.Count(joined, customQuery), "asked once, after Helm")
	})

	t.Run("the openrouter profile awaits the decision model once", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, openrouterEnv("deepseek-v4-1-flash", "STUB_SECRET_MODELS=deepseek-v4-1-flash "+jev), "openrouter")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{helmArgv(s, "openrouter")}, s.helmCalls(t), "the openrouter profile removes nothing")
		joined := strings.Join(s.calls(t), "\n")
		for _, cond := range []string{"Accepted", "ResolvedRefs"} {
			assert.Equal(t, 1, strings.Count(joined, conditionCall(jev, cond)))
			assert.Equal(t, 1, strings.Count(joined, conditionCall("deepseek-v4-1-flash", cond)))
		}
	})

	t.Run("the openrouter profile with only the decision model installed is not empty", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, openrouterEnv("", "STUB_SECRET_MODELS="+jev), "openrouter")
		require.Equal(t, 0, res.exit, res.output)
		assert.Contains(t, strings.Join(s.calls(t), "\n"), conditionCall(jev, "Accepted"))
	})
}

// helmGetCalls returns the recorded `helm get values` argv lines.
func (s *sandbox) helmGetCalls(t *testing.T) []string {
	t.Helper()
	return s.recorded(t, "helm.get.argv")
}

// releaseValuesQuery is the one read of the release's values the script is allowed.
const releaseValuesQuery = "get values drydock -n drydock-inference --all -o json"

// releaseJSON is a release's values as `helm get values --all -o json` prints them: the given providers
// (name to type) and models (name to its JSON object, or null).
func releaseJSON(providers map[string]string, models map[string]string) string {
	var p, m []string
	for name, typ := range providers {
		p = append(p, fmt.Sprintf("%q:{\"type\":%q}", name, typ))
	}
	for name, obj := range models {
		m = append(m, fmt.Sprintf("%q:%s", name, obj))
	}
	slices.Sort(p)
	slices.Sort(m)
	return `{"providers":{` + strings.Join(p, ",") + `},"models":{` + strings.Join(m, ",") + `}}`
}

// TestProfileScriptReleaseValues: Helm keeps a model key in the release values until something nulls it, so a
// model held there but deleted from the cluster with kubectl is rendered again by the next upgrade. A selection
// without openrouter reads the values before it changes anything and nulls the decision and OpenRouter models
// it finds there, with the same filters as the names the cluster gives.
func TestProfileScriptReleaseValues(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	const jev = "jev-1-14"
	profiles := []struct {
		name  string
		setup func(t *testing.T, s *sandbox) (env []string, base string)
	}{
		{"mock", func(_ *testing.T, s *sandbox) ([]string, string) { return nil, helmArgv(s, "mock") }},
		{"anthropic", func(_ *testing.T, s *sandbox) ([]string, string) {
			return []string{"ANTHROPIC_API_KEY=" + secretValue}, helmArgv(s, "anthropic") + noDecisionModel
		}},
		{"bedrock", func(t *testing.T, s *sandbox) ([]string, string) {
			t.Helper()
			private := privateValues(t)
			return awsEnv("DRYDOCK_VALUES=" + private), bedrockHelmArgv(s, private)
		}},
	}
	const undeclaring = "models:\n  claude-opus-5-5:\n    provider: mock\n"
	providers := map[string]string{"mock": "mock", "openrouter": "openrouter", "bedrock": "bedrock"}
	const decisionObj = `{"provider":"mock","api":"decisions"}`
	const chatObj = `{"provider":"openrouter"}`

	t.Run("a decision model the release holds and the cluster does not is nulled, and the run succeeds", func(t *testing.T) {
		t.Parallel()
		for _, p := range profiles[1:] {
			t.Run(p.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				s.realProfile(t, p.name)
				env, base := p.setup(t, s)
				values := releaseJSON(providers, map[string]string{
					jev: decisionObj, "claude-opus-5-5": `{"provider":"mock"}`,
				})
				res := s.run(t, script, append(env, "STUB_RELEASE_VALUES="+values), p.name)
				require.Equal(t, 0, res.exit, res.output)
				assert.Equal(t, []string{base + " --set models." + jev + "=null"}, s.helmCalls(t))
				assert.Contains(t, res.output, "removing the OpenRouter and decision models an earlier profile left installed: "+jev)
				assert.Equal(t, []string{releaseValuesQuery}, s.helmGetCalls(t), "one read")
				all := s.allCalls(t)
				assert.Less(t, indexOf(all, "helm-get-values "+releaseValuesQuery), indexOf(all, "kubectl apply --server-side -f -"), "read before anything is changed")
				assert.Contains(t, res.output, "profile "+p.name+" ready")
			})
		}
	})

	t.Run("an OpenRouter chat model the release holds and the cluster does not is nulled under bedrock", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		s.realProfile(t, "bedrock")
		env, base := profiles[2].setup(t, s)
		values := releaseJSON(providers, map[string]string{"glm-5-3-flash": chatObj})
		res := s.run(t, script, append(env, "STUB_RELEASE_VALUES="+values), "bedrock")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{base + " --set models.glm-5-3-flash=null"}, s.helmCalls(t))
		assert.Contains(t, res.output, "removing the OpenRouter and decision models an earlier profile left installed: glm-5-3-flash")
	})

	t.Run("a provider that is of type openrouter under any name counts, and nothing else does", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		s.trackProfile(t, "anthropic", undeclaring)
		values := releaseJSON(map[string]string{"mock": "mock", "bedrock": "bedrock", "or2": "openrouter"}, map[string]string{
			"renamed-chat":    `{"provider":"or2"}`,
			"on-the-mock":     `{"provider":"mock"}`,
			"on-bedrock":      `{"provider":"bedrock"}`,
			"no-such-backend": `{"provider":"gone"}`,
			"provider-number": `{"provider":7}`,
			"no-provider":     `{}`,
			"removed":         `null`,
			"a-string":        `"or2"`,
			"chat-api":        `{"provider":"mock","api":"chat"}`,
		})
		res := s.run(t, script, []string{"ANTHROPIC_API_KEY=" + secretValue, "STUB_RELEASE_VALUES=" + values}, "anthropic")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{helmArgv(s, "anthropic") + noDecisionModel + " --set models.renamed-chat=null"}, s.helmCalls(t))
	})

	t.Run("a provider that reads the Secret openrouter-api-key counts whatever its type, and one that reads another Secret does not", func(t *testing.T) {
		t.Parallel()
		const keyed = `"keyed":`
		tests := []struct {
			name, provider string
			want           bool
		}{
			{"an anthropic provider", `{"type":"anthropic","secretRef":{"name":"openrouter-api-key"}}`, true},
			{"a bedrock provider", `{"type":"bedrock","region":"us-test-1","modelIds":{"m":"i"},"secretRef":{"name":"openrouter-api-key"}}`, true},
			{"a mock provider", `{"type":"mock","secretRef":{"name":"openrouter-api-key"}}`, true},
			{"another Secret", `{"type":"anthropic","secretRef":{"name":"anthropic-api-key"}}`, false},
			{"a Secret whose name only starts with it", `{"type":"anthropic","secretRef":{"name":"openrouter-api-key-2"}}`, false},
			{"a Secret whose name differs in case", `{"type":"anthropic","secretRef":{"name":"OpenRouter-Api-Key"}}`, false},
			{"no Secret", `{"type":"anthropic"}`, false},
			{"a Secret reference that is a string", `{"type":"anthropic","secretRef":"openrouter-api-key"}`, false},
			{"a Secret name that is not a string", `{"type":"anthropic","secretRef":{"name":7}}`, false},
			{"a null Secret reference", `{"type":"anthropic","secretRef":null}`, false},
		}
		for _, p := range profiles {
			for _, tt := range tests {
				t.Run(p.name+" "+tt.name, func(t *testing.T) {
					t.Parallel()
					s := newSandbox(t)
					s.realProfile(t, p.name)
					env, base := p.setup(t, s)
					values := `{"providers":{` + keyed + tt.provider + `},"models":{"renamed-chat":{"provider":"keyed"}}}`
					res := s.run(t, script, append(env, "STUB_RELEASE_VALUES="+values), p.name)
					require.Equal(t, 0, res.exit, res.output)
					if tt.want {
						assert.Equal(t, []string{base + " --set models.renamed-chat=null"}, s.helmCalls(t), "the release would render it again, and the cluster check would refuse it afterwards")
						assert.Contains(t, res.output, "removing the OpenRouter and decision models an earlier profile left installed: renamed-chat")
						return
					}
					assert.Equal(t, []string{base}, s.helmCalls(t))
					assert.NotContains(t, res.output, "removing the OpenRouter and decision models")
				})
			}
		}
		t.Run("a Secret reference on the model itself is not the provider's", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			s.trackProfile(t, "anthropic", undeclaring)
			values := `{"providers":{"mock":{"type":"mock"}},"models":{"other":{"provider":"mock","secretRef":{"name":"openrouter-api-key"}}}}`
			res := s.run(t, script, []string{"ANTHROPIC_API_KEY=" + secretValue, "STUB_RELEASE_VALUES=" + values}, "anthropic")
			require.Equal(t, 0, res.exit, res.output)
			assert.Equal(t, []string{helmArgv(s, "anthropic") + noDecisionModel}, s.helmCalls(t))
		})
	})

	t.Run("values that hold no model, or models of another shape, name no candidate and are not an error", func(t *testing.T) {
		t.Parallel()
		for _, values := range []string{
			`{"providers":null,"models":null}`, `{"providers":"x","models":["a"]}`, `{}`, `null`,
			`{"providers":{"or":"openrouter"},"models":{"m":{"provider":"or"}}}`,
		} {
			s := newSandbox(t)
			s.trackProfile(t, "anthropic", undeclaring)
			res := s.run(t, script, []string{"ANTHROPIC_API_KEY=" + secretValue, "STUB_RELEASE_VALUES=" + values}, "anthropic")
			require.Equal(t, 0, res.exit, values+": "+res.output)
			assert.Equal(t, []string{helmArgv(s, "anthropic") + noDecisionModel}, s.helmCalls(t), values)
		}
	})

	t.Run("the claude-* names and a model the profile file declares are skipped, and a name both the cluster and the release give is nulled once", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		s.trackProfile(t, "anthropic", undeclaring)
		values := releaseJSON(providers, map[string]string{
			"claude-opus-5-5": decisionObj, "claude-sonnet-5-5": chatObj, "glm-5-3-flash": chatObj, jev: decisionObj,
		})
		res := s.run(t, script, []string{
			"ANTHROPIC_API_KEY=" + secretValue, "STUB_RELEASE_VALUES=" + values,
			"STUB_OPENROUTER_MODELS=glm-5-3-flash", "STUB_CUSTOM_MODELS=" + jev,
		}, "anthropic")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{helmArgv(s, "anthropic") + noDecisionModel + " --set models.glm-5-3-flash=null --set models." + jev + "=null"}, s.helmCalls(t), "the cluster's order, then the release's")

		s = newSandbox(t)
		s.realProfile(t, "mock")
		res = s.run(t, script, []string{"STUB_RELEASE_VALUES=" + releaseJSON(providers, map[string]string{jev: decisionObj, "glm-5-3-flash": chatObj})}, "mock")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{helmArgv(s, "mock") + " --set models.glm-5-3-flash=null"}, s.helmCalls(t), "the mock file declares jev-1-14, so a --set would override it")
	})

	t.Run("a first install has no release, and that is not an error", func(t *testing.T) {
		t.Parallel()
		for _, p := range profiles {
			t.Run(p.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				s.realProfile(t, p.name)
				env, base := p.setup(t, s)
				res := s.run(t, script, append(env, "STUB_RELEASE_ABSENT=1"), p.name)
				require.Equal(t, 0, res.exit, res.output)
				assert.Equal(t, []string{base}, s.helmCalls(t))
				assert.Equal(t, []string{releaseValuesQuery}, s.helmGetCalls(t))
				assert.NotContains(t, res.output, "removing the OpenRouter and decision models")
			})
		}
	})

	// Helm's error for a missing release is one line on stderr that ends in "release: not found". The check
	// takes that line alone (anchored at its start or after a ": " prefix and at its end): the phrase in the
	// middle of another line, or a line of a longer message, is another failure and stops the run.
	t.Run("only a stderr that is one line ending in release: not found means there is no release", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name, stderr string
			noRelease    bool
		}{
			{"Helm's own line", "Error: release: not found\n", true},
			{"the line without a newline", "Error: release: not found", true},
			{"the phrase alone", "release: not found\n", true},
			{"a deeper prefix", "Error: getting the release: release: not found\n", true},
			{"the phrase mid-line", "Error: query failed: release: not found in cache, retry\n", false},
			{"the phrase with text before it and no separator", "Error: noterelease: not found\n", false},
			{"the phrase after text and a space only", "Error: could not find the release: not found\n", false},
			{"the phrase after text and a space", "Error: unexpected release: not found\n", false},
			{"the phrase with a suffix", "Error: release: not found!\n", false},
			{"the phrase on its own line in a longer message", "Error: Kubernetes cluster unreachable: dial tcp: RELEASE-ERROR-CANARY\nError: release: not found\n", false},
			{"the phrase followed by another line", "Error: release: not found\nunexpected extra line\n", false},
			{"a blank line after it", "Error: release: not found\n\n", false},
			{"an empty stderr", "", false},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				s.realProfile(t, "anthropic")
				env, base := profiles[1].setup(t, s)
				res := s.run(t, script, append(env, "STUB_RELEASE_STDERR="+tt.stderr), "anthropic")
				if tt.noRelease {
					require.Equal(t, 0, res.exit, res.output)
					assert.Equal(t, []string{base}, s.helmCalls(t))
					return
				}
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, "could not read the values of the drydock release in drydock-inference; nothing was changed")
				assert.NotContains(t, res.output, "RELEASE-ERROR-CANARY")
				assert.Empty(t, s.helmCalls(t), "no upgrade")
				assert.NotContains(t, strings.Join(s.allCalls(t), "\n"), "apply --server-side", "no Namespace, no Secret")
			})
		}
	})

	t.Run("any other failure of helm get values stops before anything is changed and prints none of its output", func(t *testing.T) {
		t.Parallel()
		tests := []struct{ name, env string }{
			{"a failing helm", "STUB_RELEASE_FAIL=1"},
			{"an empty answer", "STUB_RELEASE_VALUES="},
			{"an answer that is not JSON", "STUB_RELEASE_VALUES=region: us-canary-1"},
			{"a truncated answer", `STUB_RELEASE_VALUES={"models":{"jev-1-14":{"api":"decisions"`},
		}
		for _, p := range profiles {
			for _, tt := range tests {
				t.Run(p.name+" "+tt.name, func(t *testing.T) {
					t.Parallel()
					s := newSandbox(t)
					s.realProfile(t, p.name)
					env, _ := p.setup(t, s)
					res := s.run(t, script, append(env, tt.env), p.name)
					assert.Equal(t, 1, res.exit, res.output)
					assert.Contains(t, res.output, "could not read the values of the drydock release in drydock-inference; nothing was changed")
					assert.NotContains(t, res.output, "RELEASE-ERROR-CANARY")
					assert.NotContains(t, res.output, "us-canary-1")
					assert.Empty(t, s.helmCalls(t), "no upgrade")
					assert.NotContains(t, strings.Join(s.allCalls(t), "\n"), "apply --server-side", "no Namespace, no Secret")
					assert.NotContains(t, res.output, " ready")
				})
			}
		}
	})

	t.Run("a release key that is not a model key stops before anything is changed, without printing it", func(t *testing.T) {
		t.Parallel()
		tests := []struct{ name, key string }{
			{"an underscore and a capital", "Bad_Name"},
			{"a dot", "a.b"},
			{"a comma", "a,b=c"},
			{"a trailing newline", "jev-1-14\n"},
			{"an embedded newline", "good\nname"},
			{"a leading hyphen", "-jev"},
			{"64 characters", strings.Repeat("a", 64)},
			{"an empty key", ""},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				s.realProfile(t, "anthropic")
				obj, err := json.Marshal(map[string]any{"models": map[string]any{tt.key: map[string]any{"api": "decisions"}}})
				require.NoError(t, err)
				res := s.run(t, script, []string{"ANTHROPIC_API_KEY=" + secretValue, "STUB_RELEASE_VALUES=" + string(obj)}, "anthropic")
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, "whose key is not a model key")
				assert.Contains(t, res.output, "nothing was changed")
				if tt.key != "" {
					assert.NotContains(t, res.output, tt.key, "a name that did not pass the check is not logged")
				}
				assert.Empty(t, s.helmCalls(t))
				assert.NotContains(t, strings.Join(s.allCalls(t), "\n"), "apply --server-side")
			})
		}
		t.Run("63 characters pass", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			s.realProfile(t, "anthropic")
			long := strings.Repeat("a", 63)
			res := s.run(t, script, []string{"ANTHROPIC_API_KEY=" + secretValue, "STUB_RELEASE_VALUES=" + releaseJSON(nil, map[string]string{long: decisionObj})}, "anthropic")
			require.Equal(t, 0, res.exit, res.output)
			assert.Equal(t, []string{helmArgv(s, "anthropic") + noDecisionModel + " --set models." + long + "=null"}, s.helmCalls(t))
		})
		t.Run("a key that is not a model key but is no candidate is ignored", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			s.realProfile(t, "anthropic")
			res := s.run(t, script, []string{"ANTHROPIC_API_KEY=" + secretValue, "STUB_RELEASE_VALUES=" + releaseJSON(providers, map[string]string{"Bad_Name": `{"provider":"mock"}`, "Other_Bad": "null"})}, "anthropic")
			require.Equal(t, 0, res.exit, res.output)
			assert.Equal(t, []string{helmArgv(s, "anthropic") + noDecisionModel}, s.helmCalls(t))
		})
	})

	t.Run("the release's values are never printed or written where the run leaves them", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		s.realProfile(t, "bedrock")
		env, _ := profiles[2].setup(t, s)
		canaries := []string{"us-canary-region-7", "canary-model-id-v1"}
		values := `{"providers":{"bedrock":{"type":"bedrock","region":"us-canary-region-7","modelIds":{"claude-opus-5-5":"canary-model-id-v1"}},"openrouter":{"type":"openrouter"}},` +
			`"models":{"claude-opus-5-5":{"provider":"bedrock"},"` + jev + `":` + decisionObj + `,"glm-5-3-flash":` + chatObj + `}}`
		// TMPDIR is a directory the test searches after the run, as the sandbox is.
		res := s.run(t, script, s.withTmp(t, append(env, "STUB_RELEASE_VALUES="+values)), "bedrock")
		require.Equal(t, 0, res.exit, res.output)
		for _, part := range canaries {
			assert.NotContains(t, res.output, part)
			for _, call := range s.allCalls(t) {
				assert.NotContains(t, call, part, "no argv carries it")
			}
		}
		// The scratch directory is removed on exit, and nothing else may hold the values: no file left in the
		// sandbox, the stub directory (with TMPDIR) or the home directory contains them.
		s.assertNoneLeft(t, canaries)
		tmpEntries, err := os.ReadDir(filepath.Join(s.stubDir, "tmp"))
		require.NoError(t, err)
		for _, entry := range tmpEntries {
			if entry.IsDir() {
				scratch, readErr := os.ReadDir(filepath.Join(s.stubDir, "tmp", entry.Name()))
				require.NoError(t, readErr)
				assert.Empty(t, scratch, "the private directory holds no scratch directory after the run")
			}
		}
		assert.Contains(t, res.output, "removing the OpenRouter and decision models an earlier profile left installed: "+jev+" glm-5-3-flash")
	})

	t.Run("a selection with openrouter reads no release values and needs no jq", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		require.NoError(t, os.Remove(filepath.Join(s.root, ".bin", "jq")))
		res := s.run(t, script, openrouterEnv("deepseek-v4-1-flash"), "openrouter")
		require.Equal(t, 0, res.exit, res.output)
		assert.Empty(t, s.helmGetCalls(t))

		s = newSandbox(t)
		res = s.run(t, script, bothKeysEnv("deepseek-v4-1-flash"), "anthropic,openrouter")
		require.Equal(t, 0, res.exit, res.output)
		assert.Empty(t, s.helmGetCalls(t))
	})

	t.Run("a selection without openrouter needs the verified jq, and refuses before anything is changed without it", func(t *testing.T) {
		t.Parallel()
		for _, tt := range []struct{ name, want string }{
			{"missing", "jq is missing from .bin"},
			{"swapped", "jq in .bin is not the verified binary"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				bin := filepath.Join(s.root, ".bin", "jq")
				if tt.name == "missing" {
					require.NoError(t, os.Remove(bin))
				} else {
					require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\necho '[]'\n"), 0o700)) //nolint:gosec // a planted tool in the sandbox
				}
				res := s.run(t, script, nil, "mock")
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, tt.want)
				assert.Empty(t, s.helmCalls(t))
				assert.Empty(t, s.helmGetCalls(t))
				assert.NotContains(t, strings.Join(s.allCalls(t), "\n"), "apply --server-side")
			})
		}
	})
}

// kindCalledStub is kindStub that also leaves a file in the stub directory, so a test can tell whether the
// script asked for the kubeconfig.
const kindCalledStub = "#!/bin/sh\necho called >> \"$STUB_DIR/kind.called\"\n" + `cat <<'KUBECONFIG_EOF'
apiVersion: v1
kind: Config
clusters:
- cluster:
    certificate-authority-data: AAAA
    server: https://127.0.0.1:34567
  name: kind-drydock
users:
- name: kind-drydock
  user:
    client-certificate-data: AAAA
    client-key-data: AAAA
KUBECONFIG_EOF
`

// TestProfileScriptProfileFileForms: the models a profile file declares are read once, before the first call to
// the cluster (no kubectl, no helm, no kubeconfig), and a form the reading cannot be trusted with ends the
// run there.
func TestProfileScriptProfileFileForms(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	const spelling = "the models key is not spelled exactly models:"
	tests := []struct {
		name, profile, why string
	}{
		{"a flow mapping that opens on the models line", "models: {\n  jev-1-14: x\n}\n", "models: has more than a comment on its line"},
		{"a flow mapping with a key", "models: {jev-1-14: null}\n", "models: has more than a comment on its line"},
		{"a value on the models line", "models: null\n", "models: has more than a comment on its line"},
		{"an anchor on the models line", "models: &m\n  jev-1-14: x\n", "models: has more than a comment on its line"},
		{"a double-quoted key", "models:\n  \"jev-1-14\":\n    provider: mock\n", "a model key is quoted or complex"},
		{"a single-quoted key", "models:\n  claude-opus-5-5:\n    provider: mock\n  'jev-1-14': null\n", "a model key is quoted or complex"},
		{"a complex key", "models:\n  ? jev-1-14\n  : null\n", "a model key is quoted or complex"},
		{"a model key at a four-space indent", "models:\n    jev-1-14: null\n", "a model key is not indented by two spaces"},
		{"a model key at a one-space indent", "models:\n a: x\n", "a model key is not indented by two spaces"},
		{"a model key indented by a tab", "models:\n\tjev-1-14: null\n", "a tab indents a line"},
		{"a quoted key after a readable one", "models:\n  other:\n    provider: mock\n  \"jev-1-14\": x\n", "a model key is quoted or complex"},
		{"a space before the colon of models", "models :\n  jev-1-14: x\n", spelling},
		{"several spaces before the colon of models", "models   :   # the models\n  jev-1-14: null\n", spelling},
		{"a tab before the colon of models", "models\t:\n  jev-1-14: x\n", spelling},
		{"a double-quoted models key", "\"models\":\n  jev-1-14: x\n", spelling},
		{"a single-quoted models key", "'models':\n  jev-1-14: x\n", spelling},
		{"a quoted models key with a space before the colon", "\"models\" :\n  jev-1-14: x\n", spelling},
		{"a quoted models key with a value", "'models': {}\n", spelling},
		{"a complex models key", "? models\n:\n  jev-1-14: x\n", spelling},
		{"a complex quoted models key", "? \"models\"\n:\n  jev-1-14: x\n", spelling},
		{"a quoted models key after a readable block", "models:\n  other:\n    provider: mock\n\"models\":\n  jev-1-14: x\n", spelling},
		{"a byte order mark before models", "\ufeffmodels:\n  jev-1-14: x\n", "the file starts with a byte order mark"},
		{"a byte order mark before a comment", "\ufeff# models\nmodels: {}\n", "the file starts with a byte order mark"},
		{"a byte order mark and nothing else", "\ufeff", "the file starts with a byte order mark"},
		{"a byte order mark in a CRLF file", "\ufeffmodels:\r\n  jev-1-14: null\r\n", "the file starts with a byte order mark"},
		{"the null tag as a value", "models:\n  jev-1-14: !!null\n", "a model value starts with a YAML tag"},
		{"the null tag and a null", "models:\n  jev-1-14: !!null null\n", "a model value starts with a YAML tag"},
		{"the string tag", "models:\n  jev-1-14: !!str null\n", "a model value starts with a YAML tag"},
		{"a local tag", "models:\n  jev-1-14: !mock\n    provider: mock\n", "a model value starts with a YAML tag"},
		{"a verbatim tag", "models:\n  jev-1-14: !<tag:yaml.org,2002:null> ''\n", "a model value starts with a YAML tag"},
		{"a tag on a later model", "models:\n  other:\n    provider: mock\n  jev-1-14: !!null\n", "a model value starts with a YAML tag"},
		{"a tag on a model key with spaces before its colon", "models:\n  jev-1-14 : !!null\n", "a model value starts with a YAML tag"},
	}
	for _, name := range []string{"mock", "anthropic"} {
		for _, tt := range tests {
			t.Run(name+" "+tt.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				s.trackProfile(t, name, tt.profile)
				s.setTool(t, "kind", kindCalledStub)
				env := []string{"STUB_SECRET_MODELS=jev-1-14", "STUB_OPENROUTER_MODELS=glm-5-3-flash"}
				if name == "anthropic" {
					env = append(env, "ANTHROPIC_API_KEY="+secretValue)
				}
				res := s.run(t, script, env, name)
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, "the profile file charts/drydock/profiles/"+name+".yaml has a form this script cannot read safely ("+tt.why+"); write it as the tracked profile files are")
				assert.Contains(t, res.output, "nothing was changed")
				// The file is read before the first contact with the cluster: not one kubectl or helm call, not
				// even the CRD check, and not the kubeconfig either (kind is never asked for it).
				assert.Empty(t, s.calls(t), "no kubectl call")
				assert.Empty(t, s.helmCalls(t), "no helm call")
				assert.Empty(t, s.helmGetCalls(t), "no helm get values")
				assert.Empty(t, s.allCalls(t), "no call to the cluster at all")
				assert.NoFileExists(t, filepath.Join(s.stubDir, "kind.called"), "the kubeconfig is not generated")
				assert.NotContains(t, res.output, " ready")
			})
		}
	}
	t.Run("a file that is absent says nothing, and a readable one is not refused", func(t *testing.T) {
		t.Parallel()
		for _, profile := range []string{
			"models:\n  jev-1-14:\n    provider: mock\n",
			"models: {}\nagents: {}\n",
			"# models: {\nagents:\n  \"jev-1-14\": x\n",
			"",
			// A key that only looks like models, a quoted or spaced models key below the top level or in a
			// comment, a tag outside the models values it is read from, and a ! inside a value.
			"modelsx: 1\n\"modelsx\": 2\nmodels-extra :\n  a: b\n",
			"# \"models\": x\n# models :\nmodels: {}\n",
			"providers:\n  \"models\": x\n  models : y\nmodels:\n  other:\n    provider: mock\n",
			"agents:\n  x: !!str y\nmodels:\n  other:\n    provider: mock\n    x: !!str y\n  jev-1-14: a!b\n",
			"models:\n  other:\n    provider: mock # !!null\n  jev-1-14: null # !!null\n",
			"- models : x\n",
		} {
			s := newSandbox(t)
			s.trackProfile(t, "mock", profile)
			s.setTool(t, "kind", kindCalledStub)
			res := s.run(t, script, nil, "mock")
			require.Equal(t, 0, res.exit, profile+": "+res.output)
			assert.FileExists(t, filepath.Join(s.stubDir, "kind.called"), "the control: kind is asked when the file is readable, so the refusal tests above would see it")
		}
		s := newSandbox(t)
		res := s.run(t, script, nil, "mock")
		require.Equal(t, 0, res.exit, res.output)
	})
	t.Run("a selection with openrouter reads no profile file and is not refused for one", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		s.trackProfile(t, "openrouter", "models: {\n")
		res := s.run(t, script, openrouterEnv("deepseek-v4-1-flash"), "openrouter")
		require.Equal(t, 0, res.exit, res.output)
	})
}

// TestProfileScriptCustomOnlyBranches: two branches of the checks after Helm that no other test reaches.
func TestProfileScriptCustomOnlyBranches(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	const jev = "jev-1-14"

	t.Run("openrouter alone, where the only model found after Helm is Custom, installed no OpenRouter model", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, openrouterEnv("", "STUB_SECRET_MODELS=", "STUB_CUSTOM_MODELS="+jev, "STUB_SVC_PORTS=8080 8081"), "openrouter")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "the openrouter profile installed no OpenRouter model")
		assert.NotContains(t, res.output, " ready")
		assert.NotContains(t, strings.Join(s.calls(t), "\n"), conditionCall(jev, "Accepted"), "nothing is awaited")
		assert.NotContains(t, strings.Join(s.calls(t), "\n"), "wait --for=condition=Ready")
	})

	t.Run("a Custom model named claude-* still needs port 8081 under anthropic", func(t *testing.T) {
		t.Parallel()
		for _, tt := range []struct {
			name, ports string
			wantExit    int
		}{
			{"only 8080", "8080", 1},
			{"both ports", "8080 8081", 0},
		} {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				s.realProfile(t, "anthropic")
				res := s.run(t, script, []string{"ANTHROPIC_API_KEY=" + secretValue, "STUB_CUSTOM_MODELS_AFTER=claude-opus-5-5", "STUB_SVC_PORTS=" + tt.ports}, "anthropic")
				assert.Equal(t, tt.wantExit, res.exit, res.output)
				if tt.wantExit == 1 {
					assert.Contains(t, res.output, "svc/inference-gateway does not expose port 8081, which the decision models (provider Custom) need")
					assert.NotContains(t, res.output, " ready")
					return
				}
				assert.Contains(t, res.output, "profile anthropic ready")
				assert.Equal(t, 1, strings.Count(strings.Join(s.calls(t), "\n"), conditionCall("claude-opus-5-5", "Accepted")), "the claude-* name is awaited once, as always")
			})
		}
	})
}

// --- a selection of two backends -----------------------------------------------------------------------

// Two different keys, so a run that stores both shows which value reached which Secret.
const (
	anthropicValue  = "sk-test-ANTHROPIC-0123456789"
	openrouterValue = "sk-test-OPENROUTER-9876543210"
)

const (
	anthropicOpenRouterReady = "profile anthropic,openrouter ready; requests to the Claude models are billed to the Anthropic account and requests to the OpenRouter models to the OpenRouter account whose keys you stored"
	bedrockOpenRouterReady   = "profile bedrock,openrouter ready; requests to the Claude models are billed to the AWS account whose credentials you supplied and requests to the OpenRouter models to the OpenRouter account whose key you stored"
	twoClaudeBackends        = "both serve the Claude names"
	atMostOneClaudeBackend   = "a selection names at most one of mock, anthropic and bedrock"
	openrouterAloneIsMock    = "openrouter alone already serves the Claude names from the mock"
)

// profileFile is the overlay of one profile in the sandbox's chart.
func profileFile(s *sandbox, name string) string {
	return filepath.Join(s.root, "charts", "drydock", "profiles", name+".yaml")
}

// helmArgvFiles is the exact `helm upgrade --install` command for these values files, in this order.
func helmArgvFiles(s *sandbox, files ...string) string {
	argv := []string{strings.TrimSuffix(helmArgv(s, "x"), " -f "+profileFile(s, "x"))}
	for _, f := range files {
		argv = append(argv, "-f", f)
	}
	return strings.Join(argv, " ")
}

// bothKeysEnv is a run of anthropic,openrouter: the two keys, and the OpenRouter models (separated by
// spaces) the stub cluster reports.
func bothKeysEnv(models string, extra ...string) []string {
	return append([]string{"ANTHROPIC_API_KEY=" + anthropicValue, "OPENROUTER_API_KEY=" + openrouterValue, "STUB_OPENROUTER_MODELS=" + models}, extra...)
}

func assertNoValue(t *testing.T, s *sandbox, output string, values ...string) {
	t.Helper()
	for _, v := range values {
		assert.NotContains(t, output, v)
		for _, c := range s.allCalls(t) {
			assert.NotContains(t, c, v, "a value must never be in argv")
		}
	}
}

// assertAwaited checks that every model is awaited (Accepted and ResolvedRefs) after the question after
// Helm, once, and before the agent wait, which is the last call.
func assertAwaited(t *testing.T, all []string, models []string) {
	t.Helper()
	queryAt := indexOf(all, "kubectl "+providerQuery)
	require.GreaterOrEqual(t, queryAt, 0, "the cluster is asked for the OpenRouter models")
	waitDone := -1
	for _, model := range models {
		for _, cond := range []string{"Accepted", "ResolvedRefs"} {
			at := indexOf(all, "kubectl "+conditionCall(model, cond))
			assert.Greater(t, at, queryAt, "%s %s is awaited after the question", model, cond)
			waitDone = max(waitDone, at)
		}
	}
	assert.Equal(t, agentWait, all[len(all)-1], "the agent wait is last")
	assert.Less(t, waitDone, len(all)-1, "every model is ready before the agent wait")
}

func TestProfileScriptCombination(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	aliases := []string{"deepseek-v4-1-flash", "glm-5-3-flash"}
	models := strings.Join(aliases, " ")

	t.Run("anthropic,openrouter stores both keys, then installs the files in the one order that makes the combination", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, bothKeysEnv(models), "anthropic,openrouter")
		require.Equal(t, 0, res.exit, res.output)
		want := helmArgvFiles(s, profileFile(s, "openrouter"), profileFile(s, "anthropic"))
		assert.Equal(t, []string{want}, s.helmCalls(t), "openrouter.yaml first, so the Claude backend's file overrides its pin of the claude-* names")
		assert.NotContains(t, s.helmCalls(t)[0], "--set", "nothing is removed")
		assert.Less(t, strings.Index(s.helmCalls(t)[0], "openrouter.yaml"), strings.Index(s.helmCalls(t)[0], "anthropic.yaml"))

		all := s.allCalls(t)
		anthropicAt := indexContaining(all, "create secret generic anthropic-api-key")
		openrouterAt := indexContaining(all, "create secret generic openrouter-api-key")
		helmAt := indexContaining(all, "helm upgrade --install")
		require.GreaterOrEqual(t, anthropicAt, 0)
		require.GreaterOrEqual(t, openrouterAt, 0)
		assert.Less(t, anthropicAt, openrouterAt, "the Claude backend's Secret first")
		assert.Less(t, openrouterAt, helmAt, "both Secrets exist before Helm creates the models that reference them")
		assert.Equal(t, 2, strings.Count(strings.Join(all, "\n"), "create secret generic"), "one store per live backend")
		assert.Contains(t, all[anthropicAt], "--from-file=Authorization=/dev/stdin")
		assert.Contains(t, all[openrouterAt], "--from-file=Authorization=/dev/stdin")
		assert.Equal(t, anthropicValue, s.stdin(t, "create.anthropic-api-key"), "each key reaches its own Secret on stdin")
		assert.Equal(t, openrouterValue, s.stdin(t, "create.openrouter-api-key"))
		assertNoValue(t, s, res.output, anthropicValue, openrouterValue)
		assert.NotContains(t, strings.Join(all, "\n"), "bedrock-credentials")

		assert.NotContains(t, strings.Join(s.calls(t), "\n"), "rollout status deployment/mock-llm", "the Claude names are not the mock's")
		assert.Equal(t, 1, strings.Count(strings.Join(all, "\n"), providerQuery), "asked once, after Helm: nothing is nulled")
		assertAwaited(t, all, append(slices.Clone(modelNames), aliases...))
		assert.Contains(t, res.output, "installing the drydock chart with profile anthropic,openrouter")
		assert.Contains(t, res.output, anthropicOpenRouterReady)
		assert.NotContains(t, res.output, "removing the OpenRouter models")
	})

	t.Run("the order of the names does not matter, and the logs spell it with the Claude backend first", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, bothKeysEnv(models), "openrouter,anthropic")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{helmArgvFiles(s, profileFile(s, "openrouter"), profileFile(s, "anthropic"))}, s.helmCalls(t))
		assert.Contains(t, res.output, "installing the drydock chart with profile anthropic,openrouter")
		assert.Contains(t, res.output, anthropicOpenRouterReady)
		assert.NotContains(t, res.output, "profile openrouter,anthropic")
		all := s.allCalls(t)
		assert.Less(t, indexContaining(all, "create secret generic anthropic-api-key"), indexContaining(all, "create secret generic openrouter-api-key"),
			"the Claude backend's Secret first, whatever the order of the names")
	})

	t.Run("DRYDOCK_VALUES is the third and last -f", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		private := privateValues(t)
		res := s.run(t, script, bothKeysEnv(models, "DRYDOCK_VALUES="+private), "anthropic,openrouter")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{helmArgvFiles(s, profileFile(s, "openrouter"), profileFile(s, "anthropic"), private)}, s.helmCalls(t))
		assert.Contains(t, res.output, anthropicOpenRouterReady)
	})

	t.Run("no DRYDOCK_VALUES reads nothing, whatever sits at the default path", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		path := filepath.Join(s.home, ".config", "drydock", "values.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte("providers: {}\n"), 0o600))
		res := s.run(t, script, bothKeysEnv(models), "anthropic,openrouter")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{helmArgvFiles(s, profileFile(s, "openrouter"), profileFile(s, "anthropic"))}, s.helmCalls(t), "a bedrock file is never merged into this selection")
	})

	t.Run("OpenRouter models already in the cluster are not nulled", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, bothKeysEnv(models+" claude-opus-5-5"), "anthropic,openrouter")
		require.Equal(t, 0, res.exit, res.output)
		assert.NotContains(t, strings.Join(s.helmCalls(t), "\n"), "--set")
		assert.NotContains(t, res.output, "removing the OpenRouter models")
		all := s.allCalls(t)
		assert.Equal(t, 1, strings.Count(strings.Join(all, "\n"), providerQuery), "no question before Helm")
		assert.Greater(t, indexOf(all, "kubectl "+providerQuery), indexContaining(all, "helm upgrade --install"), "the only question comes after Helm")
		assert.Equal(t, 1, strings.Count(strings.Join(s.calls(t), "\n"), conditionCall("claude-opus-5-5", "Accepted")), "a claude-* name is awaited once")
	})

	t.Run("bedrock,openrouter stores the AWS credentials, then the OpenRouter key, and installs bedrock's file and the private file last", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		private := privateValues(t)
		env := s.withTmp(t, append(awsEnv("DRYDOCK_VALUES="+private), "OPENROUTER_API_KEY="+openrouterValue, "STUB_OPENROUTER_MODELS="+models))
		res := s.run(t, script, env, "bedrock,openrouter")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{helmArgvFiles(s, profileFile(s, "openrouter"), profileFile(s, "bedrock"), private)}, s.helmCalls(t))

		all := s.allCalls(t)
		var applies []int
		for i, c := range all {
			if c == "kubectl apply --server-side -f -" {
				applies = append(applies, i)
			}
		}
		require.Len(t, applies, 3, "the Namespace, the AWS Secret, then the end of the OpenRouter Secret's pipeline")
		openrouterAt := indexContaining(all, "create secret generic openrouter-api-key")
		helmAt := indexContaining(all, "helm upgrade --install")
		assert.Less(t, applies[1], openrouterAt, "bedrock-credentials before openrouter-api-key")
		assert.Less(t, applies[2], helmAt, "both Secrets exist before Helm")
		manifest := s.stdin(t, "apply")
		assert.Contains(t, manifest, "name: bedrock-credentials")
		assert.Equal(t, openrouterValue, s.stdin(t, "create.openrouter-api-key"))
		assert.Equal(t, 1, strings.Count(strings.Join(all, "\n"), "create secret generic"), "the AWS Secret is not made with create")
		assert.NotContains(t, strings.Join(all, "\n"), "anthropic-api-key")
		assert.NotContains(t, strings.Join(s.calls(t), "\n"), "rollout status deployment/mock-llm")
		assertAwaited(t, all, append(slices.Clone(modelNames), aliases...))
		assert.Contains(t, res.output, bedrockOpenRouterReady)
		s.assertNoCanary(t, res.output)
		assertNoValue(t, s, res.output, openrouterValue)
	})

	t.Run("bedrock,openrouter reads the one private file by bedrock's rules, from the default path too", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		home := filepath.Join(s.home, ".config", "drydock", "values.yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(home), 0o750))
		require.NoError(t, os.WriteFile(home, []byte("providers: {}\n"), 0o600))
		res := s.run(t, script, awsEnv("OPENROUTER_API_KEY="+openrouterValue, "STUB_OPENROUTER_MODELS="+models), "bedrock,openrouter")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{helmArgvFiles(s, profileFile(s, "openrouter"), profileFile(s, "bedrock"), home)}, s.helmCalls(t), "one private file, not two")

		s = newSandbox(t)
		missing := filepath.Join(plainTempDir(t), "absent.yaml")
		res = s.run(t, script, awsEnv("OPENROUTER_API_KEY="+openrouterValue, "STUB_OPENROUTER_MODELS="+models, "DRYDOCK_VALUES="+missing), "bedrock,openrouter")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "absent.yaml does not exist")
		assert.Contains(t, res.output, "docs/bedrock.md", "bedrock's document: its file rule applies")
		assert.NotContains(t, res.output, "docs/openrouter.md")
		assert.Empty(t, s.allCalls(t), "no kubectl or helm call before the checks pass")
	})

	// A refusal changes nothing and touches nothing: no kubectl, no helm, and neither the private file nor the
	// keys are looked at (the missing file would be named, and the exported keys would be the only reason to
	// get as far as a store).
	refused := []struct {
		name     string
		selected string
		env      []string
		wantOut  []string
	}{
		{"anthropic key missing", "anthropic,openrouter", []string{"OPENROUTER_API_KEY=" + openrouterValue}, []string{"ANTHROPIC_API_KEY is required (unset or empty)"}},
		{"anthropic key empty", "anthropic,openrouter", []string{"ANTHROPIC_API_KEY=", "OPENROUTER_API_KEY=" + openrouterValue}, []string{"ANTHROPIC_API_KEY is required (unset or empty)"}},
		{"openrouter key missing", "anthropic,openrouter", []string{"ANTHROPIC_API_KEY=" + anthropicValue}, []string{"OPENROUTER_API_KEY is required (unset or empty)"}},
		{"openrouter key missing, names reversed", "openrouter,anthropic", []string{"ANTHROPIC_API_KEY=" + anthropicValue}, []string{"OPENROUTER_API_KEY is required (unset or empty)"}},
		{"openrouter key empty", "anthropic,openrouter", []string{"ANTHROPIC_API_KEY=" + anthropicValue, "OPENROUTER_API_KEY="}, []string{"OPENROUTER_API_KEY is required (unset or empty)"}},
		{"both keys missing", "anthropic,openrouter", nil, []string{"ANTHROPIC_API_KEY is required (unset or empty)", "OPENROUTER_API_KEY is required (unset or empty)"}},
		{"both keys missing, names reversed", "openrouter,anthropic", nil, []string{"ANTHROPIC_API_KEY is required (unset or empty)", "OPENROUTER_API_KEY is required (unset or empty)"}},
		{"both keys empty", "anthropic,openrouter", []string{"ANTHROPIC_API_KEY=", "OPENROUTER_API_KEY="}, []string{"ANTHROPIC_API_KEY is required (unset or empty)", "OPENROUTER_API_KEY is required (unset or empty)"}},
		{"bedrock,openrouter: every key missing", "bedrock,openrouter", nil, []string{
			"AWS_ACCESS_KEY_ID is required (unset or empty)", "AWS_SECRET_ACCESS_KEY is required (unset or empty)",
			"AWS_SESSION_TOKEN is required: drydock accepts only temporary credentials", "OPENROUTER_API_KEY is required (unset or empty)"}},
		{"bedrock,openrouter: access key and openrouter key missing", "bedrock,openrouter",
			[]string{"AWS_SECRET_ACCESS_KEY=" + canarySecretKey, "AWS_SESSION_TOKEN=" + canaryToken}, []string{"AWS_ACCESS_KEY_ID is required (unset or empty)", "OPENROUTER_API_KEY is required (unset or empty)"}},
		{"bedrock,openrouter: access key missing", "bedrock,openrouter",
			[]string{"AWS_SECRET_ACCESS_KEY=" + canarySecretKey, "AWS_SESSION_TOKEN=" + canaryToken, "OPENROUTER_API_KEY=" + openrouterValue}, []string{"AWS_ACCESS_KEY_ID is required"}},
		{"bedrock,openrouter: secret key missing", "bedrock,openrouter",
			[]string{"AWS_ACCESS_KEY_ID=" + canaryAccessKey, "AWS_SESSION_TOKEN=" + canaryToken, "OPENROUTER_API_KEY=" + openrouterValue}, []string{"AWS_SECRET_ACCESS_KEY is required"}},
		{"bedrock,openrouter: session token missing", "bedrock,openrouter",
			[]string{"AWS_ACCESS_KEY_ID=" + canaryAccessKey, "AWS_SECRET_ACCESS_KEY=" + canarySecretKey, "OPENROUTER_API_KEY=" + openrouterValue}, []string{"AWS_SESSION_TOKEN is required: drydock accepts only temporary credentials"}},
		{"bedrock,openrouter: openrouter key missing", "bedrock,openrouter", awsEnv(), []string{"OPENROUTER_API_KEY is required (unset or empty)"}},
		{"anthropic,bedrock", "anthropic,bedrock", append(awsEnv(), "ANTHROPIC_API_KEY="+anthropicValue), []string{twoClaudeBackends, atMostOneClaudeBackend}},
		{"bedrock,anthropic", "bedrock,anthropic", append(awsEnv(), "ANTHROPIC_API_KEY="+anthropicValue), []string{twoClaudeBackends, atMostOneClaudeBackend}},
		{"mock,anthropic", "mock,anthropic", []string{"ANTHROPIC_API_KEY=" + anthropicValue}, []string{twoClaudeBackends, atMostOneClaudeBackend}},
		{"mock,bedrock", "mock,bedrock", awsEnv(), []string{twoClaudeBackends, atMostOneClaudeBackend}},
		{"anthropic,bedrock,openrouter", "anthropic,bedrock,openrouter", append(awsEnv(), "ANTHROPIC_API_KEY="+anthropicValue, "OPENROUTER_API_KEY="+openrouterValue), []string{twoClaudeBackends, atMostOneClaudeBackend}},
		{"mock,anthropic,openrouter", "mock,anthropic,openrouter", bothKeysEnv(""), []string{twoClaudeBackends, atMostOneClaudeBackend}},
		{"mock,openrouter", "mock,openrouter", bothKeysEnv(""), []string{openrouterAloneIsMock}},
		{"openrouter,mock", "openrouter,mock", bothKeysEnv(""), []string{openrouterAloneIsMock}},
	}
	for _, tt := range refused {
		t.Run("refuses "+tt.name+" with exit 2 before any tool runs", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			// Every selection judges its deployment file before it asks for a key, so a refusal for a key is
			// only reached with a good file.
			env := append(slices.Clone(tt.env), "DRYDOCK_VALUES="+privateValues(t))
			res := s.run(t, script, env, tt.selected)
			assert.Equal(t, 2, res.exit, res.output)
			for _, want := range tt.wantOut {
				assert.Contains(t, res.output, want)
			}
			assert.NotContains(t, res.output, usageLine, "a valid spelling of an unsupported selection is not a usage error")
			assert.Empty(t, s.allCalls(t), "no kubectl or helm call")
			assert.NotContains(t, res.output, " ready")
			assertNoValue(t, s, res.output, anthropicValue, openrouterValue)
			s.assertNoCanary(t, res.output)
		})
	}

	// A combination names every key it lacks, once each, the Claude backend's before OpenRouter's, in one run
	// that exits 2 having touched nothing. A single backend still stops at the first key it lacks.
	missingKeys := []struct {
		name     string
		selected string
		env      []string
		values   bool     // bedrock reads its private values file before its keys, so the run needs a good one
		named    []string // the keys the output names, in this order
		unnamed  []string // the keys it must not name
	}{
		{"anthropic,openrouter, neither key", "anthropic,openrouter", nil, false,
			[]string{"ANTHROPIC_API_KEY", "OPENROUTER_API_KEY"}, []string{"AWS_"}},
		{"openrouter,anthropic, neither key", "openrouter,anthropic", nil, false,
			[]string{"ANTHROPIC_API_KEY", "OPENROUTER_API_KEY"}, []string{"AWS_"}},
		{"anthropic,openrouter, only the Anthropic key", "anthropic,openrouter", []string{"ANTHROPIC_API_KEY=" + anthropicValue}, false,
			[]string{"OPENROUTER_API_KEY"}, []string{"ANTHROPIC_API_KEY", "AWS_"}},
		{"bedrock,openrouter, no key at all", "bedrock,openrouter", nil, true,
			[]string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "OPENROUTER_API_KEY"}, []string{"ANTHROPIC_API_KEY"}},
		{"bedrock,openrouter, only the access key", "bedrock,openrouter", []string{"AWS_ACCESS_KEY_ID=" + canaryAccessKey}, true,
			[]string{"AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "OPENROUTER_API_KEY"}, []string{"AWS_ACCESS_KEY_ID"}},
		{"anthropic alone stops at its one key", "anthropic", nil, false,
			[]string{"ANTHROPIC_API_KEY"}, []string{"OPENROUTER_API_KEY", "AWS_"}},
		{"openrouter alone stops at its one key", "openrouter", nil, false,
			[]string{"OPENROUTER_API_KEY"}, []string{"ANTHROPIC_API_KEY", "AWS_"}},
		{"bedrock alone stops at its first missing key", "bedrock", nil, true,
			[]string{"AWS_ACCESS_KEY_ID"}, []string{"AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "OPENROUTER_API_KEY", "ANTHROPIC_API_KEY"}},
		{"bedrock alone with only the session token missing says so", "bedrock", []string{"AWS_ACCESS_KEY_ID=" + canaryAccessKey, "AWS_SECRET_ACCESS_KEY=" + canarySecretKey}, true,
			[]string{"AWS_SESSION_TOKEN"}, []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "OPENROUTER_API_KEY"}},
	}
	for _, tt := range missingKeys {
		t.Run("names the missing keys: "+tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			env := slices.Clone(tt.env)
			if tt.values {
				env = append(env, "DRYDOCK_VALUES="+privateValues(t))
			}
			res := s.run(t, script, env, tt.selected)
			assert.Equal(t, 2, res.exit, res.output)
			at := -1
			for _, key := range tt.named {
				line := "error: " + key + " is required"
				assert.Equal(t, 1, strings.Count(res.output, line), "one line for %s: %s", key, res.output)
				next := strings.Index(res.output, line)
				assert.Greater(t, next, at, "%s comes after the key before it", key)
				at = next
			}
			for _, key := range tt.unnamed {
				assert.NotContains(t, res.output, key)
			}
			assert.NotContains(t, res.output, usageLine)
			assert.Empty(t, s.allCalls(t), "no kubectl or helm call")
			assert.NotContains(t, res.output, " ready")
			s.assertNoCanary(t, res.output)
		})
	}

	// Anything that is not one of the six selections' spellings (in any order) is the usage line.
	malformed := []struct{ name, selected string }{
		{"a repeated Claude backend", "anthropic,anthropic"},
		{"a repeated openrouter", "openrouter,openrouter"},
		{"a repeated mock", "mock,mock"},
		{"a repeated bedrock", "bedrock,bedrock"},
		{"a repeat after another name", "anthropic,openrouter,anthropic"},
		{"a trailing comma", "anthropic,"},
		{"a leading comma", ",openrouter"},
		{"only a comma", ","},
		{"only commas", ",,"},
		{"a doubled comma", "anthropic,,openrouter"},
		{"commas on both ends", ",anthropic,openrouter,"},
		{"a space after the comma", "anthropic, openrouter"},
		{"a leading space", " anthropic,openrouter"},
		{"a trailing space", "anthropic,openrouter "},
		{"a space for the comma", "anthropic openrouter"},
		{"a semicolon", "anthropic;openrouter"},
		{"a pipe", "anthropic|openrouter"},
		{"an uppercase first letter", "Anthropic,openrouter"},
		{"an uppercase second name", "anthropic,OpenRouter"},
		{"an unknown third name", "anthropic,openrouter,nope"},
		{"an unknown first name", "nope,openrouter"},
		{"an unknown second name", "anthropic,nope"},
		{"a digit in a name", "anthropic,openrouter2"},
		{"a dash for the comma", "anthropic-openrouter"},
		{"an underscore for the comma", "anthropic_openrouter"},
		{"a dot for the comma", "anthropic.openrouter"},
		{"a newline for the comma", "anthropic\nopenrouter"},
		{"a trailing newline", "anthropic,openrouter\n"},
		{"a glob", "*"},
		{"a glob as a name", "anthropic,*"},
		{"a question mark", "?"},
		{"a glob after both names", "anthropic,openrouter,*"},
		{"a command substitution", "$(touch pwned)"},
		{"a backquote", "`touch pwned`"},
		{"a command substitution as a name", "anthropic,$(touch pwned)"},
		{"an option", "-f"},
		{"a long option", "--help"},
		{"the empty string", ""},
	}
	for _, tt := range malformed {
		t.Run("usage for "+tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			env := append(bothKeysEnv(models), awsEnv("DRYDOCK_VALUES="+filepath.Join(plainTempDir(t), "absent.yaml"))...)
			res := s.run(t, script, env, tt.selected)
			assert.Equal(t, 2, res.exit, res.output)
			assert.Contains(t, res.output, usageLine)
			assert.NotContains(t, res.output, twoClaudeBackends)
			assert.NotContains(t, res.output, "absent.yaml")
			assert.Empty(t, s.allCalls(t), "no kubectl or helm call")
			assert.NoFileExists(t, filepath.Join(s.root, "pwned"))
			assert.NoFileExists(t, "pwned")
			assert.NotContains(t, res.output, " ready")
		})
	}
	t.Run("usage for two arguments", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, bothKeysEnv(models), "anthropic,openrouter", "mock")
		assert.Equal(t, 2, res.exit, res.output)
		assert.Contains(t, res.output, usageLine)
		assert.Empty(t, s.allCalls(t))
	})

	// A run that fails after the checks stops where it fails, with exit 1.
	t.Run("a failed second store stops before Helm and says the release was not changed", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, bothKeysEnv(models, "STUB_SECRET_FAIL=openrouter-api-key"), "anthropic,openrouter")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Empty(t, s.helmCalls(t), "Helm is never called")
		assert.Contains(t, res.output, "storing the Secret openrouter-api-key failed; that Secret was not changed and the Helm release was not changed; rewritten earlier in this run with the current value of its key: anthropic-api-key",
			"the failed Secret is the unchanged one, and the first Secret is the one the line says was rewritten")
		assert.Contains(t, strings.Join(s.calls(t), "\n"), "create secret generic anthropic-api-key", "the first store ran")
		assert.NotContains(t, strings.Join(s.calls(t), "\n"), "rollout status")
		assert.NotContains(t, res.output, " ready")
		assertNoValue(t, s, res.output, anthropicValue, openrouterValue)
	})

	t.Run("a failed first store stops before the second and before Helm", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, bothKeysEnv(models, "STUB_SECRET_FAIL=anthropic-api-key"), "anthropic,openrouter")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Empty(t, s.helmCalls(t))
		assert.Contains(t, res.output, "storing the Secret anthropic-api-key failed; that Secret was not changed and the Helm release was not changed")
		assert.NotContains(t, res.output, "rewritten earlier in this run", "no Secret was stored before it")
		assert.NotContains(t, strings.Join(s.calls(t), "\n"), "openrouter-api-key", "the second key is not read after the first store failed")
		assert.NotContains(t, res.output, " ready")
	})

	t.Run("a failed single store says the release was not changed too, with the same exit status", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, []string{"ANTHROPIC_API_KEY=" + anthropicValue, "STUB_SECRET_FAIL=anthropic-api-key"}, "anthropic")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Empty(t, s.helmCalls(t))
		assert.Contains(t, res.output, "storing the Secret anthropic-api-key failed; that Secret was not changed and the Helm release was not changed")
		assert.NotContains(t, res.output, "rewritten earlier in this run", "no Secret was stored before it")
	})

	t.Run("a failed install stops before the question and any wait", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, bothKeysEnv(models, "STUB_HELM_FAIL=1"), "anthropic,openrouter")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "helm upgrade failed")
		joined := strings.Join(s.calls(t), "\n")
		assert.NotContains(t, joined, providerQuery)
		assert.NotContains(t, joined, "rollout status")
		assert.NotContains(t, res.output, " ready")
	})

	t.Run("no OpenRouter model after the upgrade is an error before the agent wait", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, bothKeysEnv(""), "anthropic,openrouter")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "the anthropic,openrouter profile installed no OpenRouter model", "it names the selection that was applied")
		assert.NotContains(t, res.output, "the openrouter profile installed", "not the openrouter profile, which this run did not select")
		assert.NotEmpty(t, s.helmCalls(t), "the install ran")
		assert.NotContains(t, strings.Join(s.calls(t), "\n"), "wait --for=condition=Ready", "stops before the agent wait")
		assert.NotContains(t, res.output, " ready")
	})

	t.Run("no OpenRouter model under bedrock,openrouter names that selection, spelled with the Claude backend first", func(t *testing.T) {
		t.Parallel()
		for _, selection := range []string{"bedrock,openrouter", "openrouter,bedrock"} {
			s := newSandbox(t)
			env := awsEnv("DRYDOCK_VALUES="+privateValues(t), "OPENROUTER_API_KEY="+openrouterValue, "STUB_OPENROUTER_MODELS=")
			res := s.run(t, script, env, selection)
			assert.Equal(t, 1, res.exit, res.output)
			assert.Contains(t, res.output, "the bedrock,openrouter profile installed no OpenRouter model", selection)
			assert.NotContains(t, res.output, "the openrouter profile installed", selection)
			assert.NotContains(t, res.output, "profile openrouter,bedrock", "the canonical spelling")
			assert.NotContains(t, strings.Join(s.calls(t), "\n"), "wait --for=condition=Ready", "stops before the agent wait")
		}
	})

	t.Run("an agent that never becomes ready fails the run, with no ready line", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, bothKeysEnv(models, "STUB_WAIT_FAIL=1"), "anthropic,openrouter")
		assert.Equal(t, 1, res.exit, res.output)
		assert.NotContains(t, res.output, anthropicOpenRouterReady)
		assert.NotContains(t, res.output, " ready")
	})
}

// TestProfileScriptDecisionModelSelections: a decision model is served exactly when the selection includes
// mock or openrouter, combinations included. The Claude backends' files say nothing of it, so under
// anthropic,openrouter and bedrock,openrouter it stays, as one of the OpenRouter models; anthropic or bedrock
// alone removes it with two nulls.
func TestProfileScriptDecisionModelSelections(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	const jev = "jev-1-14"
	aliases := []string{"deepseek-v4-1-flash", "glm-5-3-flash"}
	models := strings.Join(aliases, " ")
	held := models + " " + jev
	combinations := []struct {
		name, selected, claude string
		env                    func(t *testing.T, s *sandbox, extra ...string) ([]string, []string)
	}{
		{"anthropic,openrouter", "anthropic,openrouter", "anthropic", func(_ *testing.T, _ *sandbox, extra ...string) ([]string, []string) {
			return bothKeysEnv(models, extra...), nil
		}},
		{"bedrock,openrouter", "bedrock,openrouter", "bedrock", func(t *testing.T, _ *sandbox, extra ...string) ([]string, []string) {
			t.Helper()
			private := privateValues(t)
			return awsEnv(append([]string{"OPENROUTER_API_KEY=" + openrouterValue, "DRYDOCK_VALUES=" + private, "STUB_OPENROUTER_MODELS=" + models}, extra...)...), []string{private}
		}},
	}

	t.Run("a combination keeps the decision model: no --set, and it is awaited with the OpenRouter models", func(t *testing.T) {
		t.Parallel()
		for _, c := range combinations {
			t.Run(c.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				s.realProfile(t, "openrouter")
				s.realProfile(t, c.claude)
				env, private := c.env(t, s, "STUB_SECRET_MODELS="+held, "STUB_CUSTOM_MODELS="+jev, "STUB_SVC_PORTS=8080 8081")
				res := s.run(t, script, env, c.selected)
				require.Equal(t, 0, res.exit, res.output)
				files := append([]string{profileFile(s, "openrouter"), profileFile(s, c.claude)}, private...)
				assert.Equal(t, []string{helmArgvFiles(s, files...)}, s.helmCalls(t), "nothing is removed, and orchestration.decisionModel is left to the files")
				assert.NotContains(t, res.output, "removing the OpenRouter and decision models")
				all := s.allCalls(t)
				assertAwaited(t, all, append(append(slices.Clone(modelNames), aliases...), jev))
				assert.Contains(t, res.output, c.selected+" ready")
			})
		}
	})

	t.Run("a combination needs the decisions port while the decision model exists", func(t *testing.T) {
		t.Parallel()
		for _, c := range combinations {
			t.Run(c.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				s.realProfile(t, "openrouter")
				s.realProfile(t, c.claude)
				env, _ := c.env(t, s, "STUB_SECRET_MODELS="+held, "STUB_CUSTOM_MODELS="+jev)
				res := s.run(t, script, env, c.selected)
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, "does not expose port 8081")
				assert.NotContains(t, res.output, " ready")
			})
		}
	})

	t.Run("a combination awaits a Custom model only the Custom question finds, as openrouter does", func(t *testing.T) {
		t.Parallel()
		for _, c := range combinations {
			t.Run(c.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				s.realProfile(t, "openrouter")
				s.realProfile(t, c.claude)
				env, _ := c.env(t, s, "STUB_CUSTOM_MODELS=renamed-decisions", "STUB_SVC_PORTS=8080 8081")
				res := s.run(t, script, env, c.selected)
				require.Equal(t, 0, res.exit, res.output)
				joined := strings.Join(s.calls(t), "\n")
				for _, cond := range []string{"Accepted", "ResolvedRefs"} {
					assert.Equal(t, 1, strings.Count(joined, conditionCall("renamed-decisions", cond)))
				}
			})
		}
	})

	t.Run("a combination with no OpenRouter model installed is still an error", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		s.realProfile(t, "openrouter")
		s.realProfile(t, "anthropic")
		res := s.run(t, script, bothKeysEnv("", "STUB_CUSTOM_MODELS="+jev, "STUB_SVC_PORTS=8080 8081"), "anthropic,openrouter")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "the anthropic,openrouter profile installed no OpenRouter model")
	})

	t.Run("switching from the combination to anthropic removes the OpenRouter models and the decision model", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		s.realProfile(t, "anthropic")
		res := s.run(t, script, []string{
			"ANTHROPIC_API_KEY=" + anthropicValue,
			"STUB_OPENROUTER_MODELS=" + models, "STUB_SECRET_MODELS=" + held, "STUB_CUSTOM_MODELS=" + jev,
		}, "anthropic")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{helmArgvFiles(s, profileFile(s, "anthropic")) + noDecisionModel +
			" --set models.deepseek-v4-1-flash=null --set models.glm-5-3-flash=null --set models." + jev + "=null"}, s.helmCalls(t))
		assert.Contains(t, res.output, "removing the OpenRouter and decision models an earlier profile left installed: deepseek-v4-1-flash glm-5-3-flash "+jev)
		assert.Contains(t, res.output, "profile anthropic ready")
	})

	t.Run("switching from the combination to mock repoints the decision model and removes the chat models", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		s.realProfile(t, "mock")
		res := s.run(t, script, []string{
			"STUB_OPENROUTER_MODELS=" + models, "STUB_SECRET_MODELS=" + held, "STUB_CUSTOM_MODELS=" + jev, "STUB_SVC_PORTS=8080 8081",
		}, "mock")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{helmArgvFiles(s, profileFile(s, "mock")) + " --set models.deepseek-v4-1-flash=null --set models.glm-5-3-flash=null"}, s.helmCalls(t))
		assert.Contains(t, res.output, "profile mock ready")
	})
}

// TestProfileScriptSingleSelectionsKeepTheirFiles: a selection of one backend gets only its own profile
// file, and the mock serves the claude-* names under mock and under openrouter alone, and under no other
// selection.
func TestProfileScriptSingleSelectionsKeepTheirFiles(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	tests := []struct {
		name     string
		selected string
		env      func(t *testing.T, s *sandbox) []string
		files    []string
		wantMock bool
	}{
		{"mock", "mock", func(*testing.T, *sandbox) []string { return nil }, []string{"mock"}, true},
		{"anthropic", "anthropic", func(*testing.T, *sandbox) []string { return []string{"ANTHROPIC_API_KEY=" + anthropicValue} }, []string{"anthropic"}, false},
		{"openrouter", "openrouter", func(*testing.T, *sandbox) []string { return openrouterEnv("deepseek-v4-1-flash") }, []string{"openrouter"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			res := s.run(t, script, tt.env(t, s), tt.selected)
			require.Equal(t, 0, res.exit, res.output)
			var files []string
			for _, f := range tt.files {
				files = append(files, profileFile(s, f))
			}
			want := helmArgvFiles(s, files...)
			if tt.selected == "anthropic" {
				want += noDecisionModel
			}
			assert.Equal(t, []string{want}, s.helmCalls(t))
			assert.Equal(t, tt.wantMock, slices.Contains(s.calls(t), "-n drydock-inference rollout status deployment/mock-llm --timeout=300s"))
		})
	}
}

// runGit runs git for a fixture repository: a fixed identity, no signing, no prompts.
func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	argv := append([]string{"-C", dir, "-c", "user.email=t@example.test", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)
	out, err := exec.CommandContext(t.Context(), gitBin, argv...).CombinedOutput() //nolint:gosec // fixed tool, fixture repositories
	require.NoError(t, err, string(out))
}

// gitOut is runGit that returns the output.
func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	out, err := exec.CommandContext(t.Context(), gitBin, append([]string{"-C", dir}, args...)...).Output() //nolint:gosec // fixed tool, fixture repositories
	require.NoError(t, err)
	return string(out)
}

// selectionProfiles are the profile files each selection passes to Helm, in order.
var selectionProfiles = map[string][]string{
	"mock":                 {"mock"},
	"anthropic":            {"anthropic"},
	"bedrock":              {"bedrock"},
	"openrouter":           {"openrouter"},
	"anthropic,openrouter": {"openrouter", "anthropic"},
	"bedrock,openrouter":   {"openrouter", "bedrock"},
}

// selectionEnv is the environment of a run of the selection that reaches Helm: its keys, and the one model
// the stub cluster reports where the selection serves OpenRouter models.
func selectionEnv(selection string, extra ...string) []string {
	const model = "deepseek-v4-1-flash"
	switch selection {
	case "mock":
		return extra
	case "anthropic":
		return append([]string{"ANTHROPIC_API_KEY=" + anthropicValue}, extra...)
	case "bedrock":
		return awsEnv(extra...)
	case "openrouter":
		return openrouterEnv(model, extra...)
	case "anthropic,openrouter":
		return bothKeysEnv(model, extra...)
	default: // bedrock,openrouter
		return awsEnv(append([]string{"OPENROUTER_API_KEY=" + openrouterValue, "STUB_OPENROUTER_MODELS=" + model}, extra...)...)
	}
}

// selectionArgv is the exact Helm command of a run of the selection with these deployment files: the profile
// files, then the deployment files, then what anthropic and bedrock alone add.
func selectionArgv(s *sandbox, selection string, deployment ...string) string {
	var files []string
	for _, p := range selectionProfiles[selection] {
		files = append(files, profileFile(s, p))
	}
	want := helmArgvFiles(s, append(files, deployment...)...)
	if selection == "anthropic" || selection == "bedrock" {
		want += noDecisionModel
	}
	return want
}

// bedrockDefaultFile writes bedrock's default deployment file in the sandbox's own home and returns its path.
func bedrockDefaultFile(t *testing.T, s *sandbox) string {
	t.Helper()
	path := filepath.Join(s.home, ".config", "drydock", "values.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte("providers: {}\n"), 0o600))
	return path
}

// TestProfileScriptDeploymentFile: every selection reads DRYDOCK_VALUES when it is set and not empty, passes
// each file to Helm as -f after the profile files, in the order written, and says which files it applies, or
// that it applies none.
func TestProfileScriptDeploymentFile(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	const noFile = "no deployment file (DRYDOCK_VALUES is not set): installing the chart defaults for "
	for _, selection := range []string{"mock", "anthropic", "bedrock", "openrouter", "anthropic,openrouter", "bedrock,openrouter"} {
		t.Run(selection, func(t *testing.T) {
			t.Parallel()
			t.Run("no file", func(t *testing.T) {
				t.Parallel()
				for _, variant := range []string{"unset", "empty"} {
					t.Run(variant, func(t *testing.T) {
						t.Parallel()
						s := newSandbox(t)
						var env []string
						if variant == "empty" {
							env = append(env, "DRYDOCK_VALUES=")
						}
						if strings.HasPrefix(selection, "bedrock") {
							// Bedrock alone has a default path, so it is never without a file.
							def := bedrockDefaultFile(t, s)
							res := s.run(t, script, selectionEnv(selection, env...), selection)
							require.Equal(t, 0, res.exit, res.output)
							assert.Equal(t, []string{selectionArgv(s, selection, def)}, s.helmCalls(t))
							assert.Contains(t, res.output, "applying the deployment file after the profile files, the last one winning: "+def)
							assert.NotContains(t, res.output, noFile)
							return
						}
						res := s.run(t, script, selectionEnv(selection, env...), selection)
						require.Equal(t, 0, res.exit, res.output)
						assert.Equal(t, []string{selectionArgv(s, selection)}, s.helmCalls(t), "the profile files and nothing else")
						assert.Contains(t, res.output, noFile+selection)
						assert.NotContains(t, res.output, "applying the deployment file")
					})
				}
			})
			t.Run("one file", func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				one := privateValues(t)
				res := s.run(t, script, selectionEnv(selection, "DRYDOCK_VALUES="+one), selection)
				require.Equal(t, 0, res.exit, res.output)
				assert.Equal(t, []string{selectionArgv(s, selection, one)}, s.helmCalls(t), "the deployment file after the profile files")
				assert.Contains(t, res.output, "applying the deployment file after the profile files, the last one winning: "+one)
				assert.NotContains(t, res.output, noFile)
				assert.NotContains(t, res.output, "providers", "the file's contents are never printed")
			})
			t.Run("two files, in the order written", func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				first, second := privateValues(t), privateValues(t)
				res := s.run(t, script, selectionEnv(selection, "DRYDOCK_VALUES="+first+":"+second), selection)
				require.Equal(t, 0, res.exit, res.output)
				assert.Equal(t, []string{selectionArgv(s, selection, first, second)}, s.helmCalls(t))
				assert.Contains(t, res.output, "applying the deployment files after the profile files, the last one winning: "+first+" "+second)

				swapped := newSandbox(t)
				res = swapped.run(t, script, selectionEnv(selection, "DRYDOCK_VALUES="+second+":"+first), selection)
				require.Equal(t, 0, res.exit, res.output)
				assert.Equal(t, []string{selectionArgv(swapped, selection, second, first)}, swapped.helmCalls(t), "the order written is the order given")
			})
		})
	}
	t.Run("sixteen files are accepted", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		var files []string
		for range 16 {
			files = append(files, privateValues(t))
		}
		res := s.run(t, script, selectionEnv("mock", "DRYDOCK_VALUES="+strings.Join(files, ":")), "mock")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{selectionArgv(s, "mock", files...)}, s.helmCalls(t))
	})
}

// TestProfileScriptDeploymentListRefusals: a bad list ends the run with exit 2 before the keyring (the key
// below is absent, and its message never appears), a tool or the cluster, whatever the selection.
func TestProfileScriptDeploymentListRefusals(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	good := privateValues
	tests := []struct {
		name    string
		list    func(t *testing.T) string
		wantOut string
	}{
		{"an empty element between two files", func(t *testing.T) string {
			t.Helper()
			return good(t) + "::" + good(t)
		}, "DRYDOCK_VALUES has an empty element"},
		{"a leading separator", func(t *testing.T) string {
			t.Helper()
			return ":" + good(t)
		}, "DRYDOCK_VALUES has an empty element"},
		{"a trailing separator", func(t *testing.T) string {
			t.Helper()
			return good(t) + ":"
		}, "DRYDOCK_VALUES has an empty element"},
		{"only a separator", func(*testing.T) string { return ":" }, "DRYDOCK_VALUES has an empty element"},
		{"a relative first element", func(*testing.T) string { return "values.yaml" }, "must be an absolute path"},
		{"a relative later element", func(t *testing.T) string {
			t.Helper()
			return good(t) + ":values.yaml"
		}, "must be an absolute path"},
		{"stdin", func(t *testing.T) string {
			t.Helper()
			return good(t) + ":-"
		}, "must be an absolute path"},
		{"a URL", func(*testing.T) string { return "https://example.test/values.yaml" }, "must be an absolute path"},
		{"a home-relative path", func(*testing.T) string { return "~/values.yaml" }, "must be an absolute path"},
		{"a comma in a path", func(t *testing.T) string {
			t.Helper()
			return filepath.Join(plainTempDir(t), "a,b.yaml")
		}, "holds a comma"},
		{"a comma in a later path", func(t *testing.T) string {
			t.Helper()
			return good(t) + ":" + filepath.Join(plainTempDir(t), "a,-")
		}, "holds a comma"},
		{"seventeen files", func(t *testing.T) string {
			t.Helper()
			one := good(t) // each element is valid, so only the count refuses
			return strings.TrimSuffix(strings.Repeat(one+":", 17), ":")
		}, "names more than 16 files"},
	}
	for _, selection := range []string{"mock", "anthropic", "openrouter", "anthropic,openrouter", "bedrock", "bedrock,openrouter"} {
		for _, tt := range tests {
			t.Run(selection+": "+tt.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				// No key at all: a run that got as far as the keyring would stop on its absence instead.
				env := []string{"DRYDOCK_VALUES=" + tt.list(t)}
				if strings.HasPrefix(selection, "bedrock") {
					env = awsEnv(env...)
				}
				res := s.run(t, script, env, selection)
				assert.Equal(t, 2, res.exit, res.output)
				assert.Contains(t, res.output, tt.wantOut)
				assert.Contains(t, res.output, "docs/")
				assert.NotContains(t, res.output, "API_KEY", "the keyring was not asked")
				assert.Empty(t, s.allCalls(t), "no kubectl or helm call")
				assert.NotContains(t, res.output, "applying the deployment")
			})
		}
	}
}

// TestProfileScriptDeploymentFileLocation: where a deployment file may live under a selection that does not
// name bedrock. A file in no git work tree passes; one in a work tree, this repository included, passes only
// when git tracks it there (modified or not); the integrity checks hold for every file.
func TestProfileScriptDeploymentFileLocation(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	body := []byte("providers: {}\n")
	// repoFile writes dir/rel in a fresh repository at dir and returns the physical path.
	repoFile := func(t *testing.T, rel string) (path, repo string) {
		t.Helper()
		repo, err := filepath.EvalSymlinks(plainTempDir(t))
		require.NoError(t, err)
		runGit(t, repo, "init", "-q")
		path = filepath.Join(repo, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, body, 0o600))
		return path, repo
	}
	// inRoot writes rel under the sandbox's own repository.
	inRoot := func(t *testing.T, s *sandbox, rel string) string {
		t.Helper()
		path := filepath.Join(s.root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, body, 0o600))
		return path
	}
	accepted := []struct {
		name  string
		setup func(t *testing.T, s *sandbox) string
	}{
		{"outside every work tree", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			return privateValues(t)
		}},
		{"tracked in another work tree", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			path, repo := repoFile(t, "team/values.yaml")
			runGit(t, repo, "add", "--", "team/values.yaml")
			runGit(t, repo, "commit", "-q", "-m", "add")
			return path
		}},
		{"tracked in this repository", func(t *testing.T, s *sandbox) string {
			t.Helper()
			path := inRoot(t, s, "examples/deployment.yaml")
			runGit(t, s.root, "add", "--", "examples/deployment.yaml")
			return path
		}},
		{"tracked and modified", func(t *testing.T, s *sandbox) string {
			t.Helper()
			path := inRoot(t, s, "examples/deployment.yaml")
			runGit(t, s.root, "add", "--", "examples/deployment.yaml")
			require.NoError(t, os.WriteFile(path, []byte("providers: {}\nmodels: {}\n"), 0o600))
			return path
		}},
		{"tracked in another work tree, with a name that is a glob", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			path, repo := repoFile(t, "team/[v]*.yaml")
			runGit(t, repo, "--literal-pathspecs", "add", "--", "team/[v]*.yaml")
			return path
		}},
		{"tracked in a submodule that this repository tracks", func(t *testing.T, s *sandbox) string {
			t.Helper()
			inner, err := filepath.EvalSymlinks(plainTempDir(t))
			require.NoError(t, err)
			runGit(t, inner, "init", "-q")
			require.NoError(t, os.WriteFile(filepath.Join(inner, "v.yaml"), body, 0o600))
			runGit(t, inner, "add", "--", "v.yaml")
			runGit(t, inner, "commit", "-q", "-m", "add")
			sha := strings.TrimSpace(gitOut(t, inner, "rev-parse", "HEAD"))
			require.NoError(t, os.MkdirAll(filepath.Join(s.root, "vendor"), 0o750))
			runGit(t, s.root, "clone", "-q", inner, "vendor/inner")
			runGit(t, s.root, "update-index", "--add", "--cacheinfo", "160000,"+sha+",vendor/inner")
			return filepath.Join(s.root, "vendor", "inner", "v.yaml")
		}},
	}
	refused := []struct {
		name    string
		setup   func(t *testing.T, s *sandbox) string
		wantOut string
	}{
		{"a relative path", func(*testing.T, *sandbox) string { return "values.yaml" }, "must be an absolute path"},
		{"a missing file", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			return filepath.Join(plainTempDir(t), "absent.yaml")
		}, "absent.yaml does not exist"},
		{"a directory", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			return plainTempDir(t)
		}, "does not exist"},
		{"a link to a good file", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			link := filepath.Join(plainTempDir(t), "values.yaml")
			require.NoError(t, os.Symlink(privateValues(t), link))
			return link
		}, "is a symbolic link"},
		{"a link to a tracked file", func(t *testing.T, s *sandbox) string {
			t.Helper()
			path := inRoot(t, s, "examples/deployment.yaml")
			runGit(t, s.root, "add", "--", "examples/deployment.yaml")
			link := filepath.Join(plainTempDir(t), "values.yaml")
			require.NoError(t, os.Symlink(path, link))
			return link
		}, "is a symbolic link"},
		{"a file another user owns", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			return foreignFile(t)
		}, "is not owned by you"},
		{"a file its group can write", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			path := privateValues(t)
			require.NoError(t, os.Chmod(path, 0o660)) //nolint:gosec // made unsafe on purpose
			return path
		}, "is writable by its group or by others"},
		{"a tracked file that others can write", func(t *testing.T, s *sandbox) string {
			t.Helper()
			path := inRoot(t, s, "examples/deployment.yaml")
			runGit(t, s.root, "add", "--", "examples/deployment.yaml")
			require.NoError(t, os.Chmod(path, 0o606)) //nolint:gosec // made unsafe on purpose
			return path
		}, "is writable by its group or by others"},
		{"untracked in another work tree", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			path, _ := repoFile(t, "team/values.yaml")
			return path
		}, "git does not track it"},
		{"an untracked file named like a tracked directory", func(t *testing.T, s *sandbox) string {
			t.Helper()
			inRoot(t, s, "cfg/x.yaml")
			runGit(t, s.root, "add", "--", "cfg/x.yaml")
			require.NoError(t, os.RemoveAll(filepath.Join(s.root, "cfg")))
			return inRoot(t, s, "cfg")
		}, "git does not track it"},
		{"a regular file where git tracks a link", func(t *testing.T, s *sandbox) string {
			t.Helper()
			path := filepath.Join(s.root, "l.yaml")
			require.NoError(t, os.Symlink("target", path))
			runGit(t, s.root, "add", "--", "l.yaml")
			require.NoError(t, os.Remove(path))
			return inRoot(t, s, "l.yaml")
		}, "git does not track it"},
		{"a regular file where git tracks a submodule", func(t *testing.T, s *sandbox) string {
			t.Helper()
			mod := filepath.Join(s.root, "mod")
			require.NoError(t, os.MkdirAll(mod, 0o750))
			runGit(t, mod, "init", "-q")
			runGit(t, mod, "commit", "-q", "--allow-empty", "-m", "init")
			runGit(t, s.root, "add", "--", "mod")
			require.NoError(t, os.RemoveAll(mod))
			return inRoot(t, s, "mod")
		}, "git does not track it"},
		{"a file in a nested repository that this repository does not track", func(t *testing.T, s *sandbox) string {
			t.Helper()
			nested := filepath.Join(s.root, "cache", "n")
			require.NoError(t, os.MkdirAll(nested, 0o750))
			runGit(t, nested, "init", "-q")
			path := filepath.Join(nested, "e.yaml")
			require.NoError(t, os.WriteFile(path, body, 0o600))
			runGit(t, nested, "add", "--", "e.yaml")
			return path
		}, "does not track it as a submodule"},
		{"a tracked directory replaced by a link to a directory outside", func(t *testing.T, s *sandbox) string {
			t.Helper()
			inRoot(t, s, "sub/y.yaml")
			runGit(t, s.root, "add", "--", "sub/y.yaml")
			outside := plainTempDir(t)
			require.NoError(t, os.WriteFile(filepath.Join(outside, "y.yaml"), body, 0o600))
			require.NoError(t, os.Rename(filepath.Join(s.root, "sub"), filepath.Join(s.root, "sub.bak")))
			require.NoError(t, os.Symlink(outside, filepath.Join(s.root, "sub")))
			return filepath.Join(s.root, "sub", "y.yaml")
		}, "not in the same git work tree"},
		{"a tracked file reached through a link from outside every work tree", func(t *testing.T, s *sandbox) string {
			t.Helper()
			path := inRoot(t, s, "examples/deployment.yaml")
			runGit(t, s.root, "add", "--", "examples/deployment.yaml")
			link := filepath.Join(plainTempDir(t), "examples")
			require.NoError(t, os.Symlink(filepath.Dir(path), link))
			return filepath.Join(link, "deployment.yaml")
		}, "not in the same git work tree"},
		{"untracked in this repository", func(t *testing.T, s *sandbox) string {
			t.Helper()
			return inRoot(t, s, "examples/deployment.yaml")
		}, "git does not track it"},
		{"ignored in this repository", func(t *testing.T, s *sandbox) string {
			t.Helper()
			require.NoError(t, os.WriteFile(filepath.Join(s.root, ".gitignore"), []byte("ignored.yaml\n"), 0o600))
			return inRoot(t, s, "ignored.yaml")
		}, "git does not track it"},
		{"ignored in another work tree", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			path, repo := repoFile(t, "ignored.yaml")
			require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("ignored.yaml\n"), 0o600))
			return path
		}, "git does not track it"},
		{"a name that only a glob would match", func(t *testing.T, s *sandbox) string {
			t.Helper()
			// examples/deployment.yaml is tracked and matches the pattern [d]*.yaml, which is only a name here.
			inRoot(t, s, "examples/deployment.yaml")
			runGit(t, s.root, "add", "--", "examples/deployment.yaml")
			return inRoot(t, s, "examples/[d]*.yaml")
		}, "git does not track it"},
		{"a directory with a .git file git cannot read", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			dir, err := filepath.EvalSymlinks(plainTempDir(t))
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: /nonexistent/drydock-test\n"), 0o600))
			path := filepath.Join(dir, "values.yaml")
			require.NoError(t, os.WriteFile(path, body, 0o600))
			return path
		}, "git could not tell whether"},
	}
	for _, selection := range []string{"mock", "anthropic,openrouter"} {
		for _, tt := range accepted {
			t.Run(selection+": accepts "+tt.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				values := tt.setup(t, s)
				res := s.run(t, script, selectionEnv(selection, "DRYDOCK_VALUES="+values), selection)
				require.Equal(t, 0, res.exit, res.output)
				physical, err := filepath.EvalSymlinks(values)
				require.NoError(t, err)
				assert.Equal(t, []string{selectionArgv(s, selection, physical)}, s.helmCalls(t), "Helm is given the physical path")
				assert.NotContains(t, res.output, "providers", "the file's contents are never printed")
			})
		}
		for _, tt := range refused {
			t.Run(selection+": refuses "+tt.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				values := tt.setup(t, s)
				res := s.run(t, script, selectionEnv(selection, "DRYDOCK_VALUES="+values), selection)
				wantExit := 1
				if strings.HasPrefix(values, "values.yaml") {
					wantExit = 2
				}
				assert.Equal(t, wantExit, res.exit, res.output)
				assert.Contains(t, res.output, tt.wantOut)
				assert.Contains(t, res.output, "docs/openrouter.md")
				assert.Empty(t, s.allCalls(t), "no kubectl or helm call before the checks pass")
				assert.NotContains(t, res.output, "providers", "the file's contents are never printed")
				assert.NotContains(t, res.output, " ready")
			})
		}
	}
	t.Run("the second file of a list gets the whole check", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		bad := inRoot(t, s, "examples/untracked.yaml")
		res := s.run(t, script, selectionEnv("mock", "DRYDOCK_VALUES="+privateValues(t)+":"+bad), "mock")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "private values file "+bad+" is inside the git work tree")
		assert.Empty(t, s.allCalls(t))
	})
	t.Run("a tracked file and a file outside every work tree, in one list", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		tracked := inRoot(t, s, "examples/deployment.yaml")
		runGit(t, s.root, "add", "--", "examples/deployment.yaml")
		outside := privateValues(t)
		res := s.run(t, script, selectionEnv("anthropic", "DRYDOCK_VALUES="+tracked+":"+outside), "anthropic")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{selectionArgv(s, "anthropic", tracked, outside)}, s.helmCalls(t))
	})
	t.Run("without git it refuses before any tool runs", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		s.useMutableSystemBin(t)
		require.NoError(t, os.Remove(filepath.Join(s.sys, "git")))
		res := s.run(t, script, selectionEnv("mock", "DRYDOCK_VALUES="+privateValues(t)), "mock")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "git not found")
		assert.Empty(t, s.allCalls(t))
	})
}

// TestProfileScriptBedrockKeepsItsLocationRule: under any selection that names bedrock every file must stay
// outside the repository and every git work tree, tracked or not, and a list is judged file by file.
func TestProfileScriptBedrockKeepsItsLocationRule(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	body := []byte("providers: {}\n")
	tracked := []struct {
		name    string
		setup   func(t *testing.T, s *sandbox) string
		wantOut string
	}{
		{"tracked in this repository", func(t *testing.T, s *sandbox) string {
			t.Helper()
			path := filepath.Join(s.root, "examples", "deployment.yaml")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
			require.NoError(t, os.WriteFile(path, body, 0o600))
			runGit(t, s.root, "add", "--", "examples/deployment.yaml")
			return path
		}, "is inside the repository"},
		{"untracked in this repository", func(t *testing.T, s *sandbox) string {
			t.Helper()
			path := filepath.Join(s.root, "deployment.yaml")
			require.NoError(t, os.WriteFile(path, body, 0o600))
			return path
		}, "is inside the repository"},
		{"tracked in another work tree", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			repo, err := filepath.EvalSymlinks(plainTempDir(t))
			require.NoError(t, err)
			runGit(t, repo, "init", "-q")
			path := filepath.Join(repo, "values.yaml")
			require.NoError(t, os.WriteFile(path, body, 0o600))
			runGit(t, repo, "add", "--", "values.yaml")
			runGit(t, repo, "commit", "-q", "-m", "add")
			return path
		}, "keep it outside every git repository"},
		{"untracked in another work tree", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			repo, err := filepath.EvalSymlinks(plainTempDir(t))
			require.NoError(t, err)
			runGit(t, repo, "init", "-q")
			path := filepath.Join(repo, "values.yaml")
			require.NoError(t, os.WriteFile(path, body, 0o600))
			return path
		}, "keep it outside every git repository"},
	}
	for _, selection := range []string{"bedrock", "bedrock,openrouter"} {
		for _, tt := range tracked {
			t.Run(selection+": refuses "+tt.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				res := s.run(t, script, selectionEnv(selection, "DRYDOCK_VALUES="+tt.setup(t, s)), selection)
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, tt.wantOut)
				assert.NotContains(t, res.output, "git does not track it", "the tracked-file rule is not bedrock's")
				assert.Contains(t, res.output, "docs/bedrock.md")
				assert.Empty(t, s.allCalls(t))
				s.assertNoCanary(t, res.output)
			})
			t.Run(selection+": refuses "+tt.name+" as the second file of a list", func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				res := s.run(t, script, selectionEnv(selection, "DRYDOCK_VALUES="+privateValues(t)+":"+tt.setup(t, s)), selection)
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, tt.wantOut)
				assert.Empty(t, s.allCalls(t))
			})
		}
		t.Run(selection+": a list of files outside every work tree is applied in order", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			first, second := privateValues(t), privateValues(t)
			res := s.run(t, script, selectionEnv(selection, "DRYDOCK_VALUES="+first+":"+second), selection)
			require.Equal(t, 0, res.exit, res.output)
			assert.Equal(t, []string{selectionArgv(s, selection, first, second)}, s.helmCalls(t))
		})
	}
}

// TestProfileScriptDeploymentFileComma: Helm's -f splits its value at commas, and a piece that no check saw
// (one named - reads stdin) would reach it. A comma in a typed path is refused with the list (see
// TestProfileScriptDeploymentListRefusals); a comma only in the physical path, reached through a link in a
// directory, is refused when the path is resolved; bedrock's default path is held to the same rule. All exit 2
// before any tool, the keyring or the cluster.
func TestProfileScriptDeploymentFileComma(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	for _, selection := range []string{"mock", "anthropic", "bedrock", "openrouter", "anthropic,openrouter", "bedrock,openrouter"} {
		t.Run(selection+": a comma only in the physical path", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			base, err := filepath.EvalSymlinks(plainTempDir(t))
			require.NoError(t, err)
			commaDir := filepath.Join(base, "dir,with")
			require.NoError(t, os.MkdirAll(commaDir, 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(commaDir, "values.yaml"), []byte("providers: {}\n"), 0o600))
			require.NoError(t, os.Symlink(commaDir, filepath.Join(base, "ln")))
			typed := filepath.Join(base, "ln", "values.yaml")
			res := s.run(t, script, selectionEnv(selection, "DRYDOCK_VALUES="+typed), selection)
			assert.Equal(t, 2, res.exit, res.output)
			assert.Contains(t, res.output, "resolves to "+filepath.Join(commaDir, "values.yaml")+", which holds a comma")
			assert.Empty(t, s.allCalls(t), "no kubectl or helm call")
			assert.Empty(t, s.helmCalls(t))
		})
	}
	t.Run("bedrock's default path holds a comma", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		lib := filepath.Join(s.root, "hack", "lib.sh")
		data, err := os.ReadFile(lib) //nolint:gosec // the sandbox's own file
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(lib, append(data, []byte("\npasswd_home() { printf '%s\\n' '/nonexistent/h,ome'; }\n")...), 0o600)) //nolint:gosec // the sandbox's own file
		res := s.run(t, script, awsEnv(), "bedrock")
		assert.Equal(t, 2, res.exit, res.output)
		assert.Contains(t, res.output, "/nonexistent/h,ome/.config/drydock/values.yaml' holds a comma")
		assert.Empty(t, s.allCalls(t))
	})
}

// TestProfileScriptDeploymentFilesAreJudgedBeforeTheCluster: under every selection but bedrock the file checks
// run right after the list is split, before the kubeconfig (which reads the cluster's trust under existing
// and disposable platforms) and before the keyring, so a bad file wins over a missing key and the cluster is
// never reached. The kind stub records that it ran.
func TestProfileScriptDeploymentFilesAreJudgedBeforeTheCluster(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	recording := "#!/bin/sh\ntouch \"$STUB_DIR/kind.called\"\n" + strings.TrimPrefix(kindStub, "#!/bin/sh\n")
	for _, selection := range []string{"mock", "anthropic", "openrouter", "anthropic,openrouter"} {
		t.Run(selection+": an untracked file in the repository, with no key", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			s.setTool(t, "kind", recording)
			bad := filepath.Join(s.root, "deployment.yaml")
			require.NoError(t, os.WriteFile(bad, []byte("providers: {}\n"), 0o600))
			res := s.run(t, script, []string{"DRYDOCK_VALUES=" + bad}, selection)
			assert.Equal(t, 1, res.exit, res.output)
			assert.Contains(t, res.output, "git does not track it")
			assert.NotContains(t, res.output, "API_KEY", "the keyring was not asked")
			assert.NoFileExists(t, filepath.Join(s.stubDir, "kind.called"), "the cluster's kubeconfig was not generated")
			assert.Empty(t, s.allCalls(t))
		})
		t.Run(selection+": control, a good file reaches the kubeconfig", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			s.setTool(t, "kind", recording)
			res := s.run(t, script, selectionEnv(selection, "DRYDOCK_VALUES="+privateValues(t)), selection)
			require.Equal(t, 0, res.exit, res.output)
			assert.FileExists(t, filepath.Join(s.stubDir, "kind.called"))
		})
	}
}

// TestProfileScriptDeploymentFileDubiousOwnership: git refuses a repository that another user owns, and the
// run refuses with it, whatever the selection. The sandbox cannot chown, so git is wrapped to behave as git
// does for such a repository (its own GIT_TEST_ASSUME_DIFFERENT_OWNER, which makes the real "dubious
// ownership" error) for a directory named dubious-owner, and as itself everywhere else.
func TestProfileScriptDeploymentFileDubiousOwnership(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	wrapper := "#!/bin/sh\nfor a in \"$@\"; do case \"$a\" in */dubious-owner|*/dubious-owner/*) export GIT_TEST_ASSUME_DIFFERENT_OWNER=1 ;; esac; done\nexec " + realGit + " \"$@\"\n"
	trackedIn := func(t *testing.T, parent string) string {
		t.Helper()
		base, evalErr := filepath.EvalSymlinks(plainTempDir(t))
		require.NoError(t, evalErr)
		repo := filepath.Join(base, parent)
		require.NoError(t, os.MkdirAll(repo, 0o750))
		runGit(t, repo, "init", "-q")
		path := filepath.Join(repo, "values.yaml")
		require.NoError(t, os.WriteFile(path, []byte("providers: {}\n"), 0o600))
		runGit(t, repo, "add", "--", "values.yaml")
		return path
	}
	for _, selection := range []string{"mock", "openrouter", "anthropic,openrouter", "bedrock"} {
		t.Run(selection, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			s.useMutableSystemBin(t)
			gitPath := filepath.Join(s.sys, "git")
			require.NoError(t, os.Remove(gitPath))
			require.NoError(t, os.WriteFile(gitPath, []byte(wrapper), 0o700)) //nolint:gosec // the sandbox's own wrapper must run
			res := s.run(t, script, selectionEnv(selection, "DRYDOCK_VALUES="+trackedIn(t, "dubious-owner")), selection)
			assert.Equal(t, 1, res.exit, res.output)
			assert.Contains(t, res.output, "git could not tell whether")
			assert.Contains(t, res.output, "dubious ownership")
			assert.Empty(t, s.allCalls(t))
			if selection != "bedrock" { // bedrock refuses every work tree, so it proves nothing about the wrapper
				control := s.run(t, script, selectionEnv(selection, "DRYDOCK_VALUES="+trackedIn(t, "plain")), selection)
				assert.Equal(t, 0, control.exit, "the same wrapper accepts a tracked file in a repository it does not mark: %s", control.output)
			}
		})
	}
}
