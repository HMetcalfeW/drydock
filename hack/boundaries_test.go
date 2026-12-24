package hack_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.test", "-c", "core.hooksPath=/dev/null"}, args...)...) //nolint:gosec // fixed tool, fixture directory
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}

func putSecretFixture(t *testing.T) (*fixture, secretScript) {
	t.Helper()
	sc := secretScriptByName(t, "put-secret.sh")
	return sc.build(t), sc
}

func TestChildrenRunWithUmask077AndNoCoreFiles(t *testing.T) {
	t.Parallel()
	sc := secretScriptByName(t, "put-secret.sh")
	f := sc.build(t)
	f.trusted(t, "kubectl", `{ umask; ulimit -c; } > "$REC/limits"
`+kubectlStubBody)
	res := f.run(t, sc.script, sc.args, sc.env(f)...)
	require.Equal(t, 0, res.code, res.stderr)
	data, err := os.ReadFile(filepath.Join(f.rec, "limits"))
	require.NoError(t, err)
	assert.Equal(t, "0077\n0\n", string(data))
}

func TestStalePrivateDirectoriesAreSweptAtStart(t *testing.T) {
	t.Parallel()
	f, sc := putSecretFixture(t)
	tmp := filepath.Join(f.rec, "tmp")
	parent := filepath.Join(tmp, "dd."+strconv.Itoa(os.Getuid()))
	require.NoError(t, os.MkdirAll(parent, 0o700))
	old := time.Now().Add(-2 * time.Hour)
	mk := func(dir, name string, age time.Time) string {
		p := filepath.Join(dir, name)
		require.NoError(t, os.Mkdir(p, 0o700))
		writeFile(t, filepath.Join(p, "inside"), "x", 0o600)
		require.NoError(t, os.Chtimes(p, age, age))
		return p
	}
	stale := mk(parent, "drydock-home.stale1", old)
	young := mk(parent, "drydock-home.young-1", time.Now())
	other := mk(parent, "other-name.stale1", old)
	outside := filepath.Join(f.rec, "outside")
	require.NoError(t, os.Mkdir(outside, 0o700))
	require.NoError(t, os.Chtimes(outside, old, old))
	require.NoError(t, os.Symlink(outside, filepath.Join(parent, "drydock-home.link1")))
	file := filepath.Join(parent, "drydock-home.afile")
	writeFile(t, file, "x", 0o600)
	require.NoError(t, os.Chtimes(file, old, old))
	elsewhere := mk(tmp, "drydock-home.not-in-parent", old)
	res := f.run(t, sc.script, sc.args, append(sc.env(f), "TMPDIR="+tmp)...)
	require.Equal(t, 0, res.code, res.stderr)
	assert.NoDirExists(t, stale, "an old private directory of this user is removed")
	assert.DirExists(t, young, "a young one is not")
	assert.DirExists(t, other, "another name is not")
	assert.DirExists(t, outside, "what a symlink points at is not")
	assert.FileExists(t, file, "a file is not")
	assert.DirExists(t, elsewhere, "TMPDIR itself is not scanned, only the per-user directory in it")
	inner, err := os.ReadDir(parent)
	require.NoError(t, err)
	for _, e := range inner {
		assert.NotRegexp(t, `^drydock-home\.[A-Za-z0-9]{6}$`, e.Name(), "this run's own directory is gone at exit")
	}
}

// A per-user parent that is a link, or not the user's, is refused: the private directories would go where
// someone else chose.
func TestPrivateParentMustBeTheUsersOwnDirectory(t *testing.T) {
	t.Parallel()
	f, sc := putSecretFixture(t)
	tmp := filepath.Join(f.rec, "tmp")
	require.NoError(t, os.MkdirAll(tmp, 0o700))
	elsewhere := filepath.Join(f.rec, "elsewhere")
	require.NoError(t, os.MkdirAll(elsewhere, 0o700))
	require.NoError(t, os.Symlink(elsewhere, filepath.Join(tmp, "dd."+strconv.Itoa(os.Getuid()))))
	res := f.run(t, sc.script, sc.args, append(sc.env(f), "TMPDIR="+tmp)...)
	assert.Equal(t, 1, res.code, res.stderr)
	assert.Contains(t, res.stderr, "is not a directory of yours")
	assert.Empty(t, f.callsTo(t, "kubectl"))
	entries, readErr := os.ReadDir(elsewhere)
	require.NoError(t, readErr)
	assert.Empty(t, entries, "nothing was made where the link points")
}

func TestHostileTMPDIRIsRefused(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"put-secret.sh", "profile.sh anthropic", "profile.sh openrouter", "task.sh", "bedrock-live.sh", "orchestrator.sh header", "subscription-image.sh"} {
		sc := secretScriptByName(t, name)
		t.Run(name, func(t *testing.T) {
			f := sc.build(t)
			inside := filepath.Join(f.root, "charts", "drydock")
			require.NoError(t, os.MkdirAll(inside, 0o700))
			for _, dir := range []string{inside, f.root} {
				res := f.run(t, sc.script, sc.args, append(sc.env(f), "TMPDIR="+dir)...)
				assert.Equal(t, 1, res.code, res.stderr)
				assert.Contains(t, res.stderr, "TMPDIR")
				assert.Empty(t, f.calls(t))
			}
			entries, err := os.ReadDir(inside)
			require.NoError(t, err)
			assert.Empty(t, entries, "nothing was made in the chart directory")
		})
	}
	t.Run("a private directory whose mode is not 700 is refused", func(t *testing.T) {
		f, sc := putSecretFixture(t)
		f.stub(t, "ls", `printf 'drwxrwxrwx 2 %s 20 64 Jan  1 00:00 x\n' "$(/usr/bin/id -u)"`)
		res := f.run(t, sc.script, sc.args, sc.env(f)...)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "mode 700")
		assert.Empty(t, f.callsTo(t, "kubectl"))
	})
}

func TestSignalsRemoveThePrivateDirectory(t *testing.T) {
	t.Parallel()
	for _, name := range clusterScripts() {
		for _, sig := range []string{"TERM", "INT"} {
			sc := secretScriptByName(t, name)
			t.Run(name+" "+sig, func(t *testing.T) {
				t.Parallel()
				f := sc.build(t)
				f.trusted(t, "kind", `case "$1" in
  get) kill -`+sig+` 0; sleep 5 ;;
esac`)
				tmp := filepath.Join(f.rec, "tmp")
				require.NoError(t, os.MkdirAll(tmp, 0o700))
				cmd := exec.CommandContext(t.Context(), filepath.Join(f.root, "hack", sc.script), sc.args...) //nolint:gosec // fixture script
				cmd.Env = f.env(append(sc.env(f), "TMPDIR="+tmp)...)
				f.writeTestEnv(t, cmd.Env)
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				res := f.finish(t, sc.script, cmd)
				assert.NotEqual(t, 0, res.code, res.stderr)
				assert.Empty(t, leftovers(t, tmp), "the private directory is removed when the script is signalled")
			})
		}
	}
}

func TestCleanEnvTreatsPatternsAsWords(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"*", "AWS_*", "!AWS_*"} {
		t.Run(name+" is refused", func(t *testing.T) {
			f := newFixture(t)
			res := f.bash(t, `clean_env "$2" x`, name)
			assert.NotEqual(t, 0, res.code)
			assert.Contains(t, res.stderr, "unexpected variable name")
		})
	}
	t.Run("files named like the variables do not change the list", func(t *testing.T) {
		f := newAWSFixture(t)
		dir := filepath.Join(f.rec, "cwd")
		writeFile(t, filepath.Join(dir, "AWS_zz"), "x", 0o600)
		writeFile(t, filepath.Join(dir, "AWS_PROFILE"), "x", 0o600)
		res := f.awsIn(t, dir, "plan", loggedIn...)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, "drydock-test", f.envOf(t, 0)["AWS_PROFILE"])
	})
}

func TestInputsAreValidatedBeforeAnyTool(t *testing.T) {
	t.Parallel()
	t.Run("DRYDOCK_REGISTRY_PORT", func(t *testing.T) {
		sc := secretScriptByName(t, "subscription-image.sh")
		for _, port := range []string{"5001/x", "0", "70000", "65536", "abc", "5001 6000", "-1"} {
			f := sc.build(t)
			res := f.run(t, sc.script, sc.args, append(sc.env(f), "DRYDOCK_REGISTRY_PORT="+port)...)
			assert.Equal(t, 2, res.code, "%q: %s", port, res.stderr)
			assert.Empty(t, f.calls(t), "%q: no tool ran", port)
		}
	})
	t.Run("KAGENT_TASK_TIMEOUT", func(t *testing.T) {
		sc := secretScriptByName(t, "task.sh")
		for _, timeout := range []string{"-K/x", "abc", "123456", "1 2", "1e3"} {
			f := sc.build(t)
			res := f.run(t, sc.script, sc.args, append(sc.env(f), "KAGENT_TASK_TIMEOUT="+timeout)...)
			assert.Equal(t, 2, res.code, "%q: %s", timeout, res.stderr)
			assert.Empty(t, f.callsTo(t, "kubectl"), "%q: no kubectl", timeout)
			assert.Empty(t, f.callsTo(t, "curl"), "%q: no curl", timeout)
		}
	})
	// For openrouter an empty DRYDOCK_VALUES is no file, and the profile is wiring only, so it is refused too.
	t.Run("DRYDOCK_VALUES for openrouter", func(t *testing.T) {
		for _, values := range []string{"-", "https://x/y.yaml", "rel/values.yaml", "~/values.yaml", ""} {
			sc := secretScriptByName(t, "profile.sh openrouter")
			f := sc.build(t)
			res := f.run(t, sc.script, sc.args, append(sc.env(f), "DRYDOCK_VALUES="+values)...)
			assert.Equal(t, 2, res.code, "%q: %s", values, res.stderr)
			assert.Contains(t, res.stderr, "docs/openrouter.md", "%q", values)
			assert.Empty(t, f.calls(t), "%q: no tool ran", values)
		}
	})
	t.Run("DRYDOCK_VALUES", func(t *testing.T) {
		for _, values := range []string{"-", "https://x/y.yaml", "rel/values.yaml", "~/values.yaml", ""} {
			f := newFixture(t, "profile.sh")
			f.gitInit(t)
			withSecretScripts(t, f)
			f.trusted(t, "kubectl", kubectlStubBody)
			f.trusted(t, "helm", "exit 0")
			res := f.run(t, "profile.sh", []string{"bedrock"}, "DRYDOCK_VALUES="+values,
				"AWS_ACCESS_KEY_ID=id", "AWS_SECRET_ACCESS_KEY=key", "AWS_SESSION_TOKEN=token")
			assert.NotEqual(t, 0, res.code, "%q: %s", values, res.stderr)
			assert.Empty(t, f.calls(t), "%q: no tool ran", values)
		}
	})
}

// TestMakeKeepsSecretsOutOfOtherRecipes: make hands its environment to every recipe, and a recipe that
// is not a secret path runs tools by name on the .bin-first PATH (a planted .bin/mkdir). The wrapper
// removes the secrets there, and a DRYDOCK_SECRET_RECIPE the caller sets enables nothing: the Makefile
// assigns it per target.
func TestMakeKeepsSecretsOutOfOtherRecipes(t *testing.T) {
	t.Parallel()
	f := makeFixture(t)
	dump := "#!/bin/sh\n/usr/bin/env > \"" + f.rec + "/env-${0##*/}\"\nexit 0\n"
	for _, tool := range []string{"mkdir", "tofu"} {
		writeFile(t, filepath.Join(f.root, ".bin", tool), dump, 0o700)
	}
	secrets := []string{"ANTHROPIC_API_KEY=a-canary", "AWS_ACCESS_KEY_ID=b-canary", "AWS_SECRET_ACCESS_KEY=c-canary",
		"AWS_SESSION_TOKEN=d-canary", "AWS_CREDENTIAL_EXPIRATION=e-canary", "AWS_BEARER_TOKEN_BEDROCK=f-canary", "OPENROUTER_API_KEY=g-canary"}
	res := f.makeWithEnv(t, append(secrets, "DRYDOCK_SECRET_RECIPE=1"), "cluster")
	require.Equal(t, 0, res.code, res.stderr)
	for _, tool := range []string{"mkdir", "tofu"} {
		data, err := os.ReadFile(filepath.Join(f.rec, "env-"+tool)) //nolint:gosec // the test's own recorder directory
		require.NoError(t, err, "%s did not run: %q %q", tool, res.stdout, res.stderr)
		for _, name := range []string{"ANTHROPIC_API_KEY", "OPENROUTER_API_KEY", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_CREDENTIAL_EXPIRATION", "AWS_BEARER_TOKEN_BEDROCK"} {
			assert.NotContains(t, string(data), name+"=", tool+" received "+name)
		}
		assert.NotContains(t, string(data), "-canary")
		assert.NotContains(t, string(data), "DRYDOCK_SECRET_RECIPE=1", "the caller's value enables nothing")
	}
}

// TestMakeWithholdsGatewayBearers: the gateway bearers test/gatewayreview reads reach no recipe, the secret
// paths included; the scripts mint their own.
func TestMakeWithholdsGatewayBearers(t *testing.T) {
	t.Parallel()
	f := makeFixture(t)
	dump := "#!/bin/sh\n/usr/bin/env > \"" + f.rec + "/env-${0##*/}\"\nexit 0\n"
	for _, tool := range []string{"mkdir", "tofu"} {
		writeFile(t, filepath.Join(f.root, ".bin", tool), dump, 0o700)
	}
	writeFile(t, filepath.Join(f.root, "hack", "profile.sh"), dump, 0o700)
	bearers := []string{"DRYDOCK_GATEWAY_TOKEN=g-canary", "DRYDOCK_GATEWAY_OTHER_TOKEN=h-canary"}
	for _, target := range []string{"cluster", "profile", "apply"} {
		res := f.makeWithEnv(t, bearers, target)
		require.Equal(t, 0, res.code, res.stderr)
	}
	for _, ran := range []string{"mkdir", "tofu", "profile.sh"} {
		data, err := os.ReadFile(filepath.Join(f.rec, "env-"+ran)) //nolint:gosec // the test's own recorder directory
		require.NoError(t, err, "%s did not run", ran)
		assert.NotContains(t, string(data), "-canary", "%s received a gateway bearer", ran)
		if ran == "profile.sh" {
			assert.Contains(t, string(data), "DRYDOCK_SECRET_RECIPE=1", "the secret path is the one checked")
		}
	}
}

// TestMakeTestRunsSystemPython: make test runs the Python tests with the system interpreter by its
// absolute path, isolated (-I), so a planted .bin/python3 on the .bin-first PATH never runs.
func TestMakeTestRunsSystemPython(t *testing.T) {
	t.Parallel()
	f := makeFixture(t)
	writeFile(t, filepath.Join(f.root, ".bin", "python3"), "#!/bin/sh\n: > '"+f.rec+"/planted-python'\n", 0o700)
	res := f.makeWithEnv(t, nil, "-n", "test")
	require.Equal(t, 0, res.code, res.stderr)
	assert.Contains(t, res.stdout, "\n/usr/bin/python3 -I -B -m unittest discover -s hack")
	assert.NotRegexp(t, `(?m)^python3 `, res.stdout)
	assert.NoFileExists(t, filepath.Join(f.rec, "planted-python"))
}

// upSteps are the commands of `make up`, in order, as `make -n up` prints them.
var upSteps = []string{"hack/tools.sh", "tofu -chdir=infra/kind", "hack/install-metrics-server.sh", "hack/install-kagent.sh", "hack/install-gateway.sh", "kind load", "hack/profile.sh", "hack/local-gateway.sh"}

// TestMakeUpRunsNoPlantedMake: GNU make's $(MAKE) is the bare name `make` the user typed, which the
// .bin-first PATH resolves to a planted .bin/make. `make up` runs its steps as prerequisites and never
// names make, so a planted one never runs, and .NOTPARALLEL keeps the order under -j.
func TestMakeUpRunsNoPlantedMake(t *testing.T) {
	t.Parallel()
	plant := func(t *testing.T, f *fixture) string {
		t.Helper()
		marker := filepath.Join(f.rec, "planted-make-ran")
		writeFile(t, filepath.Join(f.root, ".bin", "make"), "#!/bin/sh\n: > '"+marker+"'\nexit 0\n", 0o700)
		return marker
	}
	t.Run("make -n up prints the eight steps in order and runs no planted make", func(t *testing.T) {
		f := makeFixture(t)
		marker := plant(t, f)
		// MAKE=make: Apple's /usr/bin/make is a shim that starts the real make by an absolute path, which makes
		// $(MAKE) absolute; GNU make from a package manager keeps the bare name the user typed. A recipe line
		// that names $(MAKE) runs even under -n.
		res := f.makeWithEnv(t, nil, "MAKE=make", "-n", "up")
		require.Equal(t, 0, res.code, res.stderr)
		assert.NoFileExists(t, marker, "the planted .bin/make ran")
		last := -1
		for _, step := range upSteps {
			idx := strings.Index(res.stdout, step)
			if assert.GreaterOrEqual(t, idx, 0, "%q is missing from make -n up: %s", step, res.stdout) {
				assert.Greater(t, idx, last, "%q runs out of order", step)
				last = idx
			}
		}
	})
	t.Run("make -j4 up runs the steps in order", func(t *testing.T) {
		f := makeStubFixture(t)
		marker := plant(t, f)
		for _, name := range []string{"tools.sh", "install-metrics-server.sh", "install-kagent.sh", "install-gateway.sh", "local-gateway.sh"} {
			writeFile(t, filepath.Join(f.root, "hack", name), "#!/bin/sh\n. \"$REC/rec.sh\"\nrecord \"$@\"\n", 0o700)
		}
		for _, name := range []string{"tofu", "kind"} {
			f.binRecorder(t, name)
		}
		f.stub(t, "docker", `[ "$1" != version ] || echo arm64`)
		res := f.makeWithEnv(t, nil, "MAKE=make", "-j4", "up")
		require.Equal(t, 0, res.code, res.stderr)
		assert.NoFileExists(t, marker, "the planted .bin/make ran")
		var order []string
		for _, c := range f.calls(t) {
			name, _, _ := strings.Cut(c, "\t")
			if len(order) == 0 || order[len(order)-1] != name {
				order = append(order, name)
			}
		}
		assert.Equal(t, []string{"tools.sh", "tofu", "install-metrics-server.sh", "install-kagent.sh", "install-gateway.sh", "docker", "kind", "profile.sh", "local-gateway.sh"}, order)
	})
}

func TestMakeImageLoadBuildsHostArchOnly(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, serverArch, wantPlatform string
	}{
		{"aarch64 maps to linux/arm64", "aarch64", "linux/arm64"},
		{"arm64 maps to linux/arm64", "arm64", "linux/arm64"},
		{"x86_64 maps to linux/amd64", "x86_64", "linux/amd64"},
		{"amd64 maps to linux/amd64", "amd64", "linux/amd64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := makeFixture(t)
			f.binRecorder(t, "kind")
			f.stub(t, "docker", `[ "$1" != version ] || echo `+tc.serverArch)
			res := f.make(t, "image-load")
			require.Equal(t, 0, res.code, res.stderr)
			dockerCalls := f.callsTo(t, "docker")
			assert.Equal(t, []string{
				"docker\tversion\t--format\t{{.Server.Arch}}",
				"docker\tbuild\t--platform\t" + tc.wantPlatform + "\t-t\tdrydock/mock-llm:dev\t.",
			}, dockerCalls, "image-load builds only the Docker daemon's host arch")
			assert.Equal(t, []string{"kind\tload\tdocker-image\tdrydock/mock-llm:dev\t--name\tdrydock"}, f.callsTo(t, "kind"))
		})
	}
	t.Run("empty arch fails before building or loading", func(t *testing.T) {
		t.Parallel()
		f := makeFixture(t)
		f.binRecorder(t, "kind")
		f.stub(t, "docker", `exit 0`)
		res := f.make(t, "image-load")
		assert.NotEqual(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "unsupported Docker server arch:")
		assert.Equal(t, []string{"docker\tversion\t--format\t{{.Server.Arch}}"}, f.callsTo(t, "docker"))
		assert.Empty(t, f.callsTo(t, "kind"))
	})
	t.Run("unsupported arch fails before building or loading", func(t *testing.T) {
		t.Parallel()
		f := makeFixture(t)
		f.binRecorder(t, "kind")
		f.stub(t, "docker", `[ "$1" != version ] || echo ppc64le`)
		res := f.make(t, "image-load")
		assert.NotEqual(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stderr, "unsupported Docker server arch: ppc64le")
		assert.Equal(t, []string{"docker\tversion\t--format\t{{.Server.Arch}}"}, f.callsTo(t, "docker"))
		assert.Empty(t, f.callsTo(t, "kind"))
	})
	t.Run("make image still builds both amd64 and arm64", func(t *testing.T) {
		t.Parallel()
		f := makeFixture(t)
		f.stub(t, "docker", `[ "$1" != version ] || echo arm64`)
		res := f.make(t, "image")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, []string{
			"docker\tbuild\t--platform\tlinux/amd64\t-t\tdrydock/mock-llm:dev-amd64\t.",
			"docker\tbuild\t--platform\tlinux/arm64\t-t\tdrydock/mock-llm:dev-arm64\t.",
			"docker\tversion\t--format\t{{.Server.Arch}}",
			"docker\ttag\tdrydock/mock-llm:dev-arm64\tdrydock/mock-llm:dev",
		}, f.callsTo(t, "docker"))
	})
}

// secretTargets are the make targets whose recipe reaches a secret or a credential. Each is one
// path-qualified script: a bare command name would resolve on the .bin-first PATH.
var secretTargets = []string{"cluster-check", "install", "gateway", "metrics-server", "diag", "profile", "apply", "orchestration", "bedrock-credentials", "bedrock-live", "task", "orchestrator", "orchestrator-token",
	"orchestrator-config", "subscription-image", "aws-plan", "aws-plan-destroy", "aws-up", "aws-down"}

// taskGuard is the one builtin line the task recipe runs before its script.
const taskGuard = `test -n "$TASK" || { echo 'usage: make task TASK="what to do"' >&2; exit 2; }`

func TestSecretRecipesRunOnlyPathQualifiedScripts(t *testing.T) {
	t.Parallel()
	for _, target := range secretTargets {
		t.Run(target, func(t *testing.T) {
			res := makeFixture(t).make(t, "-n", target)
			require.Equal(t, 0, res.code, "%s: %s", target, res.stderr)
			lines := 0
			for _, line := range strings.Split(strings.TrimSpace(res.stdout), "\n") {
				if strings.TrimSpace(line) == "" || (target == "task" && line == taskGuard) {
					continue
				}
				lines++
				assert.Regexp(t, `^(hack|profiles)/[A-Za-z0-9_./-]+\.sh( |$)`, line, "%s: every command is a path-qualified script", target)
			}
			assert.Positive(t, lines, target)
		})
	}
	t.Run("only profile, apply and bedrock-credentials keep the secrets of the caller", func(t *testing.T) {
		var marked [][]string
		for _, line := range strings.Split(readRepoFile(t, "Makefile"), "\n") {
			if targets, ok := strings.CutSuffix(line, ": export DRYDOCK_SECRET_RECIPE := 1"); ok {
				marked = append(marked, strings.Fields(targets))
			}
		}
		assert.Equal(t, [][]string{{"profile", "apply", "bedrock-credentials"}}, marked)
	})
	t.Run("only existing-admin targets keep DRYDOCK_KUBECONFIG and DRYDOCK_KAGENT_CONFIG", func(t *testing.T) {
		makefile := readRepoFile(t, "Makefile")
		assert.Contains(t, makefile, "\nexport DRYDOCK_EXISTING_ADMIN_RECIPE :=\n")
		var marked [][]string
		for _, line := range strings.Split(makefile, "\n") {
			if targets, ok := strings.CutSuffix(line, ": export DRYDOCK_EXISTING_ADMIN_RECIPE := 1"); ok {
				marked = append(marked, strings.Fields(targets))
			}
		}
		assert.Equal(t, [][]string{{"cluster-check", "install", "gateway", "profile", "apply", "diag"}}, marked)
	})
	// apply takes its selection from ~/.config/drydock/apply.env: the recipe passes no argument, whatever
	// INFERENCE_PROFILE says, on every platform profile runs on.
	t.Run("apply runs profile.sh with no argument", func(t *testing.T) {
		for _, args := range [][]string{
			{"-n", "apply"},
			{"-n", "apply", "DRYDOCK_PLATFORM=existing"},
			{"-n", "apply", "DRYDOCK_PLATFORM=disposable"},
		} {
			res := makeFixture(t).make(t, args...)
			require.Equal(t, 0, res.code, "%v: %s", args, res.stderr)
			assert.Equal(t, "hack/profile.sh", strings.TrimSpace(res.stdout), "%v", args)
		}
	})
	// A second source for the selection would be left out without a word, so make refuses it before the script
	// starts; make profile takes it as before.
	t.Run("apply refuses INFERENCE_PROFILE", func(t *testing.T) {
		const refusal = "make apply takes its selection from ~/.config/drydock/apply.env: unset INFERENCE_PROFILE"
		for _, tt := range []struct {
			name string
			env  []string
			args []string
		}{
			{name: "on the command line", args: []string{"apply", "INFERENCE_PROFILE=anthropic"}},
			{name: "on the command line, the default value", args: []string{"apply", "INFERENCE_PROFILE=mock"}},
			{name: "on the command line, empty", args: []string{"apply", "INFERENCE_PROFILE="}},
			{name: "in the environment", env: []string{"INFERENCE_PROFILE=anthropic"}, args: []string{"apply"}},
			{name: "in the environment, a dry run", env: []string{"INFERENCE_PROFILE=anthropic"}, args: []string{"-n", "apply"}},
			{name: "in the environment that overrides", env: []string{"INFERENCE_PROFILE=anthropic"}, args: []string{"-e", "apply"}},
			{name: "beside another goal", args: []string{"help", "apply", "INFERENCE_PROFILE=anthropic"}},
		} {
			f := makeFixture(t)
			res := f.makeEnv(t, tt.env, tt.args...)
			assert.NotEqual(t, 0, res.code, tt.name)
			assert.Contains(t, res.stderr, refusal, tt.name)
			assert.Equal(t, 1, strings.Count(strings.TrimRight(res.stderr, "\n"), "\n")+1, "%s: one line: %s", tt.name, res.stderr)
			assert.Empty(t, strings.TrimSpace(res.stdout), "%s: no recipe ran or was printed", tt.name)
		}
		res := makeFixture(t).makeEnv(t, []string{"INFERENCE_PROFILE=anthropic"}, "-n", "profile")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, `hack/profile.sh "$INFERENCE_PROFILE"`, strings.TrimSpace(res.stdout))
	})
	// make apply exports no INFERENCE_PROFILE of its own to the script, which refuses one beside no argument.
	t.Run("apply runs profile.sh with no INFERENCE_PROFILE in its environment", func(t *testing.T) {
		f := makeFixture(t)
		writeFile(t, filepath.Join(f.root, "hack", "profile.sh"), "#!/bin/sh\necho \"args=$# profile=${INFERENCE_PROFILE-unset}\"\n", 0o700)
		res := f.make(t, "-s", "apply")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, "args=0 profile=unset", strings.TrimSpace(res.stdout))
		res = f.make(t, "-s", "profile")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, "args=1 profile=mock", strings.TrimSpace(res.stdout))
	})
	// The second of the two would replace what the first installed.
	t.Run("apply refuses profile and up in one command", func(t *testing.T) {
		const refusal = "make apply does not run with make profile or make up: the second of the two would undo the first; run them one at a time"
		for _, args := range [][]string{
			{"apply", "profile"},
			{"profile", "apply"},
			{"apply", "up"},
			{"up", "apply"},
			{"-n", "apply", "profile"},
			{"help", "apply", "up"},
		} {
			res := makeFixture(t).make(t, args...)
			assert.NotEqual(t, 0, res.code, "%v", args)
			assert.Contains(t, res.stderr, refusal, "%v", args)
			assert.Empty(t, strings.TrimSpace(res.stdout), "%v: no recipe ran or was printed", args)
		}
		res := makeFixture(t).make(t, "-n", "profile")
		assert.Equal(t, 0, res.code, res.stderr)
	})
	t.Run("help describes apply", func(t *testing.T) {
		res := makeFixture(t).make(t, "help")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Regexp(t, `(?m)^  apply +Install the drydock chart with the selection and deployment files saved in ~/\.config/drydock/apply\.env$`, res.stdout)
	})
}

// Every name a secret-path script declares as a secret (! or @) is one make-shell.sh removes.
func TestMakeShellRemovesEverySecretTheScriptsDeclare(t *testing.T) {
	t.Parallel()
	wrapper := readRepoFile(t, "hack", "make-shell.sh")
	files, err := filepath.Glob(filepath.Join(repoRoot(t), "hack", "*.sh"))
	require.NoError(t, err)
	more, err := filepath.Glob(filepath.Join(repoRoot(t), "profiles", "secrets", "k8s", "*.sh"))
	require.NoError(t, err)
	declared := 0
	for _, file := range append(files, more...) {
		data, readErr := os.ReadFile(file) //nolint:gosec // repository files
		require.NoError(t, readErr)
		for _, line := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, "clean_env ") && !strings.Contains(line, ") clean_env ") {
				continue
			}
			quoted := strings.SplitN(line, `"`, 3)
			if len(quoted) < 3 {
				continue
			}
			for _, word := range strings.Fields(quoted[1]) {
				if (word[0] == '!' || word[0] == '@') && !strings.ContainsAny(word, "*$") && len(word) > 1 {
					declared++
					assert.Contains(t, wrapper, word[1:], "%s declares %s: make-shell.sh must unset it", filepath.Base(file), word[1:])
				}
			}
		}
	}
	assert.Positive(t, declared)
	assert.Contains(t, wrapper, "AWS_BEARER_TOKEN_BEDROCK")
	assert.Contains(t, wrapper, "OPENROUTER_API_KEY")
}

// TestCoreWorktreeInTheGitConfigIsIgnored: a core.worktree in .git/config points git at another
// directory (an empty one makes every tracked file look deleted and every file look absent). The scripts
// name the work tree on the command line, which outranks it.
func TestCoreWorktreeInTheGitConfigIsIgnored(t *testing.T) {
	t.Parallel()
	t.Run("an untracked chart file is still refused", func(t *testing.T) {
		sc := secretScriptByName(t, "profile.sh mock")
		f := sc.build(t)
		f.write(t, "charts/drydock/Chart.yaml", "name: drydock\n")
		gitRun(t, f.root, "add", "charts")
		gitRun(t, f.root, "commit", "-q", "-m", "chart")
		f.write(t, "charts/drydock/templates/planted.yaml", "# planted\n")
		empty := filepath.Join(f.rec, "empty-tree")
		require.NoError(t, os.MkdirAll(empty, 0o700))
		gitRun(t, f.root, "config", "core.worktree", empty)
		res := f.run(t, sc.script, sc.args, sc.env(f)...)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "charts/drydock holds files git does not track")
		assert.Empty(t, f.callsTo(t, "helm"))
	})
	t.Run("aws.sh still reads the module from the real tree", func(t *testing.T) {
		f := newAWSFixture(t)
		empty := filepath.Join(f.rec, "empty-tree")
		require.NoError(t, os.MkdirAll(empty, 0o700))
		gitRun(t, f.root, "config", "core.worktree", empty)
		res := f.aws(t, "plan", loggedIn...)
		assert.Equal(t, 0, res.code, res.stderr)
	})
}

// exampleMentions are the lines of a file that name examples/: the one directory of deployment files that
// nothing a user runs may default to (examples/openrouter-deployment.yaml is one deployment, not a default).
// The one line allowed outside hack/lint-chart.sh is the message of hack/profile.sh that tells a person with
// no deployment file to copy the example; it only prints the name and reads nothing.
func exampleMentions(rel, content string) (found, allowed []string) {
	for _, line := range strings.Split(content, "\n") {
		if !strings.Contains(line, "examples/") {
			continue
		}
		if rel == "hack/profile.sh" && strings.TrimSpace(line) == `log "error: the openrouter profile is wiring only and declares no host and no model; name a deployment file in DRYDOCK_VALUES, for example a copy of examples/openrouter-deployment.yaml (docs/openrouter.md)"` {
			allowed = append(allowed, line)
			continue
		}
		found = append(found, line)
	}
	return found, allowed
}

func TestExampleMentionsScanner(t *testing.T) {
	t.Parallel()
	const message = `    log "error: the openrouter profile is wiring only and declares no host and no model; name a deployment file in DRYDOCK_VALUES, for example a copy of examples/openrouter-deployment.yaml (docs/openrouter.md)"`
	tests := []struct {
		name        string
		rel         string
		content     string
		wantFound   int
		wantAllowed int
	}{
		{"no mention", "hack/profile.sh", "echo hi\n", 0, 0},
		{"the message in profile.sh is allowed", "hack/profile.sh", message + "\n", 0, 1},
		{"the message with a suffix is not", "hack/profile.sh", message + `; DRYDOCK_VALUES="$ROOT/examples/openrouter-deployment.yaml"` + "\n", 1, 0},
		{"the same message in another script is not", "hack/task.sh", message + "\n", 1, 0},
		{"a default path in profile.sh is not", "hack/profile.sh", "VALUES=\"$ROOT/examples/openrouter-deployment.yaml\"\n", 1, 0},
		{"a comment is not", "hack/profile.sh", "# falls back to examples/openrouter-deployment.yaml\n", 1, 0},
		{"the Makefile is not", "Makefile", "DRYDOCK_VALUES ?= examples/openrouter-deployment.yaml\n", 1, 0},
		{"the chart is not", "charts/drydock/values.yaml", "# see examples/\n", 1, 0},
		{"the message and a default side by side", "hack/profile.sh", message + "\nf=examples/x.yaml\n", 1, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			found, allowed := exampleMentions(tt.rel, tt.content)
			assert.Len(t, found, tt.wantFound)
			assert.Len(t, allowed, tt.wantAllowed)
		})
	}
}

// TestNothingDefaultsToExamples: the example deployment is one deployment, not a default. Nothing that a
// user runs (the Makefile, a script in hack/ other than hack/lint-chart.sh, and everything under
// charts/drydock) names examples/, so no selection can pick the example up unless the caller passes it as
// DRYDOCK_VALUES. The one exception is the line that prints its name to a person who has no deployment file.
func TestNothingDefaultsToExamples(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	var files []string
	files = append(files, "Makefile")
	for _, pattern := range []string{"hack/*.sh", "hack/*.py"} {
		matches, err := filepath.Glob(filepath.Join(root, pattern))
		require.NoError(t, err)
		for _, m := range matches {
			rel, err := filepath.Rel(root, m)
			require.NoError(t, err)
			if rel != "hack/lint-chart.sh" {
				files = append(files, rel)
			}
		}
	}
	chart := filepath.Join(root, "charts", "drydock")
	require.NoError(t, filepath.WalkDir(chart, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		files = append(files, rel)
		return err
	}))
	require.Contains(t, files, "hack/profile.sh", "the scan reads the scripts")
	require.Contains(t, files, "charts/drydock/Chart.yaml", "the scan reads the chart")

	allowedTotal := 0
	for _, rel := range files {
		data, err := os.ReadFile(filepath.Join(root, rel)) //nolint:gosec // tracked repository files
		require.NoError(t, err)
		found, allowed := exampleMentions(rel, string(data))
		assert.Empty(t, found, "%s names examples/, so something could default to it", rel)
		allowedTotal += len(allowed)
	}
	assert.Equal(t, 1, allowedTotal, "the message of hack/profile.sh that names the example is there once")
}
