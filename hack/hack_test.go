package hack_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"cmp"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// pinnedKagentDarwinArm64 is the sha256 of the kagent v1.1.1 darwin-arm64 release asset, checked by hand
// against the release's own .sha256 file. It is deliberately independent of install/checksums.txt, the
// file under test, so it must change in the same commit as every KAGENT_VERSION bump (last updated for 1.1.1).
const pinnedKagentDarwinArm64 = "0d487a4598e01d04792ad71308fe526d4365eb94ad677679e3df9ead4f50a6a7"

// recorderLib appends a whole invocation as one line in a single write. Stubs in a pipeline
// (kagent | jq) run concurrently, so per-argument appends would interleave.
const recorderLib = `record() {
  tab=$(printf '\t')
  line=$(basename "$0")
  for a in "$@"; do line="$line$tab$a"; done
  printf '%s\n' "$line" >> "$REC/calls.log"
}
`

var allTools = []string{"kubectl", "helm", "kind", "kagent", "jq", "gitleaks", "tflint", "golangci-lint", "shellcheck", "tofu", "tflint-ruleset-aws", "grype"}

var allPlatforms = []string{"darwin-arm64", "linux-amd64", "linux-arm64"}

// fixture is a throwaway repo root holding copies of the scripts under test, so ROOT (derived from
// the script location by hack/lib.sh) points at a temp directory and .bin, .cache and .kube never
// touch the real tree. Stub executables live in stubs, first on PATH after .bin.
type fixture struct {
	root  string
	stubs string
	rec   string
	sys   string   // symlinks to the host's basic utilities, minus hostTools
	home  string   // the fixture's "real" home directory, the one passwd_home reports
	sock  string   // a Docker socket use_docker_host accepts
	pre   []string // variables every run gets after the defaults and before a test's own

	t      *testing.T
	kr     string // the fixture's keyring tools (security, secret-tool) and their store
	runDir string // the fixture's RUN_USER_DIR, holding <uid>/bus
}

// hostTools are the project tools the scripts look for. They never reach a test through the host
// PATH: a runner image that ships a real kubectl would otherwise run it where a test expects the
// tool to be missing. A test gets one only as a stub in fixture.stubs.
var hostTools = map[string]bool{
	"kubectl": true, "helm": true, "kind": true, "kagent": true, "jq": true, "gitleaks": true,
	"terraform": true, "tflint": true, "docker": true, "shellcheck": true, "golangci-lint": true,
	"kubeconform": true, "tofu": true, "tflint-ruleset-aws": true, "grype": true,
}

var (
	sharedSystemBinOnce sync.Once
	sharedSystemBin     string
	sharedSystemBinErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if sharedSystemBin != "" {
		_ = os.Chmod(sharedSystemBin, 0o700) //nolint:gosec // restore write bit to remove temp directory
		_ = os.RemoveAll(sharedSystemBin)
	}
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
			if hostTools[name] {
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
	return nil
}

// systemBin returns the shared read-only directory of symlinks to every executable in the host's
// /usr/bin and /bin except hostTools, so coreutils, bash and curl work and nothing else can leak in.
// It is created lazily so subprocess helper invocations (such as TestHelperUnixSocket) never touch TMPDIR.
func systemBin(t *testing.T) string {
	t.Helper()
	sharedSystemBinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "drydock-sysbin-*")
		if err != nil {
			sharedSystemBinErr = fmt.Errorf("create shared systemBin: %w", err)
			return
		}
		if err := populateSystemBin(dir); err != nil {
			_ = os.RemoveAll(dir)
			sharedSystemBinErr = fmt.Errorf("populate shared systemBin: %w", err)
			return
		}
		// Make the shared directory read-only and owner-private so any test that tries to mutate it fails immediately.
		if err := os.Chmod(dir, 0o500); err != nil { //nolint:gosec // owner-only read+traverse directory of system binary symlinks
			_ = os.RemoveAll(dir)
			sharedSystemBinErr = fmt.Errorf("chmod shared systemBin: %w", err)
			return
		}
		sharedSystemBin = dir
	})
	require.NoError(t, sharedSystemBinErr)
	return sharedSystemBin
}

// mutableSystemBin returns a per-test copy of systemBin for tests that remove an entry from it.
func mutableSystemBin(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, populateSystemBin(dir))
	return dir
}

// useMutableSystemBin replaces f.sys with a per-test directory and updates the fixture's lib.sh
// SYSTEM_PATH so tests that remove a system binary do not mutate the shared directory.
func (f *fixture) useMutableSystemBin(t *testing.T) {
	t.Helper()
	old := f.sys
	f.sys = mutableSystemBin(t)
	lib := filepath.Join(f.root, "hack", "lib.sh")
	data, err := os.ReadFile(lib) //nolint:gosec // the fixture's own copy
	require.NoError(t, err)
	updated := strings.Replace(string(data), `SYSTEM_PATH="`+f.stubs+":"+old+`"`, `SYSTEM_PATH="`+f.stubs+":"+f.sys+`"`, 1)
	require.NotEqual(t, string(data), updated, "SYSTEM_PATH seam not found in fixture lib.sh")
	writeFile(t, lib, updated, 0o700)
}

type result struct {
	stdout string
	stderr string
	code   int
}

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	require.NoError(t, err)
	return filepath.Dir(wd)
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte(content), mode)) //nolint:gosec,nolintlint // test fixture, scripts must be executable; gosec reports this only in some runs
}

func copyFile(t *testing.T, src, dst string, mode os.FileMode) {
	t.Helper()
	data, err := os.ReadFile(src) //nolint:gosec // paths are repo files chosen by the tests
	require.NoError(t, err)
	writeFile(t, dst, string(data), mode)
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

// plainTempDir is t.TempDir without the test's name in the path. A subtest name can hold a comma
// (bedrock,openrouter), and profile.sh refuses a deployment file whose path has one: Helm's -f would split it.
// The fixture's values files live under rec.
func plainTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "dd")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func newFixture(t *testing.T, scripts ...string) *fixture {
	t.Helper()
	repo := repoRoot(t)
	// ROOT is the physical path (lib.sh resolves symlinks, and on macOS the temp directory is one).
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	home, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	f := &fixture{root: root, stubs: t.TempDir(), rec: plainTempDir(t), sys: systemBin(t), home: home, sock: dockerSocket(t), t: t, kr: t.TempDir()}
	f.runDir = busDir(t)
	for _, s := range append([]string{"lib.sh", "existing-admin.sh"}, scripts...) {
		copyFile(t, filepath.Join(repo, "hack", s), filepath.Join(f.root, "hack", s), 0o700)
	}
	// The scripts that handle a secret look system tools up in SYSTEM_PATH only. The fixture's copy of
	// lib.sh names the stub directory and the host's basic utilities instead of /usr/bin:/bin, which
	// is the one difference from the real file; .bin stays out of it, as in the real one.
	lib := filepath.Join(f.root, "hack", "lib.sh")
	libData, err := os.ReadFile(lib) //nolint:gosec // the fixture's own copy
	require.NoError(t, err)
	const systemPath = `SYSTEM_PATH="/usr/bin:/bin:/usr/sbin:/sbin"`
	const dockerDirs = `DOCKER_DIRS="/usr/local/bin:/opt/homebrew/bin"`
	const afterRoot = "export ROOT\n"
	const securityBin = `SECURITY_BIN="/usr/bin/security"`
	const secretToolBin = `SECRET_TOOL_BIN="/usr/bin/secret-tool"`
	const runUserDir = `RUN_USER_DIR="/run/user"`
	const ttyDev = `TTY_DEV="/dev/tty"`
	const goDirs = `GO_DIRS="/usr/local/go/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin"`
	const awsDirs = `AWS_DIRS="/opt/homebrew/bin:/usr/local/bin:/usr/bin"`
	for _, seam := range []string{systemPath, dockerDirs, afterRoot, securityBin, secretToolBin, runUserDir, ttyDev, goDirs, awsDirs} {
		require.Contains(t, string(libData), seam)
	}
	// The second seam keeps the host's own docker out of the directories docker is looked up in; the
	// third exports the variables a test passes to its stubs (see run) after the script was re-executed
	// under env -i, which drops them from the caller's environment like any other.
	patched := strings.Replace(string(libData), systemPath, `SYSTEM_PATH="`+f.stubs+":"+f.sys+`"`, 1)
	patched = strings.Replace(patched, dockerDirs, `DOCKER_DIRS="`+filepath.Join(f.root, "no-docker")+`"`, 1)
	patched = strings.Replace(patched, afterRoot, afterRoot+`[ ! -f "$ROOT/.test-env" ] || { set -a; . "$ROOT/.test-env"; set +a; }`+"\n", 1)
	patched = strings.Replace(patched, securityBin, `SECURITY_BIN="`+filepath.Join(f.kr, "security")+`"`, 1)
	patched = strings.Replace(patched, secretToolBin, `SECRET_TOOL_BIN="`+filepath.Join(f.kr, "secret-tool")+`"`, 1)
	patched = strings.Replace(patched, runUserDir, `RUN_USER_DIR="`+f.runDir+`"`, 1)
	// The terminal is a file of the fixture's, which a test fills with what the person types; absent, there is no terminal.
	patched = strings.Replace(patched, ttyDev, `TTY_DEV="`+filepath.Join(f.rec, "tty")+`"`, 1)
	// go is looked up in a directory of the fixture's outside the repository (use_go skips one inside it),
	// where a test puts a stub (goStub); absent, there is no go.
	patched = strings.Replace(patched, goDirs, `GO_DIRS="`+f.goDir()+`"`, 1)
	// aws is looked up in two directories of the fixture's outside the repository, where a test puts a stub
	// (awsStub puts it in the first); absent, there is no aws.
	patched = strings.Replace(patched, awsDirs, `AWS_DIRS="`+f.awsDir()+":"+f.awsDir2()+`"`, 1)
	// The user's own home directory and the Docker socket are the fixture's, not the host's: the later
	// definitions replace the library's. The keyring platform is Linux unless a test says KEYRING_PLATFORM.
	patched += "\npasswd_home() { printf '%s\\n' '" + f.home + "'; }\ndocker_socket_candidates() { printf '%s\\n' '" + f.sock + "'; }\n"
	patched += "keyring_platform() { printf '%s' \"${KEYRING_PLATFORM:-linux}\"; }\n"
	// The buildx plugin is a stub of the fixture's, not whatever Docker Desktop or a package put on the host.
	patched += "docker_plugin_dirs() { printf '%s\\n' '" + filepath.Join(f.kr, "plugins") + "'; }\n"
	writeFile(t, filepath.Join(f.kr, "plugins", "docker-buildx"), "#!/bin/sh\n", 0o700)
	writeFile(t, lib, patched, 0o700)
	for _, s := range []string{"versions.env", "checksums.txt", "binaries.sha256", "kagent-config.yaml", "kagent-config-eks.yaml", "oci-digests.txt"} {
		copyFile(t, filepath.Join(repo, "install", s), filepath.Join(f.root, "install", s), 0o600)
	}
	writeFile(t, filepath.Join(f.rec, "rec.sh"), recorderLib, 0o600)
	f.kind(t, kubeconfigBody)
	return f
}

// goDir is the fixture's GO_DIRS: one directory, outside the fixture root.
func (f *fixture) goDir() string { return filepath.Join(f.kr, "go-bin") }

// awsDir and awsDir2 are the fixture's AWS_DIRS, in that order: two directories outside the fixture root.
func (f *fixture) awsDir() string { return filepath.Join(f.kr, "aws-bin") }

func (f *fixture) awsDir2() string { return filepath.Join(f.kr, "aws-bin-2") }

// fixtureGoMod is the go line use_go compares every candidate's `go version` with.
const fixtureGoMod = "module example.com/fixture\n\ngo 1.27.4\n"

// goStub writes a go stub into DIR that answers `go version` with VERSION (without recording it, so a
// test's list of go calls holds only the builds and lists) and otherwise records its argv and
// environment and runs BODY. It writes the fixture's go.mod unless one exists.
func (f *fixture) goStub(t *testing.T, dir, version, body string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(f.root, "go.mod")); err != nil {
		f.write(t, "go.mod", fixtureGoMod)
	}
	writeFile(t, filepath.Join(dir, "go"), "#!/bin/sh\n"+
		"if [ \"$1\" = version ]; then echo 'go version go"+version+" linux/arm64'; exit 0; fi\n"+
		"REC='"+f.rec+"'\nFIXTURE_ROOT='"+f.root+"'\n. \"$REC/rec.sh\"\nrecord \"$@\"\n"+childEnvDump+body+"\n", 0o700)
}

// gitInit makes the fixture root a git work tree with nothing tracked, for the scripts that refuse files
// git does not track.
func (f *fixture) gitInit(t *testing.T) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "git", "-C", f.root, "init", "-q").CombinedOutput() //nolint:gosec // fixed tool, fixture directory
	require.NoError(t, err, string(out))
	// The scripts' git is a stub in front of the real one, so a test sees the environment git is given.
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	writeFile(t, filepath.Join(f.stubs, "git"),
		"#!/bin/sh\n/usr/bin/env > '"+f.rec+"/childenv-git-'$$\nexec '"+realGit+"' \"$@\"\n", 0o700)
}

// trusted writes the recording stub NAME into .bin and registers its sha256 for this platform in the
// fixture's install/binaries.sha256, the way make tools does for the real binary: what trusted_tool
// in lib.sh accepts. A later call for the same name replaces the stub and its entry.
func (f *fixture) trusted(t *testing.T, name, body string) {
	t.Helper()
	// REC is set in the script itself: some callers run it under env -i.
	content := "#!/bin/sh\nREC='" + f.rec + "'\n. \"$REC/rec.sh\"\nrecord \"$@\"\n" + childEnvDump + body + "\n"
	writeFile(t, filepath.Join(f.root, ".bin", name), content, 0o700)
	f.registerBinary(t, name, sha(content))
}

// registerBinary sets the expected sha256 of .bin/NAME for this platform in the fixture's
// install/binaries.sha256.
func (f *fixture) registerBinary(t *testing.T, name, digest string) {
	t.Helper()
	path := filepath.Join(f.root, "install", "binaries.sha256")
	data, err := os.ReadFile(path) //nolint:gosec // the fixture's own copy
	require.NoError(t, err)
	key := hostPlatform(t) + "/" + name
	var lines []string
	for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		if fields := strings.Fields(line); len(fields) < 2 || fields[1] != key {
			lines = append(lines, line)
		}
	}
	lines = append(lines, digest+"  "+key+"  fixture")
	writeFile(t, path, strings.Join(lines, "\n")+"\n", 0o600)
}

// stub writes an executable that first records its argv to calls.log, then runs body.
func (f *fixture) stub(t *testing.T, name, body string) {
	t.Helper()
	writeFile(t, filepath.Join(f.stubs, name),
		"#!/bin/sh\nREC='"+f.rec+"'\n. \"$REC/rec.sh\"\nrecord \"$@\"\n"+childEnvDump+body+"\n", 0o700)
}

// childEnvDump makes a stub write the environment it received to childenv-NAME-PID in the recorder
// directory, and the kubeconfig that KUBECONFIG names to kubeconfig-NAME-PID, so a test can show what a
// child of a script was given. /usr/bin/env is called by path: the stub is terminal.
const childEnvDump = `/usr/bin/env > "$REC/childenv-${0##*/}-$$"
if [ -n "${KUBECONFIG-}" ] && [ -f "$KUBECONFIG" ]; then : > "$REC/kubeconfig-${0##*/}-$$"; while IFS= read -r l; do printf '%s\n' "$l" >> "$REC/kubeconfig-${0##*/}-$$"; done < "$KUBECONFIG"; fi
`

// spy puts a wrapper for each of the system tools NAMES in front of the real one: it writes its
// environment to childenv-NAME-PID in the recorder directory and then runs the real tool, so a test sees
// what every program a script starts was given, not only the project tools it stubs.
func (f *fixture) spy(t *testing.T, names ...string) {
	t.Helper()
	for _, name := range names {
		tool, err := filepath.EvalSymlinks(filepath.Join(f.sys, name))
		if err != nil {
			continue // the host has no such tool
		}
		writeFile(t, filepath.Join(f.stubs, name),
			"#!/bin/sh\n/usr/bin/env > '"+f.rec+"/childenv-"+name+"-'$$\nexec '"+tool+"' \"$@\"\n", 0o700)
	}
}

// systemTools are the programs the secret-path scripts and lib.sh start by name from the system
// directories (spy wraps them in the tests that look at what a child received).
var systemTools = []string{"mktemp", "ls", "id", "rm", "mkdir", "ln", "tr", "head", "grep", "uname", "cut", "sed", "awk",
	"dirname", "cat", "date", "sleep", "seq", "readlink", "basename", "tail", "shasum", "sha256sum", "od"}

func (f *fixture) childEnvs(t *testing.T, name string) []map[string]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(f.rec, "childenv-"+name+"-*"))
	require.NoError(t, err)
	var out []map[string]string
	for _, file := range files {
		out = append(out, parseEnvFile(t, file))
	}
	return out
}

// kubeconfigBody is what the kind stub prints for `kind get kubeconfig`: a cluster on the loopback
// address, the only server the scripts accept.
const kubeconfigBody = `apiVersion: v1
kind: Config
clusters:
- cluster:
    certificate-authority-data: AAAA
    server: https://127.0.0.1:34567
  name: kind-drydock
contexts:
- context:
    cluster: kind-drydock
    user: kind-drydock
  name: kind-drydock
current-context: kind-drydock
users:
- name: kind-drydock
  user:
    client-certificate-data: AAAA
    client-key-data: AAAA
`

// kind registers the verified kind stub that prints config for `get kubeconfig`. It records nothing in
// calls.log, so a test's list of calls holds only the tools it is about.
func (f *fixture) kind(t *testing.T, config string) {
	t.Helper()
	content := "#!/bin/sh\n/usr/bin/env > '" + f.rec + "/childenv-kind-'$$\ncat <<'KUBECONFIG_EOF'\n" + config + "KUBECONFIG_EOF\n"
	writeFile(t, filepath.Join(f.root, ".bin", "kind"), content, 0o700)
	f.registerBinary(t, "kind", sha(content))
}

func (f *fixture) write(t *testing.T, rel, content string) {
	t.Helper()
	writeFile(t, filepath.Join(f.root, rel), content, 0o600)
}

func (f *fixture) env(extra ...string) []string {
	// An entry TTY_TYPED=text is not an environment variable: it is what the person types on the terminal, which
	// is the fixture's tty file (TTY_DEV in lib.sh).
	var kept []string
	for _, kv := range extra {
		if typed, ok := strings.CutPrefix(kv, ttyTyped); ok {
			writeFile(f.t, filepath.Join(f.rec, "tty"), typed+"\n", 0o600)
			continue
		}
		kept = append(kept, kv)
	}
	extra = kept
	// Stubs first, then the host's basic utilities without any project tool (see hostTools).
	return append([]string{
		"PATH=" + f.stubs + ":" + f.sys,
		"REC=" + f.rec,
		"HOME=" + f.rec,
		// The tests that hand a secret to a script through the environment run as CI does (secrets from
		// the environment, GitHub Actions on Linux); the keyring tests set GITHUB_ACTIONS=false.
		"GITHUB_ACTIONS=true",
	}, append(slices.Clone(f.pre), extra...)...)
}

// ttyTyped marks an entry of a test's environment list as typed on the terminal (see env).
const ttyTyped = "TTY_TYPED="

// unmirrored are the variables run never hands to the stubs: the ones the script is expected to
// withhold or to replace, so a test sees what the script itself passes on.
func unmirrored(name string) bool {
	switch name {
	case "PATH", "HOME", "CDPATH", "GLOBIGNORE", "DEVELOPER_DIR", "SDKROOT", "BASH_ENV", "ENV", "SHELLOPTS", "BASHOPTS", "TMPDIR",
		"ANTHROPIC_API_KEY", "OPENROUTER_API_KEY", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_CREDENTIAL_EXPIRATION", "KUBECONFIG", "SECRET_VALUE", "STRAY_VARIABLE", "DOCKER_HOST", "XDG_DATA_HOME", "XDG_CACHE_HOME", "CURL_HOME", "DOCKER_CONFIG", "HELM_CONFIG_HOME", "KUBERC", "GITHUB_ACTIONS",
		"SSL_CERT_FILE", "CURL_CA_BUNDLE", "DRYDOCK_GATEWAY_TOKEN",
		"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "HELM_KUBEAPISERVER", "HELM_KUBETOKEN",
		"DRYDOCK_PLATFORM", "DRYDOCK_KUBECONFIG", "DRYDOCK_DISPOSABLE_TRUST_FILE", "DRYDOCK_DISPOSABLE_TRUST_SHA256", "DRYDOCK_KAGENT_CONFIG", "DRYDOCK_EXISTING_ADMIN_RECIPE":
		return true
	}
	// aws.sh drops every AWS_* variable but the two it keeps, so none is mirrored to the stubs.
	return name == "_DRYDOCK_CLEAN" || strings.HasPrefix(name, "BASH_FUNC_") || strings.HasPrefix(name, "GIT_") || strings.HasPrefix(name, "AWS_")
}

// writeTestEnv exports to the stubs the variables of env that are not unmirrored: the scripts drop all
// but their documented variables when they re-execute under env -i, and a stub that a test steers
// with a variable (a failure switch, a state) would not see it. A script run by a test that has no
// seam in its lib.sh ignores the file.
func (f *fixture) writeTestEnv(t *testing.T, env []string) {
	t.Helper()
	// A fixture rooted in the real repository (the lint-chart test) has the real lib.sh, with no seam.
	lib, err := os.ReadFile(filepath.Join(f.root, "hack", "lib.sh"))
	if err != nil || !strings.Contains(string(lib), ".test-env") {
		return
	}
	var b strings.Builder
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if unmirrored(name) {
			continue
		}
		b.WriteString("export " + name + "='" + strings.ReplaceAll(value, "'", `'\''`) + "'\n")
	}
	writeFile(t, filepath.Join(f.root, ".test-env"), b.String(), 0o600)
}

func (f *fixture) run(t *testing.T, script string, args []string, extra ...string) result {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), filepath.Join(f.root, "hack", script), args...) //nolint:gosec // fixture script
	cmd.Env = f.env(extra...)
	f.writeTestEnv(t, cmd.Env)
	return f.finish(t, script, cmd)
}

func (f *fixture) finish(t *testing.T, script string, cmd *exec.Cmd) result {
	t.Helper()
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := runRetrying(t, cmd)
	res := result{stdout: out.String(), stderr: errb.String()}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		res.code = ee.ExitCode()
	default:
		t.Fatalf("running %s: %v", script, err)
	}
	return res
}

// bash runs a snippet that sources the fixture's lib.sh.
func (f *fixture) bash(t *testing.T, snippet string, args ...string) result {
	t.Helper()
	argv := append([]string{"-c", `. "$1/hack/lib.sh"; ` + snippet, "bash", f.root}, args...)
	cmd := exec.CommandContext(t.Context(), "bash", argv...) //nolint:gosec // fixed shell wrapper
	cmd.Env = f.env()
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	res := result{stdout: out.String(), stderr: errb.String()}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		res.code = ee.ExitCode()
	default:
		t.Fatalf("bash: %v", err)
	}
	return res
}

func (f *fixture) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.rec, "calls.log"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimRight(string(data), "\n"), "\n")
}

func (f *fixture) callsTo(t *testing.T, name string) []string {
	t.Helper()
	var out []string
	for _, c := range f.calls(t) {
		if strings.HasPrefix(c, name+"\t") || c == name {
			out = append(out, c)
		}
	}
	return out
}

func sha(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

func parseEnvFile(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // repo file
	require.NoError(t, err)
	out := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		require.True(t, ok, "bad line in %s: %q", path, line)
		out[k] = v
	}
	return out
}

// --- lib.sh: verify_sha256 and fetch_verified -------------------------------------------------

func TestVerifySHA256(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	data := filepath.Join(f.root, "data.bin")
	writeFile(t, data, "payload", 0o600)

	tests := []struct {
		name     string
		hex      string
		wantCode int
	}{
		{"matching digest", sha("payload"), 0},
		{"uppercase digest", strings.ToUpper(sha("payload")), 0},
		{"wrong digest", sha("other"), 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := f.bash(t, `verify_sha256 "$2" "$3"`, data, tc.hex)
			assert.Equal(t, tc.wantCode, res.code)
			if tc.wantCode != 0 {
				assert.Contains(t, res.stderr, "sha256 mismatch")
				assert.Contains(t, res.stderr, sha("payload"), "reports the actual digest")
				assert.Contains(t, res.stderr, tc.hex, "reports the expected digest")
			}
		})
	}
}

func TestFetchVerified(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	src := filepath.Join(f.rec, "src.bin")
	writeFile(t, src, "payload", 0o600)
	// A curl that serves a file for a URL: what it gives is all this table needs from a server.
	f.stub(t, "curl", `out=""; url=""
while [ "$#" -gt 0 ]; do
  case "$1" in -o) out="$2"; shift ;; *) url="$1" ;; esac
  shift
done
cp "${url#https://files.invalid}" "$out" 2>/dev/null || { printf 404; exit 22; }`)
	url := "https://files.invalid" + src

	tests := []struct {
		name     string
		url      string
		hex      string
		wantCode int
		wantFile bool
	}{
		{"matching digest installs the file", url, sha("payload"), 0, true},
		{"wrong digest is rejected", url, sha("other"), 1, false},
		{"missing source is rejected", url + ".missing", sha("payload"), 1, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dest := filepath.Join(f.root, "out", strings.ReplaceAll(tc.name, " ", "-"))
			res := f.bash(t, `fetch_verified "$2" "$3" "$4"`, tc.url, dest, tc.hex)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			_, err := os.Stat(dest)
			assert.Equal(t, tc.wantFile, err == nil, "destination presence")
			if tc.wantFile {
				got, rerr := os.ReadFile(dest) //nolint:gosec // temp dir
				require.NoError(t, rerr)
				assert.Equal(t, "payload", string(got))
			}
			left, _ := filepath.Glob(filepath.Join(f.root, ".cache", "fetch.*"))
			assert.Empty(t, left, "no temp download left in .cache")
		})
	}

	t.Run("verified cached regular file skips curl", func(t *testing.T) {
		t.Parallel()
		cf := newFixture(t)
		cf.stub(t, "curl", `exit 99`)
		dest := filepath.Join(cf.root, "out", "cached.bin")
		writeFile(t, dest, "payload", 0o600)
		res := cf.bash(t, `fetch_verified "$2" "$3" "$4"`, "https://unreachable.invalid/item", dest, strings.ToUpper(sha("payload")))
		require.Equal(t, 0, res.code, res.stderr)
		assert.Empty(t, cf.callsTo(t, "curl"), "verified cache hit must not invoke curl")
		got, err := os.ReadFile(dest) //nolint:gosec // temp dir
		require.NoError(t, err)
		assert.Equal(t, "payload", string(got))
	})

	t.Run("corrupted cached file re-downloads and verifies", func(t *testing.T) {
		t.Parallel()
		cf := newFixture(t)
		cf.stub(t, "curl", `out=""
while [ "$#" -gt 0 ]; do
  case "$1" in -o) out="$2"; shift ;; esac
  shift
done
printf '%s' "payload" > "$out"`)
		dest := filepath.Join(cf.root, "out", "corrupted.bin")
		writeFile(t, dest, "corrupted-bytes", 0o600)
		res := cf.bash(t, `fetch_verified "$2" "$3" "$4"`, "https://example.invalid/item", dest, sha("payload"))
		require.Equal(t, 0, res.code, res.stderr)
		assert.Len(t, cf.callsTo(t, "curl"), 1, "mismatched cache file must trigger curl")
		got, err := os.ReadFile(dest) //nolint:gosec // temp dir
		require.NoError(t, err)
		assert.Equal(t, "payload", string(got))
	})

	t.Run("symlink at dest does not bypass download", func(t *testing.T) {
		t.Parallel()
		cf := newFixture(t)
		cf.stub(t, "curl", `out=""
while [ "$#" -gt 0 ]; do
  case "$1" in -o) out="$2"; shift ;; esac
  shift
done
printf '%s' "payload" > "$out"`)
		target := filepath.Join(cf.rec, "target.bin")
		writeFile(t, target, "payload", 0o600)
		dest := filepath.Join(cf.root, "out", "link.bin")
		require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0o750))
		require.NoError(t, os.Symlink(target, dest))
		res := cf.bash(t, `fetch_verified "$2" "$3" "$4"`, "https://example.invalid/item", dest, sha("payload"))
		require.Equal(t, 0, res.code, res.stderr)
		assert.Len(t, cf.callsTo(t, "curl"), 1, "symlink at dest must not be treated as a cache hit")
		info, err := os.Lstat(dest)
		require.NoError(t, err)
		assert.Zero(t, info.Mode()&os.ModeSymlink, "symlink should be replaced by regular file")
	})

	t.Run("directory at dest is refused before curl", func(t *testing.T) {
		t.Parallel()
		cf := newFixture(t)
		cf.stub(t, "curl", `exit 99`)
		dest := filepath.Join(cf.root, "out", "adir")
		require.NoError(t, os.MkdirAll(dest, 0o750))
		res := cf.bash(t, `fetch_verified "$2" "$3" "$4"`, "https://example.invalid/item", dest, sha("payload"))
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "refusing directory destination")
		assert.Empty(t, cf.callsTo(t, "curl"))
	})

	t.Run("symlink to directory at dest is refused before curl", func(t *testing.T) {
		t.Parallel()
		cf := newFixture(t)
		cf.stub(t, "curl", `exit 99`)
		targetDir := filepath.Join(cf.rec, "target-dir")
		require.NoError(t, os.MkdirAll(targetDir, 0o750))
		dest := filepath.Join(cf.root, "out", "dirlink")
		require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0o750))
		require.NoError(t, os.Symlink(targetDir, dest))
		res := cf.bash(t, `fetch_verified "$2" "$3" "$4"`, "https://example.invalid/item", dest, sha("payload"))
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "refusing directory destination")
		assert.Empty(t, cf.callsTo(t, "curl"))
		entries, err := os.ReadDir(targetDir)
		require.NoError(t, err)
		assert.Empty(t, entries, "nothing was written into the symlinked directory")
	})
}

// --- hack/task.sh -----------------------------------------------------------------------------

const (
	completedBody = `{"jsonrpc":"2.0","id":"1","result":{"task":{"id":"t1","contextId":"c1","status":{"state":"TASK_STATE_COMPLETED"},` +
		`"artifacts":[{"artifactId":"a1","parts":[{"text":"DRYDOCK-MOCK-OK model=claude-opus-5-6"}]}]}}}`
	messageBody = `{"jsonrpc":"2.0","id":"1","result":{"message":{"messageId":"m","role":"ROLE_AGENT","parts":[{"text":"direct reply"}]}}}`
	failedBody  = `{"jsonrpc":"2.0","id":"1","result":{"task":{"id":"t1","contextId":"c1","status":{"state":"TASK_STATE_FAILED",` +
		`"message":{"parts":[{"text":"OpenAI API error: 503 Service Unavailable"}]}}}}}`
	inputBody    = `{"jsonrpc":"2.0","id":"1","result":{"task":{"id":"t1","contextId":"c1","status":{"state":"TASK_STATE_INPUT_REQUIRED"}}}}`
	errorBody    = `{"jsonrpc":"2.0","id":"1","error":{"code":-32001,"message":"task not found"}}`
	pendingBody  = `{"jsonrpc":"2.0","id":"1","result":{"task":{"id":"t1","contextId":"c1","status":{"state":"TASK_STATE_SUBMITTED"}}}}`
	pollWorking  = `{"jsonrpc":"2.0","id":"2","result":{"id":"t1","contextId":"c1","status":{"state":"TASK_STATE_WORKING"}}}`
	pollComplete = `{"jsonrpc":"2.0","id":"2","result":{"id":"t1","contextId":"c1","status":{"state":"TASK_STATE_COMPLETED"},` +
		`"artifacts":[{"parts":[{"text":"completed after polling"}]}]}}`
)

// realJQ finds the pinned jq (make tools) or a host jq, so the tests run the script's real filters.
func realJQ(t *testing.T) string {
	t.Helper()
	pinned := filepath.Join(repoRoot(t), ".bin", "jq")
	if _, err := os.Stat(pinned); err == nil {
		return pinned
	}
	host, err := exec.LookPath("jq")
	require.NoError(t, err, "jq not found; run make tools")
	return host
}

// taskFixture is the gateway fixture (verified kubectl that mints, real jq) with a curl stub in the system
// directories that accepts the minted bearer over stdin only.
func taskFixture(t *testing.T) *fixture {
	t.Helper()
	f := gatewayFixture(t, "task.sh")
	f.stub(t, "curl", `IFS= read -r auth
[ "$auth" = 'header = "Authorization: Bearer `+fixtureGatewayToken+`"' ] || exit 98
printf '%s\n' 'authorization received on stdin' > "$REC/curl.auth"
prev=""
for arg; do
  [ "$prev" != --cacert ] || cp "$arg" "$REC/curl.ca"
  prev="$arg"
done
case "$*" in
  *'"method":"GetTask"'*)
    CURL_RC="$CURL_POLL_RC"
    CURL_BODY="$CURL_POLL_BODY"
    if [ -n "$CURL_FIRST_POLL" ] && [ ! -f "$REC/first-poll" ]; then
      CURL_BODY="$CURL_FIRST_POLL"
      touch "$REC/first-poll"
    fi ;;
  *'"method":"SendMessage"'*)
    # CURL_SEND_FAILS=N makes the first N SendMessage calls fail with the curl exit CURL_SEND_RC or the HTTP
    # status CURL_SEND_CODE (and the body CURL_SEND_BODY); CURL_SEND_ERROR_FROM=M answers the Mth and later ones (up to CURL_SEND_ERROR_TO) with a JSON-RPC error.
    sends=0
    [ ! -f "$REC/sends" ] || sends=$(cat "$REC/sends")
    sends=$((sends + 1))
    printf '%s' "$sends" > "$REC/sends"
    [ -z "$CURL_SEND_DELAY" ] || sleep "$CURL_SEND_DELAY"
    if [ "$sends" -le "${CURL_SEND_FAILS:-0}" ]; then
      CURL_RC="$CURL_SEND_RC"
      CURL_CODE="$CURL_SEND_CODE"
      [ -z "$CURL_SEND_BODY" ] || CURL_BODY="$CURL_SEND_BODY"
    elif [ -n "$CURL_SEND_ERROR_FROM" ] && [ "$sends" -ge "$CURL_SEND_ERROR_FROM" ] && [ "$sends" -le "${CURL_SEND_ERROR_TO:-999}" ]; then
      CURL_BODY='`+errorBody+`'
    fi ;;
esac
if [ -n "$CURL_RC" ]; then
  printf '%s\n' "$CURL_ERR" >&2
  if [ -n "$CURL_CODE" ]; then
    printf '%sHTTP/2 %s \r\n' "$CURL_INTERIM" "$CURL_CODE"
    [ -z "$CURL_HEADERS" ] || printf '%s\r\n' "$CURL_HEADERS"
    printf '\r\n%s\n%s' "$CURL_BODY" "$CURL_CODE"
  fi
  exit "$CURL_RC"
fi
printf '%sHTTP/2 %s \r\n' "$CURL_INTERIM" "${CURL_CODE:-200}"
[ -z "$CURL_HEADERS" ] || printf '%s\r\n' "$CURL_HEADERS"
printf '\r\n%s\n%s' "$CURL_BODY" "${CURL_CODE:-200}"`)
	return f
}

func (f *fixture) taskEnv(extra ...string) []string {
	return taskEnv(extra...)
}

func taskEnv(extra ...string) []string {
	env := append([]string{
		"CURL_BODY=" + completedBody,
		"CURL_HEADERS=X-Drydock-Edge: agentgateway",
	}, extra...)
	return gatewayEnv(env...)
}

func TestTaskSh(t *testing.T) {
	t.Parallel()
	sample := fixtureGatewayOrigin + "/agents/kagent/sample"
	tests := []struct {
		name       string
		args       []string
		env        []string
		wantCode   int
		wantStdout string
		wantStderr string
		wantURL    string
	}{
		{name: "completed task", args: []string{"say hello"}, wantStdout: "DRYDOCK-MOCK-OK model=claude-opus-5-6\n", wantURL: sample},
		{name: "named agent", args: []string{"--agent", "e2e-claude-haiku-5-5", "do it"},
			wantStdout: "DRYDOCK-MOCK-OK model=claude-opus-5-6\n", wantURL: fixtureGatewayOrigin + "/agents/kagent/e2e-claude-haiku-5-5"},
		{name: "a direct message", args: []string{"hi"}, env: []string{"CURL_BODY=" + messageBody},
			wantStdout: "direct reply\n", wantURL: sample},
		{name: "a user message cannot be a reply", args: []string{"hi"},
			env:      []string{"CURL_BODY=" + strings.ReplaceAll(messageBody, "ROLE_AGENT", "ROLE_USER")},
			wantCode: 1, wantStderr: "did not return a task or an agent reply", wantURL: sample},
		{name: "failed task", args: []string{"hi"}, env: []string{"CURL_BODY=" + failedBody},
			wantCode: 1, wantStderr: "TASK_STATE_FAILED: OpenAI API error: 503 Service Unavailable", wantURL: sample},
		{name: "input required", args: []string{"hi"}, env: []string{"CURL_BODY=" + inputBody},
			wantCode: 1, wantStderr: "TASK_STATE_INPUT_REQUIRED", wantURL: sample},
		{name: "JSON-RPC error", args: []string{"hi"}, env: []string{"CURL_BODY=" + errorBody},
			wantCode: 1, wantStderr: "task not found", wantURL: sample},
		{name: "no task state", args: []string{"hi"},
			env:      []string{"CURL_BODY=" + strings.ReplaceAll(pendingBody, "TASK_STATE_SUBMITTED", "")},
			wantCode: 1, wantStderr: "did not confirm a task ID, context ID and state", wantURL: sample},
		{name: "non-JSON is not echoed", args: []string{"hi"}, env: []string{"CURL_BODY=<html>" + fixtureGatewayToken + "</html>"},
			wantCode: 1, wantStderr: "without a valid JSON-RPC response", wantURL: sample},
		{name: "different envelope ID", args: []string{"hi"}, env: []string{"CURL_BODY=" + strings.ReplaceAll(completedBody, `"id":"1"`, `"id":"9"`)},
			wantCode: 1, wantStderr: "without a valid JSON-RPC response", wantURL: sample},
		{name: "unadmitted caller", args: []string{"hi"}, env: []string{"CURL_CODE=401"},
			wantCode: 1, wantStderr: "rejected this caller (HTTP 401)", wantURL: sample},
		{name: "unapproved agent", args: []string{"hi"}, env: []string{"CURL_CODE=403"},
			wantCode: 1, wantStderr: "rejected this caller (HTTP 403)", wantURL: sample},
		{name: "server error body is not echoed", args: []string{"hi"}, env: []string{"CURL_CODE=500", "CURL_BODY=" + fixtureGatewayToken},
			wantCode: 1, wantStderr: "the gateway answered HTTP 500", wantURL: sample},
		{name: "redirect refused without following", args: []string{"hi"},
			env:      []string{"CURL_CODE=307", "CURL_HEADERS=Location: https://others.example.test/" + fixtureGatewayToken},
			wantCode: 1, wantStderr: "returned a redirect (HTTP 307)", wantURL: sample},
		{name: "transport error is not echoed", args: []string{"hi"}, env: []string{"CURL_RC=60", "CURL_ERR=" + fixtureGatewayToken},
			wantCode: 1, wantStderr: "check the URL and TLS trust", wantURL: sample},
		{name: "missing marker", args: []string{"hi"}, env: []string{"CURL_HEADERS="},
			wantCode: 1, wantStderr: "missing X-Drydock-Edge", wantURL: sample},
		{name: "invalid marker", args: []string{"hi"}, env: []string{"CURL_HEADERS=X-Drydock-Edge: controller"},
			wantCode: 1, wantStderr: "invalid X-Drydock-Edge", wantURL: sample},
		{name: "ambiguous marker", args: []string{"hi"},
			env:      []string{"CURL_HEADERS=X-Drydock-Edge: agentgateway\r\nx-drydock-edge: agentgateway"},
			wantCode: 1, wantStderr: "multiple X-Drydock-Edge", wantURL: sample},
		{name: "marker only on interim response", args: []string{"hi"},
			env:      []string{"CURL_INTERIM=HTTP/1.1 100 Continue\r\nX-Drydock-Edge: agentgateway\r\n\r\n", "CURL_HEADERS="},
			wantCode: 1, wantStderr: "missing X-Drydock-Edge", wantURL: sample},
		{name: "marker in final response after interim response", args: []string{"hi"},
			env:        []string{"CURL_INTERIM=HTTP/1.1 100 Continue\r\n\r\n", "CURL_HEADERS=x-drydock-edge:\tagentgateway "},
			wantStdout: "DRYDOCK-MOCK-OK model=claude-opus-5-6\n", wantURL: sample},
		{name: "no argument", wantCode: 2, wantStderr: "usage"},
		{name: "empty task", args: []string{""}, wantCode: 2, wantStderr: "usage"},
		{name: "agent without task", args: []string{"--agent", "x"}, wantCode: 2, wantStderr: "usage"},
		{name: "agent flag without value", args: []string{"--agent"}, wantCode: 2, wantStderr: "usage"},
		{name: "two task arguments", args: []string{"a", "b"}, wantCode: 2, wantStderr: "usage"},
		{name: "agent cannot add a route segment", args: []string{"--agent", "../sample", "hi"},
			wantCode: 1, wantStderr: "invalid agent name"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := taskFixture(t)
			res := f.run(t, "task.sh", tc.args, taskEnv(tc.env...)...)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Equal(t, tc.wantStdout, res.stdout)
			assert.Contains(t, res.stderr, tc.wantStderr)
			assert.NotContains(t, res.stdout+res.stderr, fixtureGatewayToken)

			if tc.wantURL == "" {
				assert.Empty(t, f.callsTo(t, "curl"))
				assert.Empty(t, f.callsTo(t, "kubectl"), "nothing is minted for a refused request")
				return
			}
			assert.Equal(t, []string{gatewayMintArgs + "660s"}, f.callsTo(t, "kubectl"), "one token, for the task's deadline")
			curls := f.callsTo(t, "curl")
			require.Len(t, curls, 1)
			assert.True(t, strings.HasSuffix(curls[0], "\t"+tc.wantURL), "curl URL: %s", curls[0])
		})
	}
}

func TestTaskShKeepsCredentialOutOfDiagnostics(t *testing.T) {
	t.Parallel()
	f := taskFixture(t)
	startup := filepath.Join(f.root, "startup.sh")
	writeFile(t, startup, "set -x\n", 0o600)
	res := f.run(t, "task.sh", []string{"hello"}, taskEnv("SHELLOPTS=xtrace", "BASH_ENV="+startup,
		"CURL_BODY="+strings.ReplaceAll(errorBody, "task not found", "bad auth: "+fixtureGatewayToken))...)
	require.Equal(t, 1, res.code, res.stderr)
	assert.Contains(t, res.stderr, "bad auth: [redacted]")
	assert.NotContains(t, res.stderr, fixtureGatewayToken)
	assert.NotContains(t, strings.Join(f.calls(t), "\n"), fixtureGatewayToken)
	_, err := os.Stat(filepath.Join(f.rec, "curl.auth"))
	require.NoError(t, err, "curl received the bearer over stdin")
}

func TestTaskShRequest(t *testing.T) {
	t.Parallel()
	f := taskFixture(t)
	const task = `say "hi" \ and 'bye'` + "\nsecond line"
	res := f.run(t, "task.sh", []string{task}, taskEnv("KAGENT_TASK_TIMEOUT=999")...)
	require.Equal(t, 0, res.code, res.stderr)

	curls := f.callsTo(t, "curl")
	require.Len(t, curls, 1)
	fields := strings.Split(curls[0], "\t")
	require.Greater(t, len(fields), 2)
	assert.Equal(t, "-q", fields[1], "disables the user curl config as the first argument")
	assert.NotContains(t, fields, "--cacert", "without DRYDOCK_GATEWAY_CA, the system's trust store")
	for _, pair := range [][2]string{
		{"--config", "-"}, {"--noproxy", "*"}, {"--proto", "=https"},
		{"--max-redirs", "0"}, {"--max-time", "85"},
	} {
		i := slices.Index(fields, pair[0])
		require.GreaterOrEqual(t, i, 0, pair[0])
		require.Less(t, i+1, len(fields))
		assert.Equal(t, pair[1], fields[i+1], pair[0])
	}
	for _, flag := range []string{"--location", "--insecure", "--proxy", "-L", "-k"} {
		assert.NotContains(t, fields, flag)
	}
	assert.Contains(t, fields, "A2A-Version: 1.0")
	assert.Contains(t, fields, "Content-Type: application/json")
	assert.NotContains(t, curls[0], fixtureGatewayToken)

	i := slices.Index(fields, "--data-binary")
	require.GreaterOrEqual(t, i, 0, curls[0])
	var req struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  struct {
			Configuration struct {
				ReturnImmediately bool `json:"returnImmediately"`
			} `json:"configuration"`
			Message struct {
				MessageID string `json:"messageId"`
				Role      string `json:"role"`
				Parts     []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"message"`
		} `json:"params"`
	}
	require.NoError(t, json.Unmarshal([]byte(fields[i+1]), &req), fields[i+1])
	assert.Equal(t, "2.0", req.JSONRPC)
	assert.Equal(t, "SendMessage", req.Method)
	assert.True(t, req.Params.Configuration.ReturnImmediately)
	assert.Equal(t, "ROLE_USER", req.Params.Message.Role)
	assert.NotEmpty(t, req.Params.Message.MessageID)
	require.Len(t, req.Params.Message.Parts, 1)
	assert.Equal(t, task, req.Params.Message.Parts[0].Text, "the task survives quoting")
}

func TestTaskShPollsWithoutResending(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		env    []string
		calls  int
		stderr string
	}{
		{name: "waits for completion", env: []string{"CURL_FIRST_POLL=" + pollWorking, "CURL_POLL_BODY=" + pollComplete}, calls: 3},
		{name: "context mismatch", env: []string{"CURL_POLL_BODY=" + strings.ReplaceAll(pollComplete, "c1", "foreign")}, calls: 2,
			stderr: "different task or context for task t1 in context c1"},
		{name: "task mismatch", env: []string{"CURL_POLL_BODY=" + strings.ReplaceAll(pollComplete, "t1", "foreign")}, calls: 2,
			stderr: "different task or context for task t1 in context c1"},
		{name: "transport error", env: []string{"CURL_POLL_RC=7"}, calls: 2,
			stderr: "GetTask did not confirm the outcome of task t1 in context c1"},
		// bash's SECONDS follows the wall clock's whole second, so a budget of 1 can be spent before the send.
		// Here the slow send and the pause before the first poll spend the budget of 2.
		{name: "overall deadline", env: []string{"KAGENT_TASK_TIMEOUT=2", "CURL_SEND_DELAY=1"}, calls: 1,
			stderr: "GetTask did not confirm the outcome of task t1 in context c1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := taskFixture(t)
			env := append([]string{"CURL_BODY=" + pendingBody}, tc.env...)
			res := f.run(t, "task.sh", []string{"hello"}, taskEnv(env...)...)
			calls := f.callsTo(t, "curl")
			require.Len(t, calls, tc.calls)
			assert.Contains(t, calls[0], `"method":"SendMessage"`)
			for _, call := range calls[1:] {
				assert.Contains(t, call, `"method":"GetTask","params":{"id":"t1"}`)
				assert.True(t, strings.HasSuffix(call, "\t"+fixtureGatewayOrigin+"/agents/kagent/sample"))
			}
			if tc.stderr == "" {
				assert.Equal(t, 0, res.code, res.stderr)
				assert.Equal(t, "completed after polling\n", res.stdout)
				return
			}
			assert.Equal(t, 1, res.code)
			assert.Empty(t, res.stdout)
			assert.Contains(t, res.stderr, tc.stderr)
		})
	}
}

func TestTaskShValidatesBeforeConnecting(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		env  string
		want string
	}{
		{name: "plaintext origin", env: "DRYDOCK_GATEWAY_URL=http://localhost:8083", want: "must be a bare HTTPS origin"},
		{name: "invalid timeout", env: "KAGENT_TASK_TIMEOUT=0", want: "positive number of seconds"},
		{name: "timeout with shell code", env: "KAGENT_TASK_TIMEOUT=$(touch pwned)", want: "positive number of seconds"},
		{name: "timeout beyond the limit", env: "KAGENT_TASK_TIMEOUT=7201", want: "at most 7200"},
		{name: "relative CA path", env: "DRYDOCK_GATEWAY_CA=ca.pem", want: "must be an absolute path to a PEM file"},
		{name: "missing CA file", env: "DRYDOCK_GATEWAY_CA=/nonexistent/ca.pem", want: "is not a readable file"},
		{name: "kubectl cannot mint", env: "ORCH_TOKEN_FAIL=1", want: "could not mint a token for kagent/drydock-orchestrator"},
		{name: "kubectl prints no token", env: "ORCH_TOKEN=", want: "could not mint a token"},
		{name: "kubectl prints a header injection", env: "ORCH_TOKEN=" + fixtureGatewayToken + "\"\nverbose", want: "not a token"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := taskFixture(t)
			res := f.run(t, "task.sh", []string{"hello"}, taskEnv(tc.env)...)
			wantCode := 1
			if strings.HasPrefix(tc.env, "KAGENT_TASK_TIMEOUT=") {
				wantCode = 2 // a usage error
			}
			assert.Equal(t, wantCode, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assert.NotContains(t, res.stderr, fixtureGatewayToken)
			assert.Empty(t, f.callsTo(t, "curl"), "nothing is sent")
			if !strings.Contains(tc.want, "token") {
				assert.Empty(t, f.calls(t), "settings are checked before any tool runs")
			}
			_, err := os.Stat(filepath.Join(f.root, "pwned"))
			assert.True(t, os.IsNotExist(err))
		})
	}
}

// TestTaskShLocalGateway: with no DRYDOCK_GATEWAY_URL, task.sh uses the gateway make up installed: it
// forwards a free loopback port to its Service for the run, trusts only the last certificate of its TLS
// Secret, in a file of the scratch home, and stops the forward on exit.
func TestTaskShLocalGateway(t *testing.T) {
	t.Parallel()
	for name, env := range map[string][]string{
		"no origin":                        {"DRYDOCK_GATEWAY_URL="},
		"a CA without an origin is unused": {"DRYDOCK_GATEWAY_URL=", "DRYDOCK_GATEWAY_CA=/planted/ca.pem"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := taskFixture(t)
			tmp := shortTmp(t)
			require.NoError(t, os.MkdirAll(tmp, 0o700))
			res := f.run(t, "task.sh", []string{"hello"}, taskEnv(append(env, "TMPDIR="+tmp)...)...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, "DRYDOCK-MOCK-OK model=claude-opus-5-6\n", res.stdout)
			calls := f.callsTo(t, "kubectl")
			require.Len(t, calls, 4)
			assert.Contains(t, calls[0], "get\tgateway\torchestration")
			assert.Contains(t, calls[1], "get\tsecret\tdrydock-orchestration-tls")
			assert.Equal(t, "kubectl\t-n\tkagent\tport-forward\t--address\t127.0.0.1\tsvc/orchestration\t:443", calls[2])
			assert.Equal(t, gatewayMintArgs+"660s", calls[3])
			curls := f.callsTo(t, "curl")
			require.Len(t, curls, 1)
			assert.True(t, strings.HasSuffix(curls[0], "\thttps://localhost:40123/agents/kagent/sample"), curls[0])
			fields := strings.Split(curls[0], "\t")
			i := slices.Index(fields, "--cacert")
			require.GreaterOrEqual(t, i, 0, curls[0])
			assert.True(t, strings.HasPrefix(fields[i+1], tmp), "the CA file is in the scratch home: %s", fields[i+1])
			ca, err := os.ReadFile(filepath.Join(f.rec, "curl.ca"))
			require.NoError(t, err)
			_, wantCA := goodLocalChain(t)
			assert.Equal(t, wantCA, string(ca), "only the CA, not the server certificate")
			requireOnlyTheConstrainedCA(t, ca)
			data, err := os.ReadFile(filepath.Join(f.rec, "forward.pid"))
			require.NoError(t, err)
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			require.NoError(t, err)
			assert.Eventually(t, func() bool { return processGone(pid) }, 10*time.Second, 50*time.Millisecond, "the port-forward is stopped on exit")
			assert.Empty(t, leftovers(t, tmp), "the private directory is removed on exit")
		})
	}
	for _, tc := range []struct {
		name string
		env  []string
		want string
	}{
		{"no local gateway", []string{"ORCH_NO_GATEWAY=1"}, "no orchestration gateway on the local kind cluster"},
		{"a Secret without a certificate", []string{"ORCH_NO_CERT=1"}, "it holds 0 certificates"},
		{"the port-forward fails", []string{"ORCH_FORWARD_FAIL=1"}, "could not forward a loopback port"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := taskFixture(t)
			res := f.run(t, "task.sh", []string{"hello"}, taskEnv(append([]string{"DRYDOCK_GATEWAY_URL="}, tc.env...)...)...)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assert.Empty(t, res.stdout)
			assert.Empty(t, f.callsTo(t, "curl"), "nothing is sent")
			assert.NotContains(t, strings.Join(f.callsTo(t, "kubectl"), "\n"), "create\ttoken", "nothing is minted")
		})
	}
	// Only the constrained CA local-gateway.sh issues is trusted: anything else in the Secret stops the
	// task before a forward, a token or a request.
	for _, bad := range badLocalChains {
		t.Run("refuses "+bad.name, func(t *testing.T) {
			t.Parallel()
			f := taskFixture(t)
			chain, _, _, _ := bad.chain.issue(t)
			f.serveLocalChain(t, chain)
			res := f.run(t, "task.sh", []string{"hello"}, taskEnv("DRYDOCK_GATEWAY_URL=")...)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, "refusing the CA in the gateway's TLS Secret")
			assert.Contains(t, res.stderr, bad.want)
			assert.Contains(t, res.stderr, "run make orchestration")
			assert.Empty(t, res.stdout)
			assert.Empty(t, f.callsTo(t, "curl"), "nothing is sent")
			kubectl := strings.Join(f.callsTo(t, "kubectl"), "\n")
			assert.NotContains(t, kubectl, "port-forward")
			assert.NotContains(t, kubectl, "create\ttoken", "nothing is minted")
		})
	}
}

// TestTaskShNamedCA: DRYDOCK_GATEWAY_CA is the one trust curl gets; SSL_CERT_FILE and CURL_CA_BUNDLE from
// the caller are dropped before curl runs.
func TestTaskShNamedCA(t *testing.T) {
	t.Parallel()
	f := taskFixture(t)
	ca := filepath.Join(f.root, "gateway-ca.pem")
	writeFile(t, ca, "-----BEGIN CERTIFICATE-----\n", 0o600)
	res := f.run(t, "task.sh", []string{"hello"},
		taskEnv("DRYDOCK_GATEWAY_CA="+ca, "SSL_CERT_FILE=/planted/ca.pem", "CURL_CA_BUNDLE=/planted/ca.pem")...)
	require.Equal(t, 0, res.code, res.stderr)
	curls := f.callsTo(t, "curl")
	require.Len(t, curls, 1)
	fields := strings.Split(curls[0], "\t")
	i := slices.Index(fields, "--cacert")
	require.GreaterOrEqual(t, i, 0, curls[0])
	assert.Equal(t, ca, fields[i+1])
	for _, env := range f.childEnvs(t, "curl") {
		assert.NotContains(t, env, "SSL_CERT_FILE")
		assert.NotContains(t, env, "CURL_CA_BUNDLE")
	}
}

// TestTaskShTokenReachesOnlyCurlStdin: the minted token is in no argument list, no child's environment
// and no file; curl reads it from its config on stdin.
func TestTaskShTokenReachesOnlyCurlStdin(t *testing.T) {
	t.Parallel()
	f := taskFixture(t)
	f.spy(t, systemTools...)
	tmp := shortTmp(t)
	require.NoError(t, os.MkdirAll(tmp, 0o700))
	res := f.run(t, "task.sh", []string{"hello"}, taskEnv("TMPDIR="+tmp, "CURL_BODY="+pendingBody,
		"CURL_FIRST_POLL="+pollWorking, "CURL_POLL_BODY="+pollComplete)...)
	require.Equal(t, 0, res.code, res.stderr)
	assert.NotContains(t, res.stdout+res.stderr, fixtureGatewayToken)
	_, err := os.Stat(filepath.Join(f.rec, "curl.auth"))
	require.NoError(t, err, "curl received the bearer on stdin")
	assert.Len(t, f.callsTo(t, "curl"), 3)
	assert.Len(t, f.callsTo(t, "kubectl"), 1, "one token serves the send and every poll")
	assertTokenOnlyInStdout(t, f, fixtureGatewayToken)
	assert.Empty(t, leftovers(t, tmp), "the private directory is removed on exit")
}

func TestTaskShMissingTool(t *testing.T) {
	t.Parallel()
	f := taskFixture(t)
	require.NoError(t, os.Remove(filepath.Join(f.root, ".bin", "jq")))
	res := f.run(t, "task.sh", []string{"hello"}, taskEnv()...)
	assert.Equal(t, 1, res.code)
	assert.Contains(t, res.stderr, "jq is missing from .bin")
	assert.Empty(t, f.calls(t))
}

func processGone(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return true
	}
	return p.Signal(syscall.Signal(0)) != nil
}

// --- hack/install-kagent.sh -------------------------------------------------------------------

// installKagentFixture is an offline fixture for hack/install-kagent.sh: tracked install values and
// verified kubectl, helm and kagent stubs. `helm pull` unpacks the fixture's copy of the chart (see
// platformCharts). With useRealHelm, `helm template` runs the pinned .bin/helm and the kagent stub merges
// the values files as the CLI does; without it, every chart renders one image named by digest.
func installKagentFixture(t *testing.T, useRealHelm bool) *fixture {
	t.Helper()
	f := newFixture(t, "install-kagent.sh")
	repo := repoRoot(t)
	for _, rel := range []string{"install/values/kagent.yaml", "install/values/substrate.yaml"} {
		copyFile(t, filepath.Join(repo, rel), filepath.Join(f.root, rel), 0o600)
	}
	f.gitInit(t)
	gitRun(t, f.root, "add", "install")
	gitRun(t, f.root, "commit", "-q", "-m", "install")

	f.trusted(t, "kubectl", `case "$*" in
  *"get configmap drydock-e2e-disposable"*)
    [ -z "${STUB_DISPOSABLE_CM-}" ] || printf '%s\n' "$STUB_DISPOSABLE_CM"
    exit "${STUB_DISPOSABLE_CM_RC:-0}" ;;
  "apply --server-side -f -")
    cat > "$REC/base-apply.yaml"
    [ -z "${KUBECTL_APPLY_FAIL-}" ] || { echo "apply failed" >&2; exit 1; } ;;
esac
exit 0`)

	f.platformCharts(t)
	mergeHelm := ""
	helmBody := helmPullStub + `[ "$1" != template ] || echo "image: stub@sha256:` + digestA + `"
exit 0`
	if useRealHelm {
		mergeHelm = filepath.Join(repo, ".bin", "helm")
		helmBody = helmPullStub + `if [ "$1" = template ]; then exec '` + mergeHelm + `' "$@"; fi
exit 0`
	}
	f.trusted(t, "helm", helmBody)

	// kagent stub: on `--dry-run --output-dir DIR`, writes DIR/values/*.yaml from the config's values files,
	// a later file winning. KAGENT_DRYRUN_YAML, when set, stands for the CLI's own values: it replaces every
	// kagent file but the first, which holds the recorded images and wins over it. On `install`, invokes `helm`
	// and `kubectl` by name to prove $SCRATCH_HOME/bin is scoped onto kagent's PATH. Both keep a copy of
	// the config and of the chart directory they were given.
	kagentBody := `merge_helm='` + mergeHelm + `'
cfg=""
out=""
dry=0
files() {
  /usr/bin/python3 -I -c 'import json, sys
section = json.load(open(sys.argv[1]))["install"].get(sys.argv[2]) or {}
print(*(section.get("valuesFiles") or section.get("values_files") or []))' "$cfg" "$1"
}
plan() {
  dest="$1"; shift
  if [ -z "$merge_helm" ]; then : > "$dest"; return; fi
  n=$#
  for f in "$@"; do set -- "$@" -f "$f"; done
  shift "$n"
  "$merge_helm" template merge "$REC/merge-chart" "$@" > "$dest"
}
while [ "$#" -gt 0 ]; do
  case "$1" in
    --config) cfg="$2"; shift 2 ;;
    --output-dir) out="$2"; shift 2 ;;
    --dry-run) dry=1; shift ;;
    *) shift ;;
  esac
done
if [ "$dry" -eq 1 ]; then
  echo "DRY_KEY=$OLLAMA_API_KEY DRY_KC=${KUBECONFIG-} DRY_CFG=$cfg" >> "$REC/env.log"
  cp "$cfg" "$REC/dryrun-config.yaml"
  cp -R "${cfg%/*}/../charts" "$REC/dryrun-charts"
  [ -z "${KAGENT_DRYRUN_FAIL-}" ] || { echo "dry-run failed" >&2; exit 1; }
  mkdir -p "$out/values"
  set -- $(files kagent)
  if [ -n "${KAGENT_DRYRUN_YAML+x}" ]; then
    printf '%s\n' "$KAGENT_DRYRUN_YAML" > "$out/override.yaml"
    set -- "$out/override.yaml" "$1"
  fi
  plan "$out/values/kagent.yaml" "$@"
  cp "$out/values/kagent.yaml" "$REC/plan-kagent.yaml"
  for release in substrate substrate-atelet substrate-podcert; do
    plan "$out/values/$release.yaml" $(files substrate)
  done
  if [ -n "${KAGENT_TOCTOU_MUTATE:-}" ]; then
    printf 'tampered: true\n' > "$KAGENT_TOCTOU_MUTATE"
  fi
  exit 0
fi
echo "KEY=$OLLAMA_API_KEY KUBECONFIG=${KUBECONFIG-} CFG=$cfg" >> "$REC/env.log"
cp "$cfg" "$REC/installed-config.yaml"
cp -R "${cfg%/*}/../charts" "$REC/installed-charts"
[ ! -f "${cfg%/*}/values-1.yaml" ] || cp "${cfg%/*}/values-1.yaml" "$REC/installed-overlay.yaml"
helm version >/dev/null
kubectl version >/dev/null
`
	f.trusted(t, "kagent", kagentBody)
	return f
}

func TestInstallKagent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		breakKind    bool
		env          []string
		wantCode     int
		wantStderr   string
		wantNoDeploy bool
	}{
		{name: "no kind cluster fails before kagent install runs", breakKind: true, wantCode: 1, wantStderr: "kind cannot print the kubeconfig", wantNoDeploy: true},
		{name: "placeholder key when unset", wantCode: 0},
		{name: "caller OLLAMA_API_KEY is ignored and placeholder is always used", env: []string{"OLLAMA_API_KEY=caller-secret-value"}, wantCode: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := installKagentFixture(t, true)
			if tc.breakKind {
				content := "#!/bin/sh\nexit 1\n"
				writeFile(t, filepath.Join(f.root, ".bin", "kind"), content, 0o700)
				f.registerBinary(t, "kind", sha(content))
			}
			res := f.run(t, "install-kagent.sh", nil, tc.env...)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
			envLog, err := os.ReadFile(filepath.Join(f.rec, "env.log"))
			require.NoError(t, err)
			assert.NotContains(t, string(envLog), "caller-secret-value")
			if tc.wantNoDeploy {
				assert.NotContains(t, string(envLog), "\nKEY=")
				assert.Empty(t, f.callsTo(t, "kubectl"))
				return
			}
			assert.Contains(t, string(envLog), "DRY_KEY=not-a-secret DRY_KC=/dev/null/drydock-disabled")
			assert.Contains(t, string(envLog), "KEY=not-a-secret ")
			assert.Contains(t, string(envLog), "/kube/config")
			assert.NotContains(t, string(envLog), filepath.Join(f.root, ".kube", "config"))
			kCalls := f.callsTo(t, "kagent")
			require.Len(t, kCalls, 2, "dry-run then install")
			assert.Contains(t, kCalls[0], "--dry-run\t--output-dir\t")
			assert.Contains(t, kCalls[1], "--timeout\t20m\tinstall")
			assert.Contains(t, kCalls[0], "/kagent-snap/kagent-config.yaml")
			assert.Contains(t, kCalls[1], "/kagent-snap/kagent-config.yaml")
		})
	}
}

func TestInstallKagentRequiresCLI(t *testing.T) {
	t.Parallel()
	f := installKagentFixture(t, false)
	require.NoError(t, os.Remove(filepath.Join(f.root, ".bin", "kagent")))
	res := f.run(t, "install-kagent.sh", nil)
	assert.NotEqual(t, 0, res.code)
	assert.Contains(t, res.stderr, "kagent is missing from .bin")
}

// --- hack/check-versions.sh -------------------------------------------------------------------

const (
	goModOK      = "module example.com/m\n\ngo 1.27.5\n"
	dockerfileOK = "FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:abc AS build\nFROM scratch\n"
	versionsTFOK = "terraform {\n  required_version = \"~> 1.13.14\"\n  required_providers {\n" +
		"    kind = {\n      source  = \"tehcyx/kind\"\n      version = \"0.13.0\"\n    }\n  }\n}\n"
	awsVersionsTFOK = "terraform {\n  required_version = \"~> 1.13.14\"\n  required_providers {\n" +
		"    aws = {\n      source  = \"hashicorp/aws\"\n      version = \"6.75.0\"\n    }\n  }\n}\n"
	inferenceGatewayPath     = "charts/drydock/templates/inference/gateway.yaml"
	orchestrationGatewayPath = "charts/drydock/templates/orchestration/gateway.yaml"
)

func (f *fixture) writeGatewayTemplates(t *testing.T) {
	t.Helper()
	repo := repoRoot(t)
	for _, rel := range []string{inferenceGatewayPath, orchestrationGatewayPath} {
		copyFile(t, filepath.Join(repo, rel), filepath.Join(f.root, rel), 0o600)
	}
}

func TestCheckVersions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		goMod      string
		dockerfile string
		tf         string
		aws        string // infra/aws/bedrock/versions.tf; empty means a consistent one
		locale     string // LANG; empty leaves it unset
		tofuPin    string // when set, versions.env holds no OPENTOFU_VERSION and the environment gives this one
		wantCode   int
		wantStderr []string
	}{
		{name: "all consistent", goMod: goModOK, dockerfile: dockerfileOK, tf: versionsTFOK, wantStderr: []string{"versions consistent"}},
		{name: "CRLF line ends", goMod: goModOK, dockerfile: dockerfileOK, tf: strings.ReplaceAll(versionsTFOK, "\n", "\r\n")},
		{
			name: "a NUL after the pins", goMod: goModOK, dockerfile: dockerfileOK, tf: versionsTFOK + "\x00",
			wantCode: 1, wantStderr: []string{"infra/kind/versions.tf holds a byte other than printable ASCII, tab, LF and CR", "1 version mismatch"},
		},
		{
			name: "a letter outside ASCII", goMod: goModOK, dockerfile: dockerfileOK, tf: versionsTFOK + "# \u00e9\n", locale: "en_US.UTF-8",
			wantCode: 1, wantStderr: []string{"infra/kind/versions.tf holds a byte other than printable ASCII, tab, LF and CR", "1 version mismatch"},
		},
		{
			// versions.env cannot hold a pattern character (lib.sh refuses it), so the environment does.
			name: "the opentofu version is not a pattern", goMod: goModOK, dockerfile: dockerfileOK, tf: versionsTFOK, tofuPin: "1.13.*",
			wantCode: 1, wantStderr: []string{"infra/kind/versions.tf lacks '~> 1.13.*'", "3 version mismatch"},
		},
		{name: "plain tag form", goMod: goModOK, dockerfile: "FROM golang:1.27.5 AS b\n", tf: versionsTFOK},
		{
			name: "go.mod differs", goMod: "module m\n\ngo 1.26.0\n", dockerfile: dockerfileOK, tf: versionsTFOK,
			wantCode: 1, wantStderr: []string{"go.mod has go '1.26.0'", "1 version mismatch"},
		},
		{
			name: "go.mod has no go line", goMod: "module m\n", dockerfile: dockerfileOK, tf: versionsTFOK,
			wantCode: 1, wantStderr: []string{"go.mod has go '<none>'"},
		},
		{
			name: "dockerfile minor tag only", goMod: goModOK, dockerfile: "FROM golang:1.27 AS b\n", tf: versionsTFOK,
			wantCode: 1, wantStderr: []string{"Dockerfile has no 'FROM golang:1.27.5'"},
		},
		{
			name: "dockerfile longer patch number", goMod: goModOK, dockerfile: "FROM golang:1.27.50 AS b\n", tf: versionsTFOK,
			wantCode: 1, wantStderr: []string{"Dockerfile has no 'FROM golang:1.27.5'"},
		},
		{
			name: "dockerfile other version", goMod: goModOK, dockerfile: "FROM golang:1.26.0@sha256:abc AS b\n", tf: versionsTFOK,
			wantCode: 1, wantStderr: []string{"Dockerfile has no 'FROM golang:1.27.5'"},
		},
		{
			name: "dockerfile version only in a comment", goMod: goModOK, dockerfile: "# golang:1.27.5\nFROM golang:1.26.0 AS b\n", tf: versionsTFOK,
			wantCode: 1, wantStderr: []string{"Dockerfile has no 'FROM golang:1.27.5'"},
		},
		{
			name: "kind opentofu constraint differs", goMod: goModOK, dockerfile: dockerfileOK,
			tf:       strings.Replace(versionsTFOK, "~> 1.13.14", "~> 1.12.0", 1),
			wantCode: 1, wantStderr: []string{"infra/kind/versions.tf lacks '~> 1.13.14' (OPENTOFU_VERSION in versions.env)", "1 version mismatch"},
		},
		{
			name: "kind provider differs", goMod: goModOK, dockerfile: dockerfileOK,
			tf:       strings.Replace(versionsTFOK, "0.13.0", "0.12.0", 1),
			wantCode: 1, wantStderr: []string{"infra/kind/versions.tf lacks kind provider version 0.13.0"},
		},
		{
			name: "kind provider version substring is rejected", goMod: goModOK, dockerfile: dockerfileOK,
			tf:       strings.Replace(versionsTFOK, `"0.13.0"`, `"0.13.00"`, 1),
			wantCode: 1, wantStderr: []string{"infra/kind/versions.tf lacks kind provider version 0.13.0", "1 version mismatch"},
		},
		{
			name: "opentofu constraint differs", goMod: goModOK, dockerfile: dockerfileOK, tf: versionsTFOK,
			aws:      strings.Replace(awsVersionsTFOK, "~> 1.13.14", "~> 1.12.0", 1),
			wantCode: 1, wantStderr: []string{"infra/aws/bedrock/versions.tf lacks '~> 1.13.14' (OPENTOFU_VERSION in versions.env)", "1 version mismatch"},
		},
		{
			name: "aws provider differs", goMod: goModOK, dockerfile: dockerfileOK, tf: versionsTFOK,
			aws:      strings.Replace(awsVersionsTFOK, "6.75.0", "6.74.0", 1),
			wantCode: 1, wantStderr: []string{"infra/aws/bedrock/versions.tf lacks AWS provider version 6.75.0"},
		},
		{
			name: "every file wrong", goMod: "go 1.0.0\n", dockerfile: "FROM golang:1.0.0\n", tf: "", aws: "# nothing\n",
			wantCode: 1, wantStderr: []string{
				"go.mod has go",
				"Dockerfile has no",
				"infra/kind/versions.tf lacks '~> 1.13.14'",
				"infra/kind/versions.tf lacks kind provider version 0.13.0",
				"infra/aws/bedrock/versions.tf lacks '~> 1.13.14'",
				"infra/aws/bedrock/versions.tf lacks AWS provider version 6.75.0",
				"6 version mismatch",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "check-versions.sh")
			f.write(t, "go.mod", tc.goMod)
			f.write(t, "Dockerfile", tc.dockerfile)
			f.write(t, "infra/kind/versions.tf", tc.tf)
			f.write(t, "infra/aws/bedrock/versions.tf", cmp.Or(tc.aws, awsVersionsTFOK))
			f.writeGatewayTemplates(t)
			f.writeEKSModule(t)
			var env []string
			if tc.locale != "" {
				env = append(env, "LANG="+tc.locale)
			}
			if tc.tofuPin != "" {
				data := readFileString(t, filepath.Join(f.root, "install", "versions.env"))
				var kept []string
				for _, line := range strings.Split(data, "\n") {
					if !strings.HasPrefix(line, "OPENTOFU_VERSION=") {
						kept = append(kept, line)
					}
				}
				f.write(t, "install/versions.env", strings.Join(kept, "\n"))
				env = append(env, "OPENTOFU_VERSION="+tc.tofuPin)
			}
			res := f.run(t, "check-versions.sh", nil, env...)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			for _, s := range tc.wantStderr {
				assert.Contains(t, res.stderr, s)
			}
		})
	}
}

// Each Dockerfile that builds with golang is checked, wherever it is.
func TestCheckVersionsDockerfiles(t *testing.T) {
	t.Parallel()
	const stale = "FROM golang:1.26.0@sha256:abc AS build\nFROM scratch\n"
	for _, tc := range []struct{ name, path, content, want string }{
		{name: "another that agrees", path: "images/x/Dockerfile", content: "FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:abc AS build\n"},
		{name: "one behind a registry", path: "images/x/Dockerfile", content: "FROM docker.io/library/golang:1.27.5\n"},
		{name: "one that does not build with golang", path: "images/x/Dockerfile", content: "FROM example.test/golang-tools:1.0\n"},
		{name: "one in a hidden directory", path: ".cache/x/Dockerfile", content: stale},
		{name: "a build context's ignore file", path: "images/x/Dockerfile.dockerignore", content: stale},
		{name: "a stale one", path: "images/x/Dockerfile", content: stale, want: "images/x/Dockerfile has no"},
		{name: "a stale one deeper", path: "a/b/c/Dockerfile", content: stale, want: "a/b/c/Dockerfile has no"},
		{name: "a stale one by another name", path: "images/x/build.Dockerfile", content: stale, want: "images/x/build.Dockerfile has no"},
		{name: "a stale one with a suffix", path: "images/x/Dockerfile.arm64", content: stale, want: "images/x/Dockerfile.arm64 has no"},
		{name: "no tag", path: "images/x/Dockerfile", content: "FROM golang AS build\n", want: "images/x/Dockerfile has no"},
		{name: "a digest alone", path: "images/x/Dockerfile", content: "FROM golang@sha256:abc\n", want: "images/x/Dockerfile has no"},
		{name: "in lower case", path: "images/x/Dockerfile", content: "from golang:1.26.0\n", want: "images/x/Dockerfile has no"},
		{name: "a second stage that is stale", path: "Dockerfile", content: dockerfileOK + "FROM golang:1.26.0 AS tools\n", want: "Dockerfile has no"},
		{name: "a root one with no golang stage", path: "Dockerfile", content: "FROM scratch\n", want: "Dockerfile has no"},
		{name: "ARGs that hold no golang image", path: "images/x/Dockerfile", content: "# FROM \"golang\"\nARG TARGETOS\nARG BASE=scratch\nFROM ${BASE}\n"},
		{name: "an image in an ARG", path: "images/x/Dockerfile", content: "ARG GO=golang:1.26.0\nFROM ${GO}\n", want: "images/x/Dockerfile: write each image"},
		{name: "an image with no tag in an ARG", path: "images/x/Dockerfile", content: "ARG GO=golang\nFROM ${GO}\n", want: "images/x/Dockerfile: write each image"},
		{name: "a quoted image", path: "images/x/Dockerfile", content: "FROM \"golang:1.26.0\"\n", want: "images/x/Dockerfile: write each image"},
		{name: "a continued FROM", path: "images/x/Dockerfile", content: "FROM \\\n  golang:1.26.0\n", want: "images/x/Dockerfile: write each image"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "check-versions.sh")
			f.write(t, "go.mod", goModOK)
			f.write(t, "Dockerfile", dockerfileOK)
			f.write(t, "infra/kind/versions.tf", versionsTFOK)
			f.write(t, "infra/aws/bedrock/versions.tf", awsVersionsTFOK)
			f.writeGatewayTemplates(t)
			f.writeEKSModule(t)
			f.write(t, tc.path, tc.content)
			res := f.run(t, "check-versions.sh", nil)
			if tc.want == "" {
				assert.Equal(t, 0, res.code, res.stderr)
				return
			}
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assert.Contains(t, res.stderr, "1 version mismatch")
		})
	}
}

func TestCheckVersionsKagentConfig(t *testing.T) {
	t.Parallel()
	pins := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))
	sub, pg := pins["SUBSTRATE_VERSION"], pins["POSTGRES_IMAGE"]
	require.NotEmpty(t, pg)
	name, _, ok := strings.Cut(pg, "@")
	require.True(t, ok, "POSTGRES_IMAGE has a digest")
	// config holds the given lines of the install block; cfg adds the pinned PostgreSQL image to them.
	config := func(postgres, substrate string) string {
		return "install:\n  defaultModelProvider: Ollama\n" + postgres + "  kagent:\n    version: \"" + sub + "x\"\n" + substrate
	}
	cfg := func(substrate string) string {
		return config("  bundledPostgresImage: \""+pg+"\"\n", substrate)
	}
	pinned := "  substrate:\n    version: \"" + sub + "\"\n"
	otherDigestImage := name + "@sha256:" + strings.Repeat("a", 64)
	tests := []struct {
		name       string
		config     string
		wantCode   int
		wantStderr string
		wantKey    string // the key a failure names; empty means install.substrate.version
	}{
		{name: "match, quoted", config: cfg("  substrate:\n    version: \"" + sub + "\"\n    valuesFiles: [v.yaml]\n"), wantStderr: "versions consistent"},
		{name: "match, unquoted", config: cfg("  substrate:\n    valuesFiles: [v.yaml]\n    version: " + sub + "\n"), wantStderr: "versions consistent"},
		{
			name: "mismatch", config: cfg("  substrate:\n    version: \"0.9.9\"\n"),
			wantCode: 1, wantStderr: "install.substrate.version '0.9.9', versions.env SUBSTRATE_VERSION is '" + sub + "'",
		},
		{
			name: "version only under kagent", config: cfg("  substrate:\n    valuesFiles: [v.yaml]\n"),
			wantCode: 1, wantStderr: "install.substrate.version '<none>'",
		},
		{
			name: "version under the next key, not substrate", config: cfg("  substrate:\n    valuesFiles: [v.yaml]\n  atelet:\n    version: \"" + sub + "\"\n"),
			wantCode: 1, wantStderr: "install.substrate.version '<none>'",
		},
		{name: "PostgreSQL image unquoted", config: config("  bundledPostgresImage: "+pg+"\n", pinned), wantStderr: "versions consistent"},
		{
			name: "PostgreSQL image of another digest", config: config("  bundledPostgresImage: \""+otherDigestImage+"\"\n", pinned),
			wantCode: 1, wantStderr: "install.bundledPostgresImage '" + otherDigestImage + "', versions.env POSTGRES_IMAGE is '" + pg + "'",
			wantKey: "install.bundledPostgresImage",
		},
		{
			name: "PostgreSQL image by tag only", config: config("  bundledPostgresImage: "+name+"\n", pinned),
			wantCode: 1, wantStderr: "install.bundledPostgresImage '" + name + "', versions.env POSTGRES_IMAGE is",
			wantKey: "install.bundledPostgresImage",
		},
		{
			name: "no PostgreSQL image", config: config("", pinned),
			wantCode: 1, wantStderr: "install.bundledPostgresImage '<none>'", wantKey: "install.bundledPostgresImage",
		},
		{
			name: "PostgreSQL image outside the install block", config: config("", pinned) + "other:\n  bundledPostgresImage: " + pg + "\n",
			wantCode: 1, wantStderr: "install.bundledPostgresImage '<none>'", wantKey: "install.bundledPostgresImage",
		},
	}
	// Each file is changed alone: the other keeps the committed version.
	for _, rel := range []string{"install/kagent-config.yaml", "install/kagent-config-eks.yaml"} {
		fixture := func(t *testing.T) *fixture {
			t.Helper()
			f := newFixture(t, "check-versions.sh")
			f.write(t, "go.mod", goModOK)
			f.write(t, "Dockerfile", dockerfileOK)
			f.write(t, "infra/kind/versions.tf", versionsTFOK)
			f.write(t, "infra/aws/bedrock/versions.tf", awsVersionsTFOK)
			f.writeGatewayTemplates(t)
			f.writeEKSModule(t)
			return f
		}
		for _, tc := range tests {
			t.Run(rel+", "+tc.name, func(t *testing.T) {
				f := fixture(t)
				f.write(t, rel, tc.config)
				res := f.run(t, "check-versions.sh", nil)
				assert.Equal(t, tc.wantCode, res.code, res.stderr)
				assert.Contains(t, res.stderr, tc.wantStderr)
				if tc.wantCode != 0 {
					assert.Contains(t, res.stderr, rel+" has "+cmp.Or(tc.wantKey, "install.substrate.version"), "the message names the file")
					assert.Contains(t, res.stderr, "1 version mismatch", "the other file still agrees")
				}
			})
		}
		t.Run(rel+", missing", func(t *testing.T) {
			f := fixture(t)
			require.NoError(t, os.Remove(filepath.Join(f.root, rel)))
			res := f.run(t, "check-versions.sh", nil)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, rel+" is missing")
		})
	}
}

// POSTGRES_IMAGE has a tag and a digest. Both config files restate each value, so only its form can fail.
func TestCheckVersionsPostgresImage(t *testing.T) {
	t.Parallel()
	hex64 := strings.Repeat("a", 64)
	tests := []struct {
		name  string
		image string
		bad   bool
	}{
		{name: "tag and digest", image: "postgres:18.7-alpine@sha256:" + hex64},
		{name: "a registry with a port", image: "registry.example.test:5000/library/postgres:18@sha256:" + hex64},
		{name: "tag only", image: "postgres:18.7-alpine", bad: true},
		{name: "digest only", image: "postgres@sha256:" + hex64, bad: true},
		{name: "a port and no tag", image: "registry.example.test:5000/postgres@sha256:" + hex64, bad: true},
		{name: "short digest", image: "postgres:18@sha256:" + hex64[:63], bad: true},
		{name: "long digest", image: "postgres:18@sha256:" + hex64 + "a", bad: true},
		{name: "uppercase digest", image: "postgres:18@sha256:" + strings.Repeat("A", 64), bad: true},
		{name: "empty", image: "", bad: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "check-versions.sh")
			f.write(t, "go.mod", goModOK)
			f.write(t, "Dockerfile", dockerfileOK)
			f.write(t, "infra/kind/versions.tf", versionsTFOK)
			f.write(t, "infra/aws/bedrock/versions.tf", awsVersionsTFOK)
			f.writeGatewayTemplates(t)
			f.writeEKSModule(t)
			// The later assignment wins.
			path := filepath.Join(f.root, "install", "versions.env")
			base, err := os.ReadFile(path) //nolint:gosec // temp dir
			require.NoError(t, err)
			f.write(t, "install/versions.env", string(base)+"POSTGRES_IMAGE="+tc.image+"\n")
			for _, rel := range []string{"install/kagent-config.yaml", "install/kagent-config-eks.yaml"} {
				f.write(t, rel, "install:\n  bundledPostgresImage: \""+tc.image+"\"\n  substrate:\n    version: \""+
					parseEnvFile(t, path)["SUBSTRATE_VERSION"]+"\"\n")
			}
			res := f.run(t, "check-versions.sh", nil)
			if !tc.bad {
				assert.Equal(t, 0, res.code, res.stderr)
				return
			}
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, "is not <name>:<tag>@sha256:<64 lowercase hex>")
		})
	}
}

func TestCheckVersionsKubernetes(t *testing.T) {
	t.Parallel()
	// Each case appends to the fixture's copy of versions.env, so the later assignment wins.
	patched := func(version, patched string) string {
		return "KIND_NODE_IMAGE=kindest/node:v" + version + "\nKUBERNETES_VERSION=" + version +
			"\nKUBERNETES_PATCHED_VERSION=" + patched + "\n"
	}
	tests := []struct {
		name       string
		override   string
		eksDefault string // the default of the EKS module's kubernetes_version; empty leaves the committed one
		wantCode   int
		wantStderr string
	}{
		{name: "match", wantStderr: "versions consistent"},
		{
			name:       "match with a digest-free tag",
			override:   "KIND_NODE_IMAGE=kindest/node:v1.40.2\nKUBERNETES_VERSION=1.40.2\nKUBERNETES_PATCHED_VERSION=1.40.2\n",
			eksDefault: "1.40", wantStderr: "versions consistent",
		},
		{
			name:     "mismatch",
			override: "KIND_NODE_IMAGE=kindest/node:v1.40.2@sha256:abc\nKUBERNETES_VERSION=1.40.1\n",
			wantCode: 1, wantStderr: "KUBERNETES_VERSION '1.40.1' differs from the version '1.40.2' in KIND_NODE_IMAGE",
		},
		{
			name:     "a longer patch number is not a match",
			override: "KIND_NODE_IMAGE=kindest/node:v1.40.20@sha256:abc\nKUBERNETES_VERSION=1.40.2\n",
			wantCode: 1, wantStderr: "differs from the version '1.40.20'",
		},
		{
			name: "KUBERNETES_VERSION is unset", override: "unset KUBERNETES_VERSION\n",
			wantCode: 1, wantStderr: "KUBERNETES_VERSION '<unset>' differs",
		},
		{
			name: "KIND_NODE_IMAGE has no version tag", override: "KIND_NODE_IMAGE=kindest/node@sha256:abc\n",
			wantCode: 1, wantStderr: "KIND_NODE_IMAGE 'kindest/node@sha256:abc' has no tag vX.Y.Z",
		},
		{
			name: "a node tag with a suffix", override: "KIND_NODE_IMAGE=kindest/node:v1.40.2-rc1\nKUBERNETES_VERSION=1.40.2\nKUBERNETES_PATCHED_VERSION=1.40.2\n",
			eksDefault: "1.40", wantCode: 1, wantStderr: "KIND_NODE_IMAGE 'kindest/node:v1.40.2-rc1' has no tag vX.Y.Z",
		},
		{
			name: "KIND_NODE_IMAGE is unset", override: "unset KIND_NODE_IMAGE\n",
			wantCode: 1, wantStderr: "KIND_NODE_IMAGE '<unset>' has no tag vX.Y.Z",
		},
		{name: "patched version equal", override: patched("1.40.8", "1.40.8"), eksDefault: "1.40", wantStderr: "versions consistent"},
		{name: "patched version higher", override: patched("1.40.8", "1.40.10"), eksDefault: "1.40", wantStderr: "versions consistent"},
		{
			name: "patched version lower", override: patched("1.40.10", "1.40.9"), eksDefault: "1.40",
			wantCode: 1, wantStderr: "KUBERNETES_PATCHED_VERSION '1.40.9' is lower than KUBERNETES_VERSION '1.40.10'",
		},
		{
			name: "patched version of a later minor", override: patched("1.40.2", "1.41.3"), eksDefault: "1.40",
			wantCode: 1, wantStderr: "KUBERNETES_PATCHED_VERSION '1.41.3' is not of the same minor",
		},
		{
			name: "patched version of an earlier minor", override: patched("1.40.2", "1.39.3"), eksDefault: "1.40",
			wantCode: 1, wantStderr: "KUBERNETES_PATCHED_VERSION '1.39.3' is not of the same minor",
		},
		{
			name: "patched version with two parts", override: patched("1.40.2", "1.40"), eksDefault: "1.40",
			wantCode: 1, wantStderr: "KUBERNETES_PATCHED_VERSION '1.40' is not X.Y.Z",
		},
		{
			name: "patched version with a v prefix", override: patched("1.40.2", "v1.40.3"), eksDefault: "1.40",
			wantCode: 1, wantStderr: "KUBERNETES_PATCHED_VERSION 'v1.40.3' is not X.Y.Z",
		},
		{
			name: "patched version is unset", override: "unset KUBERNETES_PATCHED_VERSION\n",
			wantCode: 1, wantStderr: "KUBERNETES_PATCHED_VERSION '<unset>' is not X.Y.Z",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "check-versions.sh")
			f.write(t, "go.mod", goModOK)
			f.write(t, "Dockerfile", dockerfileOK)
			f.write(t, "infra/kind/versions.tf", versionsTFOK)
			f.write(t, "infra/aws/bedrock/versions.tf", awsVersionsTFOK)
			f.writeGatewayTemplates(t)
			f.writeEKSModule(t)
			if tc.eksDefault != "" {
				f.setEKSKubernetesDefault(t, tc.eksDefault)
			}
			path := filepath.Join(f.root, "install", "versions.env")
			base, err := os.ReadFile(path) //nolint:gosec // temp dir
			require.NoError(t, err)
			// versions.env is data (KEY=VALUE lines), so an unset is the line removed, not a shell command.
			content := string(base)
			if name, ok := strings.CutPrefix(strings.TrimSpace(tc.override), "unset "); ok {
				var kept []string
				for _, line := range strings.Split(content, "\n") {
					if !strings.HasPrefix(line, name+"=") {
						kept = append(kept, line)
					}
				}
				content, tc.override = strings.Join(kept, "\n"), ""
			}
			f.write(t, "install/versions.env", content+tc.override)
			res := f.run(t, "check-versions.sh", nil)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
		})
	}
}

// binStub writes an executable .bin/NAME that prints out, as the real tool's version command does.
func (f *fixture) binStub(t *testing.T, name, out string) {
	t.Helper()
	writeFile(t, filepath.Join(f.root, ".bin", name), "#!/bin/sh\ncat <<'EOF'\n"+out+"\nEOF\n", 0o700)
}

func TestCheckVersionsBinTools(t *testing.T) {
	t.Parallel()
	pins := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))
	version := map[string]string{
		"tflint":        pins["TFLINT_VERSION"],
		"golangci-lint": pins["GOLANGCI_LINT_VERSION"],
		"shellcheck":    pins["SHELLCHECK_VERSION"],
		"tofu":          pins["OPENTOFU_VERSION"],
	}
	// Each tool's real version output, with the version substituted.
	output := map[string]string{
		"tflint":        "TFLint version %s\n+ ruleset.terraform (0.1.0-bundled)",
		"golangci-lint": "golangci-lint has version %s built with go1 from abc on 2026-01-01",
		"shellcheck":    "ShellCheck - shell script analysis tool\nversion: %s\nlicense: GNU GPL, version 3",
		"tofu":          "OpenTofu v%s\non test_arch",
	}
	tools := []string{"tflint", "golangci-lint", "shellcheck", "tofu"}
	envVar := map[string]string{
		"tflint":        "TFLINT_VERSION",
		"golangci-lint": "GOLANGCI_LINT_VERSION",
		"shellcheck":    "SHELLCHECK_VERSION",
		"tofu":          "OPENTOFU_VERSION",
	}
	setup := func(t *testing.T, versions map[string]string) *fixture {
		t.Helper()
		f := newFixture(t, "check-versions.sh")
		f.write(t, "go.mod", goModOK)
		f.write(t, "Dockerfile", dockerfileOK)
		f.write(t, "infra/kind/versions.tf", versionsTFOK)
		f.write(t, "infra/aws/bedrock/versions.tf", awsVersionsTFOK)
		f.writeGatewayTemplates(t)
		f.writeEKSModule(t)
		for tool, v := range versions {
			f.binStub(t, tool, strings.Replace(output[tool], "%s", v, 1))
		}
		return f
	}

	t.Run("all at the pins", func(t *testing.T) {
		res := setup(t, version).run(t, "check-versions.sh", nil)
		assert.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "versions consistent")
	})
	t.Run("absent tools are left to lint-prereqs", func(t *testing.T) {
		res := setup(t, nil).run(t, "check-versions.sh", nil)
		assert.Equal(t, 0, res.code, res.stderr)
	})
	t.Run("host tools are not consulted", func(t *testing.T) {
		t.Parallel()
		f := setup(t, nil)
		f.stub(t, "tflint", "echo 'TFLint version 0.1.0'")
		f.stub(t, "tofu", "echo 'OpenTofu v1.0.0'")
		res := f.run(t, "check-versions.sh", nil)
		assert.Equal(t, 0, res.code, res.stderr)
		assert.Empty(t, f.callsTo(t, "tflint"))
		assert.Empty(t, f.callsTo(t, "tofu"))
	})
	for _, tool := range tools {
		t.Run(tool+" at another version", func(t *testing.T) {
			stale := map[string]string{}
			for k, v := range version {
				stale[k] = v
			}
			stale[tool] = "0.0.1"
			res := setup(t, stale).run(t, "check-versions.sh", nil)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, ".bin/"+tool+" is '0.0.1', need "+version[tool]+" ("+envVar[tool]+" in versions.env); run: make tools; if that keeps it, update install/checksums.txt, "+
				"run hack/tools.sh --update-binaries, then make tools again")
			assert.Contains(t, res.stderr, "1 version mismatch")
		})
		t.Run(tool+" prints nothing readable", func(t *testing.T) {
			t.Parallel()
			f := setup(t, nil)
			writeFile(t, filepath.Join(f.root, ".bin", tool), "#!/bin/sh\nexit 1\n", 0o700)
			res := f.run(t, "check-versions.sh", nil)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, ".bin/"+tool+" is '<unreadable>'")
		})
	}
	t.Run("tofu newer than the pin is also stale", func(t *testing.T) {
		newer := map[string]string{"tofu": "99.0.0"}
		res := setup(t, newer).run(t, "check-versions.sh", nil)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, ".bin/tofu is '99.0.0'")
	})
	t.Run("every tool stale", func(t *testing.T) {
		all := map[string]string{}
		for _, tool := range tools {
			all[tool] = "0.0.1"
		}
		res := setup(t, all).run(t, "check-versions.sh", nil)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "4 version mismatch")
	})
	t.Run("leftover .bin/terraform is ignored", func(t *testing.T) {
		t.Parallel()
		f := setup(t, version)
		writeFile(t, filepath.Join(f.root, ".bin", "terraform"), "#!/bin/sh\n. \"$REC/rec.sh\"\nrecord \"$@\"\necho 'Terraform v0.0.1'\nexit 1\n", 0o700)
		res := f.run(t, "check-versions.sh", nil)
		assert.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "versions consistent")
		assert.Empty(t, f.callsTo(t, "terraform"))
	})
}

func TestCheckVersionsMissingFiles(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "check-versions.sh")
	res := f.run(t, "check-versions.sh", nil)
	assert.Equal(t, 1, res.code)
	for _, s := range []string{
		"go.mod is missing",
		"Dockerfile is missing",
		"infra/kind/versions.tf is missing",
		"infra/aws/bedrock/versions.tf is missing",
		"infra/aws/eks/versions.tf is missing",
		"infra/aws/eks/variables.tf is missing",
		inferenceGatewayPath + " is missing",
		orchestrationGatewayPath + " is missing",
		"8 version mismatch",
	} {
		assert.Contains(t, res.stderr, s)
	}
}

func TestCheckVersionsAgentgateway(t *testing.T) {
	t.Parallel()
	pins := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))
	ver := pins["AGENTGATEWAY_VERSION"]
	proxyDigest := pins["AGENTGATEWAY_PROXY_DIGEST"]
	otherDigest := "sha256:" + strings.Repeat("0", 64)

	replaceVersionsLine := func(t *testing.T, f *fixture, key, val string, drop bool) {
		t.Helper()
		path := filepath.Join(f.root, "install", "versions.env")
		data, err := os.ReadFile(path) //nolint:gosec // temp fixture file
		require.NoError(t, err)
		var out []string
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, key+"=") {
				if drop {
					continue
				}
				line = key + "=" + val
			}
			out = append(out, line)
		}
		f.write(t, "install/versions.env", strings.Join(out, "\n"))
	}

	replaceInFile := func(t *testing.T, f *fixture, rel, oldStr, newStr string) {
		t.Helper()
		path := filepath.Join(f.root, rel)
		data, err := os.ReadFile(path) //nolint:gosec // temp fixture file
		require.NoError(t, err)
		require.Contains(t, string(data), oldStr)
		f.write(t, rel, strings.Replace(string(data), oldStr, newStr, 1))
	}

	tests := []struct {
		name       string
		mutate     func(t *testing.T, f *fixture)
		wantCode   int
		wantStderr []string
	}{
		{
			name:       "real templates match versions.env",
			wantStderr: []string{"versions consistent"},
		},
		{
			name: "quoted values and trailing comments match",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				replaceInFile(t, f, inferenceGatewayPath, "tag: v"+ver, `tag: "v`+ver+`" # pinned`)
				replaceInFile(t, f, orchestrationGatewayPath, "digest: "+proxyDigest, "digest: '"+proxyDigest+"' # pinned")
			},
			wantStderr: []string{"versions consistent"},
		},
		{
			name: "drifted tag in inference gateway template",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				replaceInFile(t, f, inferenceGatewayPath, "tag: v"+ver, "tag: v0.0.1")
			},
			wantCode: 1,
			wantStderr: []string{
				inferenceGatewayPath + " has spec.image.tag 'v0.0.1'",
				"1 version mismatch",
			},
		},
		{
			name: "drifted tag in orchestration gateway template",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				replaceInFile(t, f, orchestrationGatewayPath, "tag: v"+ver, "tag: v0.0.1")
			},
			wantCode: 1,
			wantStderr: []string{
				orchestrationGatewayPath + " has spec.image.tag 'v0.0.1'",
				"1 version mismatch",
			},
		},
		{
			name: "drifted digest in inference gateway template",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				replaceInFile(t, f, inferenceGatewayPath, "digest: "+proxyDigest, "digest: "+otherDigest)
			},
			wantCode: 1,
			wantStderr: []string{
				inferenceGatewayPath + " has spec.image.digest '" + otherDigest + "'",
				"1 version mismatch",
			},
		},
		{
			name: "drifted digest in orchestration gateway template",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				replaceInFile(t, f, orchestrationGatewayPath, "digest: "+proxyDigest, "digest: "+otherDigest)
			},
			wantCode: 1,
			wantStderr: []string{
				orchestrationGatewayPath + " has spec.image.digest '" + otherDigest + "'",
				"1 version mismatch",
			},
		},
		{
			name: "tag and digest only in comments or after document separator are ignored",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				f.write(t, inferenceGatewayPath, "apiVersion: agentgateway.dev/v1alpha1\nkind: AgentgatewayParameters\nspec:\n  image:\n    # tag: v"+ver+"\n    # digest: "+proxyDigest+"\n---\nkind: Gateway\nspec:\n  image:\n    tag: v"+ver+"\n    digest: "+proxyDigest+"\n")
			},
			wantCode: 1,
			wantStderr: []string{
				inferenceGatewayPath + " has spec.image.tag '<none>'",
				inferenceGatewayPath + " has spec.image.digest '<none>'",
				"2 version mismatch",
			},
		},
		{
			name: "commented document separator resets state before following Gateway",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				f.write(t, inferenceGatewayPath, "apiVersion: agentgateway.dev/v1alpha1\nkind: AgentgatewayParameters\nspec:\n  service:\n    spec:\n      type: ClusterIP\n--- # next document\nkind: Gateway\nspec:\n  image:\n    tag: v"+ver+"\n    digest: "+proxyDigest+"\n")
			},
			wantCode: 1,
			wantStderr: []string{
				inferenceGatewayPath + " has spec.image.tag '<none>'",
				inferenceGatewayPath + " has spec.image.digest '<none>'",
				"2 version mismatch",
			},
		},
		{
			name: "ellipsis document terminator resets state",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				f.write(t, inferenceGatewayPath, "apiVersion: agentgateway.dev/v1alpha1\nkind: AgentgatewayParameters\nspec:\n  service:\n    spec:\n      type: ClusterIP\n...\nspec:\n  image:\n    tag: v"+ver+"\n    digest: "+proxyDigest+"\n")
			},
			wantCode: 1,
			wantStderr: []string{
				inferenceGatewayPath + " has spec.image.tag '<none>'",
				inferenceGatewayPath + " has spec.image.digest '<none>'",
				"2 version mismatch",
			},
		},
		{
			name: "unspaced hash in tag is not treated as a YAML comment",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				replaceInFile(t, f, inferenceGatewayPath, "tag: v"+ver, "tag: v"+ver+"#notacomment")
			},
			wantCode: 1,
			wantStderr: []string{
				inferenceGatewayPath + " has spec.image.tag 'v" + ver + "#notacomment'",
				"1 version mismatch",
			},
		},
		{
			name: "unspaced hash in kind is not treated as a YAML comment",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				replaceInFile(t, f, inferenceGatewayPath, "kind: AgentgatewayParameters", "kind: AgentgatewayParameters#notacomment")
			},
			wantCode: 1,
			wantStderr: []string{
				inferenceGatewayPath + " has no AgentgatewayParameters document",
				"1 version mismatch",
			},
		},
		{
			name: "second drifted AgentgatewayParameters document in same file fails",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				path := filepath.Join(f.root, inferenceGatewayPath)
				data, err := os.ReadFile(path) //nolint:gosec // temp fixture file
				require.NoError(t, err)
				extra := "\n---\napiVersion: agentgateway.dev/v1alpha1\nkind: AgentgatewayParameters\nmetadata:\n  name: extra\nspec:\n  image:\n    tag: v0.0.1\n    digest: " + otherDigest + "\n"
				f.write(t, inferenceGatewayPath, string(data)+extra)
			},
			wantCode: 1,
			wantStderr: []string{
				inferenceGatewayPath + " has spec.image.tag 'v0.0.1' (AgentgatewayParameters #2)",
				inferenceGatewayPath + " has spec.image.digest '" + otherDigest + "' (AgentgatewayParameters #2)",
				"2 version mismatch",
			},
		},
		{
			name: "duplicate tag with empty first value fails",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				replaceInFile(t, f, inferenceGatewayPath, "    tag: v"+ver, "    tag: \"\"\n    tag: v"+ver)
			},
			wantCode: 1,
			wantStderr: []string{
				inferenceGatewayPath + " has spec.image.tag ',v" + ver + "'",
				"1 version mismatch",
			},
		},
		{
			name: "quoted tag with surrounding whitespace fails",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				replaceInFile(t, f, inferenceGatewayPath, "tag: v"+ver, `tag: " v`+ver+` "`)
			},
			wantCode: 1,
			wantStderr: []string{
				inferenceGatewayPath + " has spec.image.tag ' v" + ver + " '",
				"1 version mismatch",
			},
		},
		{
			name: "missing inference gateway template",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				require.NoError(t, os.Remove(filepath.Join(f.root, inferenceGatewayPath)))
			},
			wantCode:   1,
			wantStderr: []string{inferenceGatewayPath + " is missing", "1 version mismatch"},
		},
		{
			name: "missing orchestration gateway template",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				require.NoError(t, os.Remove(filepath.Join(f.root, orchestrationGatewayPath)))
			},
			wantCode:   1,
			wantStderr: []string{orchestrationGatewayPath + " is missing", "1 version mismatch"},
		},
		{
			name: "malformed controller digest (short hex)",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				replaceVersionsLine(t, f, "AGENTGATEWAY_CONTROLLER_DIGEST", "sha256:abcd", false)
			},
			wantCode:   1,
			wantStderr: []string{"AGENTGATEWAY_CONTROLLER_DIGEST 'sha256:abcd' is not a sha256:<64 lowercase hex> digest", "1 version mismatch"},
		},
		{
			name: "malformed controller digest (uppercase hex)",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				replaceVersionsLine(t, f, "AGENTGATEWAY_CONTROLLER_DIGEST", "sha256:"+strings.Repeat("A", 64), false)
			},
			wantCode:   1,
			wantStderr: []string{"AGENTGATEWAY_CONTROLLER_DIGEST", "not a sha256:<64 lowercase hex> digest", "1 version mismatch"},
		},
		{
			name: "unset controller digest",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				replaceVersionsLine(t, f, "AGENTGATEWAY_CONTROLLER_DIGEST", "", true)
			},
			wantCode:   1,
			wantStderr: []string{"AGENTGATEWAY_CONTROLLER_DIGEST '<unset>' is not a sha256:<64 lowercase hex> digest", "1 version mismatch"},
		},
		{
			name: "malformed proxy digest (missing sha256 prefix)",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				replaceVersionsLine(t, f, "AGENTGATEWAY_PROXY_DIGEST", strings.Repeat("a", 64), false)
			},
			wantCode:   1,
			wantStderr: []string{"AGENTGATEWAY_PROXY_DIGEST", "not a sha256:<64 lowercase hex> digest"},
		},
		{
			name: "unset proxy digest",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				replaceVersionsLine(t, f, "AGENTGATEWAY_PROXY_DIGEST", "", true)
			},
			wantCode: 1,
			wantStderr: []string{
				"AGENTGATEWAY_PROXY_DIGEST '<unset>' is not a sha256:<64 lowercase hex> digest",
				inferenceGatewayPath + " has spec.image.digest",
				orchestrationGatewayPath + " has spec.image.digest",
			},
		},
		{
			name: "unset agentgateway version",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				replaceVersionsLine(t, f, "AGENTGATEWAY_VERSION", "", true)
			},
			wantCode: 1,
			wantStderr: []string{
				inferenceGatewayPath + " has spec.image.tag",
				orchestrationGatewayPath + " has spec.image.tag",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "check-versions.sh")
			f.write(t, "go.mod", goModOK)
			f.write(t, "Dockerfile", dockerfileOK)
			f.write(t, "infra/kind/versions.tf", versionsTFOK)
			f.write(t, "infra/aws/bedrock/versions.tf", awsVersionsTFOK)
			f.writeGatewayTemplates(t)
			f.writeEKSModule(t)
			if tc.mutate != nil {
				tc.mutate(t, f)
			}
			res := f.run(t, "check-versions.sh", nil)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			for _, s := range tc.wantStderr {
				assert.Contains(t, res.stderr, s)
			}
		})
	}
}

func TestCheckVersionsMetricsServer(t *testing.T) {
	t.Parallel()
	hex64 := strings.Repeat("a", 64)
	tests := []struct {
		name       string
		key        string
		val        string
		drop       bool
		wantCode   int
		wantStderr []string
	}{
		{name: "real pins pass", wantStderr: []string{"versions consistent"}},
		{name: "version with v prefix", key: "METRICS_SERVER_VERSION", val: "v0.9.2", wantCode: 1, wantStderr: []string{"METRICS_SERVER_VERSION 'v0.9.2' is not X.Y.Z", "1 version mismatch"}},
		{name: "version two parts", key: "METRICS_SERVER_VERSION", val: "0.9", wantCode: 1, wantStderr: []string{"METRICS_SERVER_VERSION '0.9' is not X.Y.Z", "1 version mismatch"}},
		{name: "version prerelease", key: "METRICS_SERVER_VERSION", val: "0.9.2-rc1", wantCode: 1, wantStderr: []string{"METRICS_SERVER_VERSION '0.9.2-rc1' is not X.Y.Z", "1 version mismatch"}},
		{name: "version empty", key: "METRICS_SERVER_VERSION", val: "", wantCode: 1, wantStderr: []string{"METRICS_SERVER_VERSION '<unset>'", "1 version mismatch"}},
		{name: "version unset", key: "METRICS_SERVER_VERSION", drop: true, wantCode: 1, wantStderr: []string{"METRICS_SERVER_VERSION '<unset>'", "1 version mismatch"}},
		{name: "digest short", key: "METRICS_SERVER_IMAGE_DIGEST", val: "sha256:bad", wantCode: 1, wantStderr: []string{"METRICS_SERVER_IMAGE_DIGEST 'sha256:bad' is not a sha256:<64 lowercase hex> digest", "1 version mismatch"}},
		{name: "digest uppercase", key: "METRICS_SERVER_IMAGE_DIGEST", val: "sha256:" + strings.Repeat("A", 64), wantCode: 1, wantStderr: []string{"METRICS_SERVER_IMAGE_DIGEST", "1 version mismatch"}},
		{name: "digest without prefix", key: "METRICS_SERVER_IMAGE_DIGEST", val: hex64, wantCode: 1, wantStderr: []string{"METRICS_SERVER_IMAGE_DIGEST"}},
		{name: "digest unset", key: "METRICS_SERVER_IMAGE_DIGEST", drop: true, wantCode: 1, wantStderr: []string{"METRICS_SERVER_IMAGE_DIGEST '<unset>'", "1 version mismatch"}},
		{name: "sha256 short", key: "METRICS_SERVER_SHA256", val: hex64[:63], wantCode: 1, wantStderr: []string{"METRICS_SERVER_SHA256 '" + hex64[:63] + "' is not 64 lowercase hex", "1 version mismatch"}},
		{name: "sha256 uppercase", key: "METRICS_SERVER_SHA256", val: strings.Repeat("A", 64), wantCode: 1, wantStderr: []string{"METRICS_SERVER_SHA256", "1 version mismatch"}},
		{name: "sha256 prefixed", key: "METRICS_SERVER_SHA256", val: "sha256:" + hex64, wantCode: 1, wantStderr: []string{"METRICS_SERVER_SHA256"}},
		{name: "sha256 unset", key: "METRICS_SERVER_SHA256", drop: true, wantCode: 1, wantStderr: []string{"METRICS_SERVER_SHA256 '<unset>'", "1 version mismatch"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "check-versions.sh")
			f.write(t, "go.mod", goModOK)
			f.write(t, "Dockerfile", dockerfileOK)
			f.write(t, "infra/kind/versions.tf", versionsTFOK)
			f.write(t, "infra/aws/bedrock/versions.tf", awsVersionsTFOK)
			f.writeGatewayTemplates(t)
			f.writeEKSModule(t)
			if tc.key != "" {
				path := filepath.Join(f.root, "install", "versions.env")
				data, err := os.ReadFile(path) //nolint:gosec // temp fixture file
				require.NoError(t, err)
				var out []string
				for _, line := range strings.Split(string(data), "\n") {
					if strings.HasPrefix(line, tc.key+"=") {
						if tc.drop {
							continue
						}
						line = tc.key + "=" + tc.val
					}
					out = append(out, line)
				}
				f.write(t, "install/versions.env", strings.Join(out, "\n"))
			}
			res := f.run(t, "check-versions.sh", nil)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			for _, s := range tc.wantStderr {
				assert.Contains(t, res.stderr, s)
			}
		})
	}
}

func TestKindModuleLockFile(t *testing.T) {
	t.Parallel()
	lock := readRepoFile(t, "infra", "kind", ".terraform.lock.hcl")
	assert.Contains(t, lock, `provider "registry.opentofu.org/tehcyx/kind"`)
	assert.NotContains(t, lock, "registry.terraform.io")
	assert.Regexp(t, `(?m)^\s*version\s*=\s*"0\.13\.0"`, lock)
	assert.GreaterOrEqual(t, len(regexp.MustCompile(`(?m)^\s*"h1:[A-Za-z0-9+/]+=*",$`).FindAllString(lock, -1)), 3, "three platforms, three h1 hashes")

	pins := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))
	require.NotEmpty(t, pins["OPENTOFU_VERSION"])
	versions := readRepoFile(t, "infra", "kind", "versions.tf")
	assert.Contains(t, versions, `~> `+pins["OPENTOFU_VERSION"])
	assert.Contains(t, versions, `source  = "tehcyx/kind"`)
	assert.Contains(t, versions, `version = "0.13.0"`)
}

// --- hack/drift.sh ----------------------------------------------------------------------------

const exportStub = `
out=""
while [ "$#" -gt 0 ]; do
  [ "$1" = "--output-dir" ] && out="$2"
  shift
done
echo "KEY=$OLLAMA_API_KEY" >> "$REC/env.log"
[ ! -e "$out" ] || { echo "output dir exists" >&2; exit 3; }
mkdir -p "$out/values"
cp "$REC/fake/install.sh" "$out/install.sh"
cp "$REC/fake/kagent.yaml" "$out/values/kagent.yaml"
`

// driftFixture has a record of three lines, one chart and image of each registry, which is all a check needs.
func driftFixture(t *testing.T) *fixture {
	t.Helper()
	f := fullDriftFixture(t)
	f.shortRecord(t)
	return f
}

// fullDriftFixture has every reference in its record, as --update-digests writes it.
func fullDriftFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "drift.sh", "check-versions.sh")
	f.stub(t, "kagent", exportStub)
	f.registry(t)
	for _, dir := range []string{filepath.Join(f.rec, "fake"), filepath.Join(f.root, "install", "kagent-export", "values")} {
		require.NoError(t, os.MkdirAll(dir, 0o750))
	}
	for _, base := range []string{filepath.Join(f.rec, "fake"), filepath.Join(f.root, "install", "kagent-export")} {
		writeFile(t, filepath.Join(base, "install.sh"), "helm upgrade kagent --version 1.0.1\n", 0o600)
	}
	for _, base := range []string{filepath.Join(f.rec, "fake"), filepath.Join(f.root, "install", "kagent-export", "values")} {
		writeFile(t, filepath.Join(base, "kagent.yaml"), "apiKey: ${OLLAMA_API_KEY}\n", 0o600)
	}
	return f
}

func TestDriftCheck(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		mutate     func(t *testing.T, f *fixture)
		args       []string
		wantCode   int
		wantStdout []string
		wantStderr string
	}{
		{name: "in sync", wantStderr: "no drift"},
		{
			name: "chart version drift",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				writeFile(t, filepath.Join(f.rec, "fake", "install.sh"), "helm upgrade kagent --version 1.0.2\n", 0o600)
			},
			wantCode:   1,
			wantStdout: []string{"-helm upgrade kagent --version 1.0.1", "+helm upgrade kagent --version 1.0.2"},
			wantStderr: "drifted",
		},
		{
			name: "new file in export",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				require.NoError(t, os.Remove(filepath.Join(f.root, "install", "kagent-export", "values", "kagent.yaml")))
			},
			wantCode:   1,
			wantStderr: "drifted",
		},
		{
			name: "no committed export",
			mutate: func(t *testing.T, f *fixture) {
				t.Helper()
				require.NoError(t, os.RemoveAll(filepath.Join(f.root, "install", "kagent-export")))
			},
			wantCode:   1,
			wantStderr: "drift.sh --update",
		},
		{name: "unknown argument", args: []string{"--bogus"}, wantCode: 2, wantStderr: "usage"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := driftFixture(t)
			if tc.mutate != nil {
				tc.mutate(t, f)
			}
			res := f.run(t, "drift.sh", tc.args, "OLLAMA_API_KEY=caller-value")
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
			for _, s := range tc.wantStdout {
				assert.Contains(t, res.stdout, s)
			}
			if tc.wantCode == 2 {
				return
			}
			env, err := os.ReadFile(filepath.Join(f.rec, "env.log"))
			require.NoError(t, err)
			assert.Equal(t, "KEY=not-a-secret\n", string(env), "the caller's key never reaches the CLI")
		})
	}
}

func TestDriftUpdate(t *testing.T) {
	t.Parallel()
	f := driftFixture(t)
	writeFile(t, filepath.Join(f.rec, "fake", "install.sh"), "helm upgrade kagent --version 1.0.2\n", 0o600)
	stale := filepath.Join(f.root, "install", "kagent-export", "values", "stale.yaml")
	writeFile(t, stale, "x: 1\n", 0o600)

	res := f.run(t, "drift.sh", []string{"--update"})
	require.Equal(t, 0, res.code, res.stderr)

	got, err := os.ReadFile(filepath.Join(f.root, "install", "kagent-export", "install.sh"))
	require.NoError(t, err)
	assert.Equal(t, "helm upgrade kagent --version 1.0.2\n", string(got))
	assert.NoFileExists(t, stale, "files the CLI no longer writes are removed")

	info, err := os.Stat(filepath.Join(f.root, "install", "kagent-export", "values", "kagent.yaml"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm(), "modes are normalised for git")

	again := f.run(t, "drift.sh", nil)
	assert.Equal(t, 0, again.code, again.stderr)
}

func TestDriftExportFailure(t *testing.T) {
	t.Parallel()
	f := driftFixture(t)
	f.stub(t, "kagent", `exit 5`)
	res := f.run(t, "drift.sh", nil)
	assert.Equal(t, 1, res.code)
	assert.Contains(t, res.stderr, "dry-run failed")
}

// TestCommittedExport guards the real committed export: chart versions follow the pins, and the key is a placeholder.
func TestCommittedExport(t *testing.T) {
	t.Parallel()
	repo := repoRoot(t)
	pins := parseEnvFile(t, filepath.Join(repo, "install", "versions.env"))
	script, err := os.ReadFile(filepath.Join(repo, "install", "kagent-export", "install.sh")) //nolint:gosec // repo file
	require.NoError(t, err)

	assert.Contains(t, string(script), "--version "+pins["KAGENT_VERSION"], "kagent chart version")
	for _, release := range []string{"substrate", "substrate-crds", "substrate-atelet", "substrate-podcert"} {
		assert.Regexp(t, "helm/"+release+" --version "+regexp.QuoteMeta(pins["SUBSTRATE_VERSION"])+" ", string(script), release+" chart version")
	}
	kagentValues, err := os.ReadFile(filepath.Join(repo, "install", "kagent-export", "values", "kagent.yaml")) //nolint:gosec // repo file
	require.NoError(t, err)
	assert.Contains(t, string(kagentValues), "ateworker-gvisor:v"+pins["SUBSTRATE_VERSION"]+"\n", "worker image follows the Substrate version")
	config, err := os.ReadFile(filepath.Join(repo, "install", "kagent-config.yaml")) //nolint:gosec // repo file
	require.NoError(t, err)
	assert.Contains(t, string(config), "version: \""+pins["SUBSTRATE_VERSION"]+"\"", "kagent-config.yaml pins the Substrate version")

	err = filepath.Walk(filepath.Join(repo, "install", "kagent-export"), func(path string, info os.FileInfo, werr error) error {
		if werr != nil || info.IsDir() {
			return werr
		}
		data, rerr := os.ReadFile(path) //nolint:gosec // repo file
		require.NoError(t, rerr)
		assert.NotContains(t, string(data), "not-a-secret", path)
		return nil
	})
	require.NoError(t, err)

	values, err := os.ReadFile(filepath.Join(repo, "install", "kagent-export", "values", "kagent.yaml")) //nolint:gosec // repo file
	require.NoError(t, err)
	assert.Contains(t, string(values), "apiKey: ${OLLAMA_API_KEY}", "the key is a placeholder")
}

// --- hack/diag.sh -----------------------------------------------------------------------------

func TestDiag(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "diag.sh")
	f.trusted(t, "kubectl", `echo "error: stub failure" >&2; exit 1`)

	res := f.run(t, "diag.sh", nil)
	assert.Equal(t, 0, res.code, "diag never fails the job on kind: %s", res.stderr)
	assert.Contains(t, res.stdout, "error: stub failure", "command errors are folded into the report")

	calls := f.callsTo(t, "kubectl")
	for _, want := range []string{
		"kubectl\tget\tpods\t-A\t-o\twide",
		"kubectl\tget\tevents\t-A\t--sort-by=.lastTimestamp",
		"kubectl\tdescribe\tnodes",
		"kubectl\tget\tgateways.gateway.networking.k8s.io\t-A\t-o\tyaml",
		"kubectl\tget\tagentgatewaymodels.agentgateway.dev\t-A\t-o\tyaml",
		"kubectl\tget\tagents.api.kagent.dev\t-A\t-o\tyaml",
		"kubectl\tget\tagenttemplates.api.kagent.dev\t-A\t-o\tyaml",
		"kubectl\tget\tmodelconfigs.api.kagent.dev\t-A\t-o\tyaml",
		"kubectl\tget\tapiservice\tv1beta1.metrics.k8s.io\t-o\tyaml",
		"kubectl\tlogs\t-n\tkube-system\tdeploy/metrics-server\t--tail=200",
		"kubectl\tlogs\t-n\tdrydock-inference\tdeploy/inference-gateway\t--tail=200",
		"kubectl\tlogs\t-n\tdrydock-inference\tdeploy/mock-llm\t--tail=200",
		"kubectl\tlogs\t-n\tkagent\tdeploy/kagent-controller\t--tail=200",
		"kubectl\tlogs\t-n\tkagent\tdeploy/orchestration-filter\t--tail=200",
		"kubectl\tlogs\t-n\tkagent\tdeploy/drydock-snapshots\t--tail=200",
		"kubectl\tget\tdeployment\t-n\tkagent\tdrydock-snapshots\t-o\tyaml",
		"kubectl\tlogs\t-n\tate-system\tdeploy/atenet-egress\t--tail=200",
	} {
		assert.Contains(t, calls, want)
	}
	for _, c := range calls {
		assert.NotContains(t, strings.ToLower(c), "secret", "diag must never read Secrets")
	}
}

// The filter is there only while orchestration is on, and the snapshot store only while it has an image:
// without them the report goes on and diag still passes.
func TestDiagOrchestrationFilter(t *testing.T) {
	t.Parallel()
	const logsOf = "===== logs %s (last 200 lines) =====\n"
	for _, tc := range []struct{ name, stub, header, want string }{
		{
			"the filter's log is redacted",
			`case "$*" in *deploy/orchestration-filter*) echo "class=dns Authorization: Bearer synthetic-filter-canary" ;; esac`,
			fmt.Sprintf(logsOf, "orchestration-filter"),
			"class=dns Authorization: Bearer [REDACTED]",
		},
		{
			"a cluster without the filter",
			`case "$*" in *deploy/orchestration-filter*) echo 'deployments.apps "orchestration-filter" not found' >&2; exit 1 ;; esac`,
			fmt.Sprintf(logsOf, "orchestration-filter"),
			`deployments.apps "orchestration-filter" not found`,
		},
		{
			"the store's log is redacted",
			`case "$*" in *deploy/drydock-snapshots*) echo "class=read Authorization: Bearer synthetic-filter-canary" ;; esac`,
			fmt.Sprintf(logsOf, "drydock-snapshots"),
			"class=read Authorization: Bearer [REDACTED]",
		},
		{
			"the store's log is bounded to its last lines",
			`case "$*" in *deploy/drydock-snapshots*) i=0; while [ $i -lt 250 ]; do echo "line-$i."; i=$((i + 1)); done ;; esac`,
			fmt.Sprintf(logsOf, "drydock-snapshots"),
			"line-50.\n",
		},
		{
			"the store's Deployment is in the report",
			`case "$*" in "get deployment -n kagent drydock-snapshots"*) echo "readOnlyRootFilesystem: true" ;; esac`,
			"===== deployment drydock-snapshots =====\n",
			"readOnlyRootFilesystem: true",
		},
		{
			"a cluster without the store",
			`case "$*" in *drydock-snapshots*) echo 'deployments.apps "drydock-snapshots" not found' >&2; exit 1 ;; esac`,
			fmt.Sprintf(logsOf, "drydock-snapshots"),
			`deployments.apps "drydock-snapshots" not found`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "diag.sh")
			f.trusted(t, "kubectl", tc.stub)

			res := f.run(t, "diag.sh", nil)
			assert.Equal(t, 0, res.code, res.stderr)
			assert.Contains(t, res.stdout, tc.header+tc.want)
			assert.NotContains(t, res.stdout, "synthetic-filter-canary")
			assert.NotContains(t, res.stdout, "line-49.")
			assert.Contains(t, res.stdout, "===== logs atenet-egress", "the report goes on")
		})
	}
}

// The report is made to be pasted: the account ID of an ARN and of an ECR registry host is left out of what a
// tool wrote to either stream. Other numbers of twelve digits stay.
func TestDiagRedactsAWSAccounts(t *testing.T) {
	t.Parallel()
	const left = "[REDACTED:AWS_ACCOUNT_ID]"
	type line struct{ name, in, want string }
	var lines []line
	// account adds a line that holds account where format has %[1]s; kept adds one that stays as it is.
	account := func(name, format, account string) {
		lines = append(lines, line{name, fmt.Sprintf(format, account), fmt.Sprintf(format, left)})
	}
	kept := func(name, text string) { lines = append(lines, line{name, text, text}) }
	account("a role ARN", "User: arn:aws:iam::%[1]s:role/drydock-admin is not authorized", wsAccount)
	account("a session ARN", "arn:aws:sts::%[1]s:assumed-role/drydock-admin/EKSGetTokenAuth", wsOtherAccount)
	account("an ARN with a region", "cluster arn:aws:eks:us-east-1:%[1]s:cluster/drydock-test", wsAccount)
	account("an ARN of another partition and any region", "arn:aws-us-gov:bedrock:*:%[1]s:inference-profile/synthetic", wsAccount)
	account("an ARN cut after its account", "resource arn:aws:iam::%[1]s", wsAccount)
	account("two ARNs", "arn:aws:iam::%[1]s:role/a and arn:aws:iam::%[1]s:role/b", wsAccount)
	account("an ARN in JSON", `{"roleArn":"arn:aws:iam::%[1]s:role/drydock-admin"}`, wsOtherAccount)
	account("an ECR host", `Failed to pull image "%[1]s.dkr.ecr.us-east-1.amazonaws.com/drydock:v1"`, wsAccount)
	account("a dual-stack ECR host", "image: %[1]s.dkr-ecr.us-east-1.on.aws/drydock:v1", wsOtherAccount)
	account("a FIPS ECR host", "image: %[1]s.dkr.ecr-fips.us-gov-west-1.amazonaws.com/drydock:v1", wsAccount)
	account("a FIPS dual-stack ECR host", "image: %[1]s.dkr-ecr-fips.us-gov-west-1.on.aws/drydock:v1", wsAccount)
	kept("a counter", `resourceVersion: "`+wsOtherAccount+`"`)
	kept("a timestamp", "started=202612290000 bytes="+wsAccount)
	kept("a number before a dot", "took "+wsAccount+".5s at "+wsOtherAccount+".example.test")
	kept("an ARN with no account", "arn:aws:s3:::drydock-bucket/"+wsAccount)
	kept("an ARN of an AWS policy", "arn:aws:iam::aws:policy/AmazonEKSClusterPolicy")
	kept("thirteen digits", "arn:aws:iam::"+wsAccount+"0:role/a and 1"+wsOtherAccount+".dkr.ecr.us-east-1.amazonaws.com")

	var all strings.Builder
	for _, l := range lines {
		all.WriteString(l.in + "\n")
	}
	f := newFixture(t, "diag.sh")
	writeFile(t, filepath.Join(f.rec, "aws-lines"), all.String(), 0o600)
	f.trusted(t, "kubectl", `case "$*" in
  "get pods -A -o wide") cat "$REC/aws-lines" ;;
  "get events "*) cat "$REC/aws-lines" >&2; exit 1 ;;
  "describe nodes") echo 'Allocated resources:'; cat "$REC/aws-lines" >&2; echo 'Events:' ;;
  "get agents.api.kagent.dev "*) cat "$REC/aws-lines" >&2; exit 1 ;;
  *deploy/inference-gateway*) cat "$REC/aws-lines" >&2; exit 1 ;;
  *deploy/mock-llm*) cat "$REC/aws-lines" ;;
esac`)
	res := f.run(t, "diag.sh", nil)
	require.Equal(t, 0, res.code, res.stderr)

	for _, source := range []struct{ name, header string }{
		{"stdout, from the head", "pods (all namespaces)"},
		{"stderr, from the tail", "events (all namespaces)"},
		{"stderr, of the node description", "node allocated resources"},
		{"stderr, from the head", "agents.api.kagent.dev"},
		{"stdout of a log", "logs mock-llm (last 200 lines)"},
		{"stderr of the gateway's log", "logs inference-gateway (last 200 lines)"},
	} {
		t.Run(source.name, func(t *testing.T) {
			t.Parallel()
			_, section, found := strings.Cut(res.stdout, "===== "+source.header+" =====\n")
			require.True(t, found, res.stdout)
			section, _, _ = strings.Cut(section, "\n===== ")
			got := strings.Split(section, "\n")
			for _, l := range lines {
				t.Run(l.name, func(t *testing.T) {
					t.Parallel()
					assert.Contains(t, got, l.want)
				})
			}
		})
	}
}

// From the inference gateway's log only allow-listed values are printed; the other logs stay as they were.
func TestDiagInferenceGatewayLog(t *testing.T) {
	t.Parallel()

	// Synthetic credentials, joined so that no secret scanner takes one for a real key. The first four have
	// shapes that redact_stream does not know, so only the allow-list keeps them out.
	opaque := "Synthetic" + "Opaque_" + "Token0001"
	github := "gh" + "p_" + "Synthetic0123456789abcdefABCDEF0002"
	password := "https://user:" + "Synthetic-Pass_0003@example.com"
	spaced := "correct Horse " + "synthetic 0004"
	anthropic := "sk-" + "ant-" + "Synthetic0005abcdefABCDEF"
	awsID := "AKIA" + "SYNTHETIC0000006"
	jwt := "eyJhbGciOiJub25lIn0." + "eyJzdWIiOiJzeW50aGV0aWMifQ." + "c3ludGhldGljc2ln"
	bearer := "Bearer " + "Synthetic.Bearer_0007"
	secrets := []string{opaque, github, password, spaced, anthropic, awsID, jwt, bearer}
	// In lowercase this shape is also a model name, so the allow-list prints it and only redact_stream hides it.
	modelKey := "sk-" + "ant-" + "synthetic0008abcdef"
	arn := "arn:aws:" + "bedrock:us-east-1:" + "1234" + "56789012:inference-profile/synthetic"

	line := func(entry map[string]any) string {
		data, err := json.Marshal(entry)
		require.NoError(t, err)
		return string(data) + "\n"
	}
	const at = "2026-12-23T04:18:08.950196Z"
	// request is a request line with the given keys changed; a nil value removes the key.
	request := func(change map[string]any) string {
		entry := map[string]any{
			"time": at, "scope": "request", "route": "internal/llm:request",
			"agw.ai.original_model": "claude-opus-5-6", "http.status": 200, "duration": "4086ms",
		}
		for k, v := range change {
			entry[k] = v
			if v == nil {
				delete(entry, k)
			}
		}
		return line(entry)
	}
	printed := func(route, status, duration, finish, tokens, reason, model string) string {
		return fmt.Sprintf("time=%s route=%s status=%s duration=%s finish=%s output_tokens=%s reason=%s model=%s\n",
			at, route, status, duration, finish, tokens, reason, model)
	}
	shown := func(route, model, status, duration string) string {
		return printed(route, status, duration, "-", "-", "-", model)
	}
	usual := shown("internal/llm:request", "claude-opus-5-6", "200", "4086ms")
	// answered and answer are a request and its line with what the gateway says of the answer.
	const finishKey, outputKey = "gen_ai.response.finish_reasons", "gen_ai.usage.output_tokens"
	answered := func(finish, tokens, reason any) string {
		return request(map[string]any{finishKey: finish, outputKey: tokens, "reason": reason})
	}
	answer := func(finish, tokens, reason string) string {
		return printed("internal/llm:request", "200", "4086ms", finish, tokens, reason, "claude-opus-5-6")
	}
	const kindRead = ": .bin/kubectl --kubeconfig .kube/config --context kind-drydock"
	closing := func(names string, unnamed, unread int) string {
		return fmt.Sprintf("other fields seen: %s (and %d not named)\n"+
			"lines left out as too long or not a JSON object: %d\n"+
			"To read the whole log, which can hold credentials, run"+kindRead+
			" logs -n drydock-inference deploy/inference-gateway\n", names, unnamed, unread)
	}
	none := closing("none named", 0, 0)
	const out = "[left out]"
	const other = `{"scope":"request","error":"kept as before"}`

	run := func(t *testing.T, f *fixture, log string, env ...string) (result, string) {
		t.Helper()
		writeFile(t, filepath.Join(f.rec, "gateway.log"), log, 0o600)
		res := f.run(t, "diag.sh", nil, env...)
		assert.Equal(t, 0, res.code, res.stderr)
		for _, name := range []string{"mock-llm", "metrics-server", "kagent-controller", "orchestration-filter", "drydock-snapshots", "atenet-egress"} {
			assert.Contains(t, res.stdout, "===== logs "+name+" (last 200 lines) =====\n"+other+"\n", "the other logs are printed as before")
		}
		_, section, found := strings.Cut(res.stdout, "===== logs inference-gateway (last 200 lines) =====\n")
		require.True(t, found, res.stdout)
		section, _, found = strings.Cut(section, "\n===== logs mock-llm")
		require.True(t, found, res.stdout)
		return res, section
	}
	diagFixture := func(t *testing.T, gateway string) *fixture {
		t.Helper()
		f := newFixture(t, "diag.sh")
		f.trusted(t, "kubectl", `case "$*" in
  *"get configmap drydock-e2e-disposable"*) printf '%s\n' "$STUB_DISPOSABLE_CM" ;;
  *deploy/inference-gateway*) `+gateway+` ;;
  *"logs "*) echo '`+other+`' ;;
esac`)
		return f
	}

	var knownLog, knownLines strings.Builder
	for _, name := range strings.Fields("end_turn max_tokens stop_sequence tool_use refusal pause_turn " +
		"model_context_window_exceeded content_filtered guardrail_intervened stop length tool_calls " +
		"content_filter function_call max_output_tokens incomplete cancelled error") {
		knownLog.WriteString(answered([]string{name}, nil, nil))
		knownLines.WriteString(answer(name, "-", "-"))
	}
	for _, name := range strings.Fields("DirectResponse NotFound NoHealthyBackend Internal InvalidRequest JwtAuth " +
		"Oidc BasicAuth APIKeyAuth ExtAuth Authorization Timeout ExtProc RateLimit Overload Guardrail " +
		"ModelRouting MCP UpstreamFailure DownstreamDisconnect") {
		knownLog.WriteString(answered(nil, nil, name))
		knownLines.WriteString(answer("-", "-", name))
	}

	many := func(v string, n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = v
		}
		return out
	}

	manyNames := map[string]any{}
	var named []string
	for i := range 60 {
		manyNames[fmt.Sprintf("field_%02d", i)] = 1
		if i < 50 {
			named = append(named, fmt.Sprintf("field_%02d", i))
		}
	}

	var numbered strings.Builder
	for i := range 205 {
		numbered.WriteString(request(map[string]any{"duration": fmt.Sprintf("%dms", i)}))
	}
	var last200 strings.Builder
	for i := 5; i < 205; i++ {
		last200.WriteString(shown("internal/llm:request", "claude-opus-5-6", "200", fmt.Sprintf("%dms", i)))
	}

	for _, tc := range []struct{ name, log, want string }{
		{
			"a request",
			request(map[string]any{"level": "info", "endpoint": "api.anthropic.com:443", "gen_ai.request.model": arn}),
			usual + closing("endpoint, gen_ai.request.model", 0, 0),
		},
		{
			"a normal answer",
			answered([]string{"end_turn"}, 312, nil),
			answer("end_turn", "312", "-") + none,
		},
		{
			"calls cut off at their output limit",
			answered([]string{"max_tokens"}, 32000, nil) + answered([]string{"length"}, 32000, nil),
			answer("max_tokens", "32000", "-") + answer("length", "32000", "-") + none,
		},
		{
			"a failed call with the gateway's reason",
			request(map[string]any{"http.status": 503, "reason": "UpstreamFailure", "error": opaque}),
			printed("internal/llm:request", "503", "4086ms", "-", "-", "UpstreamFailure", "claude-opus-5-6") +
				closing("error", 0, 0),
		},
		{"every known finish reason and error reason", knownLog.String(), knownLines.String() + none},
		{
			"more than one finish reason, of which only a few are listed",
			answered([]string{"stop", "tool_calls"}, nil, nil) +
				answered([]string{"stop", opaque, "length"}, nil, nil) +
				answered(many("stop", 4), nil, nil) +
				answered(many("stop", 5000), nil, nil) +
				answered(many(opaque, 1000), nil, nil),
			answer("stop,tool_calls", "-", "-") +
				answer("stop,[left out],length", "-", "-") +
				answer("stop,stop,stop,stop", "-", "-") +
				answer("stop,stop,stop,stop,...", "-", "-") +
				answer(strings.Repeat(out+",", 4)+"...", "-", "-") + none,
		},
		{
			"hostile finish reasons",
			answered([]string{opaque}, nil, nil) +
				answered([]any{map[string]any{"k": github}}, nil, nil) +
				answered([]any{[]string{"stop"}}, nil, nil) +
				answered([]any{5}, nil, nil) +
				answered([]any{true}, nil, nil) +
				answered([]any{nil}, nil, nil) +
				answered([]string{"stop\n" + opaque}, nil, nil) +
				answered([]string{"stop\n"}, nil, nil) +
				answered([]string{}, nil, nil) +
				answered("max_tokens", nil, nil) +
				answered(map[string]any{"stop": password}, nil, nil) +
				answered(5, nil, nil) +
				answered(true, nil, nil),
			strings.Repeat(answer(out, "-", "-"), 13) + none,
		},
		{
			"hostile error reasons",
			answered(nil, nil, opaque) +
				answered(nil, nil, map[string]any{"k": github}) +
				answered(nil, nil, []string{"Timeout"}) +
				answered(nil, nil, []any{[]string{"Timeout"}}) +
				answered(nil, nil, many("Timeout", 5000)) +
				answered(nil, nil, 5) +
				answered(nil, nil, true) +
				answered(nil, nil, "Timeout\n") +
				answered(nil, nil, "Timeout\n"+opaque) +
				answered(nil, nil, "timeout"),
			strings.Repeat(answer("-", "-", out), 10) + none,
		},
		{
			"hostile output token counts",
			answered(nil, opaque, nil) +
				answered(nil, map[string]any{"k": github}, nil) +
				answered(nil, []int{1}, nil) +
				answered(nil, []any{[]int{1}}, nil) +
				answered(nil, many("1", 5000), nil) +
				answered(nil, true, nil) +
				answered(nil, 1.5, nil) +
				answered(nil, -1, nil) +
				answered(nil, "1\n", nil) +
				answered(nil, 12345678901, nil),
			strings.Repeat(answer("-", out, "-"), 10) + none,
		},
		{
			// redact_stream takes the text after some of these words for a credential, so the model comes last.
			"models named like the words redact_stream looks for",
			request(map[string]any{"agw.ai.original_model": "bearer"}) +
				request(map[string]any{"agw.ai.original_model": "claude-basic"}) +
				request(map[string]any{"agw.ai.original_model": "x-api-key"}),
			shown("internal/llm:request", "bearer", "200", "4086ms") +
				shown("internal/llm:request", "claude-basic", "200", "4086ms") +
				shown("internal/llm:request", "x-api-key", "200", "4086ms") + none,
		},
		{
			"a max model and a status in digits",
			request(map[string]any{"agw.ai.original_model": "deepseek-v4-pro.max", "http.status": "429", "route": "drydock-inference/decisions.0"}),
			shown("drydock-inference/decisions.0", "deepseek-v4-pro.max", "429", "4086ms") + none,
		},
		{
			"credentials in an error, a header field and a field name",
			request(map[string]any{
				"http.status":                   401,
				"error":                         strings.Join(secrets, " "),
				"request.headers.authorization": bearer,
				"x-api-key":                     anthropic,
				opaque:                          "1",
				github:                          "2",
				password:                        "3",
				spaced:                          "4",
				jwt:                             "5",
				awsID:                           "6",
			}),
			shown("internal/llm:request", "claude-opus-5-6", "401", "4086ms") +
				closing("error, request.headers.authorization", 7, 0),
		},
		{
			"two credentials on consecutive lines inside one string",
			request(map[string]any{"error": "upstream said\nx-api-key: " + opaque + "\nsecond: " + github + "\n"}),
			usual + closing("error", 0, 0),
		},
		{
			"a credential in every printed field",
			request(map[string]any{
				"time": opaque, "route": password, "agw.ai.original_model": github, "http.status": spaced, "duration": opaque,
			}),
			fmt.Sprintf("time=%[1]s route=%[1]s status=%[1]s duration=%[1]s finish=- output_tokens=- reason=- model=%[1]s\n", out) + none,
		},
		{
			"models that are no model name",
			request(map[string]any{"agw.ai.original_model": arn}) +
				request(map[string]any{"agw.ai.original_model": "claude\n" + opaque}) +
				request(map[string]any{"agw.ai.original_model": "claude-opus-5-6\n"}) +
				request(map[string]any{"agw.ai.original_model": "\x1b[2J\x1b]0;title\x07\r\x00"}) +
				request(map[string]any{"agw.ai.original_model": strings.Repeat("a", 10000)}) +
				request(map[string]any{"agw.ai.original_model": strings.Repeat("a", 64)}) +
				request(map[string]any{"agw.ai.original_model": "claude\u2028opus"}),
			strings.Repeat(shown("internal/llm:request", out, "200", "4086ms"), 7) + none,
		},
		{
			"a model name shaped like a key",
			request(map[string]any{"agw.ai.original_model": modelKey}),
			shown("internal/llm:request", "[REDACTED:ANTHROPIC_KEY]", "200", "4086ms") + none,
		},
		{
			"missing keys",
			line(map[string]any{"scope": "request"}),
			"time=- route=- status=- duration=- finish=- output_tokens=- reason=- model=-\n" + none,
		},
		{
			"wrong types",
			request(map[string]any{
				"time": 1, "route": []string{opaque}, "agw.ai.original_model": map[string]string{"k": github},
				"http.status": true, "duration": 4086,
			}) + request(map[string]any{"agw.ai.original_model": 5, "http.status": 200.5}) +
				request(map[string]any{"http.status": -20}) +
				`{"scope":"request","agw.ai.original_model":null,"http.status":1` + strings.Repeat("0", 5000) + `,"duration":1e999999}` + "\n",
			fmt.Sprintf("time=%[1]s route=%[1]s status=%[1]s duration=%[1]s finish=- output_tokens=- reason=- model=%[1]s\n", out) +
				shown("internal/llm:request", "5", out, "4086ms") + // an integer is read as its text
				shown("internal/llm:request", "claude-opus-5-6", out, "4086ms") +
				fmt.Sprintf("time=- route=- status=%[1]s duration=%[1]s finish=- output_tokens=- reason=- model=%[1]s\n", out) + none,
		},
		{
			"lines that are no request",
			line(map[string]any{"time": at, "level": "warn", "scope": "agentgateway::proxy::gateway", "message": opaque}) +
				line(map[string]any{"level": github, "scope": password, "route": "internal/llm:request"}) +
				line(map[string]any{"time": at, "scope": []string{"request"}, "error": spaced}),
			"time=" + at + " level=warn scope=agentgateway::proxy::gateway message left out\n" +
				"time=- level=[left out] scope=[left out] message left out\n" +
				"time=" + at + " level=- scope=[left out] message left out\n" +
				closing("error, message", 0, 0),
		},
		{
			"duplicate keys, where the last one counts",
			`{"scope":"request","agw.ai.original_model":"claude-opus-5-6","agw.ai.original_model":"` + opaque + `"}` + "\n",
			"time=- route=- status=- duration=- finish=- output_tokens=- reason=- model=[left out]\n" + none,
		},
		{
			"text lines",
			at + "\tinfo\trequest route=internal/llm:request error=\"" + opaque + "\"\n" +
				"panicked at " + github + "\n" + `["` + password + `"]` + "\n" + `"` + spaced + `"` + "\n\n",
			closing("none named", 0, 5),
		},
		{
			"invalid UTF-8",
			"\xff\xfe " + opaque + "\n" +
				`{"scope":"request","agw.ai.original_model":"claude` + "\xff" + `","error":"` + "\xc3" + github + `"}` + "\n",
			"time=- route=- status=- duration=- finish=- output_tokens=- reason=- model=[left out]\n" + closing("error", 0, 1),
		},
		{
			"very deep nesting and a line too long to read",
			// Not an object, so it counts as unread whether or not this Python can parse that deep.
			strings.Repeat("[", 30000) + strings.Repeat("]", 30000) + "\n" +
				request(map[string]any{"error": strings.Repeat(opaque+" ", 10000)}) + request(nil),
			usual + closing("none named", 0, 2),
		},
		{
			"more field names than are listed",
			request(manyNames),
			usual + closing(strings.Join(named, ", "), 10, 0),
		},
		{"only the last 200 lines", numbered.String(), last200.String() + none},
		{"an empty log", "", none},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res, section := run(t, diagFixture(t, `cat "$REC/gateway.log"`), tc.log)
			assert.Equal(t, tc.want, section)
			for _, secret := range append([]string{arn, modelKey}, secrets...) {
				assert.NotContains(t, res.stdout+res.stderr, secret)
			}
		})
	}

	t.Run("a failing kubectl prints its error, redacted", func(t *testing.T) {
		t.Parallel()
		f := diagFixture(t, `cat "$REC/gateway.log"; echo 'error: Authorization: Bearer synthetic-kubectl-canary' >&2; exit 1`)
		res, section := run(t, f, request(nil))
		assert.Equal(t, usual+none+"error: Authorization: Bearer [REDACTED]\n", section)
		assert.NotContains(t, res.stdout+res.stderr, "synthetic-kubectl-canary")
	})

	t.Run("an error file that cannot be created does not end the report", func(t *testing.T) {
		t.Parallel()
		f := diagFixture(t, `cat "$REC/gateway.log"`)
		// Only the fixture's copy changes: the file goes into a directory that is not there.
		f.patchScript(t, "diag.sh", "/request-log.err", "/absent/request-log.err")
		res, section := run(t, f, request(nil))
		assert.Equal(t, none, section)
		assert.Contains(t, res.stdout, "===== logs atenet-egress", "the report goes on")
	})

	for _, platform := range []string{"existing", "disposable"} {
		t.Run("under "+platform+" the closing line names no kubeconfig", func(t *testing.T) {
			t.Parallel()
			f := diagFixture(t, `cat "$REC/gateway.log"`)
			env := []string{"DRYDOCK_PLATFORM=" + platform}
			if platform == "existing" {
				kcPath, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig(testExistingServer, testExistingCAPEM))
				env = append(env, "DRYDOCK_KUBECONFIG="+kcPath)
			} else {
				trustFile, trustSHA := setupDisposableTrust(t, testDisposableServer, testDisposableCAPEM, makeYAMLKubeconfig(testDisposableServer, testDisposableCAPEM))
				env = append(env, "DRYDOCK_DISPOSABLE_TRUST_FILE="+trustFile, "DRYDOCK_DISPOSABLE_TRUST_SHA256="+trustSHA,
					"STUB_DISPOSABLE_CM="+disposableMarkerJSON(testDisposableUID, testDisposableServer))
			}
			_, section := run(t, f, request(nil), env...)
			assert.Equal(t, usual+strings.Replace(none, kindRead, " with your cluster's kubeconfig: kubectl", 1), section)
		})
	}

	t.Run("a failing Python prints one fixed line", func(t *testing.T) {
		t.Parallel()
		f := diagFixture(t, `cat "$REC/gateway.log"`)
		// Only the fixture's copy changes: the filter raises with the whole log in its traceback.
		f.patchScript(t, "diag.sh", "LIMIT = 65536\n", "raise RuntimeError(sys.stdin.read(100))\n")
		res, section := run(t, f, strings.Repeat(request(map[string]any{"error": opaque}), 200))
		assert.Equal(t, "log left out: the filter failed\n", section)
		assert.NotContains(t, res.stdout+res.stderr, opaque)
		assert.NotContains(t, res.stdout+res.stderr, "Traceback")
	})
}

// --- hack/tools.sh and install/checksums.txt --------------------------------------------------

func expectedAsset(v map[string]string, tool, plat string) string {
	_, arch, _ := strings.Cut(plat, "-")
	os, _, _ := strings.Cut(plat, "-")
	switch tool {
	case "kubectl":
		return "kubectl-" + plat
	case "helm":
		return "helm-v" + v["HELM_VERSION"] + "-" + plat + ".tar.gz"
	case "kind":
		return "kind-" + plat
	case "kagent":
		return "kagent-" + plat
	case "jq":
		if os == "darwin" {
			os = "macos"
		}
		return "jq-" + os + "-" + arch
	case "tflint":
		return "tflint_" + os + "_" + arch + ".zip"
	case "tofu":
		return "tofu_" + v["OPENTOFU_VERSION"] + "_" + os + "_" + arch + ".zip"
	case "tflint-ruleset-aws":
		return "tflint-ruleset-aws_" + os + "_" + arch + ".zip"
	case "grype":
		return "grype_" + v["GRYPE_VERSION"] + "_" + os + "_" + arch + ".tar.gz"
	case "golangci-lint":
		return "golangci-lint-" + v["GOLANGCI_LINT_VERSION"] + "-" + plat + ".tar.gz"
	case "shellcheck":
		arch = map[string]string{"arm64": "aarch64", "amd64": "x86_64"}[arch]
		return "shellcheck-v" + v["SHELLCHECK_VERSION"] + "." + os + "." + arch + ".tar.gz"
	default: // gitleaks
		if arch == "amd64" {
			arch = "x64"
		}
		return "gitleaks_" + v["GITLEAKS_VERSION"] + "_" + os + "_" + arch + ".tar.gz"
	}
}

// expectedMember is the archive member tools.sh installs, empty for a bare binary.
func expectedMember(v map[string]string, tool, plat string) string {
	switch tool {
	case "helm":
		return plat + "/helm"
	case "gitleaks":
		return "gitleaks"
	case "tflint", "tofu", "tflint-ruleset-aws", "grype":
		return tool
	case "golangci-lint":
		return "golangci-lint-" + v["GOLANGCI_LINT_VERSION"] + "-" + plat + "/golangci-lint"
	case "shellcheck":
		return "shellcheck-v" + v["SHELLCHECK_VERSION"] + "/shellcheck"
	}
	return ""
}

func expectedURL(v map[string]string, tool, plat string) string {
	os, arch, _ := strings.Cut(plat, "-")
	asset := expectedAsset(v, tool, plat)
	switch tool {
	case "kubectl":
		return "https://dl.k8s.io/release/v" + v["KUBECTL_VERSION"] + "/bin/" + os + "/" + arch + "/kubectl"
	case "helm":
		return "https://get.helm.sh/" + asset
	case "kind":
		return "https://github.com/kubernetes-sigs/kind/releases/download/v" + v["KIND_VERSION"] + "/" + asset
	case "kagent":
		return "https://github.com/kagent-dev/kagent/releases/download/v" + v["KAGENT_VERSION"] + "/" + asset
	case "jq":
		return "https://github.com/jqlang/jq/releases/download/jq-" + v["JQ_VERSION"] + "/" + asset
	case "tflint":
		return "https://github.com/terraform-linters/tflint/releases/download/v" + v["TFLINT_VERSION"] + "/" + asset
	case "tofu":
		return "https://github.com/opentofu/opentofu/releases/download/v" + v["OPENTOFU_VERSION"] + "/" + asset
	case "tflint-ruleset-aws":
		return "https://github.com/terraform-linters/tflint-ruleset-aws/releases/download/v" + v["TFLINT_AWS_RULESET_VERSION"] + "/" + asset
	case "grype":
		return "https://github.com/anchore/grype/releases/download/v" + v["GRYPE_VERSION"] + "/" + asset
	case "golangci-lint":
		return "https://github.com/golangci/golangci-lint/releases/download/v" + v["GOLANGCI_LINT_VERSION"] + "/" + asset
	case "shellcheck":
		return "https://github.com/koalaman/shellcheck/releases/download/v" + v["SHELLCHECK_VERSION"] + "/" + asset
	default:
		return "https://github.com/gitleaks/gitleaks/releases/download/v" + v["GITLEAKS_VERSION"] + "/" + asset
	}
}

func TestChecksumsFile(t *testing.T) {
	t.Parallel()
	repo := repoRoot(t)
	pins := parseEnvFile(t, filepath.Join(repo, "install", "versions.env"))
	data, err := os.ReadFile(filepath.Join(repo, "install", "checksums.txt")) //nolint:gosec // repo file
	require.NoError(t, err)

	digests := map[string]string{}
	hexRe := regexp.MustCompile(`^[0-9a-f]{64}$`)
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "  ")
		require.Len(t, fields, 2, "line %q must be '<sha256>  <asset>'", line)
		assert.Regexp(t, hexRe, fields[0], line)
		_, dup := digests[fields[1]]
		assert.False(t, dup, "duplicate asset %s", fields[1])
		digests[fields[1]] = fields[0]
	}

	var want []string
	for _, plat := range allPlatforms {
		for _, tool := range allTools {
			want = append(want, expectedAsset(pins, tool, plat))
		}
	}
	got := make([]string, 0, len(digests))
	for asset := range digests {
		got = append(got, asset)
	}
	sort.Strings(want)
	sort.Strings(got)
	assert.Equal(t, want, got, "exactly the 36 assets for twelve tools on three platforms")
	assert.Equal(t, pinnedKagentDarwinArm64, digests["kagent-darwin-arm64"], "matches the digest verified for KAGENT_VERSION")
}

func hostPlatform(t *testing.T) string {
	t.Helper()
	p := runtime.GOOS + "-" + runtime.GOARCH
	if p != "darwin-arm64" && p != "linux-amd64" && p != "linux-arm64" {
		t.Skipf("unsupported platform %s", p)
	}
	return p
}

func zipFile(t *testing.T, member, content string) string {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.CreateHeader(&zip.FileHeader{Name: member, Method: zip.Deflate})
	require.NoError(t, err)
	_, err = w.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.String()
}

func versionStub(out string) string {
	return "#!/bin/sh\necho '" + out + "'\n"
}

func tarGz(t *testing.T, member, content string) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: member, Mode: 0o755, Size: int64(len(content))}))
	_, err := tw.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.String()
}

// toolsFixture serves a fake release for every tool and platform: a curl stub copies the file keyed
// by URL out of a serve directory, and checksums.txt is rewritten to the digests of those files.
type toolsFixture struct {
	*fixture
	pins   map[string]string
	plat   string
	serve  string
	served map[string]string // asset -> content
	// binaries is the sha256 of the binary inside each asset, keyed platform/tool.
	binaries map[string]string
}

func urlKey(url string) string {
	return strings.NewReplacer("/", "_", ":", "_").Replace(url)
}

func newToolsFixture(t *testing.T) *toolsFixture {
	t.Helper()
	plat := hostPlatform(t)
	f := newFixture(t, "tools.sh")
	// tools.sh installs into .bin, which must start empty; newFixture's verified kind belongs to the
	// scripts that need a kubeconfig.
	require.NoError(t, os.RemoveAll(filepath.Join(f.root, ".bin")))
	tf := &toolsFixture{
		fixture: f,
		pins:    parseEnvFile(t, filepath.Join(f.root, "install", "versions.env")),
		plat:    plat,
		serve:   filepath.Join(f.rec, "serve"),
		served:  map[string]string{},

		binaries: map[string]string{},
	}
	hostOut := map[string]string{
		"kubectl":  "Client Version: v" + tf.pins["KUBECTL_VERSION"],
		"helm":     "v" + tf.pins["HELM_VERSION"] + "+gdeadbee",
		"kind":     "kind v" + tf.pins["KIND_VERSION"] + " go1 " + plat,
		"kagent":   `{"kagent_version":"` + tf.pins["KAGENT_VERSION"] + `"}`,
		"jq":       "jq-" + tf.pins["JQ_VERSION"],
		"gitleaks": tf.pins["GITLEAKS_VERSION"],

		"tflint":        "TFLint version " + tf.pins["TFLINT_VERSION"],
		"golangci-lint": "golangci-lint has version " + tf.pins["GOLANGCI_LINT_VERSION"] + " built with go1 from abc on today",
		"shellcheck":    "version: " + tf.pins["SHELLCHECK_VERSION"],
		"tofu":          "OpenTofu v" + tf.pins["OPENTOFU_VERSION"],
		// A tflint plugin cannot report a version.
		"tflint-ruleset-aws": "This binary is a plugin",
		"grype":              "grype " + tf.pins["GRYPE_VERSION"],
	}
	var lines []string
	for _, p := range allPlatforms {
		for _, tool := range allTools {
			asset := expectedAsset(tf.pins, tool, p)
			inner := "dummy " + asset
			if p == plat {
				inner = versionStub(hostOut[tool])
			}
			content := inner
			switch member := expectedMember(tf.pins, tool, p); {
			case strings.HasSuffix(asset, ".zip"):
				content = zipFile(t, member, inner)
			case member != "":
				content = tarGz(t, member, inner)
			}
			tf.binaries[p+"/"+tool] = sha(inner)
			tf.served[asset] = content
			writeFile(t, filepath.Join(tf.serve, urlKey(expectedURL(tf.pins, tool, p))), content, 0o600)
			lines = append(lines, sha(content)+"  "+asset)
		}
	}
	f.write(t, "install/checksums.txt", "# fixture\n"+strings.Join(lines, "\n")+"\n")
	// The digests tools.sh keeps a tool by are those of the fake binaries, made from the fake assets.
	for _, tool := range allTools {
		tf.registerBinary(t, tool, tf.binaries[plat+"/"+tool])
	}
	f.stub(t, "curl", `out=""; url=""
while [ "$#" -gt 0 ]; do
  case "$1" in -o) out="$2"; shift ;; -*) ;; *) url="$1" ;; esac
  shift
done
key=$(printf '%s' "$url" | tr '/:' '__')
[ -f "$REC/serve/$key" ] || { echo "curl: not served: $url" >&2; exit 22; }
cp "$REC/serve/$key" "$out"`)
	for _, prereq := range []string{"docker", "go"} {
		f.stub(t, prereq, "exit 0")
	}
	return tf
}

// registerBinary is fixture.registerBinary with the third column tools.sh requires: the sha256 that the
// fixture's install/checksums.txt pins for the asset of NAME on this platform.
func (tf *toolsFixture) registerBinary(t *testing.T, name, digest string) {
	t.Helper()
	tf.fixture.registerBinary(t, name, digest)
	data, err := os.ReadFile(filepath.Join(tf.root, "install", "checksums.txt"))
	require.NoError(t, err)
	want := expectedAsset(tf.pins, name, tf.plat)
	for _, line := range strings.Split(string(data), "\n") {
		if fields := strings.Fields(line); len(fields) == 2 && fields[1] == want {
			tf.setAssetColumn(t, tf.plat+"/"+name, fields[0])
			return
		}
	}
	require.Fail(t, "no checksum for "+want)
}

// setAssetColumn replaces the third column of the line of KEY (platform/tool) in install/binaries.sha256.
func (tf *toolsFixture) setAssetColumn(t *testing.T, key, asset string) {
	t.Helper()
	path := filepath.Join(tf.root, "install", "binaries.sha256")
	data, err := os.ReadFile(path) //nolint:gosec // fixture file
	require.NoError(t, err)
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	found := 0
	for i, line := range lines {
		if fields := strings.Fields(line); len(fields) == 3 && fields[1] == key {
			lines[i] = fields[0] + "  " + key + "  " + asset
			found++
		}
	}
	require.Equal(t, 1, found, "lines for %s", key)
	writeFile(t, path, strings.Join(lines, "\n")+"\n", 0o600)
}

func (tf *toolsFixture) urls(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, c := range tf.callsTo(t, "curl") {
		fields := strings.Split(c, "\t")
		out = append(out, fields[len(fields)-1])
	}
	return out
}

func TestToolsInstall(t *testing.T) {
	t.Parallel()
	tf := newToolsFixture(t)

	res := tf.run(t, "tools.sh", nil)
	require.Equal(t, 0, res.code, res.stderr)

	var wantURLs []string
	for _, tool := range allTools {
		wantURLs = append(wantURLs, expectedURL(tf.pins, tool, tf.plat))
		info, err := os.Stat(filepath.Join(tf.root, ".bin", tool))
		require.NoError(t, err, tool)
		assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(), tool)
		out, err := combinedOutputRetrying(t, exec.CommandContext(t.Context(), filepath.Join(tf.root, ".bin", tool), "--version")) //nolint:gosec // fixture binary
		require.NoError(t, err, tool)
		assert.NotEmpty(t, string(out), tool)
	}
	assert.Equal(t, wantURLs, tf.urls(t), "downloads exactly the twelve pinned URLs for this platform")

	t.Run("second run skips the installed tools", func(t *testing.T) {
		before := len(tf.urls(t))
		again := tf.run(t, "tools.sh", nil)
		require.Equal(t, 0, again.code, again.stderr)
		assert.Len(t, tf.urls(t), before, "no download")
		assert.Equal(t, len(allTools), strings.Count(again.stderr, "matches install/binaries.sha256"))
	})

	t.Run("a tool with another digest is replaced", func(t *testing.T) {
		writeFile(t, filepath.Join(tf.root, ".bin", "kind"), versionStub("kind v0.1.0"), 0o700)
		before := len(tf.urls(t))
		again := tf.run(t, "tools.sh", nil)
		require.Equal(t, 0, again.code, again.stderr)
		assert.Len(t, tf.urls(t), before, "the cached, verified download is reused")
		data, err := os.ReadFile(filepath.Join(tf.root, ".bin", "kind"))
		require.NoError(t, err)
		assert.Equal(t, tf.binaries[tf.plat+"/kind"], sha(string(data)))
	})
}

var newLintTools = []string{"tflint", "golangci-lint", "shellcheck"}

var awsTools = []string{"tofu", "tflint-ruleset-aws"}

var scanTools = []string{"grype"}

// pinVar names the versions.env key that pins tool when it is not the upper-cased tool name.
func pinVar(tool string) string {
	switch tool {
	case "tofu":
		return "OPENTOFU_VERSION"
	case "tflint-ruleset-aws":
		return "TFLINT_AWS_RULESET_VERSION"
	}
	return strings.ToUpper(strings.ReplaceAll(tool, "-", "_")) + "_VERSION"
}

func TestToolsInstallsLintTools(t *testing.T) {
	t.Parallel()
	tf := newToolsFixture(t)
	res := tf.run(t, "tools.sh", nil)
	require.Equal(t, 0, res.code, res.stderr)
	require.NoFileExists(t, filepath.Join(tf.stubs, "tofu"), "no host tofu is provided")

	for _, tool := range slices.Concat(newLintTools, awsTools, scanTools) {
		t.Run(tool+" is installed and verified", func(t *testing.T) {
			info, err := os.Stat(filepath.Join(tf.root, ".bin", tool))
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
			assert.Contains(t, tf.urls(t), expectedURL(tf.pins, tool, tf.plat))
		})
		if tool == "tflint-ruleset-aws" {
			continue // reports no version; TestToolsRulesetByDigest covers it
		}
		t.Run(tool+" at another version is replaced", func(t *testing.T) {
			writeFile(t, filepath.Join(tf.root, ".bin", tool), versionStub("0.0.1"), 0o700)
			again := tf.run(t, "tools.sh", nil)
			require.Equal(t, 0, again.code, again.stderr)
			out, err := combinedOutputRetrying(t, exec.CommandContext(t.Context(), filepath.Join(tf.root, ".bin", tool), "--version")) //nolint:gosec // fixture binary
			require.NoError(t, err)
			assert.Contains(t, string(out), tf.pins[pinVar(tool)])
		})
	}
}

// TestToolsRulesetByDigest covers the ruleset, which is a tflint plugin and cannot print its version:
// its digest alone decides, and no file beside it is written or read.
func TestToolsRulesetByDigest(t *testing.T) {
	t.Parallel()
	const ruleset = "tflint-ruleset-aws"
	tf := newToolsFixture(t)
	bin := filepath.Join(tf.root, ".bin", ruleset)
	require.Equal(t, 0, tf.run(t, "tools.sh", nil).code)
	require.NoFileExists(t, filepath.Join(tf.root, ".bin", "."+ruleset+".version"))

	t.Run("the tracked binary is kept", func(t *testing.T) {
		res := tf.run(t, "tools.sh", nil)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, ruleset+" matches install/binaries.sha256")
	})
	t.Run("another binary is replaced", func(t *testing.T) {
		writeFile(t, bin, versionStub("another plugin"), 0o700)
		res := tf.run(t, "tools.sh", nil)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "installed "+ruleset)
		data, err := os.ReadFile(bin) //nolint:gosec // fixture file
		require.NoError(t, err)
		assert.Equal(t, tf.binaries[tf.plat+"/"+ruleset], sha(string(data)))
	})
}

func TestToolsRejectsTamperedLintTool(t *testing.T) {
	t.Parallel()
	for _, tool := range slices.Concat(newLintTools, awsTools, scanTools) {
		t.Run(tool, func(t *testing.T) {
			tf := newToolsFixture(t)
			writeFile(t, filepath.Join(tf.serve, urlKey(expectedURL(tf.pins, tool, tf.plat))), "tampered", 0o600)
			res := tf.run(t, "tools.sh", nil)
			assert.NotEqual(t, 0, res.code)
			assert.Contains(t, res.stderr, "sha256 mismatch")
			assert.NoFileExists(t, filepath.Join(tf.root, ".bin", tool))
		})
	}
}

func TestToolsArchiveErrors(t *testing.T) {
	t.Parallel()
	t.Run("zip without the expected member", func(t *testing.T) {
		tf := newToolsFixture(t)
		content := zipFile(t, "LICENSE.txt", "no binary here")
		asset := expectedAsset(tf.pins, "tofu", tf.plat)
		writeFile(t, filepath.Join(tf.serve, urlKey(expectedURL(tf.pins, "tofu", tf.plat))), content, 0o600)
		tf.write(t, "install/checksums.txt", replaceDigest(t, tf, asset, sha(content)))
		tf.registerBinary(t, "tofu", tf.binaries[tf.plat+"/tofu"])
		res := tf.run(t, "tools.sh", nil)
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "could not extract tofu from")
		assert.NoFileExists(t, filepath.Join(tf.root, ".bin", "tofu"))
	})
	t.Run("unzip missing names the install command", func(t *testing.T) {
		tf := newToolsFixture(t)
		tf.useMutableSystemBin(t)
		require.NoError(t, os.Remove(filepath.Join(tf.sys, "unzip")))
		res := tf.run(t, "tools.sh", nil)
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "unzip not found")
		assert.NoFileExists(t, filepath.Join(tf.root, ".bin", "tflint"))
		assert.NoFileExists(t, filepath.Join(tf.root, ".bin", "tofu"))
	})
	t.Run("symlink at cached asset is not trusted and is replaced", func(t *testing.T) {
		tf := newToolsFixture(t)
		asset := expectedAsset(tf.pins, "kubectl", tf.plat)
		target := filepath.Join(tf.rec, "real-"+asset)
		writeFile(t, target, tf.served[asset], 0o600)
		cacheDest := filepath.Join(tf.root, ".cache", asset)
		require.NoError(t, os.MkdirAll(filepath.Dir(cacheDest), 0o750))
		require.NoError(t, os.Symlink(target, cacheDest))
		res := tf.run(t, "tools.sh", nil)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "downloading "+asset)
		assert.NotContains(t, res.stderr, "cached "+asset)
		info, err := os.Lstat(cacheDest)
		require.NoError(t, err)
		assert.Zero(t, info.Mode()&os.ModeSymlink, "cached symlink must be replaced by a regular file")
	})
	t.Run("directory at cached asset is refused before download", func(t *testing.T) {
		tf := newToolsFixture(t)
		asset := expectedAsset(tf.pins, "kubectl", tf.plat)
		require.NoError(t, os.MkdirAll(filepath.Join(tf.root, ".cache", asset), 0o750))
		res := tf.run(t, "tools.sh", nil)
		assert.NotEqual(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "refusing directory destination")
		assert.Empty(t, tf.callsTo(t, "curl"), "directory destination must fail before curl")
	})
}

func replaceDigest(t *testing.T, tf *toolsFixture, asset, digest string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(tf.root, "install", "checksums.txt"))
	require.NoError(t, err)
	var lines []string
	for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		if strings.HasSuffix(line, "  "+asset) {
			line = digest + "  " + asset
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n") + "\n"
}

func TestToolsVerifyAll(t *testing.T) {
	t.Parallel()
	tf := newToolsFixture(t)
	res := tf.run(t, "tools.sh", []string{"--verify-all"})
	require.Equal(t, 0, res.code, res.stderr)
	assert.Contains(t, res.stderr, "verified 36 assets")
	assert.NoDirExists(t, filepath.Join(tf.root, ".bin"), "verify-all installs nothing")

	var want []string
	for _, plat := range allPlatforms {
		for _, tool := range allTools {
			want = append(want, expectedURL(tf.pins, tool, plat))
		}
	}
	assert.Equal(t, want, tf.urls(t))
	assert.Empty(t, tf.callsTo(t, "docker"), "prerequisites are not needed to verify checksums")
}

func TestToolsRejectsTamperedDownload(t *testing.T) {
	t.Parallel()
	tf := newToolsFixture(t)
	// kind is the third tool: kubectl and helm install, kind fails verification.
	kindURL := expectedURL(tf.pins, "kind", tf.plat)
	writeFile(t, filepath.Join(tf.serve, urlKey(kindURL)), "tampered", 0o600)

	res := tf.run(t, "tools.sh", nil)
	assert.NotEqual(t, 0, res.code)
	assert.Contains(t, res.stderr, "sha256 mismatch")
	assert.Equal(t, 1, strings.Count(strings.Join(tf.urls(t), "\n"), kindURL), "a wrong checksum is not downloaded again")
	assert.NoFileExists(t, filepath.Join(tf.root, ".bin", "kind"))
	assert.NoFileExists(t, filepath.Join(tf.root, ".cache", "kind-"+tf.plat), "a failed verify leaves no cached file")
	assert.Empty(t, tf.callsTo(t, "kagent"))
}

func TestToolsErrors(t *testing.T) {
	t.Parallel()
	t.Run("missing checksum line", func(t *testing.T) {
		tf := newToolsFixture(t)
		tf.write(t, "install/checksums.txt", "# nothing\n")
		res := tf.run(t, "tools.sh", nil)
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "no checksum for kubectl-"+tf.plat)
		assert.Empty(t, tf.urls(t))
	})
	t.Run("missing prerequisite names the install command", func(t *testing.T) {
		tf := newToolsFixture(t)
		require.NoError(t, os.Remove(filepath.Join(tf.stubs, "docker")))
		res := tf.run(t, "tools.sh", nil)
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "docker not found")
		assert.Contains(t, res.stderr, "brew install")
		assert.Empty(t, tf.urls(t), "nothing is downloaded")
	})
	t.Run("a prerequisite outside the system directories is found on PATH", func(t *testing.T) {
		tf := newToolsFixture(t)
		require.NoError(t, os.Remove(filepath.Join(tf.stubs, "docker")))
		elsewhere := filepath.Join(tf.rec, "elsewhere")
		writeFile(t, filepath.Join(elsewhere, "docker"), "#!/bin/sh\nexit 1\n", 0o700)
		res := tf.run(t, "tools.sh", nil, "PATH="+tf.stubs+":"+tf.sys+":"+elsewhere)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Len(t, tf.urls(t), len(allTools))
	})
	t.Run("a prerequisite that is only in .bin is missing", func(t *testing.T) {
		tf := newToolsFixture(t)
		require.NoError(t, os.Remove(filepath.Join(tf.stubs, "docker")))
		bin := filepath.Join(tf.root, ".bin")
		writeFile(t, filepath.Join(bin, "docker"), "#!/bin/sh\n", 0o700)
		res := tf.run(t, "tools.sh", nil, "PATH="+bin+"/:"+tf.stubs+":"+tf.sys)
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "docker not found")
		assert.Empty(t, tf.urls(t), "nothing is downloaded")
	})
	t.Run("download failure", func(t *testing.T) {
		tf := newToolsFixture(t)
		require.NoError(t, os.RemoveAll(tf.serve))
		res := tf.run(t, "tools.sh", nil)
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "download failed")
	})
	t.Run("unknown argument", func(t *testing.T) {
		tf := newToolsFixture(t)
		res := tf.run(t, "tools.sh", []string{"--nope"})
		assert.Equal(t, 2, res.code)
		assert.Contains(t, res.stderr, "usage")
	})
}

// --- the controller-auth configuration ---------------------------------------------------------

func readRepoFile(t *testing.T, rel ...string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(append([]string{repoRoot(t)}, rel...)...))
	require.NoError(t, err)
	return string(data)
}

// TestControllerAuthIsConfigured guards the values and the committed export: kagent's chart default is
// `mode: insecure`, so both must name trusted-proxy and the TokenReview authority.
func TestControllerAuthIsConfigured(t *testing.T) {
	t.Parallel()
	for _, rel := range [][]string{
		{"install", "values", "kagent.yaml"},
		{"install", "kagent-export", "values", "kagent.yaml"},
	} {
		t.Run(filepath.Join(rel...), func(t *testing.T) {
			data := readRepoFile(t, rel...)
			assert.Contains(t, data, "mode: trusted-proxy")
			assert.Contains(t, data, "authority: drydock")
			assert.NotContains(t, data, "mode: insecure")
		})
	}
}

// examplesDisabled reports whether a kagent values document sets examples.enabled to the boolean false. A
// missing key, a non-boolean and true all fail: the pinned kagent 1.1.1 CLI writes `examples: enabled: true`
// into the export unless the values override it, which installs example agents whose tools can apply,
// delete and exec in the cluster.
func examplesDisabled(doc string) error {
	var values struct {
		Examples *struct {
			Enabled any `json:"enabled"`
		} `json:"examples"`
	}
	if err := yaml.Unmarshal([]byte(doc), &values); err != nil {
		return fmt.Errorf("parse values: %w", err)
	}
	if values.Examples == nil {
		return errors.New("examples.enabled is not set")
	}
	if enabled, ok := values.Examples.Enabled.(bool); !ok || enabled {
		return fmt.Errorf("examples.enabled is %#v, want false", values.Examples.Enabled)
	}
	return nil
}

// TestExamplesAreDisabled guards the values and the committed export against kagent's example agents. Deleting
// the override from install/values/kagent.yaml and running `hack/drift.sh --update` would otherwise regenerate
// an export with them on, and nothing else would fail.
func TestExamplesAreDisabled(t *testing.T) {
	t.Parallel()
	t.Run("the committed files disable the examples", func(t *testing.T) {
		for _, rel := range [][]string{
			{"install", "values", "kagent.yaml"},
			{"install", "kagent-export", "values", "kagent.yaml"},
		} {
			t.Run(filepath.Join(rel...), func(t *testing.T) {
				assert.NoError(t, examplesDisabled(readRepoFile(t, rel...)))
			})
		}
	})
	t.Run("the check refuses anything else", func(t *testing.T) {
		tests := []struct {
			name, doc, want string
		}{
			{"false passes", "examples:\n  enabled: false\n", ""},
			{"true", "examples:\n  enabled: true\n", "examples.enabled is true"},
			{"key missing", "controller:\n  resources: {}\n", "examples.enabled is not set"},
			{"examples without enabled", "examples:\n  platformAgent:\n    enabled: false\n", "examples.enabled is <nil>"},
			{"string false", "examples:\n  enabled: \"false\"\n", "examples.enabled is \"false\""},
			{"invalid yaml", "examples: [\n", "parse values"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				err := examplesDisabled(tc.doc)
				if tc.want == "" {
					assert.NoError(t, err)
					return
				}
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.want)
			})
		}
	})
}

// toolsServerSafe reports whether a kagent values document keeps the kagent-tools server from holding
// cluster-admin. kagent 1.1.1's chart depends on kagent-tools 0.3.2, whose ClusterRole (rbac.readOnly false,
// the default) grants every verb on every resource and is bound to the tool server's ServiceAccount. Either
// the server is off (kagent-tools.enabled is the boolean false) or rbac.readOnly is the boolean true with
// rbac.allowSecrets not true, which keeps Secrets out of the read-only role. A missing key means the chart
// default, an enabled admin server, and fails.
func toolsServerSafe(doc string) error {
	var values struct {
		Tools *struct {
			Enabled any `json:"enabled"`
			RBAC    *struct {
				ReadOnly     any `json:"readOnly"`
				AllowSecrets any `json:"allowSecrets"`
			} `json:"rbac"`
		} `json:"kagent-tools"`
	}
	if err := yaml.Unmarshal([]byte(doc), &values); err != nil {
		return fmt.Errorf("parse values: %w", err)
	}
	if values.Tools == nil {
		return errors.New("kagent-tools is not set: the chart default installs the tool server with cluster-admin")
	}
	if enabled, ok := values.Tools.Enabled.(bool); ok && !enabled {
		return nil
	}
	if values.Tools.Enabled != nil {
		if _, ok := values.Tools.Enabled.(bool); !ok {
			return fmt.Errorf("kagent-tools.enabled is %#v, want the boolean false", values.Tools.Enabled)
		}
	}
	rbac := values.Tools.RBAC
	if rbac == nil {
		return errors.New("kagent-tools is enabled and rbac.readOnly is not set: the tool server holds cluster-admin")
	}
	if readOnly, ok := rbac.ReadOnly.(bool); !ok || !readOnly {
		return fmt.Errorf("kagent-tools.rbac.readOnly is %#v, want true", rbac.ReadOnly)
	}
	if rbac.AllowSecrets != nil && rbac.AllowSecrets != false {
		return fmt.Errorf("kagent-tools.rbac.allowSecrets is %#v: the read-only role would read Secrets", rbac.AllowSecrets)
	}
	return nil
}

// TestKagentToolsHoldsNoClusterAdmin guards the values and the committed export against the tool server's
// cluster-admin ClusterRole. Deleting the override from install/values/kagent.yaml and running
// `hack/drift.sh --update` would otherwise regenerate an export that installs it, and nothing else would fail.
func TestKagentToolsHoldsNoClusterAdmin(t *testing.T) {
	t.Parallel()
	t.Run("the committed files keep the tool server off", func(t *testing.T) {
		for _, rel := range [][]string{
			{"install", "values", "kagent.yaml"},
			{"install", "kagent-export", "values", "kagent.yaml"},
			{"install", "kagent-export", "values", "kagent-crds.yaml"},
		} {
			t.Run(filepath.Join(rel...), func(t *testing.T) {
				doc := readRepoFile(t, rel...)
				assert.NoError(t, toolsServerSafe(doc))
				var values struct {
					Tools struct {
						Enabled any `json:"enabled"`
					} `json:"kagent-tools"`
				}
				require.NoError(t, yaml.Unmarshal([]byte(doc), &values))
				assert.Equal(t, false, values.Tools.Enabled, "drydock uses no kagent-tools tool: keep the server off")
			})
		}
	})
	t.Run("the check refuses anything else", func(t *testing.T) {
		tests := []struct {
			name, doc, want string
		}{
			{"disabled passes", "kagent-tools:\n  enabled: false\n", ""},
			{"disabled with resources passes", "kagent-tools:\n  enabled: false\n  tools:\n    resources: {}\n", ""},
			{"read-only passes", "kagent-tools:\n  rbac:\n    readOnly: true\n", ""},
			{"read-only with explicit enable passes", "kagent-tools:\n  enabled: true\n  rbac:\n    readOnly: true\n    allowSecrets: false\n", ""},
			{"key missing", "controller:\n  resources: {}\n", "kagent-tools is not set"},
			{"only resources", "kagent-tools:\n  tools:\n    resources:\n      requests:\n        cpu: 25m\n",
				"rbac.readOnly is not set"},
			{"enabled true", "kagent-tools:\n  enabled: true\n", "rbac.readOnly is not set"},
			{"enabled string false", "kagent-tools:\n  enabled: \"false\"\n", "kagent-tools.enabled is \"false\""},
			{"read-only false", "kagent-tools:\n  rbac:\n    readOnly: false\n", "readOnly is false"},
			{"read-only string true", "kagent-tools:\n  rbac:\n    readOnly: \"true\"\n", "readOnly is \"true\""},
			{"read-only with secrets", "kagent-tools:\n  rbac:\n    readOnly: true\n    allowSecrets: true\n", "read Secrets"},
			{"invalid yaml", "kagent-tools: [\n", "parse values"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				err := toolsServerSafe(tc.doc)
				if tc.want == "" {
					assert.NoError(t, err)
					return
				}
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.want)
			})
		}
	})
}

// workerSized checks that a kagent values document sizes the Substrate worker and the default actor. Substrate
// takes a worker's capacity from its limits, so a worker with no limits reports the whole node and two would
// double-book it; the requests let it schedule on a small node; the actor default is what each actor books.
func workerSized(doc string) error {
	type pair struct {
		CPU    any `json:"cpu"`
		Memory any `json:"memory"`
	}
	var values struct {
		Config struct {
			RuntimeDefaults *pair `json:"runtimeDefaults"`
		} `json:"config"`
		SubstrateWorkerPool struct {
			Template struct {
				Resources struct {
					Requests *pair `json:"requests"`
					Limits   *pair `json:"limits"`
				} `json:"resources"`
			} `json:"template"`
		} `json:"substrateWorkerPool"`
	}
	if err := yaml.Unmarshal([]byte(doc), &values); err != nil {
		return fmt.Errorf("parse values: %w", err)
	}
	res := values.SubstrateWorkerPool.Template.Resources
	for _, c := range []struct {
		name     string
		got      *pair
		cpu, mem string
	}{
		{"substrateWorkerPool.template.resources.requests", res.Requests, "500m", "1Gi"},
		{"substrateWorkerPool.template.resources.limits", res.Limits, "4", "4Gi"},
		{"config.runtimeDefaults", values.Config.RuntimeDefaults, "250m", "384Mi"},
	} {
		if c.got == nil {
			return fmt.Errorf("%s is not set", c.name)
		}
		if c.got.CPU != c.cpu {
			return fmt.Errorf("%s.cpu is %#v, want %q", c.name, c.got.CPU, c.cpu)
		}
		if c.got.Memory != c.mem {
			return fmt.Errorf("%s.memory is %#v, want %q", c.name, c.got.Memory, c.mem)
		}
	}
	return nil
}

// TestWorkerIsSized guards the worker and actor sizing in the values and the committed export. Without the
// limits the worker reports the whole node as capacity (measured on kagent 1.1.0 and Substrate 1.1.0); the
// values give CPU 4000m / 250m = 16 and memory (4096 - 64) Mi / 384 Mi = 10 (integer division), so about 10
// concurrent agents.
func TestWorkerIsSized(t *testing.T) {
	t.Parallel()
	t.Run("the committed files size the worker and the actor", func(t *testing.T) {
		for _, rel := range [][]string{
			{"install", "values", "kagent.yaml"},
			{"install", "kagent-export", "values", "kagent.yaml"},
		} {
			t.Run(filepath.Join(rel...), func(t *testing.T) {
				assert.NoError(t, workerSized(readRepoFile(t, rel...)))
			})
		}
	})
	t.Run("the check refuses anything else", func(t *testing.T) {
		const full = "config:\n  runtimeDefaults:\n    cpu: 250m\n    memory: 384Mi\n" +
			"substrateWorkerPool:\n  template:\n    resources:\n      requests:\n        cpu: 500m\n        memory: 1Gi\n" +
			"      limits:\n        cpu: \"4\"\n        memory: 4Gi\n"
		tests := []struct {
			name, doc, want string
		}{
			{"full sizing passes", full, ""},
			{"no limits", strings.Replace(full, "      limits:\n        cpu: \"4\"\n        memory: 4Gi\n", "", 1),
				"limits is not set"},
			{"no requests", strings.Replace(full, "      requests:\n        cpu: 500m\n        memory: 1Gi\n", "", 1),
				"requests is not set"},
			{"limits cpu changed", strings.Replace(full, "cpu: \"4\"", "cpu: \"2\"", 1), "limits.cpu is \"2\", want \"4\""},
			{"limits memory changed", strings.Replace(full, "memory: 4Gi", "memory: 2Gi", 1), "limits.memory is \"2Gi\", want \"4Gi\""},
			{"requests cpu changed", strings.Replace(full, "cpu: 500m", "cpu: 1", 1), "requests.cpu is 1, want \"500m\""},
			{"requests memory changed", strings.Replace(full, "memory: 1Gi", "memory: 512Mi", 1), "requests.memory is \"512Mi\", want \"1Gi\""},
			{"no actor default", strings.Replace(full, "config:\n  runtimeDefaults:\n    cpu: 250m\n    memory: 384Mi\n", "", 1),
				"config.runtimeDefaults is not set"},
			{"actor cpu changed", strings.Replace(full, "cpu: 250m", "cpu: 1", 1), "runtimeDefaults.cpu is"},
			{"actor memory changed", strings.Replace(full, "memory: 384Mi", "memory: 1Gi", 1), "runtimeDefaults.memory is \"1Gi\""},
			{"integer limit instead of a string", strings.Replace(full, "cpu: \"4\"", "cpu: 4", 1), "limits.cpu is 4"},
			{"empty document", "", "is not set"},
			{"invalid yaml", "config: [\n", "parse values"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				err := workerSized(tc.doc)
				if tc.want == "" {
					assert.NoError(t, err)
					return
				}
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.want)
			})
		}
	})
}

// --- Makefile targets and hack/ci-prep.sh ------------------------------------------------------

// makeFixture is a fixture whose root holds a copy of the Makefile, so make runs there with .bin,
// the stubs and the fixture's own CURDIR.
func makeFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "ci-prep.sh", "cluster-check.sh", "diag.sh", "aws.sh", "make-shell.sh", "host-kubeconfig.sh")
	copyFile(t, filepath.Join(repoRoot(t), "Makefile"), filepath.Join(f.root, "Makefile"), 0o600)
	// A checkout is a git work tree, and recipes that build an image ask git about its sources.
	f.gitInit(t)
	return f
}

func (f *fixture) make(t *testing.T, args ...string) result {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "make", args...) //nolint:gosec // fixed tool, test arguments
	cmd.Dir = f.root
	cmd.Env = f.env()
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	res := result{stdout: out.String(), stderr: errb.String()}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		res.code = ee.ExitCode()
	default:
		t.Fatalf("make %v: %v", args, err)
	}
	return res
}

// binRecorder writes an executable .bin/NAME that records its argv, like fixture.stub does for PATH.
func (f *fixture) binRecorder(t *testing.T, name string) {
	t.Helper()
	writeFile(t, filepath.Join(f.root, ".bin", name), "#!/bin/sh\n. \"$REC/rec.sh\"\nrecord \"$@\"\n", 0o700)
}

var lintPrereqTools = []string{"golangci-lint", "shellcheck", "tflint", "tofu", "helm", "gitleaks"}

func TestMakeLintPrereqs(t *testing.T) {
	t.Parallel()
	t.Run("all pinned tools present", func(t *testing.T) {
		f := makeFixture(t)
		for _, tool := range lintPrereqTools {
			f.binRecorder(t, tool)
		}
		res := f.make(t, "lint-prereqs")
		assert.Equal(t, 0, res.code, res.stderr)
	})
	for _, missing := range lintPrereqTools {
		t.Run(missing+" missing", func(t *testing.T) {
			f := makeFixture(t)
			for _, tool := range lintPrereqTools {
				if tool != missing {
					f.binRecorder(t, tool)
				}
			}
			res := f.make(t, "lint-prereqs")
			assert.NotEqual(t, 0, res.code)
			assert.Contains(t, res.stderr, "missing tool: "+missing+"; install: run make tools")
		})
	}
	t.Run("a host tool does not stand in for .bin", func(t *testing.T) {
		f := makeFixture(t)
		for _, tool := range lintPrereqTools {
			if tool != "shellcheck" {
				f.binRecorder(t, tool)
			}
		}
		f.stub(t, "shellcheck", "exit 0")
		res := f.make(t, "lint-prereqs")
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "missing tool: shellcheck")
	})
}

func TestMakeDryRunTargets(t *testing.T) {
	t.Parallel()
	tests := []struct {
		target string
		want   []string
	}{
		{"fmt", []string{"golangci-lint fmt"}},
		{"cluster-check", []string{"hack/cluster-check.sh"}},
		{"diag", []string{"hack/diag.sh"}},
		{"ci-prep", []string{"hack/ci-prep.sh"}},
		{"metrics-server", []string{"hack/install-metrics-server.sh"}},
		{"cluster", []string{
			"tofu -chdir=infra/kind init -input=false -lockfile=readonly",
			"tofu -chdir=infra/kind apply -input=false -auto-approve",
		}},
		{"lint", []string{
			"golangci-lint run",
			"tofu fmt -check -recursive infra/kind",
			"tofu -chdir=infra/kind init -input=false -backend=false -lockfile=readonly",
			"tofu -chdir=infra/kind validate",
			"tflint --config=",
			"hack/aws.sh lint",
			"hack/lint-chart.sh",
		}},
		{"test", []string{"hack/aws.sh test", "hack/test-slots.py", "go test -race", "-coverprofile=coverage.out", "go test -timeout 40m ./hack"}},
		{"test-unit", []string{"hack/aws.sh test", "hack/test-slots.py", "go test -race", "-coverprofile=coverage.out", "go tool cover"}},
		{"test-hack", []string{"hack/test-slots.py", "go test -timeout 40m ./hack"}},
		{"aws-plan", []string{"hack/aws.sh plan"}},
		{"aws-up", []string{"hack/aws.sh up"}},
		{"aws-down", []string{"hack/aws.sh down"}},
		{"drift", []string{"hack/drift.sh", "hack/crd-schemas.sh", "hack/check-images.sh"}},
	}
	for _, tc := range tests {
		t.Run(tc.target, func(t *testing.T) {
			res := makeFixture(t).make(t, "-n", tc.target)
			require.Equal(t, 0, res.code, res.stderr)
			last := -1
			for _, w := range tc.want {
				idx := strings.Index(res.stdout, w)
				if assert.GreaterOrEqual(t, idx, 0, "%q is missing from the recipe", w) {
					assert.Greater(t, idx, last, "%q runs out of order", w)
					last = idx
				}
			}
			assert.NotContains(t, res.stdout, "helm lint", "chart linting lives in hack/lint-chart.sh")
			assert.NotContains(t, res.stdout, "terraform")
		})
	}
}

func TestMakeDown(t *testing.T) {
	t.Parallel()
	t.Run("without .bin/tofu no cluster exists: skip destroy, still remove the registry", func(t *testing.T) {
		f := makeFixture(t)
		f.stub(t, "tofu", "exit 1")
		f.stub(t, "docker", "exit 0")
		res := f.make(t, "down")
		assert.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stdout, ".bin/tofu is absent")
		assert.Empty(t, f.callsTo(t, "tofu"), "neither host nor .bin tofu runs")
		assert.Contains(t, f.callsTo(t, "docker"), "docker\trm\t-f\tdrydock-registry")
	})
	t.Run("with .bin/tofu it initialises, destroys and removes the registry", func(t *testing.T) {
		f := makeFixture(t)
		f.binRecorder(t, "tofu")
		f.stub(t, "docker", "exit 0")
		res := f.make(t, "down")
		assert.Equal(t, 0, res.code, res.stderr)
		calls := f.callsTo(t, "tofu")
		require.Len(t, calls, 2)
		assert.Contains(t, calls[0], "-chdir=infra/kind\tinit")
		assert.Contains(t, calls[1], "-chdir=infra/kind\tdestroy\t-input=false\t-auto-approve")
		assert.Contains(t, f.callsTo(t, "docker"), "docker\trm\t-f\tdrydock-registry")
	})
	t.Run("a failing destroy fails make down", func(t *testing.T) {
		f := makeFixture(t)
		writeFile(t, filepath.Join(f.root, ".bin", "tofu"), "#!/bin/sh\n[ \"$2\" = destroy ] && exit 1\nexit 0\n", 0o700)
		f.stub(t, "docker", "exit 0")
		res := f.make(t, "down")
		assert.NotEqual(t, 0, res.code)
	})
}

func TestCIPrep(t *testing.T) {
	t.Parallel()
	stubs := func(t *testing.T, uname string) *fixture {
		t.Helper()
		f := makeFixture(t)
		f.stub(t, "uname", "echo "+uname)
		for _, name := range []string{"df", "nproc", "free"} {
			f.stub(t, name, "exit 0")
		}
		f.stub(t, "sudo", "exit 0")
		return f
	}

	t.Run("refuses without CI=true", func(t *testing.T) {
		for _, extra := range [][]string{nil, {"CI=false"}, {"CI=1"}} {
			f := stubs(t, "Linux")
			res := f.run(t, "ci-prep.sh", nil, extra...)
			assert.NotEqual(t, 0, res.code, extra)
			assert.Contains(t, res.stderr, "refusing to run outside CI")
			assert.Empty(t, f.callsTo(t, "sudo"), "nothing is touched")
		}
	})
	t.Run("refuses on a platform other than Linux", func(t *testing.T) {
		f := stubs(t, "Darwin")
		res := f.run(t, "ci-prep.sh", nil, "CI=true")
		assert.NotEqual(t, 0, res.code)
		assert.Contains(t, res.stderr, "Linux runners only")
		assert.Empty(t, f.callsTo(t, "sudo"))
	})
	const rmSDKs = "sudo\trm\t-rf\t/usr/share/dotnet\t/opt/ghc\t/usr/local/lib/android\t/opt/hostedtoolcache/CodeQL"
	const sysctl = "sudo\tsysctl\t-w\tkernel.apparmor_restrict_unprivileged_userns=0"
	// df answers -Pk with a POSIX report whose Available column, in KB, is the given text.
	dfAvailable := func(available string) string {
		return `[ "$1" != -Pk ] || printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/root 152000000 1 %s 30%% /\n' '` + available + `'`
	}
	const fortyGB = 40 * 1024 * 1024
	for _, tc := range []struct {
		name  string
		df    string
		clean bool
	}{
		{"plenty of disk", dfAvailable("110000000"), false},
		{"exactly enough", dfAvailable(strconv.Itoa(fortyGB)), false},
		{"one KB short of enough", dfAvailable(strconv.Itoa(fortyGB - 1)), true},
		{"short disk", dfAvailable("9000000"), true},
		{"df fails", `[ "$1" != -Pk ] || exit 1`, true},
		{"df prints no report", "exit 0", true},
		{"df prints no number", dfAvailable("-"), true},
		{"df prints a number with a unit", dfAvailable("105G"), true},
	} {
		t.Run("cleans the disk only when it is short: "+tc.name, func(t *testing.T) {
			t.Parallel()
			f := stubs(t, "Linux")
			f.stub(t, "df", tc.df)
			res := f.run(t, "ci-prep.sh", nil, "CI=true")
			require.Equal(t, 0, res.code, res.stderr)
			assert.Contains(t, f.callsTo(t, "df"), "df\t-Pk\t/")
			assert.Len(t, f.callsTo(t, "nproc"), 1)
			assert.Len(t, f.callsTo(t, "free"), 1)
			if tc.clean {
				assert.Equal(t, []string{rmSDKs, sysctl}, f.callsTo(t, "sudo"))
				assert.Len(t, f.callsTo(t, "df"), 3, "disk is reported before and after, and read once")
				assert.NotContains(t, res.stderr, "keeping the preinstalled SDKs")
				return
			}
			assert.Equal(t, []string{sysctl}, f.callsTo(t, "sudo"), "nothing is removed and the sysctl still runs")
			assert.Len(t, f.callsTo(t, "df"), 2, "disk is reported once and read once")
			assert.Contains(t, res.stderr, "/ has at least 40 GB free; keeping the preinstalled SDKs")
		})
	}
	t.Run("an unsupported sysctl is tolerated, a failed cleanup is not", func(t *testing.T) {
		f := stubs(t, "Linux")
		f.stub(t, "sudo", `[ "$1" = sysctl ] && exit 1; exit 0`)
		res := f.run(t, "ci-prep.sh", nil, "CI=true")
		assert.Equal(t, 0, res.code, res.stderr)

		f = stubs(t, "Linux")
		f.stub(t, "sudo", `[ "$1" = rm ] && exit 1; exit 0`)
		res = f.run(t, "ci-prep.sh", nil, "CI=true")
		assert.NotEqual(t, 0, res.code)
	})
}

// --- Bedrock: the live check, the repository guards and the Make targets ---------------------

// liveFixture is a fixture for hack/bedrock-live.sh with stub kubectl and curl. kubectl answers the
// model queries from LIVE_PROVIDER (default Bedrock) and LIVE_BASEURL (default none), fails them when
// LIVE_MISSING is set, and `proxy --unix-socket=PATH` runs TestHelperUnixSocket, which listens on PATH.
// curl prints CURL_BODY_<n> (default liveChatReply, then liveStreamReply; \n is a newline) and the status
// CURL_CODE_<n> for its nth call (default 200); CURL_FAIL_<n> makes that call exit with that status. jq is
// the real one, so the script's own filters read the bodies.
func liveFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "bedrock-live.sh")
	f.trusted(t, "kubectl", `case "$*" in
  *"get agentgatewaymodel claude-haiku-5-5 -o jsonpath={.spec.provider}")
    [ -z "$LIVE_MISSING" ] || exit 1
    printf '%s' "${LIVE_PROVIDER-Bedrock}" ;;
  *"get agentgatewaymodel claude-haiku-5-5 -o jsonpath={.spec.baseURL}") printf '%s' "${LIVE_BASEURL-}" ;;
  "proxy "*)
    # kubectl proxy --unix-socket=PATH: the test binary listens on PATH (TestHelperUnixSocket).
    args="$*"; sock="${args#*--unix-socket=}"; sock="${sock%% *}"
    DRYDOCK_TEST_SOCKET="$sock" exec "$PROXY_HELPER" -test.run='^TestHelperUnixSocket$' ;;
esac`)
	exe, err := os.Executable()
	require.NoError(t, err)
	f.pre = append(f.pre, "PROXY_HELPER="+exe)
	f.stub(t, "curl", `n=$(grep -c '^curl' "$REC/calls.log")
eval "fail=\${CURL_FAIL_$n-}"
[ -z "$fail" ] || exit "$fail"
eval "code=\${CURL_CODE_$n:-200}"
eval "body=\${CURL_BODY_$n-}"
if [ -z "$body" ]; then
  case "$n" in 1) body='`+liveChatReply+`' ;; *) body='`+liveStreamReply+`' ;; esac
fi
printf '%b\n%s' "$body" "$code"`)
	f.trusted(t, "jq", `exec "`+realJQ(t)+`" "$@"`)
	return f
}

// The replies the gateway gives to the live check's two requests, in the shape agentgateway 1.8.1 returns
// them. LIVE-REPLY-TEXT stands for the model's words, which the script must never log.
const (
	liveChatReply = `{"model":"m","usage":{"prompt_tokens":10,"completion_tokens":3},"choices":[{"message":` +
		`{"content":"LIVE-REPLY-TEXT","role":"assistant"},"index":0,"finish_reason":"stop"}]}`
	liveStreamStart = `event: message_start\ndata: {"type":"message_start","message":{"content":[],"usage":{"output_tokens":1}}}\n\n` +
		`event: content_block_start\ndata: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}\n\n`
	liveStreamText = `event: content_block_delta\ndata: {"type":"content_block_delta","index":0,` +
		`"delta":{"type":"text_delta","text":"LIVE-REPLY-TEXT"}  }\n\n`
	liveStreamStop = `event: message_delta\ndata: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}\n\n` +
		`event: message_stop\ndata: {"type":"message_stop"   }\n\n`
	liveStreamError = `event: error\ndata: {"type":"error","error":{"type":"api_error","message":"LIVE-REPLY-TEXT"}}\n\n`
	liveStreamReply = liveStreamStart + liveStreamText + liveStreamStop
)

func TestBedrockLive(t *testing.T) {
	t.Parallel()
	f := liveFixture(t)
	res := f.run(t, "bedrock-live.sh", nil, "DRYDOCK_LIVE=bedrock", "MAX_TOKENS=100000")
	require.Equal(t, 0, res.code, res.stderr)

	curls := f.callsTo(t, "curl")
	require.Len(t, curls, 2, "exactly two requests, no retries")
	base := "http://localhost/api/v1/namespaces/drydock-inference/services/http:inference-gateway:8080/proxy"
	chat, messages := strings.Split(curls[0], "\t"), strings.Split(curls[1], "\t")
	assert.Equal(t, "-q", chat[1], "curl ignores ~/.curlrc: -q is its first argument")
	assert.Equal(t, "-q", messages[1])
	assert.Equal(t, base+"/v1/chat/completions", chat[len(chat)-1])
	for _, c := range [][]string{chat, messages} {
		i := slices.Index(c, "--unix-socket")
		require.Positive(t, i, "the requests go through the proxy's Unix socket, not a TCP port")
		assert.Equal(t, "proxy.sock", filepath.Base(c[i+1]))
	}
	assert.Equal(t, base+"/v1/messages", messages[len(messages)-1])
	assert.Contains(t, curls[0], `{"model":"claude-haiku-5-5","max_tokens":16,"messages":`)
	assert.NotContains(t, curls[0], `"stream"`, "the first request does not stream")
	assert.Contains(t, curls[1], `{"model":"claude-haiku-5-5","max_tokens":16,"stream":true,"messages":`)
	assert.Contains(t, curls[1], "anthropic-version: 2023-06-01")
	for _, c := range curls {
		assert.Contains(t, c, "-X\tPOST")
		assert.NotContains(t, c, "100000", "no variable raises the limit")
		assert.NotContains(t, c, "--retry")
	}
	assert.Equal(t, 2, strings.Count(res.stderr, "output tokens: 3"))
	assert.Contains(t, res.stderr, "at most 32 output tokens")
	assert.NotContains(t, res.stdout+res.stderr, "LIVE-REPLY-TEXT", "the reply text is never logged")

	var kubectl []string
	for _, c := range f.callsTo(t, "kubectl") {
		if !strings.HasPrefix(c, "kubectl\tproxy") {
			kubectl = append(kubectl, c)
		}
	}
	assert.Equal(t, []string{
		"kubectl\t-n\tdrydock-inference\tget\tagentgatewaymodel\tclaude-haiku-5-5\t-o\tjsonpath={.spec.provider}",
		"kubectl\t-n\tdrydock-inference\tget\tagentgatewaymodel\tclaude-haiku-5-5\t-o\tjsonpath={.spec.baseURL}",
	}, kubectl, "the model is checked first and nothing else is read or changed")
	var proxy string
	for _, c := range f.callsTo(t, "kubectl") {
		if strings.HasPrefix(c, "kubectl\tproxy") {
			proxy = c
		}
	}
	assert.Regexp(t, `^kubectl\tproxy\t--unix-socket=.*/proxy\.sock$`, proxy, "a Unix socket in the private directory, no TCP listener")
	assert.NotContains(t, proxy, "--port")
}

func TestBedrockLiveRefusals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		env      []string
		wantCode int
		wantErr  string
		wantCurl int
	}{
		{"DRYDOCK_LIVE unset", nil, 2, "DRYDOCK_LIVE=bedrock", 0},
		{"DRYDOCK_LIVE empty", []string{"DRYDOCK_LIVE="}, 2, "DRYDOCK_LIVE=bedrock", 0},
		{"DRYDOCK_LIVE is another value", []string{"DRYDOCK_LIVE=1"}, 2, "DRYDOCK_LIVE=bedrock", 0},
		{"DRYDOCK_LIVE differs in case", []string{"DRYDOCK_LIVE=Bedrock"}, 2, "DRYDOCK_LIVE=bedrock", 0},
		{"the model is not found", []string{"DRYDOCK_LIVE=bedrock", "LIVE_MISSING=1"}, 1, "not found", 0},
		{"the model is not Bedrock", []string{"DRYDOCK_LIVE=bedrock", "LIVE_PROVIDER=Anthropic"}, 1, "not Bedrock", 0},
		{"the model has no provider", []string{"DRYDOCK_LIVE=bedrock", "LIVE_PROVIDER="}, 1, "not Bedrock", 0},
		{"the model has a baseURL", []string{"DRYDOCK_LIVE=bedrock", "LIVE_BASEURL=http://mock-llm:8080"}, 1, "has a baseURL", 0},
		{"the first reply is not 200", []string{"DRYDOCK_LIVE=bedrock", "CURL_CODE_1=403"}, 1, "chat completions: HTTP 403", 1},
		{"the second reply is not 200", []string{"DRYDOCK_LIVE=bedrock", "CURL_CODE_2=500"}, 1, "messages (streaming): HTTP 500", 2},
		{"the first request cannot be sent", []string{"DRYDOCK_LIVE=bedrock", "CURL_FAIL_1=7"}, 1, "chat completions: the request failed before the whole reply arrived (exit 7 from curl)", 1},
		{"the stream's connection breaks", []string{"DRYDOCK_LIVE=bedrock", "CURL_FAIL_2=18"}, 1, "messages (streaming): the request failed before the whole reply arrived (exit 18 from curl)", 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := liveFixture(t)
			res := f.run(t, "bedrock-live.sh", nil, tc.env...)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantErr)
			assert.Len(t, f.callsTo(t, "curl"), tc.wantCurl, "a refused or failed check sends no further request")
			assert.NotContains(t, res.stderr, "live check passed")
			if tc.wantCode == 2 {
				assert.Empty(t, f.calls(t), "refused before any command")
			}
		})
	}
	t.Run("kubectl missing", func(t *testing.T) {
		f := liveFixture(t)
		require.NoError(t, os.Remove(filepath.Join(f.root, ".bin", "kubectl")))
		res := f.run(t, "bedrock-live.sh", nil, "DRYDOCK_LIVE=bedrock")
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "kubectl is missing from .bin")
		assert.Empty(t, f.callsTo(t, "curl"))
	})
}

// TestBedrockLiveChecksTheReply: a 200 is not enough. Bedrock can fail after the status line is sent, so the
// chat reply must hold text and the stream must hold text and end with message_stop. A failed check says why,
// never what the model wrote, and sends nothing further.
func TestBedrockLiveChecksTheReply(t *testing.T) {
	t.Parallel()
	chat := func(content string) string {
		return `{"usage":{"completion_tokens":3},"choices":[{"message":{"content":` + content + `}}]}`
	}
	const (
		noText     = "HTTP 200, but no text in the reply"
		cut        = "HTTP 200, but the stream did not end with message_stop"
		errorEvent = "HTTP 200, but an error event in the stream"
		unreadable = "HTTP 200, but the reply is not readable JSON"
		badEvent   = "HTTP 200, but an event in the stream is not a JSON object"
	)
	tests := []struct {
		name    string
		request int
		body    string
		want    string
	}{
		{"chat with null content", 1, chat(`null`), noText},
		{"chat with empty content", 1, chat(`""`), noText},
		{"chat with only white space", 1, chat(`" \\n"`), noText},
		{"chat with content that is not text", 1, chat(`["LIVE-REPLY-TEXT"]`), noText},
		{"chat with no choice", 1, `{"choices":[]}`, noText},
		{"chat with an error object", 1, `{"error":{"message":"LIVE-REPLY-TEXT"}}`, noText},
		{"chat that is not JSON", 1, `<html>LIVE-REPLY-TEXT</html>`, unreadable},
		{"chat that is blank", 1, ` `, unreadable},
		{"stream cut after text", 2, liveStreamStart + liveStreamText, cut},
		{"stream cut inside an event", 2, liveStreamStart + liveStreamText + `event: message_stop\ndata: {"type":"mess`, cut},
		{"stream that names message_stop only as an event line", 2, liveStreamStart + liveStreamText + `event: message_stop\n`, cut},
		{"stream that goes on after message_stop", 2, liveStreamReply + liveStreamText, cut},
		{"stream with part of an event after message_stop", 2, liveStreamReply + `data: {"type":"mess`, cut},
		{"stream with a broken event before the end", 2, liveStreamStart + liveStreamText + `data: {"type":"content_bl\n\n` + liveStreamStop, badEvent},
		{"stream with an event that is not an object", 2, liveStreamStart + liveStreamText + `data: "LIVE-REPLY-TEXT"\n\n` + liveStreamStop, badEvent},
		{"stream with an error that only its event line names", 2, liveStreamStart + liveStreamText +
			`event: error\ndata: {"message":"LIVE-REPLY-TEXT"}\n\n` + liveStreamStop, errorEvent},
		{"stream with an error that only its data names", 2, liveStreamStart + liveStreamText +
			`data: {"type":"error","error":{"message":"LIVE-REPLY-TEXT"}}\n\n` + liveStreamStop, errorEvent},
		{"stream with an error event", 2, liveStreamStart + liveStreamText + liveStreamError, errorEvent},
		{"stream with an error event and an end", 2, liveStreamStart + liveStreamText + liveStreamError + liveStreamStop, errorEvent},
		{"stream with no text", 2, liveStreamStart + liveStreamStop, noText},
		{"stream with thinking only", 2, liveStreamStart +
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"LIVE-REPLY-TEXT"}}\n\n` + liveStreamStop, noText},
		{"stream answered with one JSON object", 2, liveChatReply, cut},
		{"stream that is blank", 2, ` `, cut},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := liveFixture(t)
			label := map[int]string{1: "chat completions: ", 2: "messages (streaming): "}[tc.request]
			res := f.run(t, "bedrock-live.sh", nil, "DRYDOCK_LIVE=bedrock", fmt.Sprintf("CURL_BODY_%d=%s", tc.request, tc.body))
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, label+tc.want)
			assert.Len(t, f.callsTo(t, "curl"), tc.request, "no retry, and nothing sent after a failed check")
			assert.NotContains(t, res.stdout+res.stderr, "LIVE-REPLY-TEXT", "the reply text is never logged")
			assert.NotContains(t, res.stderr, "live check passed")
		})
	}
	// Claude Haiku 5.5 thinks unless told not to, and max_tokens covers its thinking, which the reply does not
	// show. A reply that stopped at the limit is a whole and billed one, so the check passes and says so.
	for _, tc := range []struct {
		name    string
		request int
		body    string
	}{
		{"chat", 1, `{"usage":{"completion_tokens":16},"choices":[{"message":{"content":null},"finish_reason":"length"}]}`},
		{"stream", 2, liveStreamStart + strings.ReplaceAll(liveStreamStop, "end_turn", "max_tokens")},
	} {
		t.Run(tc.name+" that spent every token before any text", func(t *testing.T) {
			t.Parallel()
			f := liveFixture(t)
			res := f.run(t, "bedrock-live.sh", nil, "DRYDOCK_LIVE=bedrock", fmt.Sprintf("CURL_BODY_%d=%s", tc.request, tc.body))
			require.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, 1, strings.Count(res.stderr, "the model reached max_tokens before it wrote any text"), res.stderr)
			assert.Len(t, f.callsTo(t, "curl"), 2)
			assert.Contains(t, res.stderr, "live check passed")
		})
	}
	t.Run("a stream that reached the limit and broke off", func(t *testing.T) {
		t.Parallel()
		f := liveFixture(t)
		body := liveStreamStart + `data: {"type":"message_delta","delta":{"stop_reason":"max_tokens"}}\n\n`
		res := f.run(t, "bedrock-live.sh", nil, "DRYDOCK_LIVE=bedrock", "CURL_BODY_2="+body)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, cut)
	})
	t.Run("a stream with carriage returns and no space after data", func(t *testing.T) {
		t.Parallel()
		f := liveFixture(t)
		body := strings.ReplaceAll(strings.ReplaceAll(liveStreamReply, `\n`, `\r\n`), "data: ", "data:")
		res := f.run(t, "bedrock-live.sh", nil, "DRYDOCK_LIVE=bedrock", "CURL_BODY_2="+body)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "live check passed")
	})
}

// TestBedrockLiveWithoutUsage: a 200 reply with no usage field is a pass, with the count unknown.
func TestBedrockLiveWithoutUsage(t *testing.T) {
	t.Parallel()
	f := liveFixture(t)
	res := f.run(t, "bedrock-live.sh", nil, "DRYDOCK_LIVE=bedrock",
		`CURL_BODY_1={"choices":[{"message":{"content":"ok"}}]}`,
		"CURL_BODY_2="+liveStreamText+`data: {"type":"message_stop"}\n`)
	require.Equal(t, 0, res.code, res.stderr)
	assert.Len(t, f.callsTo(t, "curl"), 2)
	assert.Equal(t, 2, strings.Count(res.stderr, "output tokens: unknown"))
	assert.Contains(t, res.stderr, "live check passed")
}

// TestBedrockLiveStopsItsProxy proves the proxy it starts does not outlive the script.
func TestBedrockLiveStopsItsProxy(t *testing.T) {
	t.Parallel()
	f := liveFixture(t)
	f.trusted(t, "kubectl", `case "$*" in
  *"jsonpath={.spec.provider}") printf Bedrock ;;
  "proxy "*)
    echo $$ > "$REC/proxy.pid"
    args="$*"; sock="${args#*--unix-socket=}"; sock="${sock%% *}"
    DRYDOCK_TEST_SOCKET="$sock" exec "$PROXY_HELPER" -test.run='^TestHelperUnixSocket$' ;;
esac`)
	res := f.run(t, "bedrock-live.sh", nil, "DRYDOCK_LIVE=bedrock")
	require.Equal(t, 0, res.code, res.stderr)
	data, err := os.ReadFile(filepath.Join(f.rec, "proxy.pid"))
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	assert.Eventually(t, func() bool { return processGone(pid) }, 5*time.Second, 50*time.Millisecond)
}

// TestBedrockLiveReadsNoCredential: the live check uses the Secret the gateway already holds.
func TestBedrockLiveReadsNoCredential(t *testing.T) {
	t.Parallel()
	src := readRepoFile(t, "hack", "bedrock-live.sh")
	for _, banned := range []string{"AWS_", "aws ", "get secret"} {
		assert.NotContains(t, src, banned)
	}
}

// gitleaksFindings runs the pinned gitleaks with the repository's config over one file with the
// given content, in a directory of its own, and returns the rule IDs it reports.
func gitleaksFindings(t *testing.T, name, content string) []string {
	t.Helper()
	repo := repoRoot(t)
	bin := filepath.Join(repo, ".bin", "gitleaks")
	if _, err := os.Stat(bin); err != nil {
		t.Skip("pinned gitleaks is missing; run make tools")
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "scan", name), content, 0o600)
	report := filepath.Join(dir, "report.json")
	cmd := exec.CommandContext(t.Context(), bin, "dir", "--config", filepath.Join(repo, ".gitleaks.toml"), //nolint:gosec // pinned tool, test arguments
		"--no-banner", "--redact", "--report-format", "json", "--report-path", report, filepath.Join(dir, "scan"))
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatalf("gitleaks: %v\n%s", err, out)
	}
	data, readErr := os.ReadFile(report) //nolint:gosec // temp dir
	require.NoError(t, readErr, string(out))
	var findings []struct{ RuleID string }
	require.NoError(t, json.Unmarshal(data, &findings), string(data))
	var ids []string
	for _, f := range findings {
		ids = append(ids, f.RuleID)
	}
	return ids
}

// TestGitleaksAWSRules covers the custom AWS rules of .gitleaks.toml. The accounts are built at run time:
// make lint scans this file too, and a literal account here would be a finding.
func TestGitleaksAWSRules(t *testing.T) {
	t.Parallel()
	account := strings.Repeat("7", 12)
	docAccounts := []string{"111122223333", "123456789012", "000000000000"}
	digest := strings.Repeat("ab", 32)

	flagged := []struct {
		name, file, content, rule string
	}{
		{"an IAM role ARN", "role.txt", "role = \"arn:aws:iam::" + account + ":role/some-role\"\n", "drydock-aws-arn-account"},
		{"an application inference-profile ARN", "profile.yaml",
			"id: arn:aws:bedrock:us-east-1:" + account + ":application-inference-profile/abc123\n", "drydock-aws-arn-account"},
		{"an ARN in another partition", "gov.txt", "arn:aws-us-gov:iam::" + account + ":role/x\n", "drydock-aws-arn-account"},
		{"an account assigned in a tfvars file", "aws.tfvars", "aws_account_id = \"" + account + "\"\n", "drydock-aws-account-id"},
		{"an uppercase ARN prefix", "upper.txt", "ARN:AWS:IAM::" + account + ":ROLE/x\n", "drydock-aws-arn-account"},
		{"an account as sts get-caller-identity prints it", "who.json",
			"{\n    \"UserId\": \"AROAEXAMPLE\",\n    \"Account\": \"" + account + "\"\n}\n", "drydock-aws-caller-identity"},
		{"an Account key in lowercase JSON", "who.json", "{\"account\": \"" + account + "\"}\n", "drydock-aws-caller-identity"},
		{"an Account key in YAML, quoted", "who.yaml", "Account: '" + account + "'\n", "drydock-aws-caller-identity"},
		{"an Account key in YAML, unquoted", "who.yaml", "Account: " + account + "\n", "drydock-aws-caller-identity"},
		{"a dual-stack ECR registry host", "image.yaml", "image: " + account + ".dkr-ecr.us-east-1.on.aws/drydock/mock:dev\n", "drydock-aws-ecr-host"},
		{"an ECR registry host", "image.yaml", "image: " + account + ".dkr.ecr.us-east-1.amazonaws.com/drydock/mock:dev\n", "drydock-aws-ecr-host"},
		{"an ECR FIPS registry host", "image.yaml", "image: " + account + ".dkr.ecr-fips.us-gov-west-1.amazonaws.com/x:1\n", "drydock-aws-ecr-host"},
		{"an account in prose, with the ID label", "notes.md", "AWS Account ID: " + account + "\n", "drydock-aws-account-id"},
		{"an account in prose, lowercase", "notes.md", "the aws account " + account + " owns it\n", "drydock-aws-account-id"},
		{"an account in prose, hyphenated", "notes.md", "aws-account-id " + account + "\n", "drydock-aws-account-id"},
		{"an account assigned in YAML", "values.yaml", "aws_account: '" + account + "'\n", "drydock-aws-account-id"},
		{"an account in state content saved under another name", "saved-state.json",
			"{\"values\": {\"arn\": \"arn:aws:iam::" + account + ":role/drydock-bedrock-invoke\"}}\n", "drydock-aws-arn-account"},
		{"a role ARN in a tfvars list", "list.tfvars",
			"invoke_trusted_principals = [\"arn:aws:iam::" + account + ":role/a-*\"]\n", "drydock-aws-arn-account"},
	}
	for _, tc := range flagged {
		t.Run("flags "+tc.name, func(t *testing.T) {
			assert.Contains(t, gitleaksFindings(t, tc.file, tc.content), tc.rule)
		})
	}

	var clean []struct{ name, file, content string }
	for _, doc := range docAccounts {
		clean = append(clean,
			struct{ name, file, content string }{"documentation account " + doc + " in a role ARN", "role.txt", "arn:aws:iam::" + doc + ":role/x\n"},
			struct{ name, file, content string }{"documentation account " + doc + " in a profile ARN", "p.yaml",
				"arn:aws:bedrock:us-east-1:" + doc + ":inference-profile/us.example\n"},
			struct{ name, file, content string }{"documentation account " + doc + " assigned", "aws.tfvars", "aws_account_id = \"" + doc + "\"\n"})
	}
	clean = append(clean,
		struct{ name, file, content string }{"a documentation account as sts prints it", "who.json", "{\"Account\": \"123456789012\"}\n"},
		struct{ name, file, content string }{"a documentation account in an ECR host", "image.yaml", "image: 111122223333.dkr.ecr.us-east-1.amazonaws.com/x:1\n"},
		struct{ name, file, content string }{"a documentation account under a YAML Account key", "who.yaml", "Account: 123456789012\n"},
		struct{ name, file, content string }{"a documentation account in a dual-stack ECR host", "image.yaml", "image: 000000000000.dkr-ecr.us-east-1.on.aws/x:1\n"},
		struct{ name, file, content string }{"an Account key with a non-ID value", "who.yaml", "Account: example-team\n"},
		struct{ name, file, content string }{"a public ECR host", "image.yaml", "image: public.ecr.aws/example/x:1\n"},
		struct{ name, file, content string }{"an Account key that is not an ID", "who.json", "{\"Account\": \"example\"}\n"},
		struct{ name, file, content string }{"a foundation-model ARN with no account", "m.yaml", "arn:aws:bedrock:us-east-1::foundation-model/example\n"},
		struct{ name, file, content string }{"a sha256 digest", "d.txt", "access_key_sha256: " + digest + "\n"},
		struct{ name, file, content string }{"prose about account IDs without a number", "p.md", "An AWS account ID is twelve digits; AWS Account IDs are not secret.\n"},
		struct{ name, file, content string }{"a documentation account in prose", "p.md", "AWS Account ID: 111122223333\n"},
		struct{ name, file, content string }{"twelve digits with no account key", "n.txt", "build_number = " + account + "\n"},
		struct{ name, file, content string }{"an account_id key without the aws prefix", "a.tfvars", "account_id = \"" + account + "\"\n"})
	for _, tc := range clean {
		t.Run("passes "+tc.name, func(t *testing.T) {
			assert.Empty(t, gitleaksFindings(t, tc.file, tc.content))
		})
	}
}

func TestGitignoreKeepsPrivateValuesOut(t *testing.T) {
	t.Parallel()
	lines := strings.Split(readRepoFile(t, ".gitignore"), "\n")
	for _, want := range []string{"/values.yaml", "*.private.yaml", "/.drydock/", ".env", "*.tfstate"} {
		assert.Contains(t, lines, want)
	}
}

func TestMakeBedrockTargets(t *testing.T) {
	t.Parallel()
	tests := []struct {
		target string
		want   string
	}{
		{"bedrock-credentials", "profiles/secrets/k8s/put-aws-secret.sh drydock-inference bedrock-credentials"},
		{"bedrock-live", "hack/bedrock-live.sh"},
	}
	for _, tc := range tests {
		t.Run(tc.target, func(t *testing.T) {
			res := makeFixture(t).make(t, "-n", tc.target)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, tc.want, strings.TrimSpace(res.stdout))
			assert.NotContains(t, res.stdout, "DRYDOCK_LIVE", "the Makefile never sets the switch for the caller")
		})
	}
	t.Run("the profile target passes the chosen profile as data", func(t *testing.T) {
		res := makeFixture(t).make(t, "-n", "profile", "INFERENCE_PROFILE=bedrock")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, `hack/profile.sh "$INFERENCE_PROFILE"`, strings.TrimSpace(res.stdout))
	})
	t.Run("the profile target passes openrouter as data too", func(t *testing.T) {
		res := makeFixture(t).make(t, "-n", "profile", "INFERENCE_PROFILE=openrouter")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, `hack/profile.sh "$INFERENCE_PROFILE"`, strings.TrimSpace(res.stdout))
	})
	t.Run("the profile target passes a selection of two backends as one argument", func(t *testing.T) {
		res := makeFixture(t).make(t, "-n", "profile", "INFERENCE_PROFILE=anthropic,openrouter")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, `hack/profile.sh "$INFERENCE_PROFILE"`, strings.TrimSpace(res.stdout), "the recipe is the same line: the value is data")
	})
	t.Run("help names bedrock and openrouter, and the combination", func(t *testing.T) {
		res := makeFixture(t).make(t, "help")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stdout, "mock|anthropic|bedrock|openrouter")
		assert.Contains(t, res.stdout, "anthropic,openrouter")
		assert.Contains(t, res.stdout, "bedrock-credentials")
		assert.Contains(t, res.stdout, "bedrock-live")
	})
}

// TestNothingAutomaticReachesAWS: no target CI or a developer runs by habit calls the live check or
// stores AWS credentials, and the workflow neither has an AWS variable nor the live switch.
func TestNothingAutomaticReachesAWS(t *testing.T) {
	t.Parallel()
	for _, target := range []string{"up", "build", "lint", "test", "test-unit", "test-hack", "e2e", "drift", "diag", "down", "image", "tools"} {
		t.Run("make "+target, func(t *testing.T) {
			res := makeFixture(t).make(t, "-n", target)
			require.Equal(t, 0, res.code, res.stderr)
			for _, banned := range []string{"bedrock-live", "put-aws-secret", "DRYDOCK_LIVE", "AWS_", "aws "} {
				assert.NotContains(t, res.stdout, banned)
			}
		})
	}
	workflow := readRepoFile(t, ".github", "workflows", "ci.yml")
	for _, banned := range []string{"AWS_", "DRYDOCK_LIVE", "bedrock-live", "aws-actions", "id-token", "secrets."} {
		assert.NotContains(t, workflow, banned)
	}
}

// TestHelperUnixSocket is not a test: the stub `kubectl proxy --unix-socket` of liveFixture runs the test
// binary with this one selected, so the script finds a real socket where it waits for one. It listens
// for a minute, or until it is killed.
func TestHelperUnixSocket(t *testing.T) {
	path := os.Getenv("DRYDOCK_TEST_SOCKET")
	if path == "" {
		t.Skip("only run as the stub kubectl proxy")
	}
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", path)
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	time.Sleep(time.Minute)
}

// busDir makes a RUN_USER_DIR holding <uid>/bus, a Unix socket this user owns, where the Secret Service
// session bus of the user is looked up. The path is short: a socket path is limited to 104 bytes.
func busDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "dr")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	uid := strconv.Itoa(os.Getuid())
	require.NoError(t, os.MkdirAll(filepath.Join(dir, uid), 0o700))
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", filepath.Join(dir, uid, "bus"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	return dir
}

// keyring installs the keyring tools of both platforms at the absolute paths lib.sh runs them from, holding
// secrets (name to value), and selects the platform. Each records its argv and its environment like any
// other stub. The tools are terminal and take no PATH: they run under env -i.
func (f *fixture) keyring(t *testing.T, platform string, secrets map[string]string) {
	t.Helper()
	store := filepath.Join(f.kr, "store")
	require.NoError(t, os.MkdirAll(store, 0o700))
	for name, value := range secrets {
		writeFile(t, filepath.Join(store, name), value, 0o600)
	}
	head := "#!/bin/sh\nREC='" + f.rec + "'\nKR='" + f.kr + "'\n. \"$REC/rec.sh\"\nrecord \"$@\"\n" + childEnvDump
	// find-generic-password prints the value only with -w (without it a real security prints the attributes, which
	// never makes the keychain ask); -i reads add-generic-password from standard input, where the value is hex.
	writeFile(t, filepath.Join(f.kr, "security"), head+`case "$1" in
  find-generic-password)
    shift; want=""
    while [ $# -gt 0 ]; do [ "$1" != -a ] || name="$2"; [ "$1" != -w ] || want=1; shift; done
    [ -f "$KR/store/$name" ] || exit 44
    if [ -n "$want" ]; then /bin/cat "$KR/store/$name"; printf '\n'; else printf 'keychain: item\n'; fi ;;
  -i)
    IFS= read -r line
    printf '%s\n' "$line" >> "$KR/security.stdin"
    set -f; set -- $line
    while [ $# -gt 0 ]; do [ "$1" != -a ] || name="$2"; [ "$1" != -X ] || hex="$2"; shift; done
    value=""
    while [ -n "$hex" ]; do b="${hex%"${hex#??}"}"; hex="${hex#??}"; value="$value$(printf "\\$(printf '%03o' "0x$b")")"; done
    printf '%s' "$value" > "$KR/store/$name" ;;
  delete-generic-password)
    shift
    while [ $# -gt 0 ]; do [ "$1" != -a ] || name="$2"; shift; done
    /bin/rm -f "$KR/store/$name" ;;
esac
`, 0o700)
	writeFile(t, filepath.Join(f.kr, "secret-tool"), head+`op="$1"; shift
while [ $# -gt 0 ]; do [ "$1" != account ] || name="$2"; shift; done
case "$op" in
  lookup) [ -f "$KR/store/$name" ] || exit 1; /bin/cat "$KR/store/$name" ;;
  store) /bin/cat > "$KR/store/$name" ;;
  clear) /bin/rm -f "$KR/store/$name" ;;
esac
`, 0o700)
	if platform == "macos" {
		writeFile(t, f.loginKeychain(), "keychain", 0o600)
	}
	f.pre = append(f.pre, "GITHUB_ACTIONS=false", "KEYRING_PLATFORM="+platform)
}

// loginKeychain is the macOS login keychain file of the fixture's user: the one every security call names.
func (f *fixture) loginKeychain() string {
	return filepath.Join(f.home, "Library", "Keychains", "login.keychain-db")
}
