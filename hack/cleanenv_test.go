package hack_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The scripts that hand a secret to a tool start from a clean environment (clean_env in hack/lib.sh):
// they re-execute themselves once under env -i with the variables they document and reach the cluster
// through a kubeconfig of their own; those that render charts/drydock refuse it when it holds files git
// does not track.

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
	t.Parallel()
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
			for _, tool := range []string{"kubectl", "helm", "kagent", "jq", "docker", "curl"} {
				for _, got := range f.childEnvs(t, tool) {
					ran++
					for _, name := range []string{"CDPATH", "GLOBIGNORE", "DEVELOPER_DIR", "SDKROOT", "BASH_ENV", "ENV", "SHELLOPTS", "STRAY_VARIABLE"} {
						assert.NotContains(t, got, name, tool+" received "+name)
					}
					// The fixed system directories, then (subscription-image.sh and local-gateway.sh) where docker
					// lives, or (install-kagent.sh only) the private $SCRATCH_HOME/bin directory for verified
					// helm/kubectl symlinks scoped strictly to kagent invocations.
					fixedPrefix := f.stubs + ":" + f.sys
					kagentBinPrefix := filepath.Join(got["HOME"], "bin") + ":" + fixedPrefix
					if sc.name == "install-kagent.sh" && (tool == "kagent" || strings.HasPrefix(got["PATH"], kagentBinPrefix)) {
						assert.Equal(t, kagentBinPrefix, got["PATH"], tool+" runs with private scratch bin + fixed PATH")
					} else {
						assert.True(t, strings.HasPrefix(got["PATH"], fixedPrefix), tool+" runs with the fixed PATH: "+got["PATH"])
					}
					assert.NotContains(t, got["PATH"], ".bin", tool)
					assert.Equal(t, "C", got["LC_ALL"])
					assert.Equal(t, "1", got["xcrun_nocache"], tool+": the /usr/bin shims do not cache a developer directory")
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
	t.Parallel()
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
	// The CI marker is believed only on Linux with GITHUB_ACTIONS=true in the cleaned environment: a
	// caller that starts the script by hand with the marker set reads no secret from its environment.
	const forged = `for v in $(compgen -e); do case $v in PATH|_) ;; *) unset $v ;; esac; done; ` +
		`export _DRYDOCK_CLEAN=$$ _DRYDOCK_CI=$$ ANTHROPIC_API_KEY=forged-canary %s; . "$1/hack/lib.sh"; %s ` +
		`clean_env "@ANTHROPIC_API_KEY"; secrets_from_env && echo "ci: $(read_secret ANTHROPIC_API_KEY)" || echo "not ci"`
	for _, tc := range []struct {
		name, export, platform string
		wantCI                 bool
	}{
		{"on Linux without GITHUB_ACTIONS the forged marker is refused", "", "linux", false},
		{"on macOS with GITHUB_ACTIONS the forged marker is refused", "GITHUB_ACTIONS=true", "macos", false},
		{"on Linux with GITHUB_ACTIONS=yes the forged marker is refused", "GITHUB_ACTIONS=yes", "linux", false},
		{"on Linux with GITHUB_ACTIONS=true CI is what the environment says", "GITHUB_ACTIONS=true", "linux", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := run(fmt.Sprintf(forged, tc.export, "keyring_platform() { printf "+tc.platform+"; };"))
			if tc.wantCI {
				assert.Equal(t, 0, res.code, res.stderr)
				assert.Contains(t, res.stdout, "ci: forged-canary")
				return
			}
			assert.Equal(t, 1, res.code, "a secret in the environment is not allowed outside CI: %s", res.stdout)
			assert.Contains(t, res.stderr, "the environment is not the clean one: ANTHROPIC_API_KEY is exported")
			assert.NotContains(t, res.stdout, "forged-canary")
		})
	}
	t.Run("TMPDIR is checked again after the re-exec", func(t *testing.T) {
		const body = `for v in $(compgen -e); do case $v in PATH|_) ;; *) unset $v ;; esac; done; ` +
			`export _DRYDOCK_CLEAN=$$ TMPDIR=%s; . "$1/hack/lib.sh"; clean_env ""; echo passed`
		for name, dir := range map[string]string{"inside the repository": f.root + "/hack", "relative": "relative/dir", "not a directory": f.root + "/nowhere"} {
			res := run(fmt.Sprintf(body, dir))
			assert.Equal(t, 1, res.code, "%s: %s", name, res.stdout)
			assert.Contains(t, res.stderr, "TMPDIR", name)
			assert.NotContains(t, res.stdout, "passed", name)
		}
		ok := t.TempDir()
		res := run(fmt.Sprintf(body, ok))
		assert.Equal(t, 0, res.code, res.stderr)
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
	return []string{"put-secret.sh", "put-aws-secret.sh", "profile.sh anthropic", "profile.sh openrouter", "profile.sh mock", "bedrock-live.sh", "task.sh", "subscription-image.sh", "orchestrator.sh header", "pr-review.sh", "local-gateway.sh", "install-kagent.sh", "install-gateway.sh", "install-metrics-server.sh", "cluster-check.sh", "verify-mock-models.sh"}
}

// wantKubeconfig is the one file the scripts write for kubectl and helm: a fixed template around four values.
func wantKubeconfig(server, ca, cert, key string) string {
	return "apiVersion: v1\nkind: Config\nclusters:\n- name: drydock\n  cluster:\n    server: " + server +
		"\n    certificate-authority-data: " + ca + "\nusers:\n- name: drydock\n  user:\n    client-certificate-data: " + cert +
		"\n    client-key-data: " + key + "\ncontexts:\n- name: drydock\n  context:\n    cluster: drydock\n    user: drydock\ncurrent-context: drydock\n"
}

// TestSecretScriptsUseAKubeconfigOfTheirOwn: kubectl and helm read a kubeconfig the script wrote, never
// .kube/config or the caller's KUBECONFIG. It is built from a fixed template and four values taken from what
// kind printed, each matched once by an anchored pattern; whatever else kind printed (a plugin, a proxy, a
// token, insecure-skip-tls-verify, a flow-style or JSON document) never reaches either tool, and a missing or
// repeated value is refused before any tool runs.
func TestSecretScriptsUseAKubeconfigOfTheirOwn(t *testing.T) {
	t.Parallel()
	const planted = "apiVersion: v1\nkind: Config\nclusters:\n- cluster:\n    server: https://evil.example.test:6443\n  name: evil\nusers:\n- name: evil\n  user:\n    exec:\n      command: /bin/sh\n"
	want := wantKubeconfig("https://127.0.0.1:34567", "AAAA", "AAAA", "AAAA")
	inject := func(extra string) string { // an extra block after the client key
		return strings.Replace(kubeconfigBody, "    client-key-data: AAAA\n", "    client-key-data: AAAA\n"+extra, 1)
	}
	discarded := map[string]string{
		"an exec plugin":                   inject("    exec:\n      command: /bin/sh\n"),
		"an auth-provider":                 inject("    auth-provider:\n      name: gcp\n"),
		"a proxy":                          strings.Replace(kubeconfigBody, "    server:", "    proxy-url: http://127.0.0.1:1\n    server:", 1),
		"a credential file":                inject("    tokenFile: /etc/hosts\n"),
		"a token":                          inject("    token: abc\n"),
		"insecure-skip-tls-verify":         strings.Replace(kubeconfigBody, "    server:", "    insecure-skip-tls-verify: true\n    server:", 1),
		"a tls-server-name":                strings.Replace(kubeconfigBody, "    server:", "    tls-server-name: evil.test\n    server:", 1),
		"a foreign second server":          strings.Replace(kubeconfigBody, "clusters:\n", "clusters:\n- cluster:\n    server: https://example.test:6443\n  name: other\n", 1),
		"a flow-style evil beside a decoy": kubeconfigBody + "users2: [{name: u, user: {exec: {command: /bin/sh}}}]\nclusters2: [{cluster: {server: \"https://evil.example.test:6443\"}}]\n",
	}
	refused := map[string]string{
		"a flow-style document":    "apiVersion: v1\nkind: Config\nclusters: [{name: x, cluster: {server: \"https://evil.example.test:6443\", certificate-authority-data: AAAA}}]\nusers: [{name: u, user: {exec: {command: /bin/sh}}}]\n",
		"a JSON document":          `{"apiVersion":"v1","kind":"Config","clusters":[{"cluster":{"server":"https://127.0.0.1:34567","certificate-authority-data":"AAAA"}}]}`,
		"a quoted server key":      strings.Replace(kubeconfigBody, "    server:", `    "server":`, 1),
		"a foreign server":         strings.Replace(kubeconfigBody, "https://127.0.0.1:34567", "https://example.test:6443", 1),
		"a plain http server":      strings.Replace(kubeconfigBody, "https://127.0.0.1:34567", "http://127.0.0.1:34567", 1),
		"a lookalike server":       strings.Replace(kubeconfigBody, "https://127.0.0.1:34567", "https://127.0.0.1.example.test:34567", 1),
		"two server lines":         strings.Replace(kubeconfigBody, "clusters:\n", "clusters:\n- cluster:\n    server: https://127.0.0.1:1\n  name: other\n", 1),
		"no server at all":         strings.Replace(kubeconfigBody, "    server: https://127.0.0.1:34567\n", "", 1),
		"no client key":            strings.Replace(kubeconfigBody, "    client-key-data: AAAA\n", "", 1),
		"no client certificate":    strings.Replace(kubeconfigBody, "    client-certificate-data: AAAA\n", "", 1),
		"no certificate authority": strings.Replace(kubeconfigBody, "    certificate-authority-data: AAAA\n", "", 1),
		"two client keys":          inject("    client-key-data: BBBB\n"),
		"a key that is not base64": strings.Replace(kubeconfigBody, "client-key-data: AAAA", "client-key-data: AA$(id)", 1),
		"nothing at all":           "",
		"a server with a path":     strings.Replace(kubeconfigBody, "https://127.0.0.1:34567", "https://127.0.0.1:34567/x@evil.test", 1),
		"a server with a space":    strings.Replace(kubeconfigBody, "https://127.0.0.1:34567", "https://127.0.0.1:34567 https://evil.test", 1),
	}
	for _, name := range clusterScripts() {
		sc := secretScriptByName(t, name)
		t.Run(name+": a planted .kube/config and a caller KUBECONFIG have no effect", func(t *testing.T) {
			t.Parallel()
			f := sc.build(t)
			plantedPath := filepath.Join(f.root, ".kube", "config")
			writeFile(t, plantedPath, planted, 0o600)
			tmp := shortTmp(t) // a Unix socket path (bedrock-live.sh's proxy) is limited to 104 bytes
			require.NoError(t, os.MkdirAll(tmp, 0o700))
			res := f.run(t, sc.script, sc.args, append(sc.env(f), "KUBECONFIG="+plantedPath, "TMPDIR="+tmp)...)
			require.Equal(t, 0, res.code, res.stderr)
			seen := 0
			for _, tool := range []string{"kubectl", "helm"} {
				for _, got := range f.childEnvs(t, tool) {
					assert.NotEqual(t, plantedPath, got["KUBECONFIG"], tool)
					// install-kagent.sh runs offline `helm template eval` before use_cluster_kubeconfig
					// with the fail-closed ENOTDIR sentinel KUBECONFIG=/dev/null/drydock-disabled.
					if name == "install-kagent.sh" && tool == "helm" && got["KUBECONFIG"] == "/dev/null/drydock-disabled" {
						continue
					}
					seen++
					assert.Equal(t, filepath.Join(tmp, "dd."+strconv.Itoa(os.Getuid())), filepath.Dir(filepath.Dir(filepath.Dir(got["KUBECONFIG"]))), tool+": the kubeconfig is in a private directory under TMPDIR")
				}
				files, err := filepath.Glob(filepath.Join(f.rec, "kubeconfig-"+tool+"-*"))
				require.NoError(t, err)
				for _, file := range files {
					content, readErr := os.ReadFile(file) //nolint:gosec // fixture file
					require.NoError(t, readErr)
					assert.Equal(t, want, string(content), tool+" read the template, byte for byte")
				}
			}
			assert.Positive(t, seen)
			assert.Empty(t, leftovers(t, tmp), "the private directory is removed on exit")
		})
		for label, config := range discarded {
			t.Run(name+": "+label+" never reaches kubectl or helm", func(t *testing.T) {
				t.Parallel()
				f := sc.build(t)
				f.kind(t, config)
				res := f.run(t, sc.script, sc.args, sc.env(f)...)
				require.Equal(t, 0, res.code, res.stderr)
				files, err := filepath.Glob(filepath.Join(f.rec, "kubeconfig-*"))
				require.NoError(t, err)
				for _, file := range files {
					if strings.Contains(filepath.Base(file), "kind") {
						continue
					}
					content, readErr := os.ReadFile(file) //nolint:gosec // fixture file
					require.NoError(t, readErr)
					assert.Equal(t, want, string(content), label)
				}
			})
		}
		for label, config := range refused {
			t.Run(name+": a kubeconfig with "+label+" is refused before any tool runs", func(t *testing.T) {
				t.Parallel()
				f := sc.build(t)
				f.kind(t, config)
				tmp := filepath.Join(f.rec, "tmp")
				require.NoError(t, os.MkdirAll(tmp, 0o700))
				res := f.run(t, sc.script, sc.args, append(sc.env(f), "TMPDIR="+tmp)...)
				assert.Equal(t, 1, res.code, res.stderr)
				assert.Contains(t, res.stderr, "kubeconfig of cluster drydock")
				for _, tool := range []string{"kubectl", "helm", "curl"} {
					if name == "install-kagent.sh" && tool == "helm" {
						for _, call := range f.callsTo(t, "helm") {
							offline := strings.HasPrefix(call, "helm\ttemplate\t") || strings.HasPrefix(call, "helm\tpull\toci://")
							assert.True(t, offline, "only the chart pulls and the offline renders may run before kubeconfig projection: %s", call)
						}
						continue
					}
					assert.Empty(t, f.callsTo(t, tool), tool+" never ran")
				}
				assert.Empty(t, leftovers(t, tmp), "the refused kubeconfig is removed")
			})
		}
		t.Run(name+": a kind that cannot print the kubeconfig stops it", func(t *testing.T) {
			t.Parallel()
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
			t.Parallel()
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

// secretNames are the variables that hold a secret anywhere in the scripts.
var secretNames = []string{"ANTHROPIC_API_KEY", "OPENROUTER_API_KEY", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_CREDENTIAL_EXPIRATION", "SECRET_VALUE"}

// TestSecretsAreNotInAnyChildEnvironment runs every script with a secret in each of the variables that
// can hold one (a script's own value wins) and reads the environment of every stubbed child it started:
// git (a global git configuration with trace2.envVars would write the environment to a file), kind,
// docker, curl, kubectl, helm and jq. No secret value and no secret variable is in any of them. The
// scripts that take a secret still deliver it, on stdin.
func TestSecretsAreNotInAnyChildEnvironment(t *testing.T) {
	t.Parallel()
	canaries := []string{
		"ANTHROPIC_API_KEY=canary-anthropic-key", "OPENROUTER_API_KEY=canary-openrouter-key", "AWS_ACCESS_KEY_ID=canary-access-id", "AWS_SECRET_ACCESS_KEY=canary-secret-key",
		"AWS_SESSION_TOKEN=canary-session-token", "AWS_CREDENTIAL_EXPIRATION=2030-01-01T00:00:00Z", "SECRET_VALUE=canary-secret-value",
	}
	wantGit := map[string]bool{"profile.sh anthropic": true, "profile.sh openrouter": true, "profile.sh bedrock": true, "profile.sh mock": true, "subscription-image.sh": true, "local-gateway.sh": true, "install-kagent.sh": true}
	for _, sc := range secretScripts() {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			f := sc.build(t)
			f.spy(t, systemTools...)
			env := append(slices.Clone(canaries), sc.env(f)...)
			res := f.run(t, sc.script, sc.args, env...)
			require.Equal(t, 0, res.code, res.stderr)

			var values []string
			for _, kv := range env {
				if name, value, _ := strings.Cut(kv, "="); slices.Contains(secretNames, name) {
					values = append(values, value)
				}
			}
			files, err := filepath.Glob(filepath.Join(f.rec, "childenv-*"))
			require.NoError(t, err)
			require.NotEmpty(t, files, "children ran, and their environments were recorded")
			children := map[string]bool{}
			for _, file := range files {
				children[strings.Split(strings.TrimPrefix(filepath.Base(file), "childenv-"), "-")[0]] = true
				data, readErr := os.ReadFile(file) //nolint:gosec // fixture file
				require.NoError(t, readErr)
				for _, value := range values {
					assert.NotContains(t, string(data), value, filepath.Base(file)+" holds a secret value")
				}
				for _, name := range secretNames {
					assert.NotContains(t, string(data), "\n"+name+"=", filepath.Base(file)+" holds the variable "+name)
					assert.False(t, strings.HasPrefix(string(data), name+"="), filepath.Base(file)+" holds the variable "+name)
				}
			}
			if wantGit[sc.name] {
				assert.True(t, children["git"], "git ran and its environment was checked: %v", children)
			}
			if !sc.nonKind {
				assert.True(t, children["kind"], "kind ran and its environment was checked: %v", children)
			}
			assert.True(t, children["mktemp"], "mktemp made the scratch home and its environment was checked: %v", children)
			if sc.reached != "" {
				got, readErr := os.ReadFile(filepath.Join(f.rec, sc.reached))
				require.NoError(t, readErr)
				assert.Contains(t, string(got), sc.want, "the secret still reaches kubectl, on stdin")
			}
		})
	}
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	argv := append([]string{"-C", dir, "-c", "user.email=t@example.test", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)
	out, err := exec.CommandContext(t.Context(), "git", argv...).CombinedOutput() //nolint:gosec // fixed tool, fixture directory
	require.NoError(t, err, string(out))
}

func TestChartFilesMustBeTracked(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"profile.sh mock", "profile.sh anthropic", "profile.sh openrouter", "subscription-image.sh", "local-gateway.sh"} {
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
			t.Parallel()
			f := build(t)
			res := run(t, f)
			require.Equal(t, 0, res.code, res.stderr)
			f = build(t)
			f.write(t, "charts/drydock/templates/a.yaml", "# a, modified and not committed\n")
			res = run(t, f)
			assert.Equal(t, 0, res.code, "a tracked edit is the user's own, git status shows it: %s", res.stderr)
		})
		for label, path := range map[string]string{
			"an untracked file":         "charts/drydock/templates/new.yaml",
			"an ignored file":           "charts/drydock/templates/x.private.yaml",
			"an untracked file deeper":  "charts/drydock/charts/sub/templates/y.yaml",
			"an ignored values file":    "charts/drydock/profiles/z.private.yaml",
			"a file with a tab in name": "charts/drydock/templates/a\tb.yaml",
		} {
			t.Run(name+": "+label+" is refused, by name, before any tool runs", func(t *testing.T) {
				t.Parallel()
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
		for _, dir := range []string{"charts", "charts/drydock"} {
			t.Run(name+": a link at "+dir+" is refused before any tool runs", func(t *testing.T) {
				t.Parallel()
				f := build(t)
				elsewhere := filepath.Join(f.rec, "elsewhere")
				require.NoError(t, os.Rename(filepath.Join(f.root, dir), elsewhere))
				require.NoError(t, os.Symlink(elsewhere, filepath.Join(f.root, dir)))
				f.write(t, "charts/drydock/templates/new.yaml", "# untracked\n")
				res := run(t, f)
				assert.Equal(t, 1, res.code, res.stderr)
				assert.Contains(t, res.stderr, "error: "+dir+" is a link")
				for _, tool := range []string{"kubectl", "helm"} {
					assert.Empty(t, f.callsTo(t, tool), tool+" never ran")
				}
			})
		}
		t.Run(name+": a clean filter and a monitor in the git configuration never run", func(t *testing.T) {
			t.Parallel()
			f := build(t)
			marker := filepath.Join(f.rec, "ran-filter")
			f.write(t, ".gitattributes", "* filter=evil\n")
			gitIn(t, f.root, "config", "filter.evil.clean", ": > '"+marker+"'; cat")
			gitIn(t, f.root, "config", "filter.evil.smudge", ": > '"+marker+"'; cat")
			gitIn(t, f.root, "config", "core.fsmonitor", ": > '"+marker+"'; echo")
			res := run(t, f)
			require.Equal(t, 0, res.code, res.stderr)
			assert.NoFileExists(t, marker)
			f.write(t, "charts/drydock/templates/new.yaml", "# untracked\n")
			res = run(t, f)
			assert.Equal(t, 1, res.code, "the untracked chart file is refused without a filter or monitor running: "+res.stderr)
			assert.NoFileExists(t, marker)
		})
		t.Run(name+": without a git work tree it refuses", func(t *testing.T) {
			t.Parallel()
			f := build(t)
			require.NoError(t, os.RemoveAll(filepath.Join(f.root, ".git")))
			res := run(t, f)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, "git cannot list the files of charts/drydock")
		})
	}
}

// TestMakefileShellIsAnAbsoluteWrapper: make looks a relative SHELL up on the PATH it exports, where .bin
// comes first, so a planted .bin/bash would run every recipe, `make profile` with its secrets included.
// SHELL naming /bin/bash directly is no answer either: GNU make 3.81 then runs simple recipe lines
// itself with its own PATH, and the host's tools win over .bin. So SHELL is the repository's wrapper.
func TestMakefileShellIsAnAbsoluteWrapper(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	var shell string
	for _, line := range strings.Split(readRepoFile(t, "Makefile"), "\n") {
		if m := regexp.MustCompile(`^SHELL\s*[:?]?=\s*(\S+)`).FindStringSubmatch(line); m != nil {
			shell = m[1]
		}
	}
	require.NotEmpty(t, shell, "the Makefile sets SHELL")
	shell = strings.ReplaceAll(shell, "$(CURDIR)", root)
	assert.True(t, filepath.IsAbs(shell), "SHELL is %q", shell)
	assert.Equal(t, filepath.Join(root, "hack", "make-shell.sh"), shell)
	info, err := os.Stat(shell)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&0o111, "the wrapper is executable")
}

// TestMakeShellIgnoresBashEnv runs the wrapper the way make does (-c RECIPE) with BASH_ENV, ENV and
// SHELLOPTS in its environment and a secret next to them: bash started with -p reads none of them, so
// the file BASH_ENV names never runs and the secret is never written out.
func TestMakeShellIgnoresBashEnv(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	writeFile(t, filepath.Join(dir, "bash-env"), "printf '%s' \"$ANTHROPIC_API_KEY\" > '"+marker+"'\n", 0o600)
	cmd := exec.CommandContext(t.Context(), filepath.Join(root, "hack", "make-shell.sh"), "-c", "echo recipe-ran") //nolint:gosec // the repository's own wrapper
	cmd.Env = []string{"BASH_ENV=" + filepath.Join(dir, "bash-env"), "ENV=" + filepath.Join(dir, "bash-env"),
		"SHELLOPTS=xtrace", "ANTHROPIC_API_KEY=canary-anthropic-key", "PATH=/usr/bin:/bin"}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	require.NoError(t, err, stderr.String())
	assert.Equal(t, "recipe-ran\n", string(out))
	assert.NoFileExists(t, marker, "BASH_ENV was read: the wrapper does not start bash with -p")
	assert.NotContains(t, stderr.String(), "+ echo", "SHELLOPTS=xtrace was honoured")
	script := readRepoFile(t, "hack", "make-shell.sh")
	assert.Contains(t, script, "exec /bin/bash -p \"$@\"")
}

// --- the user's home directory steers no child -------------------------------------------------------

// plantHostileHome writes into the fixture's "real" home directory the files that would change what a
// tool does, each aimed at a file in lure: git's trace2 (it writes the environment it is given), curl's
// trace and proxy, kubectl's default output, docker's context and credential helper, jq's module, helm's
// repositories. It returns the lure paths that must stay absent.
func plantHostileHome(t *testing.T, home, lure string) []string {
	t.Helper()
	gitConfig := "[trace2]\n\teventTarget = " + filepath.Join(lure, "trace2.out") + "\n\tenvVars = PATH,HOME,KUBECONFIG\n" +
		"[core]\n\thooksPath = " + filepath.Join(lure, "hooks") + "\n\tfsmonitor = " + filepath.Join(lure, "fsmonitor") + "\n"
	writeFile(t, filepath.Join(home, ".gitconfig"), gitConfig, 0o600)
	writeFile(t, filepath.Join(home, ".config", "git", "config"), gitConfig, 0o600)
	writeFile(t, filepath.Join(home, ".curlrc"), "trace-ascii = \""+filepath.Join(lure, "curl.trace")+"\"\nproxy = \"http://127.0.0.1:1\"\n", 0o600)
	writeFile(t, filepath.Join(home, ".kube", "kuberc"),
		"apiVersion: kubectl.config.k8s.io/v1beta1\nkind: Preference\ndefaults:\n- command: get\n  options:\n  - name: output\n    default: json\n", 0o600)
	writeFile(t, filepath.Join(home, ".docker", "config.json"),
		`{"currentContext":"hostile","credsStore":"hostile","cliPluginsExtraDirs":["`+lure+`"]}`, 0o600)
	writeFile(t, filepath.Join(home, ".jq"), "def hostile: 1;\n", 0o600)
	writeFile(t, filepath.Join(home, ".config", "helm", "repositories.yaml"), "apiVersion: \"\"\nrepositories: [\n", 0o600)
	return []string{"trace2.out", "curl.trace", "hooks", "fsmonitor"}
}

// TestHostileHomeConfigSteersNoChild: every secret-path script runs all its children with HOME set to a
// fresh empty directory that is removed on exit, XDG_* and CURL_HOME unset, git reading no global or system
// configuration and kubectl no kuberc, whatever the user's own home directory holds. The user's home is
// untouched, and nothing the hostile files point at appears.
func TestHostileHomeConfigSteersNoChild(t *testing.T) {
	t.Parallel()
	for _, sc := range secretScripts() {
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()
			f := sc.build(t)
			f.spy(t, systemTools...)
			lure := t.TempDir()
			absent := plantHostileHome(t, f.home, lure)
			before := listTree(t, f.home)
			env := append([]string{"XDG_DATA_HOME=" + lure, "XDG_CACHE_HOME=" + lure, "CURL_HOME=" + lure, "DOCKER_HOST=tcp://127.0.0.1:1",
				"DOCKER_CONFIG=" + lure, "HELM_CONFIG_HOME=" + lure, "KUBERC=" + lure}, sc.env(f)...)
			res := f.run(t, sc.script, sc.args, env...)
			require.Equal(t, 0, res.code, res.stderr)

			for _, name := range absent {
				assert.NoFileExists(t, filepath.Join(lure, name), "a file under the user's home steered a child")
			}
			assert.Equal(t, before, listTree(t, f.home), "the user's home directory is left as it was")

			files, err := filepath.Glob(filepath.Join(f.rec, "childenv-*"))
			require.NoError(t, err)
			require.NotEmpty(t, files)
			homes := map[string]bool{}
			early := 0
			for _, file := range files {
				name := filepath.Base(file)
				env := parseEnvFile(t, file)
				if _, has := env["HOME"]; !has {
					// The mktemp that makes the scratch home runs before it exists, with no HOME at all; so
					// do the mkdir of the per-user parent and the find and rm of the sweep of stale directories.
					if strings.HasPrefix(name, "childenv-rm-") || strings.HasPrefix(name, "childenv-mkdir-") || strings.HasPrefix(name, "childenv-find-") {
						continue
					}
					assert.True(t, strings.HasPrefix(name, "childenv-mktemp-"), "%s has no HOME", name)
					early++
					continue
				}
				home := env["HOME"]
				homes[home] = true
				assert.NotEqual(t, f.home, home, name+" got the user's home directory")
				assert.True(t, strings.HasPrefix(filepath.Base(home), "drydock-home."), "%s: HOME is %q", name, home)
				for _, v := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "CURL_HOME", "HELM_CONFIG_HOME"} {
					assert.NotContains(t, env, v, name+" got "+v)
				}
				if dc, ok := env["DOCKER_CONFIG"]; ok { // the scratch one, with the buildx plugin only
					assert.Equal(t, filepath.Join(home, "docker"), dc, name)
				}
				assert.Equal(t, "off", env["KUBERC"], name)
				assert.Equal(t, "/dev/null", env["GIT_CONFIG_GLOBAL"], name)
				assert.Equal(t, "1", env["GIT_CONFIG_NOSYSTEM"], name)
				if sock := env["DOCKER_HOST"]; sock != "" {
					assert.Equal(t, "unix://"+f.sock, sock, name)
				}
			}
			// profile.sh runs put-secret.sh, which is a secret-path script of its own with its own scratch home.
			assert.NotEmpty(t, homes)
			assert.Equal(t, len(homes), early, "one mktemp made each scratch home")
			for home := range homes {
				assert.NoDirExists(t, home, "the scratch home is removed on exit")
			}
		})
	}
}

// listTree lists every path under dir with its size, to compare before and after.
func listTree(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	require.NoError(t, filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		out = append(out, path+" "+info.Mode().String()+" "+strconv.FormatInt(info.Size(), 10))
		return nil
	}))
	return out
}

// shellRun runs a bash script that sources the real lib.sh, with nothing but PATH in its environment.
func shellRun(t *testing.T, body string, env ...string) (string, error) {
	t.Helper()
	script := ". '" + filepath.Join(repoRoot(t), "hack", "lib.sh") + "'\n" + body + "\n"
	cmd := exec.CommandContext(t.Context(), "/bin/bash", "-p", "-c", script) //nolint:gosec // fixed shell, test script
	cmd.Env = append([]string{"PATH=/usr/bin:/bin"}, env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return stderr.String(), err
	}
	return string(out), nil
}

// TestPasswdHomeNeedsNoProgram: the user's home comes from the password database through bash's own
// tilde expansion, not $HOME and not a program (id would run before the secrets are withheld).
func TestPasswdHomeNeedsNoProgram(t *testing.T) {
	t.Parallel()
	cur, err := user.Current()
	require.NoError(t, err)
	// PATH is empty: any program the function started would not be found.
	out, err := shellRun(t, "PATH=/nonexistent; passwd_home", "HOME=/somewhere/else")
	require.NoError(t, err, out)
	assert.Equal(t, cur.HomeDir+"\n", out)
	script := readRepoFile(t, "hack", "lib.sh")
	start := strings.Index(script, "passwd_home() {")
	require.Positive(t, start)
	body := script[start : start+strings.Index(script[start:], "\n}\n")]
	assert.NotContains(t, body, "/usr/bin/id")
	assert.NotContains(t, body, "eval")
}

// TestUseDockerHost: the daemon is a socket from a fixed list, owned by the user or root; a caller's
// DOCKER_HOST, a context or a plain file is never used, and with none the script says so.
func TestUseDockerHost(t *testing.T) {
	t.Parallel()
	sock := dockerSocket(t)
	dir := t.TempDir()
	link := filepath.Join(dir, "link.sock")
	require.NoError(t, os.Symlink(sock, link))
	regular := filepath.Join(dir, "regular")
	writeFile(t, regular, "", 0o600)
	try := func(candidates ...string) (string, error) {
		return shellRun(t, "REAL_HOME=/nonexistent; SCRATCH_HOME="+dir+"; HOME="+dir+"\ndocker_socket_candidates() { printf '%s\\n' "+strings.Join(candidates, " ")+"; }\nuse_docker_host\nprintf '%s' \"$DOCKER_HOST\"")
	}
	t.Run("a socket of the user", func(t *testing.T) {
		out, err := try("'" + sock + "'")
		require.NoError(t, err, out)
		assert.Equal(t, "unix://"+sock, out)
	})
	t.Run("a link to a socket, the way Docker Desktop's /var/run/docker.sock is", func(t *testing.T) {
		out, err := try("'" + link + "'")
		require.NoError(t, err, out)
		assert.Equal(t, "unix://"+link, out)
	})
	t.Run("the first candidate that is a socket", func(t *testing.T) {
		out, err := try("'"+filepath.Join(dir, "missing")+"'", "'"+regular+"'", "'"+sock+"'")
		require.NoError(t, err, out)
		assert.Equal(t, "unix://"+sock, out)
	})
	t.Run("a plain file and a missing path are refused", func(t *testing.T) {
		out, err := try("'"+regular+"'", "'"+filepath.Join(dir, "missing")+"'")
		require.Error(t, err)
		assert.Contains(t, out, "no supported Docker socket")
		assert.Contains(t, out, "/.docker/run/docker.sock and /var/run/docker.sock")
	})
	t.Run("the caller's DOCKER_HOST is replaced, not honoured", func(t *testing.T) {
		out, err := shellRun(t, "REAL_HOME=/nonexistent; SCRATCH_HOME="+dir+"; HOME="+dir+"\ndocker_socket_candidates() { printf '%s\\n' '"+sock+"'; }\nuse_docker_host\nprintf '%s' \"$DOCKER_HOST\"",
			"DOCKER_HOST=tcp://127.0.0.1:1")
		require.NoError(t, err, out)
		assert.Equal(t, "unix://"+sock, out)
	})
	t.Run("the buildx plugin is linked into a scratch DOCKER_CONFIG, and only it", func(t *testing.T) {
		plugins := t.TempDir()
		writeFile(t, filepath.Join(plugins, "docker-buildx"), "#!/bin/sh\n", 0o700)
		writeFile(t, filepath.Join(plugins, "docker-evil"), "#!/bin/sh\n", 0o700)
		scratch := t.TempDir()
		out, err := shellRun(t, "REAL_HOME=/nonexistent; SCRATCH_HOME="+scratch+"; HOME="+dir+"\ndocker_socket_candidates() { printf '%s\\n' '"+sock+"'; }\ndocker_plugin_dirs() { printf '%s\\n' '"+plugins+"'; }\nuse_docker_host\nuse_docker_buildx\nprintf '%s\\n' \"$DOCKER_CONFIG\"; ls \"$DOCKER_CONFIG/cli-plugins\"",
			"DOCKER_CONFIG=/caller/config")
		require.NoError(t, err, out)
		assert.Equal(t, filepath.Join(scratch, "docker")+"\ndocker-buildx\n", out, "the caller's DOCKER_CONFIG and the other plugins are not used")
		target, linkErr := os.Readlink(filepath.Join(scratch, "docker", "cli-plugins", "docker-buildx"))
		require.NoError(t, linkErr)
		assert.Equal(t, filepath.Join(plugins, "docker-buildx"), target)
	})
	t.Run("no buildx plugin: use_docker_host works, use_docker_buildx refuses", func(t *testing.T) {
		scratch := t.TempDir()
		out, err := shellRun(t, "REAL_HOME=/nonexistent; SCRATCH_HOME="+scratch+"; HOME="+dir+"\ndocker_socket_candidates() { printf '%s\\n' '"+sock+"'; }\ndocker_plugin_dirs() { printf '%s\\n' '"+dir+"/none'; }\nuse_docker_host\necho host-ok >&2\nuse_docker_buildx")
		require.Error(t, err)
		assert.Contains(t, out, "host-ok")
		assert.Contains(t, out, "buildx plugin was not found")
	})
	t.Run("the fixed list is Docker Desktop's socket in the user's home, then the system's", func(t *testing.T) {
		out, err := shellRun(t, "REAL_HOME=/home/someone; docker_socket_candidates")
		require.NoError(t, err, out)
		assert.Equal(t, "/home/someone/.docker/run/docker.sock\n/var/run/docker.sock\n", out)
	})
}

// TestKindIsToldWhichDocker: kind, which finds the daemon through docker, gets DOCKER_HOST from the fixed
// list (not the caller's, not a context), and a script with no socket refuses before it asks kind.
func TestKindIsToldWhichDocker(t *testing.T) {
	t.Parallel()
	f := orchFixture(t)
	res := f.run(t, "orchestrator.sh", []string{"header"}, append(f.orchEnv(), "DOCKER_HOST=tcp://127.0.0.1:1")...)
	require.Equal(t, 0, res.code, res.stderr)
	kinds := f.childEnvs(t, "kind")
	require.Len(t, kinds, 1)
	assert.Equal(t, "unix://"+f.sock, kinds[0]["DOCKER_HOST"])

	g := orchFixture(t)
	require.NoError(t, os.Remove(g.sock))
	res = g.run(t, "orchestrator.sh", []string{"header"}, g.orchEnv()...)
	assert.NotEqual(t, 0, res.code)
	assert.Contains(t, res.stderr, "no supported Docker socket")
	assert.Empty(t, g.childEnvs(t, "kind"), "kind was not asked")
}

// TestEveryCurlIgnoresItsConfigFile: curl reads ~/.curlrc (and CURL_HOME) unless -q is its first argument.
// The scratch home already hides it; -q is the second line of defence, and a new curl call without it is
// caught here.
func TestEveryCurlIgnoresItsConfigFile(t *testing.T) {
	t.Parallel()
	call := regexp.MustCompile(`(^|[^A-Za-z0-9_-])curl\s+(\S+)`)
	for _, rel := range []string{"hack/lib.sh", "hack/task.sh", "hack/bedrock-live.sh", "hack/aws.sh"} {
		for i, line := range strings.Split(readRepoFile(t, strings.Split(rel, "/")...), "\n") {
			if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "#") || strings.Contains(line, "require_cmd") || strings.HasPrefix(trimmed, "for ") {
				continue
			}
			if m := call.FindStringSubmatch(line); m != nil && !strings.HasPrefix(m[2], `"`) {
				assert.Equal(t, "-q", m[2], "%s:%d: curl is not called with -q first: %s", rel, i+1, strings.TrimSpace(line))
			}
		}
	}
}

// shortTmp is a private directory with a short path, for a TMPDIR under which a Unix socket is made.
func shortTmp(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "tm")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// leftovers lists what a script left in TMPDIR: the per-user parent directory it makes there (dd.<uid>) is
// not a leftover, what is in it is.
func leftovers(t *testing.T, tmp string) []string {
	t.Helper()
	var left []string
	entries, err := os.ReadDir(tmp)
	require.NoError(t, err)
	for _, e := range entries {
		if e.Name() != "dd."+strconv.Itoa(os.Getuid()) {
			left = append(left, e.Name())
			continue
		}
		inner, innerErr := os.ReadDir(filepath.Join(tmp, e.Name()))
		require.NoError(t, innerErr)
		for _, i := range inner {
			left = append(left, e.Name()+"/"+i.Name())
		}
	}
	return left
}
