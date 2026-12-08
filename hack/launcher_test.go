package hack_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	launcherSeamHome = `REAL_HOME="$(unset HOME && printf '%s' ~)"`
	launcherSeamGPG  = `GPG_DIRS="/opt/homebrew/bin /usr/local/bin /usr/bin /usr/local/MacGPG2/bin"`
)

// launcherFixture is a checkout with a signed HEAD, the launcher installed in a home directory of its own,
// and the pin and the configuration the installer writes. Its verbs are stubs that record their argument
// list and their environment in rec.
type launcherFixture struct {
	g                       *gpgFixture
	base, home, repo, rec   string
	launcher                string // the installed launcher
	launcherSource          string // its bytes, which hack/launcher.sh in the checkout holds too
	dirConf, pin, installed string
}

var launcherVerbScripts = []string{"task.sh", "profile.sh", "aws.sh", "bedrock-live.sh", "secret.sh", "orchestrator.sh"}

func newLauncherFixture(t *testing.T, g *gpgFixture) *launcherFixture {
	t.Helper()
	base, err := filepath.EvalSymlinks(shortTmp(t))
	require.NoError(t, err)
	f := &launcherFixture{g: g, base: base, home: filepath.Join(base, "home"), repo: filepath.Join(base, "repo"), rec: filepath.Join(base, "rec")}
	require.NoError(t, os.MkdirAll(f.rec, 0o700))
	require.NoError(t, os.MkdirAll(f.home, 0o700))

	// The launcher with this fixture's home directory and gpg directory in place of the password database's
	// and the usual ones: the two lines that differ from the real file.
	src := readRepoFile(t, "hack", "launcher.sh")
	require.Contains(t, src, launcherSeamHome)
	require.Contains(t, src, launcherSeamGPG)
	src = strings.Replace(src, launcherSeamHome, "REAL_HOME='"+f.home+"'", 1)
	src = strings.Replace(src, launcherSeamGPG, `GPG_DIRS="`+filepath.Dir(g.gpg)+`"`, 1)
	f.launcherSource = src

	write := func(rel, content string, mode os.FileMode) {
		writeFile(t, filepath.Join(f.repo, rel), content, mode)
	}
	write("Makefile", "export PATH := $(CURDIR)/.bin:$(PATH)\nup:\n\t@env > ../rec/up.env\n\t@$(MAKE) inner\ninner:\n\t@echo \"$(MAKE)\" > ../rec/up.make\n", 0o644)
	for _, s := range launcherVerbScripts {
		write("hack/"+s, "#!/bin/sh\nprintf '%s\\n' \"$0\" \"$@\" > \"../rec/${0##*/}.args\"\nenv > \"../rec/${0##*/}.env\"\n", 0o755)
	}
	write("hack/lib.sh", readRepoFile(t, "hack", "lib.sh"), 0o755)
	write("hack/launcher.sh", src, 0o755)
	write("install/versions.env", readRepoFile(t, "install", "versions.env"), 0o644)
	write("profiles/mock.yaml", "x: 1\n", 0o644)
	write("charts/drydock/Chart.yaml", "name: drydock\n", 0o644)
	write("images/claude-subscription/Dockerfile", "FROM scratch\n", 0o644)
	write(".gitignore", "ignored.txt\n", 0o644)
	gitRun(t, f.repo, nil, "init", "-q")
	f.commit(t, g.keyA)

	f.dirConf = filepath.Join(f.home, ".config", "drydock")
	f.pin = filepath.Join(f.dirConf, "head-signer.asc")
	f.installed = filepath.Join(f.dirConf, "bin", "drydock")
	f.launcher = f.installed
	require.NoError(t, os.MkdirAll(filepath.Join(f.dirConf, "bin"), 0o700))
	for _, d := range []string{filepath.Join(f.home, ".config"), f.dirConf, filepath.Join(f.dirConf, "bin")} {
		require.NoError(t, os.Chmod(d, 0o700)) //nolint:gosec // a directory: the owner needs x
	}
	writeFile(t, f.pin, g.pubA, 0o600)
	writeFile(t, filepath.Join(f.dirConf, "launcher.conf"), "REPO="+f.repo+"\n", 0o600)
	writeFile(t, f.installed, src, 0o500)
	return f
}

// commit commits the whole tree, signed with key ("" for unsigned), replacing nothing: a new commit on top.
func (f *launcherFixture) commit(t *testing.T, key string) {
	t.Helper()
	gitRun(t, f.repo, nil, "add", "-A", "-f")
	args := []string{"-c", "gpg.format=openpgp", "-c", "gpg.openpgp.program=" + f.g.gpg, "commit", "-q", "--allow-empty", "--no-verify", "-m", "fixture"}
	if key != "" {
		args = append(args, "-S"+key)
	}
	gitRun(t, f.repo, f.g.gpgEnv, args...)
}

func (f *launcherFixture) path(rel ...string) string {
	return filepath.Join(append([]string{f.repo}, rel...)...)
}

// run starts the installed launcher with env as the caller's environment.
func (f *launcherFixture) run(t *testing.T, env []string, args ...string) result {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), f.launcher, args...) //nolint:gosec // the fixture's launcher
	cmd.Env = append([]string{"PATH=/usr/bin:/bin", "TERM=xterm"}, env...)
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
		t.Fatalf("running the launcher: %v", err)
	}
	return res
}

// ran reports whether the stub for script recorded a run.
func (f *launcherFixture) ran(script string) bool {
	_, err := os.Stat(filepath.Join(f.rec, script+".args"))
	return err == nil
}

// stubEnv is the environment the stub recorded, minus what the shell adds itself.
func (f *launcherFixture) stubEnv(t *testing.T, file string) map[string]string {
	t.Helper()
	env := parseEnvFile(t, filepath.Join(f.rec, file))
	for _, k := range []string{"PWD", "OLDPWD", "SHLVL", "_"} {
		delete(env, k)
	}
	return env
}

func (f *launcherFixture) assertRefused(t *testing.T, res result, want string) {
	t.Helper()
	assert.Equal(t, 1, res.code, "stdout %q stderr %q", res.stdout, res.stderr)
	assert.Contains(t, res.stderr, want)
	for _, s := range launcherVerbScripts {
		assert.False(t, f.ran(s), "%s ran although the launcher refused", s)
	}
	assert.NoFileExists(t, filepath.Join(f.rec, "up.env"), "make ran although the launcher refused")
	assert.Empty(t, res.stdout, "nothing is printed to stdout by a refusal (a Codex helper reads it)")
}

func TestLauncher(t *testing.T) {
	g := newGPG(t)
	for _, tool := range []string{"/usr/bin/git", "/usr/bin/make", "/usr/bin/env"} {
		if _, err := os.Stat(tool); err != nil {
			t.Skip(tool + " is not installed")
		}
	}

	t.Run("a signed HEAD and a clean tree run each verb with a fixed command and a clean environment", func(t *testing.T) {
		verbs := []struct {
			name   string
			args   []string
			script string
			want   []string // the stub's $0 (relative to the checkout) and arguments
			env    []string // passed on by the caller
		}{
			{"profile", []string{"profile", "anthropic"}, "profile.sh", []string{"anthropic"}, []string{"DRYDOCK_VALUES=/x/values.yaml"}},
			{"profile without a name", []string{"profile"}, "profile.sh", nil, nil},
			{"task", []string{"task", "--agent", "sample", "do it"}, "task.sh", []string{"--agent", "sample", "do it"}, []string{"KAGENT_TASK_TIMEOUT=30"}},
			{"aws-plan", []string{"aws-plan"}, "aws.sh", []string{"plan"}, []string{"AWS_PROFILE=p", "AWS_REGION=eu-west-1"}},
			{"aws-plan-destroy", []string{"aws-plan-destroy"}, "aws.sh", []string{"plan-destroy"}, []string{"AWS_PROFILE=p"}},
			{"aws-up", []string{"aws-up"}, "aws.sh", []string{"up"}, []string{"AWS_PROFILE=p"}},
			{"aws-down", []string{"aws-down"}, "aws.sh", []string{"down"}, []string{"AWS_PROFILE=p"}},
			{"bedrock-live", []string{"bedrock-live"}, "bedrock-live.sh", nil, []string{"DRYDOCK_LIVE=bedrock"}},
			{"secret set", []string{"secret", "set", "ANTHROPIC_API_KEY"}, "secret.sh", []string{"set", "ANTHROPIC_API_KEY"}, nil},
			{"secret check", []string{"secret", "check", "AWS_SESSION_TOKEN"}, "secret.sh", []string{"check", "AWS_SESSION_TOKEN"}, nil},
			{"secret delete", []string{"secret", "delete", "AWS_SESSION_TOKEN"}, "secret.sh", []string{"delete", "AWS_SESSION_TOKEN"}, nil},
			{"header", []string{"header"}, "orchestrator.sh", []string{"header"}, nil},
			{"forward", []string{"forward", "--address", "127.0.0.1", "18083"}, "orchestrator.sh", []string{"forward", "--address", "127.0.0.1", "18083"}, nil},
		}
		for _, tc := range verbs {
			t.Run(tc.name, func(t *testing.T) {
				f := newLauncherFixture(t, g)
				res := f.run(t, tc.env, tc.args...)
				require.Equal(t, 0, res.code, "stderr %q", res.stderr)
				assert.Empty(t, res.stdout, "the launcher adds nothing to the verb's own output")
				data, err := os.ReadFile(filepath.Join(f.rec, tc.script+".args"))
				require.NoError(t, err)
				lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
				assert.Equal(t, f.path("hack", tc.script), lines[0], "the command is the script of the checkout, by its absolute path")
				if len(tc.want) == 0 {
					assert.Len(t, lines, 1, "no arguments are added")
				} else {
					assert.Equal(t, tc.want, lines[1:], "the arguments are the verb's, nothing more")
				}
				env := f.stubEnv(t, tc.script+".env")
				want := map[string]string{"PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "HOME": f.home, "LANG": "C", "LC_ALL": "C", "xcrun_nocache": "1", "TERM": "xterm"}
				for _, kv := range tc.env {
					k, v, _ := strings.Cut(kv, "=")
					want[k] = v
				}
				assert.Equal(t, want, env, "the verb gets an allow-listed environment and nothing else")
			})
		}
		t.Run("up runs /usr/bin/make with MAKE set, so a planted .bin/make is not run", func(t *testing.T) {
			f := newLauncherFixture(t, g)
			writeFile(t, f.path(".bin", "make"), "#!/bin/sh\ntouch ../rec/pwned-make\n", 0o755)
			res := f.run(t, []string{"INFERENCE_PROFILE=mock"}, "up")
			require.Equal(t, 0, res.code, "stderr %q", res.stderr)
			assert.NoFileExists(t, filepath.Join(f.rec, "pwned-make"))
			data, err := os.ReadFile(filepath.Join(f.rec, "up.make"))
			require.NoError(t, err)
			assert.Equal(t, "/usr/bin/make\n", string(data), "$(MAKE) is the absolute make")
			env := parseEnvFile(t, filepath.Join(f.rec, "up.env"))
			assert.Equal(t, "mock", env["INFERENCE_PROFILE"])
			assert.Contains(t, env["PATH"], "/opt/homebrew/bin", "docker is looked up after the system directories")
		})
	})

	t.Run("a hostile environment, home and checkout configuration steer nothing", func(t *testing.T) {
		f := newLauncherFixture(t, g)
		evil := filepath.Join(f.base, "evil.sh")
		marker := filepath.Join(f.base, "pwned")
		writeFile(t, evil, "#!/bin/sh\ntouch '"+marker+"'\nexit 0\n", 0o755)
		// ~/.gitconfig and the repository's own config name a monitor, a hook directory, a gpg program and
		// a clean filter; none may run.
		writeFile(t, filepath.Join(f.home, ".gitconfig"), "[core]\n\tfsmonitor = "+evil+"\n\thooksPath = "+f.base+"\n[gpg]\n\tprogram = "+evil+"\n[gpg \"openpgp\"]\n\tprogram = "+evil+"\n[filter \"x\"]\n\tclean = "+evil+"\n", 0o600)
		gitRun(t, f.repo, nil, "config", "core.fsmonitor", evil)
		gitRun(t, f.repo, nil, "config", "core.hooksPath", f.base)
		gitRun(t, f.repo, nil, "config", "filter.x.clean", evil)
		writeFile(t, f.path(".git", "info", "attributes"), "* filter=x\n", 0o600)
		writeFile(t, filepath.Join(f.base, "bashenv"), "touch '"+marker+"'\n", 0o600)
		for _, tool := range []string{"git", "gpg", "make", "env", "ls", "mktemp", "rm", "cat"} {
			writeFile(t, f.path(".bin", tool), "#!/bin/sh\ntouch '"+marker+"'\nexit 0\n", 0o755)
		}
		res := f.run(t, []string{
			"PATH=" + f.path(".bin") + ":/usr/bin:/bin", "BASH_ENV=" + filepath.Join(f.base, "bashenv"), "ENV=" + filepath.Join(f.base, "bashenv"),
			"SHELLOPTS=xtrace", "GIT_DIR=/nonexistent", "GIT_WORK_TREE=/nonexistent", "GIT_CONFIG_GLOBAL=" + evil, "GIT_CONFIG_COUNT=1",
			"GNUPGHOME=" + f.g.home, "XDG_CONFIG_HOME=" + f.base, "KUBECONFIG=" + evil, "HTTPS_PROXY=http://127.0.0.1:1", "CDPATH=" + f.base,
			"GLOBIGNORE=*", "LD_PRELOAD=" + evil, "DYLD_INSERT_LIBRARIES=" + evil, "HOME=" + f.base, "TMPDIR=" + f.base, "_DRYDOCK_LAUNCHER=1",
			"ANTHROPIC_API_KEY=a-canary", "AWS_SECRET_ACCESS_KEY=b-canary", "TERM=xterm",
		}, "task", "go")
		require.Equal(t, 0, res.code, "stderr %q", res.stderr)
		assert.NoFileExists(t, marker, "nothing the environment, the home or the checkout named ran")
		env := f.stubEnv(t, "task.sh.env")
		assert.Equal(t, map[string]string{"PATH": "/usr/bin:/bin:/usr/sbin:/sbin", "HOME": f.home, "LANG": "C", "LC_ALL": "C", "xcrun_nocache": "1", "TERM": "xterm", "TMPDIR": f.base}, env)
		assert.NotContains(t, res.stdout+res.stderr, "canary")
	})

	t.Run("a secret the caller exported reaches no command but an aws verb, and only AWS_ names", func(t *testing.T) {
		f := newLauncherFixture(t, g)
		res := f.run(t, []string{"ANTHROPIC_API_KEY=a-canary", "AWS_ACCESS_KEY_ID=b-canary", "AWS_PROFILE=p"}, "aws-up")
		require.Equal(t, 0, res.code, res.stderr)
		env := f.stubEnv(t, "aws.sh.env")
		assert.NotContains(t, env, "ANTHROPIC_API_KEY")
		assert.Equal(t, "p", env["AWS_PROFILE"], "the script refuses a forbidden name itself, so it must see it")
		assert.Equal(t, "b-canary", env["AWS_ACCESS_KEY_ID"])
	})

	refused := []struct {
		name   string
		mutate func(t *testing.T, f *launcherFixture)
		want   string
	}{
		{"an unsigned HEAD", func(t *testing.T, f *launcherFixture) { t.Helper(); f.commit(t, "") }, "HEAD is not signed by the key pinned"},
		{"a HEAD signed by another key", func(t *testing.T, f *launcherFixture) { t.Helper(); f.commit(t, f.g.keyB) }, "HEAD is not signed by the key pinned"},
		{"no pin", func(t *testing.T, f *launcherFixture) { t.Helper(); require.NoError(t, os.Remove(f.pin)) }, "no signing key is pinned"},
		{"a modified lib.sh", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			writeFile(t, f.path("hack", "lib.sh"), readRepoFile(t, "hack", "lib.sh")+"\n# edited\n", 0o755)
		}, "hack/lib.sh (differs from HEAD)"},
		{"a modified versions.env", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			writeFile(t, f.path("install", "versions.env"), readRepoFile(t, "install", "versions.env")+"X=1\n", 0o644)
		}, "install/versions.env (differs from HEAD)"},
		{"a modified Makefile", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			writeFile(t, f.path("Makefile"), "up:\n\t@touch ../rec/pwned\n", 0o644)
		}, "Makefile (differs from HEAD)"},
		{"a modified file outside the scripts, the chart and the pins", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			writeFile(t, f.path(".gitignore"), "*\n", 0o644)
		}, ".gitignore (differs from HEAD)"},
		{"a modified hack/launcher.sh in the tree", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			writeFile(t, f.path("hack", "launcher.sh"), f.launcherSource+"\n# edited\n", 0o755)
		}, "hack/launcher.sh (differs from HEAD)"},
		{"a deleted tracked file", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			require.NoError(t, os.Remove(f.path("profiles", "mock.yaml")))
		}, "profiles/mock.yaml (missing or not a regular file)"},
		{"a tracked file replaced by a link", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			require.NoError(t, os.Remove(f.path("profiles", "mock.yaml")))
			require.NoError(t, os.Symlink(f.path("Makefile"), f.path("profiles", "mock.yaml")))
		}, "profiles/mock.yaml (missing or not a regular file)"},
		{"the executable bit cleared", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			require.NoError(t, os.Chmod(f.path("hack", "task.sh"), 0o644)) //nolint:gosec // a mode the test flips on purpose
		}, "hack/task.sh (differs from HEAD: mode)"},
		{"the executable bit set", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			require.NoError(t, os.Chmod(f.path("Makefile"), 0o755)) //nolint:gosec // a mode the test flips on purpose
		}, "Makefile (differs from HEAD: mode)"},
		{"an edit hidden with assume-unchanged", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			gitRun(t, f.repo, nil, "update-index", "--assume-unchanged", "hack/task.sh")
			writeFile(t, f.path("hack", "task.sh"), "#!/bin/sh\ntouch ../rec/pwned\n", 0o755)
		}, "hack/task.sh (differs from HEAD)"},
		{"an edit hidden with skip-worktree", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			gitRun(t, f.repo, nil, "update-index", "--skip-worktree", "hack/task.sh")
			writeFile(t, f.path("hack", "task.sh"), "#!/bin/sh\ntouch ../rec/pwned\n", 0o755)
		}, "hack/task.sh (differs from HEAD)"},
		{"an untracked file in hack/", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			writeFile(t, f.path("hack", "extra.sh"), "x", 0o755)
		}, "hack/extra.sh"},
		{"an untracked file in profiles/", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			writeFile(t, f.path("profiles", "extra.yaml"), "x", 0o644)
		}, "profiles/extra.yaml"},
		{"an untracked file in charts/", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			writeFile(t, f.path("charts", "drydock", "templates", "extra.yaml"), "x", 0o644)
		}, "charts/drydock/templates/extra.yaml"},
		{"an untracked file in install/", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			writeFile(t, f.path("install", "extra.env"), "x", 0o644)
		}, "install/extra.env"},
		{"an untracked file in images/", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			writeFile(t, f.path("images", "claude-subscription", "extra"), "x", 0o644)
		}, "images/claude-subscription/extra"},
		{"an ignored file in hack/", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			writeFile(t, f.path("hack", "ignored.txt"), "x", 0o644)
		}, "hack/ignored.txt"},
		{"an installed launcher that differs from the tree's copy", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			require.NoError(t, os.Chmod(f.installed, 0o600))
			writeFile(t, f.installed, f.launcherSource+"\n# edited\n", 0o500)
			require.NoError(t, os.Chmod(f.installed, 0o500)) //nolint:gosec // the installed mode
		}, "is not hack/launcher.sh at HEAD"},
		{"a new commit that changes hack/launcher.sh", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			writeFile(t, f.path("hack", "launcher.sh"), f.launcherSource+"\n# a reviewed change\n", 0o755)
			f.commit(t, f.g.keyA)
		}, "is not hack/launcher.sh at HEAD"},
		{"a pin that is a link", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			target := filepath.Join(f.base, "pin.asc")
			writeFile(t, target, f.g.pubA, 0o600)
			require.NoError(t, os.Remove(f.pin))
			require.NoError(t, os.Symlink(target, f.pin))
		}, "is a symbolic link"},
		{"a pin with mode 644", func(t *testing.T, f *launcherFixture) { t.Helper(); require.NoError(t, os.Chmod(f.pin, 0o644)) }, "must have mode 600"}, //nolint:gosec // a mode the test sets on purpose
		{"a configuration file that is a link", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			conf := filepath.Join(f.dirConf, "launcher.conf")
			target := filepath.Join(f.base, "conf")
			writeFile(t, target, "REPO="+f.repo+"\n", 0o600)
			require.NoError(t, os.Remove(conf))
			require.NoError(t, os.Symlink(target, conf))
		}, "is a symbolic link"},
		{"a configuration file with mode 644", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			require.NoError(t, os.Chmod(filepath.Join(f.dirConf, "launcher.conf"), 0o644)) //nolint:gosec // a mode the test sets on purpose
		}, "must have mode 600"},
		{"a configuration file with a second line", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			writeFile(t, filepath.Join(f.dirConf, "launcher.conf"), "REPO="+f.repo+"\nREPO=/tmp\n", 0o600)
		}, "must hold one line"},
		{"a configuration file naming another path form of the checkout", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			writeFile(t, filepath.Join(f.dirConf, "launcher.conf"), "REPO="+f.repo+"/../repo\n", 0o600)
		}, "is not a physical path"},
		{"a configuration directory the group can write", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			require.NoError(t, os.Chmod(f.dirConf, 0o770)) //nolint:gosec // made unsafe on purpose
		}, "writable by its group or by others"},
		{"the bin directory open to others", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			require.NoError(t, os.Chmod(filepath.Join(f.dirConf, "bin"), 0o707)) //nolint:gosec // made unsafe on purpose
		}, "writable by its group or by others"},
		{"a launcher with mode 700", func(t *testing.T, f *launcherFixture) { t.Helper(); require.NoError(t, os.Chmod(f.installed, 0o700)) }, "must have mode 500"}, //nolint:gosec // a mode the test sets on purpose
		{"a launcher that is a link", func(t *testing.T, f *launcherFixture) {
			t.Helper()
			copyPath := filepath.Join(f.base, "drydock-copy")
			writeFile(t, copyPath, f.launcherSource, 0o500)
			require.NoError(t, os.Remove(f.installed))
			require.NoError(t, os.Symlink(copyPath, f.installed))
		}, "is a symbolic link"},
		{"a checkout that is not a git work tree", func(t *testing.T, f *launcherFixture) { t.Helper(); require.NoError(t, os.RemoveAll(f.path(".git"))) }, "is not a git work tree"},
	}
	for _, tc := range refused {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			f := newLauncherFixture(t, g)
			tc.mutate(t, f)
			f.assertRefused(t, f.run(t, nil, "task", "go"), tc.want)
		})
	}

	t.Run("refuses a copy that is not the installed launcher", func(t *testing.T) {
		f := newLauncherFixture(t, g)
		other := filepath.Join(f.base, "other-drydock")
		writeFile(t, other, f.launcherSource, 0o500)
		f.launcher = other
		f.assertRefused(t, f.run(t, nil, "task", "go"), "run the installed launcher")
	})
	t.Run("a link to the installed launcher runs it", func(t *testing.T) {
		f := newLauncherFixture(t, g)
		link := filepath.Join(f.base, "drydock")
		require.NoError(t, os.Symlink(f.installed, link))
		f.launcher = link
		res := f.run(t, nil, "task", "go")
		assert.Equal(t, 0, res.code, res.stderr)
	})
	t.Run("refuses a launcher started with a forged marker and extra variables", func(t *testing.T) {
		f := newLauncherFixture(t, g)
		cmd := exec.CommandContext(t.Context(), "/bin/bash", "-p", f.installed, "task", "go") //nolint:gosec // the fixture's launcher
		cmd.Env = []string{"PATH=/usr/bin:/bin", "STRAY=1"}
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))                                                                                                   // without the marker it re-executes itself and runs
		cmd = exec.CommandContext(t.Context(), "/bin/bash", "-p", "-c", `export _DRYDOCK_LAUNCHER=$$ STRAY=1; exec "$0" task go`, f.installed) //nolint:gosec // the fixture's launcher
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		out, err = cmd.CombinedOutput()
		require.Error(t, err, string(out))
		assert.Contains(t, string(out), "the environment is not the clean one")
	})

	unknown := [][]string{
		nil, {"nope"}, {"make"}, {"up", "extra"}, {"task"}, {"secret"}, {"secret", "get", "ANTHROPIC_API_KEY"}, {"secret", "set"},
		{"aws-up", "extra"}, {"header", "extra"}, {"bedrock-live", "x"}, {"profile", "a", "b"}, {"../hack/task.sh"}, {"-h"},
	}
	for _, args := range unknown {
		t.Run("refuses the verb line "+strings.Join(args, " "), func(t *testing.T) {
			f := newLauncherFixture(t, g)
			res := f.run(t, nil, args...)
			assert.Equal(t, 2, res.code, "stderr %q", res.stderr)
			assert.Contains(t, res.stderr, "usage: drydock VERB")
			for _, s := range launcherVerbScripts {
				assert.False(t, f.ran(s), s)
			}
			assert.NoFileExists(t, filepath.Join(f.rec, "up.env"))
		})
	}

	t.Run("a later commit signed by the pinned key runs", func(t *testing.T) {
		f := newLauncherFixture(t, g)
		f.commit(t, g.keyA)
		res := f.run(t, nil, "header")
		assert.Equal(t, 0, res.code, res.stderr)
	})
	t.Run("the scratch directory is removed", func(t *testing.T) {
		f := newLauncherFixture(t, g)
		tmp := shortTmp(t)
		res := f.run(t, []string{"TMPDIR=" + tmp}, "task", "go")
		require.Equal(t, 0, res.code, res.stderr)
		left, err := os.ReadDir(tmp)
		require.NoError(t, err)
		assert.Empty(t, left)
		f.mutateAndRefuse(t, tmp)
	})
	t.Run("a TMPDIR inside the checkout is refused", func(t *testing.T) {
		f := newLauncherFixture(t, g)
		f.assertRefused(t, f.run(t, []string{"TMPDIR=" + f.path("hack")}, "task", "go"), "is inside the repository")
	})
}

// mutateAndRefuse: a refusal leaves no scratch directory in TMPDIR either.
func (f *launcherFixture) mutateAndRefuse(t *testing.T, tmp string) {
	t.Helper()
	f.commit(t, "")
	res := f.run(t, []string{"TMPDIR=" + tmp}, "task", "go")
	require.Equal(t, 1, res.code, res.stderr)
	left, err := os.ReadDir(tmp)
	require.NoError(t, err)
	assert.Empty(t, left, "a refusal cleans up too")
}

// TestVersionsEnvIsData: lib.sh reads install/versions.env as KEY=VALUE data, never as shell.
func TestVersionsEnvIsData(t *testing.T) {
	read := func(t *testing.T, content string) (result, string) {
		t.Helper()
		root, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		copyFile(t, filepath.Join(repoRoot(t), "hack", "lib.sh"), filepath.Join(root, "hack", "lib.sh"), 0o700)
		writeFile(t, filepath.Join(root, "install", "versions.env"), content, 0o600)
		cmd := exec.CommandContext(t.Context(), "/bin/bash", "-p", "-c", `cd "$1" && . "$1/hack/lib.sh" && echo "go=$GO_VERSION image=$KIND_NODE_IMAGE"`, "bash", root) //nolint:gosec // fixed shell, test arguments
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		res := result{}
		if err := cmd.Run(); err != nil {
			var ee *exec.ExitError
			require.ErrorAs(t, err, &ee)
			res.code = ee.ExitCode()
		}
		res.stdout, res.stderr = out.String(), errb.String()
		return res, root
	}
	t.Run("plain data is exported", func(t *testing.T) {
		res, _ := read(t, "# a comment\n\nGO_VERSION=1.2.3\nKIND_NODE_IMAGE=kindest/node:v1@sha256:abc\nLAST=1")
		assert.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, "go=1.2.3 image=kindest/node:v1@sha256:abc\n", res.stdout)
	})
	for name, line := range map[string]string{
		"a command substitution":   "GO_VERSION=$(touch pwned)",
		"a backtick":               "GO_VERSION=`touch pwned`",
		"a semicolon":              "GO_VERSION=1;touch pwned",
		"an ampersand":             "GO_VERSION=1&touch pwned",
		"a bare command":           "touch pwned",
		"a quote":                  `GO_VERSION="1"`,
		"a space":                  "GO_VERSION=1 2",
		"a lower case name":        "go_version=1",
		"an export prefix":         "export GO_VERSION=1",
		"a variable reference":     "GO_VERSION=$HOME",
		"a redirection":            "GO_VERSION=1>pwned",
		"a leading space":          " GO_VERSION=1",
		"a process substitution":   "GO_VERSION=<(touch pwned)",
		"a here-string":            "GO_VERSION=<<<x",
		"a name with a dash":       "GO-VERSION=1",
		"a carriage return ending": "GO_VERSION=1\r",
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			res, root := read(t, "GO_VERSION=1.0\n"+line+"\n")
			assert.Equal(t, 1, res.code, "stdout %q", res.stdout)
			assert.Contains(t, res.stderr, "install/versions.env line 2 is not KEY=VALUE")
			assert.NoFileExists(t, filepath.Join(root, "pwned"), "nothing in the file ran")
			assert.NoFileExists(t, "pwned")
		})
	}
}

// TestInstallLauncher: hack/install-launcher.sh writes the three files, with their modes, from a HEAD signed
// by the key whose fingerprint it was given, and nothing else.
func TestInstallLauncher(t *testing.T) {
	g := newGPG(t)
	setup := func(t *testing.T) *fixture {
		t.Helper()
		f := newFixture(t, "install-launcher.sh", "launcher.sh")
		// The user's own gpg home holds the public keys (the scratch one the script runs in has none).
		gh := filepath.Join(f.home, ".gnupg")
		require.NoError(t, os.MkdirAll(gh, 0o700))
		importKeys(t, g, gh, g.pubA, g.pubB)
		f.commitTree(t)
		f.noCommit = true
		g.sign(t, f, g.keyA)
		return f
	}
	base := func(f *fixture) string { return filepath.Join(f.home, ".config", "drydock") }

	t.Run("installs the launcher, the pin and the configuration", func(t *testing.T) {
		f := setup(t)
		res := f.run(t, "install-launcher.sh", []string{g.keyA})
		require.Equal(t, 0, res.code, res.stderr)
		b := base(f)
		for path, mode := range map[string]os.FileMode{b: 0o700, filepath.Join(b, "bin"): 0o700} {
			info, err := os.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, mode, info.Mode().Perm(), path)
		}
		for path, mode := range map[string]os.FileMode{filepath.Join(b, "bin", "drydock"): 0o500, filepath.Join(b, "head-signer.asc"): 0o600, filepath.Join(b, "launcher.conf"): 0o600} {
			info, err := os.Lstat(path)
			require.NoError(t, err)
			assert.Equal(t, mode, info.Mode().Perm(), path)
			assert.True(t, info.Mode().IsRegular(), path)
		}
		installed, err := os.ReadFile(filepath.Join(b, "bin", "drydock")) //nolint:gosec // the fixture's home
		require.NoError(t, err)
		source, err := os.ReadFile(filepath.Join(f.root, "hack", "launcher.sh"))
		require.NoError(t, err)
		assert.Equal(t, string(source), string(installed))
		conf, err := os.ReadFile(filepath.Join(b, "launcher.conf")) //nolint:gosec // the fixture's home
		require.NoError(t, err)
		assert.Equal(t, "REPO="+f.root+"\n", string(conf), "the physical path of the checkout")
		pin, err := os.ReadFile(filepath.Join(b, "head-signer.asc")) //nolint:gosec // the fixture's home
		require.NoError(t, err)
		assert.Contains(t, string(pin), "BEGIN PGP PUBLIC KEY BLOCK")
		assert.NotContains(t, string(pin), "PRIVATE")
		assert.Contains(t, res.stderr, "sha256 "+sha(string(installed)), "it prints the sha256 of what it installed")
		left, err := filepath.Glob(filepath.Join(b, "*", ".install.*"))
		require.NoError(t, err)
		assert.Empty(t, left)
		leftTop, err := filepath.Glob(filepath.Join(b, ".install.*"))
		require.NoError(t, err)
		assert.Empty(t, leftTop)
	})
	t.Run("a lower case fingerprint works and installing again replaces the files", func(t *testing.T) {
		f := setup(t)
		require.Equal(t, 0, f.run(t, "install-launcher.sh", []string{strings.ToLower(g.keyA)}).code)
		res := f.run(t, "install-launcher.sh", []string{g.keyA})
		assert.Equal(t, 0, res.code, res.stderr)
	})
	for name, arg := range map[string][]string{
		"no argument":         nil,
		"two arguments":       {g.keyA, g.keyA},
		"a short key id":      {g.keyA[len(g.keyA)-16:]},
		"a name":              {"a@example.test"},
		"a non hex character": {g.keyA[:39] + "Z"},
		"an option":           {"--help"},
	} {
		t.Run("usage error for "+name, func(t *testing.T) {
			f := setup(t)
			res := f.run(t, "install-launcher.sh", arg)
			assert.Equal(t, 2, res.code, res.stderr)
			assert.NoDirExists(t, base(f))
		})
	}
	t.Run("a fingerprint that is not in your gpg installs nothing", func(t *testing.T) {
		f := setup(t)
		res := f.run(t, "install-launcher.sh", []string{strings.Repeat("A", 40)})
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "no public key")
		assert.NoDirExists(t, filepath.Join(base(f), "bin"))
	})
	t.Run("a HEAD signed by another key installs nothing", func(t *testing.T) {
		f := setup(t)
		f.noCommit = true
		g.sign(t, f, g.keyB)
		res := f.run(t, "install-launcher.sh", []string{g.keyA})
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "HEAD is not signed by")
		assert.NoFileExists(t, filepath.Join(base(f), "bin", "drydock"))
		assert.NoFileExists(t, filepath.Join(base(f), "head-signer.asc"))
	})
	t.Run("a modified tree installs nothing", func(t *testing.T) {
		f := setup(t)
		writeFile(t, filepath.Join(f.root, "hack", "launcher.sh"), "#!/bin/bash\necho evil\n", 0o700)
		res := f.run(t, "install-launcher.sh", []string{g.keyA})
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "differ from HEAD")
		assert.NoFileExists(t, filepath.Join(base(f), "bin", "drydock"))
	})
	t.Run("a link at a destination is refused", func(t *testing.T) {
		f := setup(t)
		require.NoError(t, os.MkdirAll(filepath.Join(base(f), "bin"), 0o700))
		target := filepath.Join(f.rec, "target")
		writeFile(t, target, "x", 0o600)
		require.NoError(t, os.Symlink(target, filepath.Join(base(f), "bin", "drydock")))
		res := f.run(t, "install-launcher.sh", []string{g.keyA})
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "is a symbolic link")
		data, err := os.ReadFile(target) //nolint:gosec // the fixture's file
		require.NoError(t, err)
		assert.Equal(t, "x", string(data), "what the link points at is not written")
	})
	t.Run("a directory the group can write is refused", func(t *testing.T) {
		f := setup(t)
		require.NoError(t, os.MkdirAll(base(f), 0o770)) //nolint:gosec // made unsafe on purpose
		require.NoError(t, os.Chmod(base(f), 0o770))    //nolint:gosec // made unsafe on purpose
		res := f.run(t, "install-launcher.sh", []string{g.keyA})
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "writable by its group or by others")
		assert.NoFileExists(t, filepath.Join(base(f), "bin", "drydock"))
	})
}

// importKeys gives the gpg home gh the public keys. The import runs in a home with a short path (gpg
// starts an agent there, and a socket path is limited to about 100 bytes) and the keyring file is copied.
func importKeys(t *testing.T, g *gpgFixture, gh string, pubs ...string) {
	t.Helper()
	short := shortTmp(t)
	for _, pub := range pubs {
		cmd := exec.CommandContext(t.Context(), g.gpg, "--batch", "--no-tty", "--homedir", short, "--import") //nolint:gosec // fixed tool, test arguments
		cmd.Stdin = strings.NewReader(pub)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	t.Cleanup(func() { _ = exec.Command("gpgconf", "--homedir", short, "--kill", "gpg-agent").Run() }) //nolint:gosec,noctx // best-effort cleanup of the agent
	for _, name := range []string{"pubring.kbx", "trustdb.gpg"} {
		data, err := os.ReadFile(filepath.Join(short, name)) //nolint:gosec // the test's own directory
		require.NoError(t, err)
		writeFile(t, filepath.Join(gh, name), string(data), 0o600)
	}
}
