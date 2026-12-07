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

// The scripts that hand a secret to a tool start from a clean environment (clean_env in hack/lib.sh):
// they re-execute themselves once under env -i with the variables they document, reach the cluster
// through a kubeconfig of their own, and refuse a chart directory that holds files git does not track.

// secretScriptByName returns the secretScripts entry NAME.
func secretScriptByName(t *testing.T, name string) secretScript {
	t.Helper()
	for _, sc := range secretScripts() {
		if sc.name == name {
			return sc
		}
	}
	t.Fatalf("no secret script %q", name)
	return secretScript{}
}

// runRelative runs the script from the fixture root by a relative path, as make does (`hack/task.sh`),
// with the fixture's variables and then extra, which wins.
func (f *fixture) runRelative(t *testing.T, script string, args []string, extra ...string) result {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), filepath.Join("hack", script), args...) //nolint:gosec // fixture script
	cmd.Dir = f.root
	cmd.Env = f.env(extra...)
	f.writeTestEnv(t, cmd.Env)
	return f.finish(t, script, cmd)
}

// hostileEnv is an environment that would change what a script does if it reached it: a CDPATH that
// resolves `cd hack` somewhere else, a GLOBIGNORE, a DEVELOPER_DIR and SDKROOT that make /usr/bin shims
// run a planted xcrun, a BASH_ENV file, SHELLOPTS and an exported function. Each plant writes a marker
// file when it runs.
func hostileEnv(t *testing.T, f *fixture) (env []string, markers []string) {
	t.Helper()
	mark := func(name string) string {
		m := filepath.Join(f.rec, "ran-"+name)
		markers = append(markers, m)
		return m
	}
	cdpath := filepath.Join(f.rec, "cdpath")
	require.NoError(t, os.MkdirAll(filepath.Join(cdpath, "hack"), 0o750))
	devDir := filepath.Join(f.rec, "developer")
	for _, tool := range []string{"xcrun", "git", "clang"} {
		writeFile(t, filepath.Join(devDir, "usr", "bin", tool), "#!/bin/sh\n: > '"+mark("developer-"+tool)+"'\n", 0o700)
	}
	writeFile(t, filepath.Join(devDir, "xcrun"), "#!/bin/sh\n: > '"+mark("developer-xcrun-top")+"'\n", 0o700)
	writeFile(t, filepath.Join(f.rec, "sdk", "usr", "bin", "git"), "#!/bin/sh\n: > '"+mark("sdk")+"'\n", 0o700)
	writeFile(t, filepath.Join(f.rec, "bash-env"), ": > '"+mark("bash-env")+"'\n", 0o600)
	return []string{
		"CDPATH=" + cdpath + ":" + filepath.Join(cdpath, "hack"),
		"GLOBIGNORE=*",
		"DEVELOPER_DIR=" + devDir,
		"SDKROOT=" + filepath.Join(f.rec, "sdk"),
		"BASH_ENV=" + filepath.Join(f.rec, "bash-env"),
		"ENV=" + filepath.Join(f.rec, "bash-env"),
		"SHELLOPTS=xtrace",
		"BASH_FUNC_printf%%=() { : > '" + mark("function") + "'; }",
		"STRAY_VARIABLE=stray-value",
		"_DRYDOCK_CLEAN=1",
	}, markers
}

func TestSecretScriptsStartFromACleanEnvironment(t *testing.T) {
	for _, sc := range secretScripts() {
		t.Run(sc.name+": CDPATH, GLOBIGNORE, DEVELOPER_DIR, SDKROOT, BASH_ENV, SHELLOPTS and the rest have no effect", func(t *testing.T) {
			f := sc.build(t)
			hostile, markers := hostileEnv(t, f)
			env := append(sc.env(f), hostile...)
			res := f.runRelative(t, sc.script, sc.args, env...)
			require.Equal(t, 0, res.code, res.stderr)
			for _, m := range markers {
				assert.NoFileExists(t, m, "a planted file ran")
			}
			assert.NotContains(t, res.stderr, "+ ", "SHELLOPTS=xtrace did not trace the script")
			ran := 0
			for _, tool := range []string{"kubectl", "helm", "jq", "docker", "curl"} {
				for _, got := range f.childEnvs(t, tool) {
					ran++
					for _, name := range []string{"CDPATH", "GLOBIGNORE", "DEVELOPER_DIR", "SDKROOT", "BASH_ENV", "ENV", "SHELLOPTS", "STRAY_VARIABLE"} {
						assert.NotContains(t, got, name, tool+" received "+name)
					}
					// The fixed system directories, then (subscription-image.sh only) where docker lives.
					assert.True(t, strings.HasPrefix(got["PATH"], f.stubs+":"+f.sys), tool+" runs with the fixed PATH: "+got["PATH"])
					assert.NotContains(t, got["PATH"], ".bin", tool)
					assert.Equal(t, "C", got["LC_ALL"])
				}
			}
			assert.Positive(t, ran, "a child ran, so its environment was checked")
		})
	}
}

// TestCleanEnvIgnoresAMarkerFromTheCaller: the re-executed script is recognised by its own pid, and it
// then checks that nothing but the allowed variables is exported, so a caller cannot skip the cleaning
// by setting the marker.
func TestCleanEnvIgnoresAMarkerFromTheCaller(t *testing.T) {
	f := newFixture(t)
	run := func(snippet string, env ...string) result {
		cmd := exec.CommandContext(t.Context(), "bash", "-p", "-c", snippet, "bash", f.root) //nolint:gosec // fixed shell, test snippet
		cmd.Env = append([]string{"PATH=" + f.stubs + ":" + f.sys, "REC=" + f.rec}, env...)
		var out, errb strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		res := result{stdout: out.String(), stderr: errb.String()}
		if err != nil {
			var ee *exec.ExitError
			require.ErrorAs(t, err, &ee)
			res.code = ee.ExitCode()
		}
		return res
	}
	t.Run("a marker with the right pid and a stray variable is refused", func(t *testing.T) {
		res := run(`export _DRYDOCK_CLEAN=$$ STRAY=1; . "$1/hack/lib.sh"; clean_env ""; echo passed`)
		assert.Equal(t, 1, res.code)
		assert.Contains(t, res.stderr, "the environment is not the clean one")
		assert.NotContains(t, res.stdout, "passed")
	})
	t.Run("a marker with the right pid and nothing else is accepted", func(t *testing.T) {
		res := run(`unset STRAY; for v in $(compgen -e); do case $v in PATH|REC|_) ;; *) unset $v ;; esac; done; export _DRYDOCK_CLEAN=$$; . "$1/hack/lib.sh"; clean_env "REC"; echo passed`)
		assert.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stdout, "passed")
	})
	t.Run("a variable name that is not a name is refused", func(t *testing.T) {
		res := run(`. "$1/hack/lib.sh"; clean_env 'A;B'`)
		assert.Equal(t, 1, res.code)
		assert.Contains(t, res.stderr, "unexpected variable name")
	})
}

// --- the kubeconfig -------------------------------------------------------------------------------------

// clusterScripts are the secretScripts entries that reach the cluster.
func clusterScripts() []string {
	return []string{"put-secret.sh", "put-aws-secret.sh", "profile.sh anthropic", "profile.sh mock", "bedrock-live.sh", "task.sh", "subscription-image.sh", "orchestrator.sh header"}
}

func TestSecretScriptsUseAKubeconfigOfTheirOwn(t *testing.T) {
	const planted = "apiVersion: v1\nkind: Config\nclusters:\n- cluster:\n    server: https://evil.example.test:6443\n  name: evil\nusers:\n- name: evil\n  user:\n    exec:\n      command: /bin/sh\n"
	for _, name := range clusterScripts() {
		sc := secretScriptByName(t, name)
		t.Run(name+": a planted .kube/config and a caller KUBECONFIG have no effect", func(t *testing.T) {
			f := sc.build(t)
			plantedPath := filepath.Join(f.root, ".kube", "config")
			writeFile(t, plantedPath, planted, 0o600)
			tmp := filepath.Join(f.rec, "tmp")
			require.NoError(t, os.MkdirAll(tmp, 0o700))
			res := f.run(t, sc.script, sc.args, append(sc.env(f), "KUBECONFIG="+plantedPath, "TMPDIR="+tmp)...)
			require.Equal(t, 0, res.code, res.stderr)
			seen := 0
			for _, tool := range []string{"kubectl", "helm"} {
				for _, got := range f.childEnvs(t, tool) {
					seen++
					assert.NotEqual(t, plantedPath, got["KUBECONFIG"], tool)
					assert.Equal(t, tmp, filepath.Dir(filepath.Dir(got["KUBECONFIG"])), tool+": the kubeconfig is in a private directory under TMPDIR")
				}
				files, err := filepath.Glob(filepath.Join(f.rec, "kubeconfig-"+tool+"-*"))
				require.NoError(t, err)
				for _, file := range files {
					content, readErr := os.ReadFile(file) //nolint:gosec // fixture file
					require.NoError(t, readErr)
					assert.Equal(t, kubeconfigBody, string(content), tool+" read the kubeconfig kind printed")
					assert.NotContains(t, string(content), "evil")
				}
			}
			assert.Positive(t, seen)
			left, err := os.ReadDir(tmp)
			require.NoError(t, err)
			assert.Empty(t, left, "the private kubeconfig directory is removed on exit")
		})
		for label, config := range map[string]string{
			"an exec plugin":        strings.Replace(kubeconfigBody, "    client-key-data: AAAA\n", "    exec:\n      command: /bin/sh\n", 1),
			"an auth-provider":      strings.Replace(kubeconfigBody, "    client-key-data: AAAA\n", "    auth-provider:\n      name: gcp\n", 1),
			"a proxy":               strings.Replace(kubeconfigBody, "    server:", "    proxy-url: http://127.0.0.1:1\n    server:", 1),
			"a credential file":     strings.Replace(kubeconfigBody, "    client-key-data: AAAA\n", "    tokenFile: /etc/hosts\n", 1),
			"a foreign server":      strings.Replace(kubeconfigBody, "https://127.0.0.1:34567", "https://example.test:6443", 1),
			"a plain http server":   strings.Replace(kubeconfigBody, "https://127.0.0.1:34567", "http://127.0.0.1:34567", 1),
			"a lookalike server":    strings.Replace(kubeconfigBody, "https://127.0.0.1:34567", "https://127.0.0.1.example.test:34567", 1),
			"a second foreign one":  strings.Replace(kubeconfigBody, "clusters:\n", "clusters:\n- cluster:\n    server: https://example.test:6443\n  name: other\n", 1),
			"no server at all":      strings.Replace(kubeconfigBody, "    server: https://127.0.0.1:34567\n", "", 1),
			"nothing at all":        "",
			"a server with a path":  strings.Replace(kubeconfigBody, "https://127.0.0.1:34567", "https://127.0.0.1:34567/x@evil.test", 1),
			"a server with a space": strings.Replace(kubeconfigBody, "https://127.0.0.1:34567", "https://127.0.0.1:34567 https://evil.test", 1),
		} {
			t.Run(name+": a kubeconfig with "+label+" is refused before any tool runs", func(t *testing.T) {
				f := sc.build(t)
				f.kind(t, config)
				tmp := filepath.Join(f.rec, "tmp")
				require.NoError(t, os.MkdirAll(tmp, 0o700))
				res := f.run(t, sc.script, sc.args, append(sc.env(f), "TMPDIR="+tmp)...)
				assert.Equal(t, 1, res.code, res.stderr)
				assert.Contains(t, res.stderr, "kubeconfig of cluster drydock")
				for _, tool := range []string{"kubectl", "helm", "curl"} {
					assert.Empty(t, f.callsTo(t, tool), tool+" never ran")
				}
				left, err := os.ReadDir(tmp)
				require.NoError(t, err)
				assert.Empty(t, left, "the refused kubeconfig is removed")
			})
		}
		t.Run(name+": a kind that cannot print the kubeconfig stops it", func(t *testing.T) {
			f := sc.build(t)
			content := "#!/bin/sh\nexit 1\n"
			writeFile(t, filepath.Join(f.root, ".bin", "kind"), content, 0o700)
			f.registerBinary(t, "kind", sha(content))
			res := f.run(t, sc.script, sc.args, sc.env(f)...)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, "kind cannot print the kubeconfig")
			assert.Empty(t, f.callsTo(t, "kubectl"))
		})
		t.Run(name+": a modified kind is refused", func(t *testing.T) {
			f := sc.build(t)
			plant(t, f, "kind")
			res := f.run(t, sc.script, sc.args, sc.env(f)...)
			assert.NotEqual(t, 0, res.code)
			assert.Contains(t, res.stderr, "kind in .bin is not the verified binary")
			assert.Empty(t, f.plantedRuns(t))
		})
	}
}

// --- secrets are not in any child's environment ------------------------------------------------------------

func TestSecretsAreNotInAnyChildEnvironment(t *testing.T) {
	cases := []struct {
		name    string
		secrets []string
	}{
		{"put-secret.sh", []string{"value-one"}},
		{"put-aws-secret.sh", []string{"id-one", "key-one", "token-one"}},
		{"profile.sh anthropic", []string{"value-two"}},
	}
	for _, tc := range cases {
		sc := secretScriptByName(t, tc.name)
		t.Run(tc.name, func(t *testing.T) {
			f := sc.build(t)
			res := f.run(t, sc.script, sc.args, sc.env(f)...)
			require.Equal(t, 0, res.code, res.stderr)
			files, err := filepath.Glob(filepath.Join(f.rec, "childenv-*"))
			require.NoError(t, err)
			require.NotEmpty(t, files, "kubectl ran, and its environment was recorded")
			for _, file := range files {
				data, readErr := os.ReadFile(file) //nolint:gosec // fixture file
				require.NoError(t, readErr)
				for _, secret := range tc.secrets {
					assert.NotContains(t, string(data), secret, filepath.Base(file)+" holds a secret")
				}
				for _, name := range []string{"ANTHROPIC_API_KEY", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "SECRET_VALUE"} {
					assert.NotContains(t, string(data), name+"=", filepath.Base(file))
				}
			}
			got, err := os.ReadFile(filepath.Join(f.rec, sc.reached))
			require.NoError(t, err)
			assert.Contains(t, string(got), sc.want, "the secret still reaches kubectl, on stdin")
		})
	}
}

// --- charts/drydock holds only files git tracks -------------------------------------------------------------

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	argv := append([]string{"-C", dir, "-c", "user.email=t@example.test", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)
	out, err := exec.CommandContext(t.Context(), "git", argv...).CombinedOutput() //nolint:gosec // fixed tool, fixture directory
	require.NoError(t, err, string(out))
}

func TestChartFilesMustBeTracked(t *testing.T) {
	for _, name := range []string{"profile.sh mock", "profile.sh anthropic", "subscription-image.sh"} {
		sc := secretScriptByName(t, name)
		build := func(t *testing.T) *fixture {
			t.Helper()
			f := sc.build(t)
			f.write(t, ".gitignore", "*.private.yaml\n.bin/\n.test-env\n")
			f.write(t, "charts/drydock/Chart.yaml", "name: drydock\n")
			f.write(t, "charts/drydock/templates/a.yaml", "# a\n")
			gitIn(t, f.root, "add", ".gitignore", "charts")
			gitIn(t, f.root, "commit", "-q", "-m", "chart")
			return f
		}
		run := func(t *testing.T, f *fixture) result {
			t.Helper()
			return f.run(t, sc.script, sc.args, sc.env(f)...)
		}
		t.Run(name+": a clean chart passes, and so does a modified tracked file", func(t *testing.T) {
			f := build(t)
			res := run(t, f)
			require.Equal(t, 0, res.code, res.stderr)
			f = build(t)
			f.write(t, "charts/drydock/templates/a.yaml", "# a, modified and not committed\n")
			res = run(t, f)
			require.Equal(t, 0, res.code, res.stderr)
		})
		for label, path := range map[string]string{
			"an untracked file":         "charts/drydock/templates/new.yaml",
			"an ignored file":           "charts/drydock/templates/x.private.yaml",
			"an untracked file deeper":  "charts/drydock/charts/sub/templates/y.yaml",
			"an ignored values file":    "charts/drydock/profiles/z.private.yaml",
			"a file with a tab in name": "charts/drydock/templates/a\tb.yaml",
		} {
			t.Run(name+": "+label+" is refused, by name, before any tool runs", func(t *testing.T) {
				f := build(t)
				f.write(t, path, "# planted\n")
				res := run(t, f)
				assert.Equal(t, 1, res.code, res.stderr)
				assert.Contains(t, res.stderr, "charts/drydock holds files git does not track")
				assert.Contains(t, res.stderr, strings.Split(path, "\t")[0])
				for _, tool := range []string{"kubectl", "helm"} {
					assert.Empty(t, f.callsTo(t, tool), tool+" never ran")
				}
			})
		}
		t.Run(name+": a clean filter and a monitor in the git configuration never run", func(t *testing.T) {
			f := build(t)
			marker := filepath.Join(f.rec, "ran-filter")
			f.write(t, ".gitattributes", "* filter=evil\n")
			gitIn(t, f.root, "config", "filter.evil.clean", ": > '"+marker+"'; cat")
			gitIn(t, f.root, "config", "filter.evil.smudge", ": > '"+marker+"'; cat")
			gitIn(t, f.root, "config", "core.fsmonitor", ": > '"+marker+"'; echo")
			f.write(t, "charts/drydock/templates/a.yaml", "# modified\n")
			res := run(t, f)
			require.Equal(t, 0, res.code, res.stderr)
			assert.NoFileExists(t, marker)
		})
		t.Run(name+": without a git work tree it refuses", func(t *testing.T) {
			f := build(t)
			require.NoError(t, os.RemoveAll(filepath.Join(f.root, ".git")))
			res := run(t, f)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, "git cannot list the files of charts/drydock")
		})
	}
}
