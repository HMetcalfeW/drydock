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
	"strconv"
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
// absent; STUB_FILTER_ROLLOUT_FAIL makes the rollout wait of the gateway's filter fail. The read of the agents,
// their templates and their models answers, at its Nth call, the file state.N of the stub directory or the last one
// before it (writeStates); with no such file, every agent of the dry run, Ready on the one revision it had before,
// unless STUB_NOT_READY (separated by spaces) names it. STUB_STATE_FAIL (call numbers, separated by spaces) and
// STUB_STATE_FAIL_FROM (the first of all further ones) make it fail with STUB_STATE_ERROR on stderr.
// STUB_GW_PROGRAMMED_FIRST overrides the
// first `get gateway inference-gateway` reply before subsequent calls return STUB_GW_PROGRAMMED
// (default "1 True 1"); STUB_SVC_TYPE, STUB_SVC_PORTS and STUB_SVC_EXTERNAL_IPS set the fields of
// the combined `get svc inference-gateway` jsonpath reply (the ports default to 8080 and 8081, the listener the
// decision models need); STUB_SVC_FAIL makes that Service lookup
// fail. After Helm, profile.sh lists every AgentgatewayModel in the namespace (get agentgatewaymodel
// -o jsonpath={range .items[*]}...): STUB_CLUSTER_MODELS, separated by spaces, one per output line, is the
// answer (the sandbox's run sets it to the models the dry run declares unless the test sets it), and
// STUB_CLUSTER_DELETING_MODELS are further ones that carry a deletionTimestamp (STUB_DELETING_GONE_AFTER=N makes
// them vanish after the Nth listing: a finalizer that finished), and STUB_MODELS_FAIL makes that listing fail.
// STUB_DISPOSABLE_CM is the disposable-cluster marker an existing or disposable platform asks for: unset is none.
// A lookup of a Secret by name (get secret NAME --ignore-not-found -o name) finds it, unless STUB_ABSENT_SECRETS
// (separated by spaces) names it; STUB_SECRET_LOOKUP_FAIL makes every such lookup fail.
const kubectlStub = `#!/usr/bin/env bash
printf '%s\n' "$*" >> "$STUB_DIR/kubectl.argv"
printf 'kubectl %s\n' "$*" >> "$STUB_DIR/all.argv"
case "$*" in
  "get crd "*)
    case " ${STUB_MISSING_CRD-} " in *" $3 "*) exit 1 ;; esac
    exit 0 ;;
  *"get configmap drydock-e2e-disposable"*)
    [ -z "${STUB_DISPOSABLE_CM-}" ] || printf '%s\n' "$STUB_DISPOSABLE_CM"
    exit 0 ;;
  *"get secret "*" --ignore-not-found -o name")
    [ -z "${STUB_SECRET_LOOKUP_FAIL-}" ] || { echo "Error from server (Forbidden): secrets is forbidden" >&2; exit 1; }
    case " ${STUB_ABSENT_SECRETS-} " in *" $5 "*) exit 0 ;; esac
    printf 'secret/%s\n' "$5"
    exit 0 ;;
  "-n kagent rollout status deployment/orchestration-filter "*)
    [ -z "${STUB_FILTER_ROLLOUT_FAIL-}" ] || exit 1
    exit 0 ;;
  "-n kagent get agents.api.kagent.dev,"*)
    n=$(( $(cat "$STUB_DIR/state.reads" 2>/dev/null || echo 0) + 1 ))
    echo "$n" > "$STUB_DIR/state.reads"
    failed=""
    case " ${STUB_STATE_FAIL-} " in *" $n "*) failed=1 ;; esac
    [ -z "${STUB_STATE_FAIL_FROM-}" ] || [ "$n" -lt "$STUB_STATE_FAIL_FROM" ] || failed=1
    [ -z "$failed" ] || { printf '%s\n' "${STUB_STATE_ERROR-Unable to connect to the server}" >&2; exit 1; }
    i=$n
    while [ "$i" -gt 0 ]; do
      [ ! -f "$STUB_DIR/state.$i" ] || { cat "$STUB_DIR/state.$i"; exit 0; }
      i=$((i - 1))
    done
    printf '%s' "${STUB_DRYRUN_JSON-}" |
      "${0%/*}/jq" -r '((.chart.values.agents // {}) * (.config.agents // {})) | to_entries[] | select(.value != null) | .key' |
      while IFS= read -r a; do
        ready=True
        case " ${STUB_NOT_READY-} " in *" $a "*) ready=False ;; esac
        printf 'Agent|%s|uid-a|1|1|r1|r1|%s|\nAgentTemplate|%s|uid-t|1|||||claude-opus-5-6\n' "$a" "$ready" "$a"
      done
    printf 'ModelConfig|claude-opus-5-6|uid-m|1|||||\n'
    exit 0 ;;
  *"get agentgatewaymodel -o jsonpath={range"*)
    [ -z "${STUB_MODELS_FAIL-}" ] || exit 1
    set -f
    n=$(( $(cat "$STUB_DIR/models.listings" 2>/dev/null || echo 0) + 1 ))
    echo "$n" > "$STUB_DIR/models.listings"
    for m in ${STUB_CLUSTER_MODELS-}; do printf '%s\t\n' "$m"; done
    if [ -z "${STUB_DELETING_GONE_AFTER-}" ] || [ "$n" -le "$STUB_DELETING_GONE_AFTER" ]; then
      for m in ${STUB_CLUSTER_DELETING_MODELS-}; do printf '%s\t2026-12-20T00:00:00Z\n' "$m"; done
    fi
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
    printf '%s\n%s\n%s\nEND\n' "${STUB_SVC_TYPE-ClusterIP}" "${STUB_SVC_PORTS-8080 8081}" "${STUB_SVC_EXTERNAL_IPS-}" ;;
  *"conditions[?"*) echo True ;;
esac
exit 0
`

// helmStub records its argv (helm.argv and the shared all.argv). STUB_HELM_FAIL makes the upgrade fail. The
// two other calls profile.sh makes are recorded apart (helm.get.argv, helm.dry.argv; and all.argv as
// helm-get-values and helm-dry-run, so the one-upgrade assertions and the order of the calls stay as they were).
// `get values drydock -n drydock-inference -o json`, the read of the release's user-supplied values, is answered
// the way a release does: STUB_RELEASE_VALUES is the JSON it prints (by default null, which is what Helm prints
// for a release with no user values), STUB_RELEASE_ABSENT is a release that does not exist yet (Helm's
// "release: not found" on stderr, exit 1), and STUB_RELEASE_FAIL is any other failure, whose stderr carries a
// canary that no output may show. STUB_RELEASE_STDERR, when set (even to the empty string), is the whole stderr of
// a failed read, printed as is, exit 1.
// `install drydock CHART --namespace drydock-inference --dry-run=client -o json -f ...`, the offline dry run,
// prints STUB_DRYRUN_JSON (the sandbox's run derives one from the selection unless the test sets it), and
// STUB_DRYRUN_FAIL makes it refuse with a Helm-shaped message that carries a canary.
// A -f argument that is the carry file (the private directory's carry.json) is recorded as CARRY, and its content
// is kept in carry.seen, so a test sees what was carried whatever the private directory is called.
const helmStub = `#!/usr/bin/env bash
args=()
for a in "$@"; do
  case "$a" in
    */carry.json) cp "$a" "$STUB_DIR/carry.seen"; a=CARRY ;;
  esac
  args+=("$a")
done
joined="${args[*]}"
case "$1 $2" in
  "get values")
    printf '%s\n' "$joined" >> "$STUB_DIR/helm.get.argv"
    printf 'helm-get-values %s\n' "$joined" >> "$STUB_DIR/all.argv"
    [ "$joined" = "get values drydock -n drydock-inference -o json" ] || exit 1
    [ -z "${STUB_RELEASE_FAIL-}" ] || { echo "Error: Kubernetes cluster unreachable: RELEASE-ERROR-CANARY" >&2; exit 1; }
    [ -z "${STUB_RELEASE_STDERR+x}" ] || { printf '%s' "$STUB_RELEASE_STDERR" >&2; exit 1; }
    [ -z "${STUB_RELEASE_ABSENT-}" ] || { echo "Error: release: not found" >&2; exit 1; }
    printf '%s\n' "${STUB_RELEASE_VALUES-null}"
    exit 0 ;;
  "install drydock")
    printf '%s\n' "$joined" >> "$STUB_DIR/helm.dry.argv"
    printf 'helm-dry-run %s\n' "$joined" >> "$STUB_DIR/all.argv"
    case "$joined" in *" --dry-run=client -o json"*) ;; *) exit 1 ;; esac
    [ -z "${STUB_DRYRUN_FAIL-}" ] || { printf "Error: INSTALLATION FAILED: values don't meet the specifications of the schema(s): DRYRUN-ERROR-CANARY\n" >&2; exit 1; }
    printf '%s\n' "${STUB_DRYRUN_JSON-}"
    exit 0 ;;
esac
printf '%s\n' "$joined" >> "$STUB_DIR/helm.argv"
printf 'helm %s\n' "$joined" >> "$STUB_DIR/all.argv"
[ -z "${STUB_HELM_FAIL-}" ] || exit 1
exit 0
`

// stubbedTools are kept out of systemBin. kubectl and helm reach a test only as stubs: a runner image
// that ships a real one would otherwise run it, or hide a "missing" case. git is re-added below as
// the binary LookPath resolves.
var stubbedTools = map[string]bool{"kubectl": true, "helm": true, "git": true}

var sharedSystemBin string

// sharedDeployment is a deployment file every run of a selection that names openrouter gets by default: the
// openrouter profile is wiring only, so with no file the script refuses (TestProfileScriptOpenRouterNeedsADeploymentFile).
// It is read, never written, so the tests share it; a test that wants another sets DRYDOCK_VALUES itself.
var sharedDeployment string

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
	valuesDir, err := os.MkdirTemp("", "drydock-profiles-values-*")
	if err != nil {
		_ = os.RemoveAll(dir)
		fmt.Fprintf(os.Stderr, "create shared deployment file: %v\n", err)
		os.Exit(1)
	}
	if valuesDir, err = filepath.EvalSymlinks(valuesDir); err != nil { // the script resolves links; macOS's temp directory is one
		_ = os.RemoveAll(dir)
		fmt.Fprintf(os.Stderr, "resolve shared deployment file: %v\n", err)
		os.Exit(1)
	}
	sharedDeployment = filepath.Join(valuesDir, "deployment.yaml")
	if err := os.WriteFile(sharedDeployment, []byte("providers: {}\n"), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		_ = os.RemoveAll(valuesDir)
		fmt.Fprintf(os.Stderr, "write shared deployment file: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.Chmod(dir, 0o700) //nolint:gosec // restore write bit to remove temp directory
	_ = os.RemoveAll(dir)
	_ = os.RemoveAll(valuesDir)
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
		"INFERENCE_PROFILE", "DRYDOCK_PLATFORM", "DRYDOCK_KUBECONFIG", "DRYDOCK_DISPOSABLE_TRUST_FILE", "DRYDOCK_DISPOSABLE_TRUST_SHA256", "DRYDOCK_KAGENT_CONFIG", "DRYDOCK_EXISTING_ADMIN_RECIPE":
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
	if script == "hack/profile.sh" && len(args) == 1 {
		cmd.Env = withClusterStubs(cmd.Env, args[0])
	}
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

// envValue is the last value the list gives NAME, and whether it gives one.
func envValue(env []string, name string) (string, bool) {
	value, found := "", false
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			value, found = v, true
		}
	}
	return value, found
}

// chartDefaults are the values a bare `helm install` of the chart renders, as the dry run's .chart.values:
// the mock provider and the three claude-* names on it, and the sample agent.
const chartDefaults = `{"providers":{"mock":{"type":"mock"}},` +
	`"models":{"claude-opus-5-6":{"provider":"mock"},"claude-sonnet-5-5":{"provider":"mock"},"claude-haiku-5-5":{"provider":"mock"}},` +
	`"agents":{"sample":{"harness":"kagent","models":[{"use":"claude-opus-5-6"}]}}}`

// dryRunOf is what `helm install --dry-run=client -o json` prints for the user values CONFIG (a JSON
// object), as far as profile.sh reads it.
func dryRunOf(config string) string {
	return `{"name":"drydock","chart":{"values":` + chartDefaults + `},"config":` + config + `}`
}

// selectionConfig is the user values a selection comes to (its profile files, no deployment file), where
// orModels are the OpenRouter models some deployment file declares: the Claude backend repoints the three
// claude-* names to itself, mock adds the decision model, openrouter adds its provider and the models.
func selectionConfig(selection string, orModels []string) string {
	providers := map[string]any{}
	models := map[string]any{}
	for _, name := range strings.Split(selection, ",") {
		switch name {
		case "anthropic", "bedrock":
			providers[name] = map[string]any{"type": name}
			for _, m := range modelNames {
				models[m] = map[string]any{"provider": name}
			}
		case "mock":
			models["jev-1-14"] = map[string]any{"provider": "mock", "api": "decisions"}
		case "openrouter":
			providers[name] = map[string]any{"type": name}
			for _, m := range orModels {
				models[m] = map[string]any{"provider": "openrouter"}
			}
		}
	}
	out, err := json.Marshal(map[string]any{"providers": providers, "models": models})
	if err != nil {
		panic(err)
	}
	return string(out)
}

// declaredModels are the model keys a dry run's values come to that are not null: the chart's defaults with
// the user values laid over them, as profile.sh reads them (an independent merge of the same two objects).
func declaredModels(dryRun string) []string {
	var doc struct {
		Chart struct {
			Values struct{ Models map[string]any }
		}
		Config struct{ Models map[string]any }
	}
	if json.Unmarshal([]byte(dryRun), &doc) != nil {
		return nil
	}
	merged := map[string]any{}
	for k, v := range doc.Chart.Values.Models {
		merged[k] = v
	}
	for k, v := range doc.Config.Models {
		merged[k] = v
	}
	var names []string
	for k, v := range merged {
		if v != nil {
			names = append(names, k)
		}
	}
	slices.Sort(names)
	return names
}

// withClusterStubs adds what the stub cluster and the stub Helm answer for a run of profile.sh when the test
// gave no answer of its own: the dry run of the selection (STUB_OPENROUTER_MODELS, separated by spaces, are
// the OpenRouter models its deployment file declares) and the AgentgatewayModels the cluster then holds, which
// are the ones the dry run declares, plus STUB_CLUSTER_EXTRA_MODELS (separated by spaces).
func withClusterStubs(env []string, selection string) []string {
	if _, ok := envValue(env, "STUB_DRYRUN_JSON"); !ok {
		or, _ := envValue(env, "STUB_OPENROUTER_MODELS")
		env = append(env, "STUB_DRYRUN_JSON="+dryRunOf(selectionConfig(selection, strings.Fields(or))))
	}
	if _, ok := envValue(env, "STUB_CLUSTER_MODELS"); !ok {
		dry, _ := envValue(env, "STUB_DRYRUN_JSON")
		extra, _ := envValue(env, "STUB_CLUSTER_EXTRA_MODELS")
		env = append(env, "STUB_CLUSTER_MODELS="+strings.Join(append(declaredModels(dry), strings.Fields(extra)...), " "))
	}
	return env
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
		" --server-side=true --force-conflicts --reset-values" +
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
				assert.Equal(t, 2, agentReads(s.allCalls(t)), "read before the upgrade, then once after it")
				assert.Equal(t, agentRead, s.allCalls(t)[len(s.allCalls(t))-1], "the agent wait is last")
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
			env:      []string{"DRYDOCK_VALUES=" + sharedDeployment},
			args:     []string{"openrouter"},
			wantExit: 2,
			wantOut:  "OPENROUTER_API_KEY is required (unset or empty)",
		},
		{
			name:     "openrouter with empty key fails before any cluster call",
			env:      []string{"OPENROUTER_API_KEY=", "DRYDOCK_VALUES=" + sharedDeployment},
			args:     []string{"openrouter"},
			wantExit: 2,
			wantOut:  "OPENROUTER_API_KEY is required (unset or empty)",
		},
		{
			name:     "openrouter is not started by the other keys",
			env:      []string{"ANTHROPIC_API_KEY=" + secretValue, "DRYDOCK_VALUES=" + sharedDeployment},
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
			check: func(t *testing.T, s *sandbox, calls []string) {
				t.Helper()
				assert.Contains(t, calls, "-n drydock-inference get svc")
				assertNoAgentWait(t, s)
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
			check: func(t *testing.T, s *sandbox, calls []string) {
				t.Helper()
				assert.Contains(t, calls, "-n drydock-inference get svc")
				assertNoAgentWait(t, s)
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
			check: func(t *testing.T, s *sandbox, calls []string) {
				t.Helper()
				assert.Contains(t, calls, "-n drydock-inference get svc")
				assertNoAgentWait(t, s)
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
			check: func(t *testing.T, s *sandbox, calls []string) {
				t.Helper()
				assert.Contains(t, calls, "-n drydock-inference get svc")
				assertNoAgentWait(t, s)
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
			env:       []string{"STUB_NOT_READY=sample"},
			args:      []string{"mock"},
			wantExit:  1,
			wantOut:   "these agents are not Ready on it after 1s: sample (not Ready)",
			wantCalls: true,
			wantHelm:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			shortAgentWait(t, s, 1, 30, 1) // the case whose agent never gets ready waits this long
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
					assert.NotContains(t, c, "--set", "values come from the files, never from the command line")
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
	modelNames = []string{"claude-opus-5-6", "claude-sonnet-5-5", "claude-haiku-5-5"}
	dateSuffix = regexp.MustCompile(`claude-(opus-5-6|sonnet-5-5|haiku-5-5)-[0-9]`)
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
	assert.False(t, dateSuffix.MatchString("model: claude-opus-5-6"))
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
	return helmArgv(s, "bedrock") + " -f " + private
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
		assert.Contains(t, s.helmCalls(t)[0], " --reset-values ", "the release holds what this run declares")
		assert.NotContains(t, s.helmCalls(t)[0], "reuse", "nothing of the release's stored values is reused")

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
		assert.Equal(t, agentRead, all[len(all)-1])
		assert.Contains(t, res.output, "profile bedrock ready")
		assert.Contains(t, res.output, "billed to the AWS account")
		s.assertNoCanary(t, res.output)
		for _, c := range all {
			if strings.HasPrefix(c, "helm ") {
				assert.NotContains(t, c, "--set")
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

// modelsQuery is the one question profile.sh asks the cluster about models, after Helm: every AgentgatewayModel in
// the namespace, to find one the values of the run do not declare. It asks nothing before Helm.
const modelsQuery = `-n drydock-inference get agentgatewaymodel -o jsonpath={range .items[*]}{.metadata.name}{"\t"}{.metadata.deletionTimestamp}{"\n"}{end}`

const openrouterReady = "profile openrouter ready; requests to its OpenRouter models are billed to the account whose key you stored"

// conditionCall is the recorded kubectl line that reads one condition of one AgentgatewayModel.
func conditionCall(model, condition string) string {
	return "-n drydock-inference get agentgatewaymodel " + model + " -o jsonpath={.status.parents[*].conditions[?(@.type=='" + condition + "')].status}"
}

// openrouterEnv is a run of the openrouter profile: the key, the OpenRouter models (separated by
// spaces) the stub cluster reports, and the shared deployment file (an extra DRYDOCK_VALUES replaces it).
func openrouterEnv(models string, extra ...string) []string {
	return append([]string{"OPENROUTER_API_KEY=" + secretValue, "STUB_OPENROUTER_MODELS=" + models, "DRYDOCK_VALUES=" + sharedDeployment}, extra...)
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
		assert.Equal(t, []string{helmArgv(s, "openrouter") + " -f " + sharedDeployment}, s.helmCalls(t), "the profile, then the deployment file, no --set")
		assert.NotContains(t, s.helmCalls(t)[0], "--set")

		all := s.allCalls(t)
		secretAt := indexContaining(all, "create secret generic openrouter-api-key")
		helmAt := indexPrefix(all, "helm ")
		queryAt := indexOf(all, "kubectl "+modelsQuery)
		require.GreaterOrEqual(t, secretAt, 0, "the Secret is created")
		assert.Contains(t, all[secretAt], "--from-file=Authorization=/dev/stdin", "under the key Authorization")
		assert.Greater(t, helmAt, secretAt, "the Secret exists before Helm creates the models that reference it")
		assert.Greater(t, queryAt, helmAt, "the cluster is asked for the OpenRouter models after Helm applied them")
		assert.Equal(t, 1, strings.Count(strings.Join(all, "\n"), modelsQuery), "asked once")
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
		assert.Equal(t, agentRead, all[len(all)-1], "the agent wait is last")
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
		res := s.run(t, script, openrouterEnv("claude-opus-5-6 "+aliases[0]), "openrouter")
		require.Equal(t, 0, res.exit, res.output)
		joined := strings.Join(s.calls(t), "\n")
		assert.Equal(t, 1, strings.Count(joined, conditionCall("claude-opus-5-6", "Accepted")))
		assert.Equal(t, 1, strings.Count(joined, conditionCall(aliases[0], "Accepted")))
	})

	t.Run("a failed question after the upgrade is an error before the agent wait", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, openrouterEnv(aliases[0], "STUB_MODELS_FAIL=1"), "openrouter")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "could not list the AgentgatewayModels")
		assertNoAgentWait(t, s)
		assert.NotContains(t, res.output, " ready")
	})

	t.Run("a failed install stops before the question", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, openrouterEnv(aliases[0], "STUB_HELM_FAIL=1"), "openrouter")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "helm upgrade failed")
		assert.NotContains(t, strings.Join(s.calls(t), "\n"), modelsQuery)
	})

	t.Run("an agent that never becomes ready fails the run, with no ready line", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		shortAgentWait(t, s, 1, 30, 1)
		res := s.run(t, script, openrouterEnv(aliases[0], "STUB_NOT_READY=sample"), "openrouter")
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

// openrouterNeedsAFile is the one exit-2 message of a selection that names openrouter and has no deployment
// file: the profile is wiring only.
const openrouterNeedsAFile = "the openrouter profile is wiring only and declares no host and no model; " +
	"name a deployment file in DRYDOCK_VALUES, for example a copy of examples/openrouter-deployment.yaml (docs/openrouter.md)"

// TestProfileScriptOpenRouterNeedsADeploymentFile: every selection that names openrouter needs a deployment
// file, because the profile declares no host and no model. With DRYDOCK_VALUES unset or empty the script exits 2
// before any tool, any cluster call and any keyring read, and names DRYDOCK_VALUES, the example and the document.
// It never falls back to the example, to a bedrock file at the default path or to anything else. Under
// bedrock,openrouter the private values file (bedrock's own, default path included) is that file.
func TestProfileScriptOpenRouterNeedsADeploymentFile(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	const models = "deepseek-v4-1-flash"
	selections := []struct {
		selection string
		keys      []string
	}{
		{"openrouter", []string{"OPENROUTER_API_KEY=" + openrouterValue}},
		{"anthropic,openrouter", []string{"ANTHROPIC_API_KEY=" + anthropicValue, "OPENROUTER_API_KEY=" + openrouterValue}},
		{"openrouter,anthropic", []string{"ANTHROPIC_API_KEY=" + anthropicValue, "OPENROUTER_API_KEY=" + openrouterValue}},
	}
	for _, tt := range selections {
		for _, values := range []string{"unset", "empty"} {
			t.Run(tt.selection+" with DRYDOCK_VALUES "+values+" exits 2 before the keyring and any tool", func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				// A bedrock file at the default path and the example in the tree are both there to be ignored.
				for _, dir := range []string{s.home, s.stubDir} {
					path := filepath.Join(dir, ".config", "drydock", "values.yaml")
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
					require.NoError(t, os.WriteFile(path, []byte("providers: {}\n"), 0o600))
				}
				example := filepath.Join(s.root, "examples", "openrouter-deployment.yaml")
				require.NoError(t, os.MkdirAll(filepath.Dir(example), 0o750))
				require.NoError(t, os.WriteFile(example, []byte("providers: {}\n"), 0o600))
				env := []string{"STUB_OPENROUTER_MODELS=" + models, "XDG_CONFIG_HOME=" + filepath.Join(s.home, ".config")}
				if values == "empty" {
					env = append(env, "DRYDOCK_VALUES=")
				}

				// No key at all: the message is the file's, so the keyring was not asked first.
				res := s.run(t, script, env, tt.selection)
				assert.Equal(t, 2, res.exit, res.output)
				assert.Equal(t, 1, strings.Count(res.output, openrouterNeedsAFile), res.output)
				assert.NotContains(t, res.output, "is required", "no key is looked for before the file")
				assert.NotContains(t, res.output, usageLine)
				assert.Empty(t, s.allCalls(t), "no kubectl or helm call")

				// Every key there: still the same refusal, and still nothing is stored.
				s = newSandbox(t)
				res = s.run(t, script, append(slices.Clone(env), tt.keys...), tt.selection)
				assert.Equal(t, 2, res.exit, res.output)
				assert.Contains(t, res.output, openrouterNeedsAFile)
				assert.Empty(t, s.allCalls(t), "no kubectl or helm call, so no Secret is stored")
				assert.NotContains(t, res.output, " ready")
				assertNoValue(t, s, res.output, anthropicValue, openrouterValue)
			})
		}
	}

	t.Run("a deployment file is applied, and the script reads no other", func(t *testing.T) {
		t.Parallel()
		for _, tt := range selections {
			t.Run(tt.selection, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				example := filepath.Join(s.root, "examples", "openrouter-deployment.yaml")
				require.NoError(t, os.MkdirAll(filepath.Dir(example), 0o750))
				require.NoError(t, os.WriteFile(example, []byte("providers: {}\n"), 0o600))
				path := filepath.Join(s.home, ".config", "drydock", "values.yaml")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
				require.NoError(t, os.WriteFile(path, []byte("providers: {}\n"), 0o600))
				env := append(slices.Clone(tt.keys), "STUB_OPENROUTER_MODELS="+models, "DRYDOCK_VALUES="+sharedDeployment)
				res := s.run(t, script, env, tt.selection)
				require.Equal(t, 0, res.exit, res.output)
				assert.NotContains(t, res.output, openrouterNeedsAFile)
				require.Len(t, s.helmCalls(t), 1)
				assert.True(t, strings.HasSuffix(s.helmCalls(t)[0], " -f "+sharedDeployment), "the deployment file is the last -f: %s", s.helmCalls(t)[0])
				assert.NotContains(t, s.helmCalls(t)[0], "examples/")
				assert.NotContains(t, s.helmCalls(t)[0], path)
			})
		}
	})

	t.Run("the other selections need no deployment file", func(t *testing.T) {
		t.Parallel()
		for _, tt := range []struct {
			selection string
			env       []string
		}{
			{"mock", nil},
			{"anthropic", []string{"ANTHROPIC_API_KEY=" + anthropicValue}},
		} {
			t.Run(tt.selection, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				res := s.run(t, script, tt.env, tt.selection)
				require.Equal(t, 0, res.exit, res.output)
				assert.NotContains(t, res.output, openrouterNeedsAFile)
				assert.Contains(t, res.output, "no deployment file (DRYDOCK_VALUES is not set): installing the chart defaults")
			})
		}
	})

	// bedrock,openrouter runs only where bedrock does (CI). Its private values file, which that selection must
	// have, is the deployment file openrouter needs: the default path counts, and without any file bedrock's own
	// refusal applies, not this one.
	t.Run("bedrock,openrouter takes bedrock's private values file as the deployment file", func(t *testing.T) {
		t.Parallel()
		envOf := func(extra ...string) []string {
			return awsEnv(append([]string{"OPENROUTER_API_KEY=" + openrouterValue, "STUB_OPENROUTER_MODELS=" + models}, extra...)...)
		}

		t.Run("DRYDOCK_VALUES names a file", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			private := privateValues(t)
			res := s.run(t, script, s.withTmp(t, envOf("DRYDOCK_VALUES="+private)), "bedrock,openrouter")
			require.Equal(t, 0, res.exit, res.output)
			assert.NotContains(t, res.output, openrouterNeedsAFile)
			assert.Equal(t, []string{helmArgvFiles(s, profileFile(s, "openrouter"), profileFile(s, "bedrock"), private)}, s.helmCalls(t))
		})

		t.Run("the default path is the file", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			home := filepath.Join(s.home, ".config", "drydock", "values.yaml")
			require.NoError(t, os.MkdirAll(filepath.Dir(home), 0o750))
			require.NoError(t, os.WriteFile(home, []byte("providers: {}\n"), 0o600))
			res := s.run(t, script, envOf(), "bedrock,openrouter")
			require.Equal(t, 0, res.exit, res.output)
			assert.NotContains(t, res.output, openrouterNeedsAFile)
			assert.Equal(t, []string{helmArgvFiles(s, profileFile(s, "openrouter"), profileFile(s, "bedrock"), home)}, s.helmCalls(t))
		})

		for _, values := range []string{"unset", "empty"} {
			t.Run("no file at the default path is bedrock's refusal ("+values+")", func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				env := envOf()
				if values == "empty" {
					env = append(env, "DRYDOCK_VALUES=")
				}
				res := s.run(t, script, env, "bedrock,openrouter")
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, "does not exist; create it as described in docs/bedrock.md")
				assert.NotContains(t, res.output, openrouterNeedsAFile)
				assert.Empty(t, s.allCalls(t), "no kubectl or helm call")
			})
		}
	})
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

// bothKeysEnv is a run of anthropic,openrouter: the two keys, the OpenRouter models (separated by
// spaces) the stub cluster reports, and the shared deployment file (an extra DRYDOCK_VALUES replaces it).
func bothKeysEnv(models string, extra ...string) []string {
	return append([]string{"ANTHROPIC_API_KEY=" + anthropicValue, "OPENROUTER_API_KEY=" + openrouterValue, "STUB_OPENROUTER_MODELS=" + models, "DRYDOCK_VALUES=" + sharedDeployment}, extra...)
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
	queryAt := indexOf(all, "kubectl "+modelsQuery)
	require.GreaterOrEqual(t, queryAt, 0, "the cluster is asked for the OpenRouter models")
	waitDone := -1
	for _, model := range models {
		for _, cond := range []string{"Accepted", "ResolvedRefs"} {
			at := indexOf(all, "kubectl "+conditionCall(model, cond))
			assert.Greater(t, at, queryAt, "%s %s is awaited after the question", model, cond)
			waitDone = max(waitDone, at)
		}
	}
	assert.Equal(t, agentRead, all[len(all)-1], "the agent wait is last")
	assert.Less(t, waitDone, len(all)-1, "every model is ready before the agent wait")
}

func TestProfileScriptCombination(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	aliases := []string{"deepseek-v4-1-flash", "glm-5-3-flash"}
	models := strings.Join(aliases, " ")

	t.Run("anthropic,openrouter stores both keys, then installs the profile files and the deployment file", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, bothKeysEnv(models), "anthropic,openrouter")
		require.Equal(t, 0, res.exit, res.output)
		want := helmArgvFiles(s, profileFile(s, "openrouter"), profileFile(s, "anthropic"), sharedDeployment)
		assert.Equal(t, []string{want}, s.helmCalls(t), "the profile files, then the deployment file")
		assert.NotContains(t, s.helmCalls(t)[0], "--set", "nothing is removed")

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
		assert.Equal(t, 1, strings.Count(strings.Join(all, "\n"), modelsQuery), "asked once, after Helm")
		assertAwaited(t, all, append(slices.Clone(modelNames), aliases...))
		assert.Contains(t, res.output, "installing the drydock chart with profile anthropic,openrouter")
		assert.Contains(t, res.output, anthropicOpenRouterReady)
	})

	t.Run("the order of the names does not matter, and the logs spell it with the Claude backend first", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, bothKeysEnv(models), "openrouter,anthropic")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{helmArgvFiles(s, profileFile(s, "openrouter"), profileFile(s, "anthropic"), sharedDeployment)}, s.helmCalls(t))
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

	t.Run("a model the values name under a claude-* name is awaited once", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, bothKeysEnv(models+" claude-opus-5-6"), "anthropic,openrouter")
		require.Equal(t, 0, res.exit, res.output)
		assert.NotContains(t, strings.Join(s.helmCalls(t), "\n"), "--set")
		all := s.allCalls(t)
		assert.Equal(t, 1, strings.Count(strings.Join(all, "\n"), modelsQuery), "no question before Helm")
		assert.Greater(t, indexOf(all, "kubectl "+modelsQuery), indexContaining(all, "helm upgrade --install"), "the only question comes after Helm")
		assert.Equal(t, 1, strings.Count(strings.Join(s.calls(t), "\n"), conditionCall("claude-opus-5-6", "Accepted")), "a claude-* name is awaited once")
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
		values   bool     // a selection that names bedrock or openrouter judges its deployment file before its keys, so the run needs a good one
		named    []string // the keys the output names, in this order
		unnamed  []string // the keys it must not name
	}{
		{"anthropic,openrouter, neither key", "anthropic,openrouter", nil, true,
			[]string{"ANTHROPIC_API_KEY", "OPENROUTER_API_KEY"}, []string{"AWS_"}},
		{"openrouter,anthropic, neither key", "openrouter,anthropic", nil, true,
			[]string{"ANTHROPIC_API_KEY", "OPENROUTER_API_KEY"}, []string{"AWS_"}},
		{"anthropic,openrouter, only the Anthropic key", "anthropic,openrouter", []string{"ANTHROPIC_API_KEY=" + anthropicValue}, true,
			[]string{"OPENROUTER_API_KEY"}, []string{"ANTHROPIC_API_KEY", "AWS_"}},
		{"bedrock,openrouter, no key at all", "bedrock,openrouter", nil, true,
			[]string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "OPENROUTER_API_KEY"}, []string{"ANTHROPIC_API_KEY"}},
		{"bedrock,openrouter, only the access key", "bedrock,openrouter", []string{"AWS_ACCESS_KEY_ID=" + canaryAccessKey}, true,
			[]string{"AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "OPENROUTER_API_KEY"}, []string{"AWS_ACCESS_KEY_ID"}},
		{"anthropic alone stops at its one key", "anthropic", nil, false,
			[]string{"ANTHROPIC_API_KEY"}, []string{"OPENROUTER_API_KEY", "AWS_"}},
		{"openrouter alone stops at its one key", "openrouter", nil, true,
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
		assert.NotContains(t, joined, modelsQuery)
		assert.NotContains(t, joined, "rollout status")
		assert.NotContains(t, res.output, " ready")
	})

	t.Run("an agent that never becomes ready fails the run, with no ready line", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		shortAgentWait(t, s, 1, 30, 1)
		res := s.run(t, script, bothKeysEnv(models, "STUB_NOT_READY=sample"), "anthropic,openrouter")
		assert.Equal(t, 1, res.exit, res.output)
		assert.NotContains(t, res.output, anthropicOpenRouterReady)
		assert.NotContains(t, res.output, " ready")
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
		{"openrouter", "openrouter", func(*testing.T, *sandbox) []string { return openrouterEnv("deepseek-v4-1-flash") }, []string{"openrouter", sharedDeployment}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			res := s.run(t, script, tt.env(t, s), tt.selected)
			require.Equal(t, 0, res.exit, res.output)
			var files []string
			for _, f := range tt.files {
				if filepath.IsAbs(f) { // the deployment file the selection must have
					files = append(files, f)
					continue
				}
				files = append(files, profileFile(s, f))
			}
			want := helmArgvFiles(s, files...)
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
	return want
}

// needsDeploymentFile is whether the selection has no file unless the run names one: openrouter is wiring only,
// so a selection that names it and not bedrock exits 2 without DRYDOCK_VALUES. Under bedrock the private values
// file, the default path included, is the file; mock and anthropic run on the chart defaults.
func needsDeploymentFile(selection string) bool {
	return strings.Contains(selection, "openrouter") && !strings.Contains(selection, "bedrock")
}

// dropVar is env without the variable NAME, as when the caller never set it.
func dropVar(env []string, name string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool { return strings.HasPrefix(kv, name+"=") })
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
						env := selectionEnv(selection)
						if variant == "empty" {
							env = append(env, "DRYDOCK_VALUES=")
						} else {
							env = dropVar(env, "DRYDOCK_VALUES")
						}
						if needsDeploymentFile(selection) {
							// The openrouter profile declares no host and no model: it has no run without a file.
							res := s.run(t, script, env, selection)
							assert.Equal(t, 2, res.exit, res.output)
							assert.Contains(t, res.output, openrouterNeedsAFile)
							assert.Empty(t, s.allCalls(t))
							return
						}
						if strings.HasPrefix(selection, "bedrock") {
							// Bedrock has a default path, so it is never without a file.
							def := bedrockDefaultFile(t, s)
							res := s.run(t, script, env, selection)
							require.Equal(t, 0, res.exit, res.output)
							assert.Equal(t, []string{selectionArgv(s, selection, def)}, s.helmCalls(t))
							assert.Contains(t, res.output, "applying the deployment file after the profile files, the last one winning: "+def)
							assert.NotContains(t, res.output, noFile)
							return
						}
						res := s.run(t, script, env, selection)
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
	t.Run("a name that only starts with dots is not a . or .. component", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		dir, err := filepath.EvalSymlinks(plainTempDir(t))
		require.NoError(t, err)
		file := filepath.Join(dir, "..dots", ".v..yaml")
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o750))
		require.NoError(t, os.WriteFile(file, []byte("providers: {}\n"), 0o600))
		res := s.run(t, script, selectionEnv("mock", "DRYDOCK_VALUES="+file), "mock")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{selectionArgv(s, "mock", file)}, s.helmCalls(t))
	})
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
		{"a .. component", func(t *testing.T) string {
			t.Helper()
			return filepath.Join(plainTempDir(t), "lnk") + "/../values.yaml"
		}, "holds a . or .. component"},
		{"a . component", func(t *testing.T) string {
			t.Helper()
			return plainTempDir(t) + "/./values.yaml"
		}, "holds a . or .. component"},
		{"a .. last component", func(t *testing.T) string {
			t.Helper()
			return plainTempDir(t) + "/.."
		}, "holds a . or .. component"},
		{"a . last component", func(t *testing.T) string {
			t.Helper()
			return plainTempDir(t) + "/."
		}, "holds a . or .. component"},
		{"a .. component in a later element", func(t *testing.T) string {
			t.Helper()
			return good(t) + ":" + plainTempDir(t) + "/../values.yaml"
		}, "holds a . or .. component"},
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
		{"tracked in a linked worktree inside this repository", func(t *testing.T, s *sandbox) string {
			t.Helper()
			// A worktree of the repository itself, as .claude/worktrees/... is: the outer repository does not
			// track it and needs no submodule entry for it, because the .git file of the worktree points into
			// the outer repository's own worktrees/ directory.
			runGit(t, s.root, "commit", "-q", "--allow-empty", "-m", "init")
			wt := filepath.Join(s.root, ".claude", "worktrees", "wt")
			runGit(t, s.root, "worktree", "add", "-q", "-b", "wt", wt)
			path := filepath.Join(wt, "team", "values.yaml")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
			require.NoError(t, os.WriteFile(path, body, 0o600))
			runGit(t, wt, "add", "--", "team/values.yaml")
			return path
		}},
		{"tracked in another work tree, reached through a symlinked work-tree root", func(t *testing.T, _ *sandbox) string {
			t.Helper()
			_, repo := repoFile(t, "team/values.yaml")
			runGit(t, repo, "add", "--", "team/values.yaml")
			link := filepath.Join(plainTempDir(t), "repo")
			require.NoError(t, os.Symlink(repo, link))
			return filepath.Join(link, "team", "values.yaml")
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
		{"a nested repository whose core.worktree points outside every repository", func(t *testing.T, s *sandbox) string {
			t.Helper()
			// The planted repository tracks e.yaml in a work tree that is somewhere else, so git answers
			// "tracked, in a work tree that no other repository encloses" for a file that this repository
			// does not track at all: only where the nearest .git is gives it away.
			elsewhere, err := filepath.EvalSymlinks(plainTempDir(t))
			require.NoError(t, err)
			nested := filepath.Join(s.root, "cache", "n")
			require.NoError(t, os.MkdirAll(nested, 0o750))
			runGit(t, nested, "init", "-q")
			runGit(t, nested, "config", "core.worktree", elsewhere)
			require.NoError(t, os.WriteFile(filepath.Join(elsewhere, "e.yaml"), body, 0o600))
			runGit(t, nested, "--work-tree", elsewhere, "add", "--", "e.yaml")
			path := filepath.Join(nested, "e.yaml")
			require.NoError(t, os.WriteFile(path, body, 0o600))
			return path
		}, "which is not where the nearest .git above the file is"},
		{"a linked worktree of another repository inside this one", func(t *testing.T, s *sandbox) string {
			t.Helper()
			other, err := filepath.EvalSymlinks(plainTempDir(t))
			require.NoError(t, err)
			runGit(t, other, "init", "-q")
			runGit(t, other, "commit", "-q", "--allow-empty", "-m", "init")
			wt := filepath.Join(s.root, "cache", "wt")
			runGit(t, other, "worktree", "add", "-q", "-b", "wt", wt)
			path := filepath.Join(wt, "values.yaml")
			require.NoError(t, os.WriteFile(path, body, 0o600))
			runGit(t, wt, "add", "--", "values.yaml")
			return path
		}, "does not track it as a submodule"},
		{"a forged nested work tree whose .git file names this repository's own directory", func(t *testing.T, s *sandbox) string {
			t.Helper()
			// An untracked directory with a .git file that says gitdir: <this repository>/.git makes git read this
			// repository's own index, so any path it tracks counts as tracked there: only a registered linked
			// worktree that points back at the directory may be accepted.
			inRoot(t, s, "hack/v.yaml")
			runGit(t, s.root, "add", "--", "hack/v.yaml")
			evil := filepath.Join(s.root, "evil")
			require.NoError(t, os.MkdirAll(filepath.Join(evil, "hack"), 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(evil, ".git"), []byte("gitdir: "+filepath.Join(s.root, ".git")+"\n"), 0o600))
			path := filepath.Join(evil, "hack", "v.yaml")
			require.NoError(t, os.WriteFile(path, body, 0o600))
			return path
		}, "does not track it as a submodule"},
		{"a forged nested work tree whose .git file names a real worktree's admin directory", func(t *testing.T, s *sandbox) string {
			t.Helper()
			inRoot(t, s, "top.yaml")
			runGit(t, s.root, "add", "--", "top.yaml")
			runGit(t, s.root, "commit", "-q", "-m", "init")
			runGit(t, s.root, "worktree", "add", "-q", "-b", "x", filepath.Join(s.root, ".claude", "worktrees", "x"))
			evil := filepath.Join(s.root, "evil2")
			require.NoError(t, os.MkdirAll(evil, 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(evil, ".git"), []byte("gitdir: "+filepath.Join(s.root, ".git", "worktrees", "x")+"\n"), 0o600))
			path := filepath.Join(evil, "top.yaml")
			require.NoError(t, os.WriteFile(path, body, 0o600))
			return path
		}, "does not track it as a submodule"},
		{"a linked worktree whose admin directory points back somewhere else", func(t *testing.T, s *sandbox) string {
			t.Helper()
			runGit(t, s.root, "commit", "-q", "--allow-empty", "-m", "init")
			wt := filepath.Join(s.root, ".claude", "worktrees", "wt")
			runGit(t, s.root, "worktree", "add", "-q", "-b", "wt", wt)
			path := filepath.Join(wt, "values.yaml")
			require.NoError(t, os.WriteFile(path, body, 0o600))
			runGit(t, wt, "add", "--", "values.yaml")
			back := filepath.Join(s.root, ".git", "worktrees", "wt", "gitdir")
			require.NoError(t, os.WriteFile(back, []byte(filepath.Join(plainTempDir(t), "elsewhere", ".git")+"\n"), 0o600))
			return path
		}, "does not track it as a submodule"},
		{"a linked worktree whose admin directory names the work tree, not its .git, which only the back-link check refuses", func(t *testing.T, s *sandbox) string {
			t.Helper()
			// git still lists this worktree (it takes a gitdir with no /.git suffix for the work tree itself), and
			// the .git file of the worktree still names a real admin directory under worktrees/: of the checks of
			// linked_worktree, only the one that ADMIN/gitdir names exactly <worktree>/.git refuses it.
			runGit(t, s.root, "commit", "-q", "--allow-empty", "-m", "init")
			wt := filepath.Join(s.root, ".claude", "worktrees", "wt")
			runGit(t, s.root, "worktree", "add", "-q", "-b", "wt", wt)
			path := filepath.Join(wt, "values.yaml")
			require.NoError(t, os.WriteFile(path, body, 0o600))
			runGit(t, wt, "add", "--", "values.yaml")
			back := filepath.Join(s.root, ".git", "worktrees", "wt", "gitdir")
			require.NoError(t, os.WriteFile(back, []byte(wt+"\n"), 0o600))
			assert.Contains(t, gitOut(t, s.root, "worktree", "list", "--porcelain"), "worktree "+wt+"\n",
				"git still lists the worktree, so the list check passes")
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

// --- the apply declares exactly this run's values ------------------------------------------------------

// dryRunCalls returns the recorded `helm install --dry-run=client` argv lines.
func (s *sandbox) dryRunCalls(t *testing.T) []string {
	t.Helper()
	return s.recorded(t, "helm.dry.argv")
}

// withCarry puts the carry file first among the -f of an upgrade argv, where profile.sh puts it.
func withCarry(argv string) string {
	return strings.Replace(argv, "--reset-values", "--reset-values -f CARRY", 1)
}

// dryRunArgv is the offline dry run that goes with an upgrade argv: the same -f list, in the same order.
func dryRunArgv(s *sandbox, upgrade string) string {
	_, files, found := strings.Cut(upgrade, " -f ")
	if !found {
		return ""
	}
	return "install drydock " + filepath.Join(s.root, "charts", "drydock") + " --namespace drydock-inference --dry-run=client -o json -f " + files
}

// carrySeen is what the stub Helm read from the carry file, and whether there was one.
func carrySeen(t *testing.T, s *sandbox) (string, bool) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.stubDir, "carry.seen"))
	if os.IsNotExist(err) {
		return "", false
	}
	require.NoError(t, err)
	return string(data), true
}

// runSelection is a run of a selection with its keys, plus extra variables. Bedrock alone and in a
// combination has no file to read unless the test names one, so it gets its default.
func runSelection(t *testing.T, s *sandbox, selection string, extra ...string) result {
	t.Helper()
	if strings.HasPrefix(selection, "bedrock") && !slices.ContainsFunc(extra, func(kv string) bool { return strings.HasPrefix(kv, "DRYDOCK_VALUES=") }) {
		bedrockDefaultFile(t, s)
	}
	return s.run(t, "hack/profile.sh", selectionEnv(selection, extra...), selection)
}

var allSelections = []string{"mock", "anthropic", "bedrock", "openrouter", "anthropic,openrouter", "bedrock,openrouter"}

// TestProfileScriptArguments: the apply is stateless. For every selection, with and without a deployment
// file, with and without a release to carry from: the first -f is the carry file when there is one, then the
// profile files, then the deployment files; --reset-values, never a reuse flag; no --set; and the dry run that
// goes first takes the very same -f list.
func TestProfileScriptArguments(t *testing.T) {
	t.Parallel()
	const carried = `{"orchestration":{"enabled":true,"hostname":"localhost","decisionModel":"jev-1-14"},"subscription":{"enabled":false},"agents":{"x":{}}}`
	for _, selection := range allSelections {
		for _, withFile := range []bool{false, true} {
			if !withFile && needsDeploymentFile(selection) {
				continue // exits 2 before anything (TestProfileScriptOpenRouterNeedsADeploymentFile)
			}
			for _, release := range []bool{false, true} {
				name := selection + " file=" + strconv.FormatBool(withFile) + " release=" + strconv.FormatBool(release)
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					s := newSandbox(t)
					var extra []string
					var deployment []string
					if withFile {
						file := privateValues(t)
						extra = append(extra, "DRYDOCK_VALUES="+file)
						deployment = append(deployment, file)
					} else if strings.HasPrefix(selection, "bedrock") {
						deployment = append(deployment, bedrockDefaultFile(t, s))
					}
					if release {
						extra = append(extra, "STUB_RELEASE_VALUES="+carried)
					} else {
						extra = append(extra, "STUB_RELEASE_ABSENT=1")
					}
					res := s.run(t, "hack/profile.sh", selectionEnv(selection, extra...), selection)
					require.Equal(t, 0, res.exit, res.output)
					want := selectionArgv(s, selection, deployment...)
					if release {
						want = withCarry(want)
					}
					assert.Equal(t, []string{want}, s.helmCalls(t))
					assert.Equal(t, []string{dryRunArgv(s, want)}, s.dryRunCalls(t), "the same -f list, in the same order")
					assert.NotContains(t, want, "--set")
					assert.NotContains(t, want, "reuse")
					assert.Contains(t, want, " --reset-values ")
					if !release {
						assert.NotContains(t, want, "CARRY")
					}
					// The two calls and the read of the release come before anything is changed or stored.
					all := s.allCalls(t)
					dryAt, getAt := indexPrefix(all, "helm-dry-run "), indexPrefix(all, "helm-get-values ")
					require.GreaterOrEqual(t, dryAt, 0)
					require.GreaterOrEqual(t, getAt, 0)
					assert.Less(t, getAt, dryAt, "the release is read before the dry run, which takes its carry")
					assert.Less(t, dryAt, indexOf(all, "kubectl apply --server-side -f -"), "nothing is changed before Helm has said what the values come to")
					if i := indexContaining(all, "create secret generic"); i >= 0 {
						assert.Less(t, dryAt, i, "no key is stored before the dry run")
					}
				})
			}
		}
	}
}

// TestProfileScriptCarry: of the release's own user values the run carries orchestration, without its
// decisionModel, and subscription, and nothing else, and says nothing of them.
func TestProfileScriptCarry(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	tests := []struct {
		name    string
		env     []string
		want    string // the carry file's JSON; empty means no carry
		wantOK  bool
		wantLog string // the key names the log line gives, by key, sorted; empty means no line
	}{
		{"no release", []string{"STUB_RELEASE_ABSENT=1"}, "", false, ""},
		{"a release with no user values", []string{"STUB_RELEASE_VALUES=null"}, "", false, ""},
		{"a release with an empty object", []string{"STUB_RELEASE_VALUES={}"}, "", false, ""},
		{"a release with neither key", []string{`STUB_RELEASE_VALUES={"agents":{"mine":{}},"models":{"m":{"provider":"mock"}},"providers":{"p":{"type":"mock"}},"inference":{"timeouts":{"request":"10m"}}}`}, "", false, ""},
		{"both keys, decisionModel dropped",
			[]string{`STUB_RELEASE_VALUES={"orchestration":{"enabled":true,"hostname":"localhost","allowedAgents":["sample","mine"],"decisionModel":"jev-1-14"},"subscription":{"enabled":true,"image":"registry.example/img@sha256:abc"},"agents":{"mine":{}}}`},
			`{"orchestration":{"enabled":true,"hostname":"localhost","allowedAgents":["sample","mine"]},"subscription":{"enabled":true,"image":"registry.example/img@sha256:abc"}}`, true, "orchestration (allowedAgents enabled hostname), subscription (enabled image)"},
		{"orchestration alone", []string{`STUB_RELEASE_VALUES={"orchestration":{"enabled":true,"publicPort":18443}}`}, `{"orchestration":{"enabled":true,"publicPort":18443}}`, true, "orchestration (enabled publicPort)"},
		{"subscription alone", []string{`STUB_RELEASE_VALUES={"subscription":{"enabled":false}}`}, `{"subscription":{"enabled":false}}`, true, "subscription (enabled)"},
		{"orchestration that holds only a decisionModel is dropped", []string{`STUB_RELEASE_VALUES={"orchestration":{"decisionModel":"jev-1-14"}}`}, "", false, ""},
		{"orchestration that is not an object is dropped", []string{`STUB_RELEASE_VALUES={"orchestration":"on","subscription":{"enabled":false}}`}, `{"subscription":{"enabled":false}}`, true, "subscription (enabled)"},
		{"an empty subscription is dropped", []string{`STUB_RELEASE_VALUES={"orchestration":{"enabled":true},"subscription":{}}`}, `{"orchestration":{"enabled":true}}`, true, "orchestration (enabled)"},
		{"a key that is not a plain name is carried but never printed", []string{`STUB_RELEASE_VALUES={"orchestration":{"enabled":true,"bad key!":"SECRET-VALUE-9"}}`},
			`{"orchestration":{"enabled":true,"bad key!":"SECRET-VALUE-9"}}`, true, "orchestration (enabled)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			res := s.run(t, script, tt.env, "mock")
			require.Equal(t, 0, res.exit, res.output)
			got, ok := carrySeen(t, s)
			assert.Equal(t, tt.wantOK, ok)
			if tt.wantOK {
				assert.JSONEq(t, tt.want, got)
				assert.Equal(t, []string{withCarry(helmArgv(s, "mock"))}, s.helmCalls(t), "the carry is the first -f")
			} else {
				assert.Equal(t, []string{helmArgv(s, "mock")}, s.helmCalls(t), "no carry file")
			}
			assert.NotContains(t, res.output, "localhost", "what was carried is not printed")
			assert.NotContains(t, res.output, "sha256:abc")
			assert.NotContains(t, res.output, "SECRET-VALUE-9")
			assert.NotContains(t, res.output, "bad key")
			assert.Equal(t, tt.wantOK, strings.Contains(res.output, "carrying from the release"), "a line exactly when a carry file is written")
			if tt.wantLog != "" {
				assert.Contains(t, res.output, "carrying from the release, which make orchestration and make subscription-image own: "+tt.wantLog+"\n")
			}
		})
	}

	t.Run("a values read that fails for any other reason ends the run with nothing changed", func(t *testing.T) {
		t.Parallel()
		reasons := []struct {
			name string
			env  []string
		}{
			{"the cluster is unreachable", []string{"STUB_RELEASE_FAIL=1"}},
			{"not found is part of a longer message", []string{"STUB_RELEASE_STDERR=Error: something failed: release: not found in this cluster\n"}},
			{"not found is on one of two lines", []string{"STUB_RELEASE_STDERR=Error: first\nError: release: not found\n"}},
			{"not found without Helm's prefix", []string{"STUB_RELEASE_STDERR=release not found\n"}},
			{"no message at all", []string{"STUB_RELEASE_STDERR="}},
			{"an empty answer", []string{"STUB_RELEASE_VALUES="}},
			{"an answer that is not JSON", []string{"STUB_RELEASE_VALUES={"}},
		}
		for _, r := range reasons {
			t.Run(r.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				res := s.run(t, script, append(r.env, "STUB_CLUSTER_MODELS="), "mock")
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, "could not read the values of the drydock release in drydock-inference")
				assert.Contains(t, res.output, "nothing was changed")
				assert.NotContains(t, res.output, "RELEASE-ERROR-CANARY", "Helm's own message is not printed")
				assert.Empty(t, s.helmCalls(t), "no upgrade")
				assert.Empty(t, s.dryRunCalls(t), "no dry run")
				assert.NotContains(t, strings.Join(s.calls(t), "\n"), "apply", "no Namespace and no Secret")
			})
		}
	})

	t.Run("a release not found is the first install, in the two forms Helm prints", func(t *testing.T) {
		t.Parallel()
		for _, stderr := range []string{"Error: release: not found\n", "Error: release: not found", "release: not found\n", "Error: failed to get: release: not found\n"} {
			s := newSandbox(t)
			res := s.run(t, script, []string{"STUB_RELEASE_STDERR=" + stderr}, "mock")
			require.Equal(t, 0, res.exit, stderr+res.output)
			_, ok := carrySeen(t, s)
			assert.False(t, ok, "no carry for a first install")
		}
	})

	t.Run("the values never reach the output, a file but the carry, or an argument", func(t *testing.T) {
		t.Parallel()
		const canary = "CANARY-REGION-eu-test-9"
		s := newSandbox(t)
		release := `{"providers":{"bedrock":{"type":"bedrock","region":"` + canary + `"}},"orchestration":{"enabled":true,"hostname":"localhost"}}`
		env := s.withTmp(t, []string{"STUB_RELEASE_VALUES=" + release})
		res := s.run(t, script, env, "mock")
		require.Equal(t, 0, res.exit, res.output)
		assert.NotContains(t, res.output, canary)
		for _, c := range s.allCalls(t) {
			assert.NotContains(t, c, canary)
		}
		got, ok := carrySeen(t, s)
		require.True(t, ok)
		assert.NotContains(t, got, "bedrock", "only orchestration and subscription are carried")
		assert.Contains(t, got, "localhost", "orchestration is carried whole")
		s.assertNoneLeft(t, []string{canary})
	})
}

// TestProfileScriptDryRun: before the keyring is read and before anything is changed, Helm says offline what
// the values come to. A refusal ends the run there; the models to await, the 8081 check, the mock-llm wait and
// the provider types in use all come from what it says.
func TestProfileScriptDryRun(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"

	t.Run("a refusal ends the run with Helm's message and nothing changed, before any key is stored", func(t *testing.T) {
		t.Parallel()
		for _, selection := range allSelections {
			t.Run(selection, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				res := runSelection(t, s, selection, "STUB_DRYRUN_FAIL=1")
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, "values don't meet the specifications of the schema(s)")
				assert.Contains(t, res.output, "DRYRUN-ERROR-CANARY", "Helm's own message is the reason")
				assert.Contains(t, res.output, "the values of this run were refused; nothing was changed")
				assert.Empty(t, s.helmCalls(t), "no upgrade")
				joined := strings.Join(s.calls(t), "\n")
				assert.NotContains(t, joined, "apply", "no Namespace")
				assert.NotContains(t, joined, "create secret", "no key is read or stored")
				assert.NotContains(t, res.output, " ready")
			})
		}
	})

	t.Run("the models to await are the ones the values declare, not the chart's three", func(t *testing.T) {
		t.Parallel()
		// claude-sonnet-5-5 is nulled, claude-haiku-5-5 is repointed, and two models are added.
		dry := dryRunOf(`{"providers":{"openrouter":{"type":"openrouter"}},"models":{"claude-sonnet-5-5":null,"claude-haiku-5-5":{"provider":"openrouter"},"alpha-1":{"provider":"openrouter"},"beta-2":{"provider":"mock"}}}`)
		s := newSandbox(t)
		res := s.run(t, script, openrouterEnv("", "STUB_DRYRUN_JSON="+dry), "openrouter")
		require.Equal(t, 0, res.exit, res.output)
		joined := strings.Join(s.calls(t), "\n")
		for _, want := range []string{"claude-opus-5-6", "claude-haiku-5-5", "alpha-1", "beta-2"} {
			assert.Equal(t, 1, strings.Count(joined, conditionCall(want, "Accepted")), want+" is awaited once")
			assert.Equal(t, 1, strings.Count(joined, conditionCall(want, "ResolvedRefs")), want+" is awaited once")
		}
		assert.NotContains(t, joined, "claude-sonnet-5-5", "a model the values null is neither awaited nor expected")
		all := s.allCalls(t)
		assert.Greater(t, indexOf(all, "kubectl "+conditionCall("alpha-1", "Accepted")), indexOf(all, "kubectl "+modelsQuery), "awaited after the cluster was asked")
		assert.Equal(t, agentRead, all[len(all)-1])
	})

	t.Run("a decision model needs port 8081; none, and it does not", func(t *testing.T) {
		t.Parallel()
		decision := dryRunOf(`{"providers":{"openrouter":{"type":"openrouter"}},"models":{"advisor-1":{"provider":"openrouter","api":"decisions"}}}`)
		chatOnly := dryRunOf(`{"providers":{"openrouter":{"type":"openrouter"}},"models":{"alpha-1":{"provider":"openrouter"}}}`)
		tests := []struct {
			name, dry, ports string
			wantExit         int
		}{
			{"a decision model, both ports", decision, "8080 8081", 0},
			{"a decision model, 8080 only", decision, "8080", 1},
			{"a decision model, 8081 first", decision, "8081 8080", 0},
			{"no decision model, 8080 only", chatOnly, "8080", 0},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				res := s.run(t, script, openrouterEnv("", "STUB_DRYRUN_JSON="+tt.dry, "STUB_SVC_PORTS="+tt.ports), "openrouter")
				assert.Equal(t, tt.wantExit, res.exit, res.output)
				if tt.wantExit != 0 {
					assert.Contains(t, res.output, "svc/inference-gateway does not expose port 8081, which the decision models (provider Custom) need")
					assert.NotContains(t, res.output, " ready")
					return
				}
				assert.Contains(t, res.output, "profile openrouter ready")
			})
		}
	})

	t.Run("the mock-llm rollout is awaited when the mock serves a model, and only then", func(t *testing.T) {
		t.Parallel()
		const rollout = "-n drydock-inference rollout status deployment/mock-llm --timeout=300s"
		tests := []struct {
			name, selection, dry string
			want                 bool
		}{
			{"the claude names on the mock", "mock", "", true},
			{"openrouter alone", "openrouter", "", true},
			{"anthropic: nothing on the mock", "anthropic", "", false},
			{"bedrock: nothing on the mock", "bedrock", "", false},
			{"anthropic,openrouter: nothing on the mock", "anthropic,openrouter", "", false},
			{"only a decision model on the mock", "mock", dryRunOf(`{"models":{"claude-opus-5-6":null,"claude-sonnet-5-5":null,"claude-haiku-5-5":null,"advisor-1":{"provider":"mock","api":"decisions"}}}`), true},
			{"every model moved off the mock", "openrouter", dryRunOf(`{"providers":{"openrouter":{"type":"openrouter"}},"models":{"claude-opus-5-6":{"provider":"openrouter"},"claude-sonnet-5-5":{"provider":"openrouter"},"claude-haiku-5-5":{"provider":"openrouter"}}}`), false},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				var extra []string
				if tt.dry != "" {
					extra = append(extra, "STUB_DRYRUN_JSON="+tt.dry)
				}
				res := runSelection(t, s, tt.selection, extra...)
				require.Equal(t, 0, res.exit, res.output)
				assert.Equal(t, tt.want, slices.Contains(s.calls(t), rollout))
			})
		}
	})

	t.Run("a provider type the selection does not name exits 2 before the keyring, whoever declared the model", func(t *testing.T) {
		t.Parallel()
		providers := map[string]string{"anthropic": "anthropic", "bedrock": "bedrock", "openrouter": "openrouter"}
		named := map[string][]string{
			"mock": {}, "anthropic": {"anthropic"}, "bedrock": {"bedrock"}, "openrouter": {"openrouter"},
			"anthropic,openrouter": {"anthropic", "openrouter"}, "bedrock,openrouter": {"bedrock", "openrouter"},
		}
		for _, sel := range allSelections {
			for typ := range providers {
				if slices.Contains(named[sel], typ) {
					continue
				}
				t.Run(sel+" serving a model through "+typ, func(t *testing.T) {
					t.Parallel()
					s := newSandbox(t)
					dry := dryRunOf(`{"providers":{"` + typ + `":{"type":"` + typ + `"}},"models":{"stray-1":{"provider":"` + typ + `"}}}`)
					res := runSelection(t, s, sel, "STUB_DRYRUN_JSON="+dry)
					assert.Equal(t, 2, res.exit, res.output)
					assert.Contains(t, res.output, "serve models through provider type "+typ+", which the selection "+sel+" does not name")
					assert.Contains(t, res.output, "add "+typ+" to INFERENCE_PROFILE or remove its models from the deployment file")
					assert.Contains(t, res.output, "nothing was changed")
					assert.Empty(t, s.helmCalls(t), "no upgrade")
					joined := strings.Join(s.calls(t), "\n")
					assert.NotContains(t, joined, "apply", "no Namespace")
					assert.NotContains(t, joined, "create secret", "no key is read or stored")
					assert.NotContains(t, res.output, "stray-1", "a model name is not part of the message")
				})
			}
		}
	})

	t.Run("a provider that no model uses is not judged, and mock is always allowed", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		dry := dryRunOf(`{"providers":{"openrouter":{"type":"openrouter"},"anthropic":{"type":"anthropic"}},"models":{"gone-1":null}}`)
		res := s.run(t, script, []string{"STUB_DRYRUN_JSON=" + dry}, "mock")
		require.Equal(t, 0, res.exit, res.output)
		s = newSandbox(t)
		mockModel := dryRunOf(`{"providers":{"anthropic":{"type":"anthropic"}},"models":{"claude-opus-5-6":{"provider":"anthropic"},"extra-1":{"provider":"mock"}}}`)
		res = s.run(t, script, []string{"ANTHROPIC_API_KEY=" + secretValue, "STUB_DRYRUN_JSON=" + mockModel}, "anthropic")
		require.Equal(t, 0, res.exit, res.output)
	})

	t.Run("a model the values cannot be read for is refused with nothing changed", func(t *testing.T) {
		t.Parallel()
		tests := []struct{ name, config string }{
			{"a key that is not a model name", `{"models":{"Bad_Name":{"provider":"mock"}}}`},
			{"a provider that is not declared", `{"models":{"stray-1":{"provider":"nowhere"}}}`},
			{"a model with no provider", `{"models":{"stray-1":{}}}`},
			{"a provider with no type", `{"providers":{"odd":{}},"models":{"stray-1":{"provider":"odd"}}}`},
			{"a type that is not a word", `{"providers":{"odd":{"type":"Odd-1"}},"models":{"stray-1":{"provider":"odd"}}}`},
			{"an agent name that is not a name", `{"agents":{"Bad Agent":{}}}`},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				res := s.run(t, script, []string{"STUB_DRYRUN_JSON=" + dryRunOf(tt.config)}, "mock")
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, "whose name is not a plain one")
				assert.Contains(t, res.output, "nothing was changed")
				assert.NotContains(t, res.output, "Bad_Name")
				assert.NotContains(t, res.output, "Bad Agent")
				assert.Empty(t, s.helmCalls(t))
			})
		}
	})

	t.Run("what Helm computed is never printed", func(t *testing.T) {
		t.Parallel()
		const canary = "CANARY-MODEL-ID-eu-test-9"
		s := newSandbox(t)
		dry := dryRunOf(`{"providers":{"bedrock":{"type":"bedrock","region":"` + canary + `","modelIds":{"claude-opus-5-6":"` + canary + `"}}},"models":{"claude-opus-5-6":{"provider":"bedrock"}}}`)
		res := s.run(t, script, awsEnv("STUB_DRYRUN_JSON="+dry, "DRYDOCK_VALUES="+privateValues(t)), "bedrock")
		require.Equal(t, 0, res.exit, res.output)
		assert.NotContains(t, res.output, canary)
		for _, c := range s.allCalls(t) {
			assert.NotContains(t, c, canary)
		}
	})
}

// TestProfileScriptStrayModels: after the upgrade an AgentgatewayModel in the namespace that the values do not
// declare (a failed upgrade left it, or it was applied by hand) is an error that names it and the delete
// line, whatever its provider, under every selection. None is no error.
func TestProfileScriptStrayModels(t *testing.T) {
	t.Parallel()
	const deleteLine = "delete them with: kubectl -n drydock-inference delete agentgatewaymodel "
	for _, sel := range allSelections {
		t.Run(sel+": none", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			res := runSelection(t, s, sel)
			require.Equal(t, 0, res.exit, res.output)
			assert.Equal(t, 1, strings.Count(strings.Join(s.allCalls(t), "\n"), modelsQuery), "asked once, after Helm")
			assert.NotContains(t, res.output, "do not declare")
		})
		for _, tt := range []struct{ name, extra, wantNames string }{
			{"one by hand", "hand-made", "hand-made"},
			{"two", "hand-made old-one", "hand-made old-one"},
			{"a name that holds a declared one", "claude-opus-5-6-old", "claude-opus-5-6-old"},
			{"a name with a shell character, quoted", "a;b", `a\;b`},
		} {
			t.Run(sel+": "+tt.name, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				res := runSelection(t, s, sel, "STUB_CLUSTER_EXTRA_MODELS="+tt.extra)
				assert.Equal(t, 1, res.exit, res.output)
				assert.Contains(t, res.output, "AgentgatewayModels that the values of this run do not declare are installed after the upgrade")
				assert.Contains(t, res.output, ":"+" "+tt.wantNames+"; "+deleteLine+tt.wantNames)
				assertNoAgentWait(t, s)
				assert.NotContains(t, res.output, " ready")
			})
		}
	}

	// The wait for a model that is being deleted is 30 s with a listing every 2 s in the script; the sandbox's
	// copy of it is shortened so the test that waits the whole time takes seconds.
	shortWait := func(t *testing.T, s *sandbox, wait, poll int) {
		t.Helper()
		path := filepath.Join(s.root, "hack", "profile.sh")
		data, err := os.ReadFile(path) //nolint:gosec // the sandbox's own file
		require.NoError(t, err)
		text := string(data)
		for _, kv := range [][2]string{
			{"STRAY_WAIT_SECONDS=30", "STRAY_WAIT_SECONDS=" + strconv.Itoa(wait)},
			{"STRAY_POLL_SECONDS=2", "STRAY_POLL_SECONDS=" + strconv.Itoa(poll)},
		} {
			require.Contains(t, text, kv[0], "the seam is in the script")
			text = strings.Replace(text, kv[0], kv[1], 1)
		}
		require.NoError(t, os.WriteFile(path, []byte(text), 0o700)) //nolint:gosec // the sandbox's own script
	}

	t.Run("a stray that is being deleted is waited for, and gone once it is", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		shortWait(t, s, 10, 1)
		res := s.run(t, "hack/profile.sh", []string{"STUB_CLUSTER_DELETING_MODELS=on-its-way-out", "STUB_DELETING_GONE_AFTER=2"}, "mock")
		require.Equal(t, 0, res.exit, res.output)
		assert.Contains(t, res.output, "waiting for AgentgatewayModels that are being deleted: on-its-way-out")
		assert.NotContains(t, res.output, "do not declare")
		assert.Equal(t, 3, strings.Count(strings.Join(s.allCalls(t), "\n"), modelsQuery), "listed again until it was gone")
		assert.Contains(t, res.output, "profile mock ready")
	})

	t.Run("a stray that is still being deleted when the wait is over is reported apart, with no delete command", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		shortWait(t, s, 2, 1)
		res := s.run(t, "hack/profile.sh", []string{"STUB_CLUSTER_DELETING_MODELS=held-by-finalizer"}, "mock")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "waiting for AgentgatewayModels that are being deleted: held-by-finalizer")
		assert.Contains(t, res.output, "are being deleted but still installed after 2s, held by a finalizer or the controller that owns it")
		assert.Contains(t, res.output, "still reach their provider: held-by-finalizer; deleting them again changes nothing")
		assert.NotContains(t, res.output, "delete them with", "a delete does nothing to a model that is already being deleted")
		assert.NotContains(t, res.output, "installed after the upgrade")
		assert.Greater(t, strings.Count(strings.Join(s.allCalls(t), "\n"), modelsQuery), 1, "it was listed again before the report")
		assertNoAgentWait(t, s)
		assert.NotContains(t, res.output, " ready")
	})

	t.Run("a stray that is not being deleted is reported after the wait, and the held one apart", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		shortWait(t, s, 2, 1)
		res := s.run(t, "hack/profile.sh", []string{"STUB_CLUSTER_DELETING_MODELS=on-its-way-out", "STUB_CLUSTER_EXTRA_MODELS=staying"}, "mock")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "waiting for AgentgatewayModels that are being deleted: on-its-way-out", "the wait runs although a stray is already certain")
		assert.Contains(t, res.output, "are being deleted but still installed after 2s")
		assert.Contains(t, res.output, deleteLine+"staying\n", "the plain stray alone has the delete line")
		assert.NotContains(t, res.output, deleteLine+"staying on-its-way-out")
		assert.Contains(t, res.output, "still reach their provider: on-its-way-out; deleting them again changes nothing")
		assert.Greater(t, strings.Count(strings.Join(s.allCalls(t), "\n"), modelsQuery), 1, "listed again during the wait")
	})

	t.Run("a model that disappears during the wait is not reported, the stray beside it still is", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		shortWait(t, s, 10, 1)
		res := s.run(t, "hack/profile.sh", []string{"STUB_CLUSTER_DELETING_MODELS=on-its-way-out", "STUB_DELETING_GONE_AFTER=2", "STUB_CLUSTER_EXTRA_MODELS=staying"}, "mock")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "waiting for AgentgatewayModels that are being deleted: on-its-way-out")
		assert.Contains(t, res.output, deleteLine+"staying\n")
		assert.NotContains(t, res.output, "being deleted but still installed")
		assert.NotContains(t, res.output, "deleting them again")
		assert.NotContains(t, res.output, deleteLine+"staying on-its-way-out")
		assert.NotContains(t, res.output, "kubectl -n drydock-inference delete agentgatewaymodel staying on-its-way-out")
	})

	t.Run("a model the values null and a failed upgrade left is a stray", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		dry := dryRunOf(`{"models":{"claude-sonnet-5-5":null}}`)
		res := s.run(t, "hack/profile.sh", []string{"STUB_DRYRUN_JSON=" + dry, "STUB_CLUSTER_MODELS=claude-opus-5-6 claude-haiku-5-5 claude-sonnet-5-5"}, "mock")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, deleteLine+"claude-sonnet-5-5")
	})

	t.Run("a listing that fails is an error before the waits", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, "hack/profile.sh", []string{"STUB_MODELS_FAIL=1"}, "mock")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "could not list the AgentgatewayModels in drydock-inference")
		assert.NotContains(t, strings.Join(s.calls(t), "\n"), "rollout status")
	})
}

// TestProfileScriptRemovedSinceLastApply: what the release's user values declared at the last apply and this
// run's do not is logged by name, after the upgrade, and only names jq checked are printed.
func TestProfileScriptRemovedSinceLastApply(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	const prefix = "removed since the last apply, which the values of this run no longer declare, "
	tests := []struct {
		name    string
		release string
		want    []string
		absent  []string
	}{
		{"models and agents that left", `{"models":{"old-model":{"provider":"openrouter"},"claude-opus-5-6":{"provider":"mock"}},"agents":{"old-agent":{},"sample":{}}}`,
			[]string{prefix + "models: old-model", prefix + "agents: old-agent"}, []string{"claude-opus-5-6", "sample"}},
		{"only models", `{"models":{"a-1":{},"b-2":{}}}`, []string{prefix + "models: a-1 b-2"}, []string{"agents:"}},
		{"only agents", `{"agents":{"a-1":{}}}`, []string{prefix + "agents: a-1"}, []string{"models:"}},
		{"a null in the old values is not a declaration", `{"models":{"gone-1":null},"agents":{"gone-2":null}}`, nil, []string{"gone-1", "gone-2", "removed since"}},
		{"nothing left", `{"models":{"claude-opus-5-6":{}},"agents":{"sample":{}}}`, nil, []string{"removed since"}},
		{"no user values", `null`, nil, []string{"removed since"}},
		{"a name that is not a plain one is not printed", `{"models":{"Bad_Name":{},"ok-1":{}}}`, []string{prefix + "models: ok-1"}, []string{"Bad_Name"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			res := s.run(t, script, []string{"STUB_RELEASE_VALUES=" + tt.release}, "mock")
			require.Equal(t, 0, res.exit, res.output)
			for _, want := range tt.want {
				assert.Contains(t, res.output, want)
			}
			for _, no := range tt.absent {
				assert.NotContains(t, res.output, no)
			}
			if len(tt.want) > 0 {
				assert.Less(t, strings.Index(res.output, "installing the drydock chart"), strings.Index(res.output, prefix), "said after the upgrade, which is what removed them")
			}
		})
	}
	t.Run("a first install says nothing", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, []string{"STUB_RELEASE_ABSENT=1"}, "mock")
		require.Equal(t, 0, res.exit, res.output)
		assert.NotContains(t, res.output, "removed since")
	})
	t.Run("a failed upgrade says nothing was removed", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, []string{"STUB_RELEASE_VALUES={\"models\":{\"old-model\":{}}}", "STUB_HELM_FAIL=1"}, "mock")
		assert.Equal(t, 1, res.exit, res.output)
		assert.NotContains(t, res.output, "removed since")
	})
}

// TestProfileScriptNewCallsRunOnlyVerifiedTools: the read of the release's values and the dry run are made
// with the verified helm and jq. A .bin/helm or .bin/jq that make tools did not install is never run. The
// hostile environment (a CDPATH, exported functions, BASH_ENV) is covered for this script by hack/cleanenv_test.go,
// which runs it as make does.
func TestProfileScriptNewCallsRunOnlyVerifiedTools(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	for _, tool := range []string{"helm", "jq"} {
		t.Run("a planted "+tool, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			marker := filepath.Join(s.stubDir, "planted-ran")
			require.NoError(t, os.WriteFile(filepath.Join(s.root, ".bin", tool), []byte("#!/bin/sh\n: > '"+marker+"'\nexit 0\n"), 0o700)) //nolint:gosec // a planted tool must be executable
			res := s.run(t, script, nil, "mock")
			assert.Equal(t, 1, res.exit, res.output)
			assert.Contains(t, res.output, tool)
			assert.NoFileExists(t, marker, "the planted tool never ran")
			assert.Empty(t, s.calls(t), "nothing reached the cluster")
		})
	}
	// The lookup of a key Secret is a call of its own, made off CI only.
	t.Run("a planted kubectl, off CI", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		keyringTool := s.stubSecretTool(t)
		marker := filepath.Join(s.stubDir, "planted-ran")
		require.NoError(t, os.WriteFile(filepath.Join(s.root, ".bin", "kubectl"), []byte("#!/bin/sh\n: > '"+marker+"'\nexit 0\n"), 0o700)) //nolint:gosec // a planted tool must be executable
		res := s.run(t, script, []string{"GITHUB_ACTIONS=false"}, "anthropic")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "kubectl")
		assert.NoFileExists(t, marker, "the planted kubectl never ran")
		assert.NoFileExists(t, keyringTool, "no keyring call")
	})
	t.Run("a CDPATH, off CI", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		keyringTool := s.stubSecretTool(t)
		planted := plainTempDir(t)
		marker := filepath.Join(s.stubDir, "planted-ran")
		for _, name := range []string{"hack/lib.sh", ".bin/kubectl"} {
			path := filepath.Join(planted, name)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
			require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n: > '"+marker+"'\n"), 0o700)) //nolint:gosec // a planted file must be executable
		}
		res := s.run(t, script, []string{"GITHUB_ACTIONS=false", "CDPATH=" + planted}, "anthropic")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{secretLookup("anthropic-api-key")}, secretLookups(t, s), "the verified kubectl did the lookup")
		assert.NoFileExists(t, marker, "nothing planted ran")
		assert.NoFileExists(t, keyringTool, "no keyring call")
		assert.Empty(t, createdSecrets(t, s), "the Secret that exists was kept")
	})
}

// stubSecretTool points the sandbox's lib.sh at a secret-tool of its own, so a run off CI can never reach the
// host's, and returns the file that stub writes if it runs.
func (s *sandbox) stubSecretTool(t *testing.T) string {
	t.Helper()
	called := filepath.Join(s.stubDir, "secret-tool-ran")
	tool := filepath.Join(s.stubDir, "secret-tool")
	require.NoError(t, os.WriteFile(tool, []byte("#!/bin/sh\n: > '"+called+"'\nexit 1\n"), 0o700)) //nolint:gosec // a stub must be executable
	lib := filepath.Join(s.root, "hack", "lib.sh")
	data, err := os.ReadFile(lib) //nolint:gosec // the sandbox's own file
	require.NoError(t, err)
	const host = `SECRET_TOOL_BIN="/usr/bin/secret-tool"`
	require.Contains(t, string(data), host)
	require.NoError(t, os.WriteFile(lib, []byte(strings.Replace(string(data), host, `SECRET_TOOL_BIN="`+tool+`"`, 1)), 0o600)) //nolint:gosec // the sandbox's own file
	return called
}

// selfHostedModels is a dry run whose values serve local-coder through a selfhosted provider, beside what the
// selection declares and the extra models given (name to provider, whose type is its name).
func selfHostedModels(t *testing.T, selection string, extra ...[2]string) string {
	t.Helper()
	var config struct {
		Providers map[string]any `json:"providers"`
		Models    map[string]any `json:"models"`
	}
	var orModels []string
	if strings.Contains(selection, "openrouter") {
		orModels = []string{"deepseek-v4-1-flash"}
	}
	require.NoError(t, json.Unmarshal([]byte(selectionConfig(selection, orModels)), &config))
	config.Providers["local"] = map[string]any{"type": "selfhosted"}
	config.Models["local-coder"] = map[string]any{"provider": "local"}
	for _, m := range extra {
		config.Providers[m[1]] = map[string]any{"type": m[1]}
		config.Models[m[0]] = map[string]any{"provider": m[1]}
	}
	out, err := json.Marshal(config)
	require.NoError(t, err)
	return dryRunOf(string(out))
}

// selfHostedKeyed is selfHostedModels whose local provider names a key Secret.
func selfHostedKeyed(t *testing.T, selection, secret string) string {
	t.Helper()
	dry := selfHostedModels(t, selection)
	const provider = `"local":{"type":"selfhosted"}`
	require.Contains(t, dry, provider)
	return strings.Replace(dry, provider, `"local":{"type":"selfhosted","secretRef":{"name":"`+secret+`"}}`, 1)
}

// enrolledPlatform writes the trust and the kubeconfig that an existing or a disposable platform needs, and returns
// the variables of a run on it.
func enrolledPlatform(t *testing.T, s *sandbox, platform string) []string {
	t.Helper()
	const server, ca, uid = "https://198.51.100.1:443", "synthetic-ca", "uid-1234"
	dir, err := filepath.EvalSymlinks(plainTempDir(t))
	require.NoError(t, err)
	kubeconfig := filepath.Join(dir, "cluster.kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfig, []byte("apiVersion: v1\nkind: Config\nclusters:\n- name: t\n  cluster:\n"+
		"    server: "+server+"\n    certificate-authority-data: "+b64(ca)+"\nusers:\n- name: t\n  user:\n"+
		"    client-certificate-data: "+b64("synthetic-cert")+"\n    client-key-data: "+b64("synthetic-key")+"\n"), 0o600))
	sum := sha256.Sum256([]byte(ca))
	trust := map[string]string{"api_server": server, "api_ca_sha256": hex.EncodeToString(sum[:])}
	trustFile := filepath.Join(s.home, ".config", "drydock", "cluster-trust.json")
	if platform == "disposable" {
		trust["kubeconfig_path"], trust["cluster_uid"] = kubeconfig, uid
		trustFile = filepath.Join(dir, "disposable-trust.json")
	}
	doc, err := json.Marshal(trust)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(trustFile), 0o700))
	require.NoError(t, os.WriteFile(trustFile, doc, 0o600))
	if platform != "disposable" {
		return []string{"DRYDOCK_PLATFORM=" + platform, "DRYDOCK_KUBECONFIG=" + kubeconfig}
	}
	docSum := sha256.Sum256(doc)
	marker := `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"drydock-e2e-disposable","namespace":"kube-system"},` +
		`"data":{"mode":"disposable","cluster_uid":"` + uid + `","api_server":"` + server + `"}}`
	return []string{
		"DRYDOCK_PLATFORM=disposable", "DRYDOCK_DISPOSABLE_TRUST_FILE=" + trustFile,
		"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + hex.EncodeToString(docSum[:]), "STUB_DISPOSABLE_CM=" + marker,
	}
}

// selfHostedNotCalled is the line a run that serves a self-hosted model logs.
const selfHostedNotCalled = "the self-hosted endpoint was not called"

// createdSecrets are the names of the Secrets the run stored, sorted: those made with `create secret generic` and
// those applied as a manifest, which is how the AWS credential is stored.
func createdSecrets(t *testing.T, s *sandbox) []string {
	t.Helper()
	var names []string
	for _, call := range s.calls(t) {
		if _, rest, ok := strings.Cut(call, "create secret generic "); ok {
			name, _, _ := strings.Cut(rest, " ")
			names = append(names, name)
		}
	}
	const manifest = "kind: Secret\nmetadata:\n  name: "
	applied := strings.Split(strings.Join(s.recorded(t, "stdin.apply"), "\n"), manifest)
	for _, rest := range applied[1:] {
		name, _, _ := strings.Cut(rest, "\n")
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// keyedModels is a mock dry run with one selfhosted provider and one model on it for each entry of secrets, whose
// secretRef names the entry ("" for a provider with none).
func keyedModels(t *testing.T, secrets ...string) string {
	t.Helper()
	providers, models := map[string]any{}, map[string]any{}
	for i, secret := range secrets {
		provider := map[string]any{"type": "selfhosted"}
		if secret != "" {
			provider["secretRef"] = map[string]any{"name": secret}
		}
		name := strconv.Itoa(i)
		providers["local-"+name] = provider
		models["coder-"+name] = map[string]any{"provider": "local-" + name}
	}
	out, err := json.Marshal(map[string]any{"providers": providers, "models": models})
	require.NoError(t, err)
	return dryRunOf(string(out))
}

// secretLookups are the kubectl calls that name the resource secret, in order.
func secretLookups(t *testing.T, s *sandbox) []string {
	t.Helper()
	var found []string
	for _, call := range s.calls(t) {
		if strings.Contains(call, "get secret") {
			found = append(found, call)
		}
	}
	return found
}

func secretLookup(name string) string {
	return "-n drydock-inference get secret " + name + " --ignore-not-found -o name"
}

// assertNothingChanged requires that the run applied no Namespace, stored no Secret and did not upgrade.
func assertNothingChanged(t *testing.T, s *sandbox, res result) {
	t.Helper()
	assert.Contains(t, res.output, "nothing was changed")
	assert.Empty(t, s.helmCalls(t), "no upgrade")
	assert.Empty(t, createdSecrets(t, s), "no store")
	assert.NotContains(t, strings.Join(s.calls(t), "\n"), "apply", "no Namespace")
	assert.NotContains(t, res.output, "keychain prompt")
	assert.NotContains(t, res.output, " ready")
}

// TestProfileScriptSelfHostedKeySecret: the Secret that a selfhosted provider names is the operator's own, so it
// is looked up by name before anything is changed.
func TestProfileScriptSelfHostedKeySecret(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	missing := func(name string) string {
		return "error: the Secret " + name + ", which a selfhosted provider names, does not exist in namespace " +
			"drydock-inference; create it (docs/selfhosted.md, Store the key); nothing was changed"
	}

	t.Run("a Secret that exists is looked up by name before anything changes", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, []string{"STUB_DRYRUN_JSON=" + keyedModels(t, "local-model-key")}, "mock")
		require.Equal(t, 0, res.exit, res.output)
		assert.Equal(t, []string{secretLookup("local-model-key")}, secretLookups(t, s))
		require.Len(t, s.helmCalls(t), 1)
		all := s.allCalls(t)
		lookup := indexOf(all, "kubectl "+secretLookup("local-model-key"))
		dry := slices.IndexFunc(all, func(c string) bool { return strings.HasPrefix(c, "helm-dry-run ") })
		apply := indexOf(all, "kubectl apply --server-side -f -")
		require.GreaterOrEqual(t, dry, 0)
		require.GreaterOrEqual(t, apply, 0)
		assert.Less(t, dry, lookup, "after the offline dry run")
		assert.Less(t, lookup, apply, "before the Namespace")
	})

	tests := []struct {
		name            string
		secrets         []string
		absent          []string
		lookups, errors []string
	}{
		{"one missing", []string{"key-a"}, []string{"key-a"}, []string{"key-a"}, []string{"key-a"}},
		{"two missing are both named", []string{"key-a", "key-b"}, []string{"key-a", "key-b"}, []string{"key-a", "key-b"}, []string{"key-a", "key-b"}},
		{"only the missing one is named", []string{"key-a", "key.b"}, []string{"key.b"}, []string{"key-a", "key.b"}, []string{"key.b"}},
		{"a shared Secret is looked up and named once", []string{"key-a", "key-a"}, []string{"key-a"}, []string{"key-a"}, []string{"key-a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			res := s.run(t, script, []string{
				"STUB_DRYRUN_JSON=" + keyedModels(t, tt.secrets...),
				"STUB_ABSENT_SECRETS=" + strings.Join(tt.absent, " "),
			}, "mock")
			assert.Equal(t, 2, res.exit, res.output)
			var lookups []string
			for _, name := range tt.lookups {
				lookups = append(lookups, secretLookup(name))
			}
			assert.Equal(t, lookups, secretLookups(t, s))
			assert.Equal(t, len(tt.errors), strings.Count(res.output, "error:"), res.output)
			for _, name := range tt.errors {
				assert.Equal(t, 1, strings.Count(res.output, missing(name)), res.output)
			}
			assertNothingChanged(t, s, res)
		})
	}

	// The keys of the selection's own backends are stored after the lookup, so none is stored or read.
	for _, selection := range allSelections {
		t.Run(selection+" stores no key of its own when the Secret is missing", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			res := runSelection(t, s, selection, "STUB_DRYRUN_JSON="+selfHostedKeyed(t, selection, "key-a"), "STUB_ABSENT_SECRETS=key-a")
			assert.Equal(t, 2, res.exit, res.output)
			assert.Contains(t, res.output, missing("key-a"))
			assertNothingChanged(t, s, res)
		})
	}

	t.Run("a lookup that fails is not a missing Secret", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, []string{"STUB_DRYRUN_JSON=" + keyedModels(t, "key-a", "key-b"), "STUB_SECRET_LOOKUP_FAIL=1"}, "mock")
		assert.Equal(t, 1, res.exit, res.output)
		assert.Contains(t, res.output, "could not look up the Secret key-a in drydock-inference; nothing was changed")
		assert.NotContains(t, res.output, "does not exist")
		assert.Equal(t, []string{secretLookup("key-a")}, secretLookups(t, s), "the first failure ends the run")
		assertNothingChanged(t, s, res)
	})

	noLookup := []struct{ name, config string }{
		{"a provider with no secretRef", `{"providers":{"local":{"type":"selfhosted"}},"models":{"coder":{"provider":"local"}}}`},
		{"a secretRef set to null", `{"providers":{"local":{"type":"selfhosted","secretRef":null}},"models":{"coder":{"provider":"local"}}}`},
		{"a provider that serves no model", `{"providers":{"local":{"type":"selfhosted","secretRef":{"name":"key-a"}}}}`},
		{"a provider whose only model is null", `{"providers":{"local":{"type":"selfhosted","secretRef":{"name":"key-a"}}},"models":{"coder":null}}`},
		{"a Secret of a provider of another type", `{"providers":{"mock":{"type":"mock","secretRef":{"name":"key-a"}}}}`},
	}
	for _, tt := range noLookup {
		t.Run("no lookup: "+tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			res := s.run(t, script, []string{"STUB_DRYRUN_JSON=" + dryRunOf(tt.config), "STUB_ABSENT_SECRETS=key-a"}, "mock")
			require.Equal(t, 0, res.exit, res.output)
			assert.Empty(t, secretLookups(t, s))
			require.Len(t, s.helmCalls(t), 1)
		})
	}

	badNames := []struct{ name, ref string }{
		{"a space", `{"name":"KEY CANARY"}`},
		{"a flag", `{"name":"--KEY-CANARY"}`},
		{"a second line", `{"name":"key\nKEY-CANARY"}`},
		{"254 characters", `{"name":"` + strings.Repeat("a", 254) + `"}`},
		{"no name", `{}`},
		{"not an object", `"KEY-CANARY"`},
	}
	for _, tt := range badNames {
		t.Run("a name that is not a Secret's is refused and never looked up: "+tt.name, func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			dry := dryRunOf(`{"providers":{"local":{"type":"selfhosted","secretRef":` + tt.ref + `}},"models":{"coder":{"provider":"local"}}}`)
			res := s.run(t, script, []string{"STUB_DRYRUN_JSON=" + dry}, "mock")
			assert.Equal(t, 1, res.exit, res.output)
			assert.Contains(t, res.output, "secretRef.name is not the name of a Secret")
			assert.NotContains(t, res.output, "CANARY")
			assert.Empty(t, secretLookups(t, s))
			assertNothingChanged(t, s, res)
		})
	}
}

// TestProfileScriptSelfHosted: a selfhosted provider uses no key this script stores, so every selection takes it,
// except on a disposable cluster, and it opens nothing for another type. The chart does not know the type here:
// the dry run is the stub's.
func TestProfileScriptSelfHosted(t *testing.T) {
	t.Parallel()
	const script = "hack/profile.sh"
	secrets := map[string][]string{
		"mock": nil, "anthropic": {"anthropic-api-key"}, "bedrock": {"bedrock-credentials"}, "openrouter": {"openrouter-api-key"},
		"anthropic,openrouter": {"anthropic-api-key", "openrouter-api-key"},
		"bedrock,openrouter":   {"bedrock-credentials", "openrouter-api-key"},
	}
	for _, selection := range allSelections {
		t.Run(selection+" takes it and stores only its own keys", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			res := runSelection(t, s, selection, "STUB_DRYRUN_JSON="+selfHostedModels(t, selection))
			require.Equal(t, 0, res.exit, res.output)
			require.Len(t, s.helmCalls(t), 1)
			assert.Equal(t, secrets[selection], createdSecrets(t, s))
			all := s.allCalls(t)
			for _, cond := range []string{"Accepted", "ResolvedRefs"} {
				assert.GreaterOrEqual(t, indexOf(all, "kubectl "+conditionCall("local-coder", cond)), 0, "the model is awaited: "+cond)
			}
			assert.Equal(t, 1, strings.Count(res.output, selfHostedNotCalled), "one line")
			assert.Less(t, strings.Index(res.output, selfHostedNotCalled), strings.Index(res.output, " ready"))
		})
		t.Run(selection+" without it says nothing of an endpoint", func(t *testing.T) {
			t.Parallel()
			s := newSandbox(t)
			res := runSelection(t, s, selection)
			require.Equal(t, 0, res.exit, res.output)
			assert.NotContains(t, res.output, selfHostedNotCalled)
		})
	}

	t.Run("a provider that no model uses is not served", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, []string{"STUB_DRYRUN_JSON=" + dryRunOf(`{"providers":{"local":{"type":"selfhosted"}}}`)}, "mock")
		require.Equal(t, 0, res.exit, res.output)
		assert.NotContains(t, res.output, selfHostedNotCalled)
	})

	t.Run("a model that the gateway does not accept gets no line about the endpoint", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, []string{"STUB_DRYRUN_JSON=" + selfHostedModels(t, "mock"), "STUB_MODELS_FAIL=1"}, "mock")
		assert.Equal(t, 1, res.exit, res.output)
		assert.NotContains(t, res.output, selfHostedNotCalled)
	})

	// The type before or after the other one in the values: neither order lets the other type through.
	for _, other := range []string{"anthropic", "bedrock", "openrouter"} {
		for _, order := range []string{"first", "last"} {
			t.Run("mock still refuses "+other+" beside it, "+other+" "+order, func(t *testing.T) {
				t.Parallel()
				s := newSandbox(t)
				local := `"local-coder":{"provider":"local"}`
				stray := `"stray-1":{"provider":"` + other + `"}`
				models := local + "," + stray
				if order == "first" {
					models = stray + "," + local
				}
				dry := dryRunOf(`{"providers":{"local":{"type":"selfhosted"},"` + other + `":{"type":"` + other + `"}},"models":{` + models + `}}`)
				res := s.run(t, script, []string{"STUB_DRYRUN_JSON=" + dry}, "mock")
				assert.Equal(t, 2, res.exit, res.output)
				assert.Contains(t, res.output, "serve models through provider type "+other+", which the selection mock does not name")
				assert.Contains(t, res.output, "nothing was changed")
				assert.Empty(t, s.helmCalls(t), "no upgrade")
				assert.NotContains(t, strings.Join(s.calls(t), "\n"), "apply", "no Namespace and no Secret")
			})
		}
	}

	t.Run("anthropic still refuses openrouter beside it", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		dry := selfHostedModels(t, "anthropic", [2]string{"stray-1", "openrouter"})
		res := runSelection(t, s, "anthropic", "STUB_DRYRUN_JSON="+dry)
		assert.Equal(t, 2, res.exit, res.output)
		assert.Contains(t, res.output, "serve models through provider type openrouter")
		assert.Empty(t, s.helmCalls(t))
		assert.Empty(t, createdSecrets(t, s))
	})

	t.Run("an existing cluster takes it", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		env := append(enrolledPlatform(t, s, "existing"), "STUB_DRYRUN_JSON="+selfHostedModels(t, "mock"))
		res := s.run(t, script, env, "mock")
		require.Equal(t, 0, res.exit, res.output)
		require.Len(t, s.helmCalls(t), 1)
		assert.Contains(t, res.output, selfHostedNotCalled)
	})

	t.Run("a disposable cluster takes mock alone", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		res := s.run(t, script, enrolledPlatform(t, s, "disposable"), "mock")
		require.Equal(t, 0, res.exit, res.output)
		require.Len(t, s.helmCalls(t), 1)
	})

	t.Run("a disposable cluster refuses it with nothing changed", func(t *testing.T) {
		t.Parallel()
		s := newSandbox(t)
		env := append(enrolledPlatform(t, s, "disposable"), "STUB_DRYRUN_JSON="+selfHostedModels(t, "mock"))
		res := s.run(t, script, env, "mock")
		assert.Equal(t, 2, res.exit, res.output)
		assert.Contains(t, res.output, "DRYDOCK_PLATFORM=disposable is mock-only")
		assert.Contains(t, res.output, "provider type selfhosted")
		assert.Contains(t, res.output, "nothing was changed")
		assert.Empty(t, s.helmCalls(t), "no upgrade")
		assert.Empty(t, createdSecrets(t, s), "no store")
		assert.NotContains(t, strings.Join(s.calls(t), "\n"), "apply", "no Namespace")
		assert.NotContains(t, res.output, " ready")
	})
}
