package hack_test

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const keyringSecret = "keyring-canary-4c1f"

func keyringProfile(t *testing.T, platform string, secrets map[string]string) *fixture {
	t.Helper()
	f := newFixture(t, "profile.sh")
	f.gitInit(t)
	withSecretScripts(t, f)
	f.trusted(t, "kubectl", kubectlStubBody)
	withProfileTools(t, f)
	withDeploymentFile(t, f)
	f.spy(t, "mktemp", "ls", "cat", "tr", "head", "grep", "dirname", "uname", "sed", "date", "basename")
	f.keyring(t, platform, secrets)
	return f
}

var keyringProfiles = []struct{ profile, secret string }{
	{"anthropic", "ANTHROPIC_API_KEY"},
	{"openrouter", "OPENROUTER_API_KEY"},
}

// keyringProfileFor is keyringProfile for a selection: the stub cluster and the stub Helm answer the same for
// every one, with one model on the mock.
func keyringProfileFor(t *testing.T, _ string, platform string, secrets map[string]string) *fixture {
	t.Helper()
	return keyringProfile(t, platform, secrets)
}

func (f *fixture) everythingChildrenSaw(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	b.WriteString(strings.Join(f.calls(t), "\n"))
	envs, err := filepath.Glob(filepath.Join(f.rec, "childenv-*"))
	require.NoError(t, err)
	for _, e := range envs {
		data, readErr := os.ReadFile(e) //nolint:gosec // the test's own recorder directory
		require.NoError(t, readErr)
		b.Write(data)
	}
	return b.String()
}

func TestKeyringSecretReachesPutSecretOnStdin(t *testing.T) {
	t.Parallel()
	for _, kp := range keyringProfiles {
		for _, platform := range []string{"macos", "linux"} {
			t.Run(kp.profile+" on "+platform, func(t *testing.T) {
				f := keyringProfileFor(t, kp.profile, platform, map[string]string{kp.secret: keyringSecret})
				res := f.run(t, "profile.sh", []string{kp.profile})
				require.Equal(t, 0, res.code, res.stderr)
				stdin, err := os.ReadFile(filepath.Join(f.rec, "secret.stdin"))
				require.NoError(t, err)
				assert.Equal(t, keyringSecret, string(stdin), "the value reaches kubectl on its standard input")
				assert.NotContains(t, f.everythingChildrenSaw(t), keyringSecret, "in no argument and no environment")
				want := "security\tfind-generic-password\t-s\tdrydock\t-a\t" + kp.secret + "\t-w\t" + f.loginKeychain()
				tool := "security"
				if platform == "linux" {
					want = "secret-tool\tlookup\tservice\tdrydock\taccount\t" + kp.secret
					tool = "secret-tool"
				}
				assert.Contains(t, f.calls(t), want)
				assert.Contains(t, f.calls(t), "kubectl\t-n\tdrydock-inference\tcreate\tsecret\tgeneric\t"+kp.profile+"-api-key\t--from-file=Authorization=/dev/stdin\t--dry-run=client\t-o\tyaml",
					"the Secret is named for the profile, under the key Authorization")
				// The keyring tool gets the user's real home and nothing else (the scratch HOME has no keychain
				// search list); on Linux also the session bus at its fixed path.
				envs := f.childEnvs(t, tool)
				require.NotEmpty(t, envs)
				for _, env := range envs {
					assert.Equal(t, f.home, env["HOME"])
					for k := range env {
						switch k {
						case "HOME", "PWD", "OLDPWD", "SHLVL", "_":
						case "DBUS_SESSION_BUS_ADDRESS":
							assert.Equal(t, "linux", platform)
							assert.Equal(t, "unix:path="+filepath.Join(f.runDir, strconv.Itoa(os.Getuid()), "bus"), env[k])
						default:
							t.Errorf("%s got the variable %s", tool, k)
						}
					}
				}
			})
		}
	}
	t.Run("each profile reads only its own entry", func(t *testing.T) {
		f := keyringProfileFor(t, "openrouter", "linux", map[string]string{"ANTHROPIC_API_KEY": keyringSecret})
		res := f.run(t, "profile.sh", []string{"openrouter"})
		assert.Equal(t, 2, res.code, "the Anthropic entry does not start the openrouter profile: %s", res.stderr)
		assert.Contains(t, res.stderr, "OPENROUTER_API_KEY is not in the keyring")
		assert.NotContains(t, strings.Join(f.callsTo(t, "secret-tool"), "\n"), "ANTHROPIC_API_KEY")
	})
}

func TestKeyringMissingEntryExits2WithTheStoreCommand(t *testing.T) {
	t.Parallel()
	for _, kp := range keyringProfiles {
		for platform, want := range map[string]string{
			"macos": `security add-generic-password -s drydock -a ` + kp.secret + ` -T ""`,
			"linux": "secret-tool store --label=drydock-" + kp.secret + " service drydock account " + kp.secret,
		} {
			t.Run(kp.profile+" on "+platform, func(t *testing.T) {
				f := keyringProfileFor(t, kp.profile, platform, nil)
				res := f.run(t, "profile.sh", []string{kp.profile})
				assert.Equal(t, 2, res.code, res.stderr)
				assert.Contains(t, res.stderr, kp.secret+" is not in the keyring")
				assert.Contains(t, res.stderr, "hack/secret.sh set "+kp.secret)
				assert.Contains(t, res.stderr, want)
				assert.Empty(t, f.callsTo(t, "kubectl"), "no cluster call")
				assert.Empty(t, f.callsTo(t, "helm"), "no install")
			})
		}
		t.Run(kp.profile+" on linux without the session bus", func(t *testing.T) {
			f := keyringProfileFor(t, kp.profile, "linux", map[string]string{kp.secret: keyringSecret})
			require.NoError(t, os.Remove(filepath.Join(f.runDir, strconv.Itoa(os.Getuid()), "bus")))
			res := f.run(t, "profile.sh", []string{kp.profile})
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Empty(t, f.callsTo(t, "secret-tool"), "the bus path is fixed and must be a socket: no lookup without it")
		})
	}
}

func TestKeyringIgnoresAnExportedSecretAndWarns(t *testing.T) {
	t.Parallel()
	const exported = "exported-canary-9d2e"
	for _, tc := range []struct {
		name, platform string
		env            []string
	}{
		{"macOS", "macos", []string{"GITHUB_ACTIONS=false"}},
		{"Linux, not in CI", "linux", []string{"GITHUB_ACTIONS=false"}},
		{"GITHUB_ACTIONS true on macOS is not CI", "macos", []string{"GITHUB_ACTIONS=true"}},
		{"GITHUB_ACTIONS yes is not CI", "linux", []string{"GITHUB_ACTIONS=yes"}},
	} {
		for _, kp := range keyringProfiles {
			t.Run(tc.name+": "+kp.profile, func(t *testing.T) {
				t.Parallel()
				f := keyringProfileFor(t, kp.profile, tc.platform, map[string]string{kp.secret: keyringSecret})
				res := f.run(t, "profile.sh", []string{kp.profile}, append(slices.Clone(tc.env), kp.secret+"="+exported)...)
				require.Equal(t, 0, res.code, res.stderr)
				stdin, err := os.ReadFile(filepath.Join(f.rec, "secret.stdin"))
				require.NoError(t, err)
				assert.Equal(t, keyringSecret, string(stdin), "the keyring value is used, not the exported one")
				assert.Contains(t, res.stderr, kp.secret+" is set in your environment and is ignored")
				assert.Contains(t, res.stderr, "hack/secret.sh set "+kp.secret)
				assert.NotContains(t, res.stderr+res.stdout, exported, "the warning names the variable, never the value")
				assert.NotContains(t, f.everythingChildrenSaw(t), exported, "the exported secret reaches no child")
				assert.NotContains(t, f.everythingChildrenSaw(t), keyringSecret)
			})
		}
	}
	for _, kp := range keyringProfiles {
		t.Run("an exported secret with an empty keyring still exits 2: "+kp.profile, func(t *testing.T) {
			t.Parallel()
			f := keyringProfileFor(t, kp.profile, "macos", nil)
			res := f.run(t, "profile.sh", []string{kp.profile}, "GITHUB_ACTIONS=false", kp.secret+"="+exported)
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Empty(t, f.callsTo(t, "kubectl"))
			assert.NotContains(t, res.stderr+f.everythingChildrenSaw(t), exported)
		})
	}
}

func TestKeyringCIReadsTheEnvironmentOnLinuxOnly(t *testing.T) {
	t.Parallel()
	for _, kp := range keyringProfiles {
		t.Run(kp.profile+": Linux with GITHUB_ACTIONS=true", func(t *testing.T) {
			t.Parallel()
			f := keyringProfileFor(t, kp.profile, "linux", map[string]string{kp.secret: "from-the-keyring"})
			res := f.run(t, "profile.sh", []string{kp.profile}, "GITHUB_ACTIONS=true", kp.secret+"=from-ci-env")
			require.Equal(t, 0, res.code, res.stderr)
			stdin, err := os.ReadFile(filepath.Join(f.rec, "secret.stdin"))
			require.NoError(t, err)
			assert.Equal(t, "from-ci-env", string(stdin))
			assert.Empty(t, f.callsTo(t, "secret-tool"), "CI never asks the keyring")
			assert.NotContains(t, f.everythingChildrenSaw(t), "from-ci-env", "not even in CI does a child get it in its environment, except put-secret.sh, which is not a recorded tool")
		})
		t.Run(kp.profile+": macOS with GITHUB_ACTIONS=true reads the keyring", func(t *testing.T) {
			t.Parallel()
			f := keyringProfileFor(t, kp.profile, "macos", map[string]string{kp.secret: "from-the-keyring"})
			res := f.run(t, "profile.sh", []string{kp.profile}, "GITHUB_ACTIONS=true", kp.secret+"=from-ci-env")
			require.Equal(t, 0, res.code, res.stderr)
			stdin, err := os.ReadFile(filepath.Join(f.rec, "secret.stdin"))
			require.NoError(t, err)
			assert.Equal(t, "from-the-keyring", string(stdin), "the CI variable is believed on Linux only")
			assert.NotEmpty(t, f.callsTo(t, "security"))
			assert.NotContains(t, res.stderr, "secrets come from the environment (CI)")
		})
	}
}

// bedrockRefusal are the three fragments of the refusal that the docs quote.
var bedrockRefusal = []string{"does not run on a workstation yet", "aws sts assume-role", "follow-up to PR #12", "use INFERENCE_PROFILE=mock, anthropic or openrouter"}

// TestBedrockRefusesOnAWorkstation: the bedrock profile runs only in CI (Linux with GITHUB_ACTIONS=true), where the
// AWS values come from the environment. Anywhere else profile.sh bedrock and put-aws-secret.sh exit 2 before they
// read the keyring, the values file or the cluster, and the exported values reach nothing.
func TestBedrockRefusesOnAWorkstation(t *testing.T) {
	t.Parallel()
	canaries := []string{"AWS_ACCESS_KEY_ID=canary-id-7e1", "AWS_SECRET_ACCESS_KEY=canary-key-7e1", "AWS_SESSION_TOKEN=canary-token-7e1"}
	for _, name := range []string{"profile.sh bedrock", "put-aws-secret.sh"} {
		sc := secretScriptByName(t, name)
		t.Run(name+": Linux with GITHUB_ACTIONS=true writes the Secret from the environment", func(t *testing.T) {
			f := sc.build(t)
			res := f.run(t, sc.script, sc.args, append(sc.env(f), "KEYRING_PLATFORM=linux", "GITHUB_ACTIONS=true")...)
			require.Equal(t, 0, res.code, res.stderr)
			manifest, err := os.ReadFile(filepath.Join(f.rec, "apply.stdin"))
			require.NoError(t, err)
			assert.Contains(t, string(manifest), "kind: Secret")
			assert.NotContains(t, res.stderr, bedrockRefusal[0])
		})
		for _, tc := range []struct{ label, platform, actions string }{
			{"macOS", "macos", "false"},
			{"Linux, not in CI", "linux", "false"},
			{"macOS with the CI variable set", "macos", "true"},
			{"Linux with GITHUB_ACTIONS=yes", "linux", "yes"},
		} {
			t.Run(name+": "+tc.label+" refuses before anything runs", func(t *testing.T) {
				f := sc.build(t)
				f.keyring(t, tc.platform, map[string]string{"AWS_ACCESS_KEY_ID": "kr-id", "AWS_SECRET_ACCESS_KEY": "kr-key", "AWS_SESSION_TOKEN": "kr-token"})
				env := append(slices.Clone(canaries), "DRYDOCK_VALUES="+filepath.Join(f.rec, "missing-values.yaml"),
					"KEYRING_PLATFORM="+tc.platform, "GITHUB_ACTIONS="+tc.actions)
				res := f.run(t, sc.script, sc.args, env...)
				assert.Equal(t, 2, res.code, res.stderr)
				for _, fragment := range bedrockRefusal {
					assert.Contains(t, res.stderr, fragment)
				}
				assert.Empty(t, f.calls(t), "no security, secret-tool, kubectl or helm call")
				assert.Empty(t, f.childEnvs(t, "kind"), "kind never ran")
				assert.NotContains(t, res.stderr, "missing-values.yaml", "the values file is not looked at")
				saw := res.stdout + res.stderr + f.everythingChildrenSaw(t)
				for _, kv := range canaries {
					_, value, _ := strings.Cut(kv, "=")
					assert.NotContains(t, saw, value)
				}
			})
		}
	}
}

// TestIgnoredSecretWarning: an exported secret is ignored away from CI. The warning tells the user to store
// ANTHROPIC_API_KEY or OPENROUTER_API_KEY in the keyring; any other name is read from the environment only in
// CI, and the warning says that instead of a store command that would fail.
func TestIgnoredSecretWarning(t *testing.T) {
	t.Parallel()
	for _, platform := range []string{"macos", "linux"} {
		t.Run(platform+": ANTHROPIC_API_KEY names the store command", func(t *testing.T) {
			t.Parallel()
			f := keyringProfile(t, platform, map[string]string{"ANTHROPIC_API_KEY": keyringSecret})
			res := f.run(t, "profile.sh", []string{"anthropic"}, "ANTHROPIC_API_KEY=exported-canary")
			require.Equal(t, 0, res.code, res.stderr)
			assert.Contains(t, res.stderr, "warning: ANTHROPIC_API_KEY is set in your environment and is ignored: unset it and store it in the keyring: hack/secret.sh set ANTHROPIC_API_KEY")
		})
		t.Run(platform+": OPENROUTER_API_KEY names the store command, whichever profile runs", func(t *testing.T) {
			t.Parallel()
			for _, profile := range []string{"mock", "anthropic", "openrouter"} {
				f := keyringProfileFor(t, profile, platform, map[string]string{"ANTHROPIC_API_KEY": keyringSecret, "OPENROUTER_API_KEY": keyringSecret})
				res := f.run(t, "profile.sh", []string{profile}, "OPENROUTER_API_KEY=exported-canary")
				require.Equal(t, 0, res.code, "%s: %s", profile, res.stderr)
				assert.Contains(t, res.stderr, "warning: OPENROUTER_API_KEY is set in your environment and is ignored: unset it and store it in the keyring: hack/secret.sh set OPENROUTER_API_KEY", profile)
				assert.NotContains(t, res.stderr+f.everythingChildrenSaw(t), "exported-canary", profile)
			}
		})
		t.Run(platform+": AWS_ACCESS_KEY_ID is CI only", func(t *testing.T) {
			t.Parallel()
			f := keyringProfile(t, platform, nil)
			res := f.run(t, "profile.sh", []string{"mock"}, "AWS_ACCESS_KEY_ID=exported-canary")
			require.Equal(t, 0, res.code, res.stderr)
			assert.Contains(t, res.stderr, "warning: AWS_ACCESS_KEY_ID is set in your environment and is ignored: it is read from the environment only in CI")
			assert.NotContains(t, res.stderr, "secret.sh set")
			assert.NotContains(t, res.stderr+f.everythingChildrenSaw(t), "exported-canary")
		})
	}
}

// keyringSecretNames are the two names secret.sh accepts.
var keyringSecretNames = []string{"ANTHROPIC_API_KEY", "OPENROUTER_API_KEY"}

func TestSecretHelper(t *testing.T) {
	t.Parallel()
	const usage = "usage: secret.sh set|check|delete ANTHROPIC_API_KEY|OPENROUTER_API_KEY"
	newHelper := func(t *testing.T, platform string, secrets map[string]string) *fixture {
		t.Helper()
		f := newFixture(t, "secret.sh")
		f.keyring(t, platform, secrets)
		return f
	}
	t.Run("check prints present or absent and never the value", func(t *testing.T) {
		for _, name := range keyringSecretNames {
			for _, platform := range []string{"macos", "linux"} {
				f := newHelper(t, platform, map[string]string{name: keyringSecret})
				res := f.run(t, "secret.sh", []string{"check", name})
				assert.Equal(t, 0, res.code, res.stderr)
				assert.Equal(t, "present\n", res.stdout)
				assert.NotContains(t, res.stdout+res.stderr, keyringSecret)
				f = newHelper(t, platform, nil)
				res = f.run(t, "secret.sh", []string{"check", name})
				assert.Equal(t, 1, res.code, res.stderr)
				assert.Equal(t, "absent\n", res.stdout)
			}
		}
	})
	t.Run("each name is its own entry", func(t *testing.T) {
		for _, platform := range []string{"macos", "linux"} {
			f := newHelper(t, platform, map[string]string{"ANTHROPIC_API_KEY": keyringSecret})
			res := f.run(t, "secret.sh", []string{"check", "OPENROUTER_API_KEY"})
			assert.Equal(t, 1, res.code, "%s: %s", platform, res.stderr)
			assert.Equal(t, "absent\n", res.stdout)
		}
	})
	t.Run("set on macOS stores it with an empty trusted-application list", func(t *testing.T) {
		for _, name := range keyringSecretNames {
			f := newHelper(t, "macos", nil)
			writeFile(t, filepath.Join(f.rec, "tty"), keyringSecret+"\n", 0o600)
			res := f.run(t, "secret.sh", []string{"set", name})
			require.Equal(t, 0, res.code, res.stderr)
			// The command goes to security -i on its standard input (security's own prompt cannot be combined
			// with a keychain operand), so the argument list is -i and the command is what security read.
			assert.Contains(t, f.calls(t), "security\t-i")
			stdin, err := os.ReadFile(filepath.Join(f.kr, "security.stdin"))
			require.NoError(t, err)
			assert.Contains(t, string(stdin), `add-generic-password -s drydock -a `+name+` -T "" -X `, "-T followed by an empty string")
			assert.NotContains(t, string(stdin), " -U ", "an existing item is deleted first: -U would keep its old trust list")
			assert.True(t, strings.HasSuffix(strings.TrimSpace(string(stdin)), `"`+f.loginKeychain()+`"`), "the login keychain file is named: %s", stdin)
			assert.NotContains(t, string(stdin), keyringSecret, "the value is hex on the standard input, never plain")
			assert.NotContains(t, f.everythingChildrenSaw(t), keyringSecret, "in no argument and no environment")
			stored, err := os.ReadFile(filepath.Join(f.kr, "store", name)) //nolint:gosec // the test's own keyring directory
			require.NoError(t, err)
			assert.Equal(t, keyringSecret, string(stored), "the hex decodes to what was typed")
			assert.Contains(t, f.calls(t), "security\tdelete-generic-password\t-s\tdrydock\t-a\t"+name+"\t"+f.loginKeychain())
		}
	})
	t.Run("set on Linux pipes it to secret-tool on standard input", func(t *testing.T) {
		for _, name := range keyringSecretNames {
			f := newHelper(t, "linux", nil)
			writeFile(t, filepath.Join(f.rec, "tty"), keyringSecret+"\n", 0o600)
			res := f.run(t, "secret.sh", []string{"set", name})
			require.Equal(t, 0, res.code, res.stderr)
			assert.Contains(t, f.calls(t), "secret-tool\tstore\t--label=drydock-"+name+"\tservice\tdrydock\taccount\t"+name)
			stored, err := os.ReadFile(filepath.Join(f.kr, "store", name)) //nolint:gosec // the test's own keyring directory
			require.NoError(t, err)
			assert.Equal(t, keyringSecret, string(stored), "the value arrived on standard input")
			assert.NotContains(t, f.everythingChildrenSaw(t), keyringSecret, "in no argument and no environment")
			assert.NotContains(t, res.stdout+res.stderr, keyringSecret)
		}
	})
	t.Run("set without a terminal or with an empty value stores nothing", func(t *testing.T) {
		for _, name := range keyringSecretNames {
			f := newHelper(t, "macos", nil)
			res := f.run(t, "secret.sh", []string{"set", name})
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, "needs a terminal")
			writeFile(t, filepath.Join(f.rec, "tty"), "\n", 0o600)
			res = f.run(t, "secret.sh", []string{"set", name})
			assert.Equal(t, 1, res.code, res.stderr)
			assert.NoFileExists(t, filepath.Join(f.kr, "store", name))
			assert.NoFileExists(t, filepath.Join(f.kr, "security.stdin"))
		}
	})
	t.Run("a presence check never asks the keychain for the value", func(t *testing.T) {
		for _, name := range keyringSecretNames {
			f := newHelper(t, "macos", map[string]string{name: keyringSecret})
			res := f.run(t, "secret.sh", []string{"check", name})
			require.Equal(t, 0, res.code, res.stderr)
			assert.NotContains(t, strings.Join(f.calls(t), "\n"), "\t-w", "check is a presence test: no -w, so no keychain prompt")
		}
	})
	t.Run("delete removes the entry", func(t *testing.T) {
		for _, name := range keyringSecretNames {
			for _, platform := range []string{"macos", "linux"} {
				f := newHelper(t, platform, map[string]string{name: keyringSecret})
				want := "secret-tool\tclear\tservice\tdrydock\taccount\t" + name
				if platform == "macos" {
					want = "security\tdelete-generic-password\t-s\tdrydock\t-a\t" + name + "\t" + f.loginKeychain()
				}
				res := f.run(t, "secret.sh", []string{"delete", name})
				require.Equal(t, 0, res.code, res.stderr)
				assert.Contains(t, f.calls(t), want)
				assert.NoFileExists(t, filepath.Join(f.kr, "store", name))
			}
		}
	})
	t.Run("delete leaves the other entry", func(t *testing.T) {
		f := newHelper(t, "linux", map[string]string{"ANTHROPIC_API_KEY": keyringSecret, "OPENROUTER_API_KEY": keyringSecret})
		res := f.run(t, "secret.sh", []string{"delete", "OPENROUTER_API_KEY"})
		require.Equal(t, 0, res.code, res.stderr)
		assert.NoFileExists(t, filepath.Join(f.kr, "store", "OPENROUTER_API_KEY"))
		assert.FileExists(t, filepath.Join(f.kr, "store", "ANTHROPIC_API_KEY"))
	})
	t.Run("usage errors exit 2 before any tool", func(t *testing.T) {
		f := newHelper(t, "macos", nil)
		writeFile(t, filepath.Join(f.rec, "tty"), keyringSecret+"\n", 0o600)
		cases := [][]string{nil, {"set"}, {"get", "ANTHROPIC_API_KEY"}, {"get", "OPENROUTER_API_KEY"}, {"set", "PATH"}, {"set", "ANTHROPIC_API_KEY", "x"},
			{"set", "OPENROUTER_API_KEY", "x"}, {"check", "../x"}, {"set", "OPENROUTER_API_KEY2"}, {"set", "openrouter_api_key"}, {"check", "OPENROUTER_API_KEY "},
			{"set", "OPENROUTER_API_KEY=x"}, {"delete", "ANTHROPIC_API_KEY|OPENROUTER_API_KEY"}}
		for _, action := range []string{"set", "check", "delete"} {
			for _, name := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN"} {
				cases = append(cases, []string{action, name})
			}
		}
		for _, args := range cases {
			res := f.run(t, "secret.sh", args)
			assert.Equal(t, 2, res.code, "%v: %s", args, res.stderr)
			assert.Contains(t, res.stderr, usage, "%v", args)
		}
		assert.Empty(t, f.calls(t))
		assert.NoFileExists(t, filepath.Join(f.kr, "security.stdin"))
	})
}

// The login keychain file is named on every security call, and it must be the user's own regular file:
// a link, a missing file or one others can write is refused before any security call.
func TestKeychainFileIsNamedAndChecked(t *testing.T) {
	t.Parallel()
	t.Run("the path is in every argument list", func(t *testing.T) {
		t.Parallel()
		f := keyringProfile(t, "macos", map[string]string{"ANTHROPIC_API_KEY": keyringSecret})
		res := f.run(t, "profile.sh", []string{"anthropic"})
		require.Equal(t, 0, res.code, res.stderr)
		seen := 0
		for _, call := range f.callsTo(t, "security") {
			seen++
			assert.True(t, strings.HasSuffix(call, "\t"+f.loginKeychain()), "%q names the login keychain", call)
		}
		assert.Positive(t, seen)
	})
	tests := []struct {
		name   string
		mutate func(t *testing.T, f *fixture)
		want   string
	}{
		{"a symlink to another keychain", func(t *testing.T, f *fixture) {
			t.Helper()
			other := filepath.Join(f.rec, "other.keychain-db")
			writeFile(t, other, "k", 0o600)
			require.NoError(t, os.Remove(f.loginKeychain()))
			require.NoError(t, os.Symlink(other, f.loginKeychain()))
		}, "is a symbolic link"},
		{"a missing file", func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, os.Remove(f.loginKeychain()))
		}, "does not exist"},
		{"a directory", func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, os.Remove(f.loginKeychain()))
			require.NoError(t, os.Mkdir(f.loginKeychain(), 0o700))
		}, "is not a regular file"},
		{"a file others can write", func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, os.Chmod(f.loginKeychain(), 0o606)) //nolint:gosec // made unsafe on purpose
		}, "writable by its group or by others"},
		{"a file the group can write", func(t *testing.T, f *fixture) {
			t.Helper()
			require.NoError(t, os.Chmod(f.loginKeychain(), 0o660)) //nolint:gosec // made unsafe on purpose
		}, "writable by its group or by others"},
	}
	for _, tc := range tests {
		t.Run("profile.sh refuses "+tc.name, func(t *testing.T) {
			t.Parallel()
			f := keyringProfile(t, "macos", map[string]string{"ANTHROPIC_API_KEY": keyringSecret})
			tc.mutate(t, f)
			res := f.run(t, "profile.sh", []string{"anthropic"})
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assert.Contains(t, res.stderr, "refusing to use it for the drydock keyring")
			assert.Empty(t, f.callsTo(t, "security"), "no security call")
			assert.Empty(t, f.callsTo(t, "kubectl"))
			assert.NotContains(t, res.stdout+res.stderr, keyringSecret)
		})
		t.Run("secret.sh refuses "+tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "secret.sh")
			f.keyring(t, "macos", map[string]string{"ANTHROPIC_API_KEY": keyringSecret})
			tc.mutate(t, f)
			writeFile(t, filepath.Join(f.rec, "tty"), keyringSecret+"\n", 0o600)
			for _, action := range []string{"set", "check", "delete"} {
				res := f.run(t, "secret.sh", []string{action, "ANTHROPIC_API_KEY"})
				assert.Equal(t, 1, res.code, "%s: %s", action, res.stderr)
				assert.Contains(t, res.stderr, tc.want)
			}
			assert.Empty(t, f.callsTo(t, "security"), "no security call")
		})
	}
	t.Run("Linux needs no keychain", func(t *testing.T) {
		t.Parallel()
		f := keyringProfile(t, "linux", map[string]string{"ANTHROPIC_API_KEY": keyringSecret})
		require.NoFileExists(t, f.loginKeychain())
		res := f.run(t, "profile.sh", []string{"anthropic"})
		assert.Equal(t, 0, res.code, res.stderr)
	})
}

// TestSecretHelperRunsNothingPlanted: secret.sh is where the key is typed. Under a hostile environment and a
// .bin-first PATH full of planted tools it stores the value through the system keyring tool only, which gets
// the user's home and nothing else, and the typed value is in no argument and no child environment.
func TestSecretHelperRunsNothingPlanted(t *testing.T) {
	t.Parallel()
	planted := []string{"security", "secret-tool", "env", "bash", "sh", "cat", "rm", "mkdir", "mktemp", "ls", "find", "tr", "head",
		"printf", "git", "uname", "id", "awk", "sed", "grep", "date", "dirname", "basename", "kubectl", "jq"}
	for _, platform := range []string{"macos", "linux"} {
		t.Run(platform, func(t *testing.T) {
			f := newFixture(t, "secret.sh")
			f.keyring(t, platform, nil)
			for _, name := range planted {
				plant(t, f, name)
			}
			hostile, markers := hostileEnv(t, f)
			env := append(slices.Clone(hostile), "PATH="+filepath.Join(f.root, ".bin")+":"+f.stubs+":"+f.sys, ttyTyped+keyringSecret)
			res := f.runRelative(t, "secret.sh", []string{"set", "ANTHROPIC_API_KEY"}, env...)
			require.Equal(t, 0, res.code, res.stderr)
			stored, err := os.ReadFile(filepath.Join(f.kr, "store", "ANTHROPIC_API_KEY"))
			require.NoError(t, err)
			assert.Equal(t, keyringSecret, string(stored))
			res = f.runRelative(t, "secret.sh", []string{"check", "ANTHROPIC_API_KEY"}, env...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, "present\n", res.stdout)

			for _, m := range markers {
				assert.NoFileExists(t, m, "a planted file ran")
			}
			assert.Empty(t, f.plantedRuns(t), "no planted tool ran")
			assert.NotContains(t, f.everythingChildrenSaw(t), keyringSecret, "in no argument and no environment")
			tool := map[string]string{"macos": "security", "linux": "secret-tool"}[platform]
			envs := f.childEnvs(t, tool)
			require.NotEmpty(t, envs)
			for _, got := range envs {
				assert.Equal(t, f.home, got["HOME"])
				for k := range got {
					switch k {
					case "HOME", "PWD", "OLDPWD", "SHLVL", "_":
					case "DBUS_SESSION_BUS_ADDRESS":
						assert.Equal(t, "linux", platform)
					default:
						t.Errorf("%s got the variable %s", tool, k)
					}
				}
			}
		})
	}
}

func putSecretKeyringFixture(t *testing.T, platform, name string) (*fixture, secretScript) {
	t.Helper()
	f, sc := putSecretFixture(t)
	f.keyring(t, platform, map[string]string{name: keyringSecret})
	sc.args = []string{"ns", "name", "Key", name}
	return f, sc
}

func TestPutSecretReadsTheKeyringBeforeItWritesAnything(t *testing.T) {
	t.Parallel()
	for _, name := range keyringSecretNames {
		for _, platform := range []string{"macos", "linux"} {
			t.Run(platform+": "+name+": the value reaches kubectl on stdin only", func(t *testing.T) {
				f, sc := putSecretKeyringFixture(t, platform, name)
				res := f.run(t, sc.script, sc.args)
				require.Equal(t, 0, res.code, res.stderr)
				stdin, err := os.ReadFile(filepath.Join(f.rec, "secret.stdin"))
				require.NoError(t, err)
				assert.Equal(t, keyringSecret, string(stdin))
				assert.Len(t, f.callsTo(t, "kubectl"), 2, "create, then apply")
				assert.NotContains(t, f.everythingChildrenSaw(t), keyringSecret, "in no argument and no environment")
				assert.NotContains(t, res.stdout+res.stderr, keyringSecret)
			})
		}
	}
	// A denied keychain prompt makes `security` fail after the item was found. The read happens first, so no
	// kubectl process starts: an empty Secret is never applied over a working one.
	t.Run("macos: a denied keychain prompt stops before kubectl runs", func(t *testing.T) {
		f, sc := putSecretKeyringFixture(t, "macos", "ANTHROPIC_API_KEY")
		writeFile(t, filepath.Join(f.kr, "security"), "#!/bin/sh\nREC='"+f.rec+"'\n. \"$REC/rec.sh\"\nrecord \"$@\"\n"+
			`case " $* " in *" -w "*) exit 51 ;; esac
printf 'keychain: item\n'
`, 0o700)
		res := f.run(t, sc.script, sc.args)
		assert.NotEqual(t, 0, res.code, "a failed read is a failed run")
		assert.Contains(t, res.stderr, "ANTHROPIC_API_KEY was not read from the keyring (prompt denied?); nothing changed")
		assert.Contains(t, f.calls(t), "security\tfind-generic-password\t-s\tdrydock\t-a\tANTHROPIC_API_KEY\t-w\t"+f.loginKeychain(), "the read was attempted")
		assert.Empty(t, f.callsTo(t, "kubectl"), "neither create nor apply ran")
		assert.NoFileExists(t, filepath.Join(f.rec, "secret.stdin"))
		assert.NoFileExists(t, filepath.Join(f.rec, "apply.stdin"))
	})
}

// TestCIAnnouncement: CI is the one place a secret is read from the environment, and a
// Linux workstation that has GITHUB_ACTIONS=true set is in it too, so the script says so on stderr, once.
func TestCIAnnouncement(t *testing.T) {
	t.Parallel()
	const announcement = "secrets come from the environment (CI)"
	for _, name := range keyringSecretNames {
		t.Run("CI mode prints it once: "+name, func(t *testing.T) {
			f, sc := putSecretKeyringFixture(t, "linux", name)
			res := f.run(t, sc.script, sc.args, "GITHUB_ACTIONS=true", name+"=from-ci-env")
			require.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, 1, strings.Count(res.stderr, announcement), res.stderr)
			assert.NotContains(t, res.stderr, "from-ci-env")
		})
	}
	for _, tc := range []struct{ name, platform, actions string }{
		{"keyring mode on macOS", "macos", "false"},
		{"keyring mode on Linux", "linux", "false"},
		{"macOS with the CI variable set", "macos", "true"},
	} {
		t.Run(tc.name+" does not print it", func(t *testing.T) {
			f, sc := putSecretKeyringFixture(t, tc.platform, "ANTHROPIC_API_KEY")
			res := f.run(t, sc.script, sc.args, "GITHUB_ACTIONS="+tc.actions)
			require.Equal(t, 0, res.code, res.stderr)
			assert.NotContains(t, res.stderr, announcement)
		})
	}
	t.Run("a script that names no secret does not print it in CI", func(t *testing.T) {
		f := newFixture(t, "secret.sh")
		f.keyring(t, "linux", nil)
		res := f.run(t, "secret.sh", []string{"check", "ANTHROPIC_API_KEY"}, "GITHUB_ACTIONS=true")
		assert.NotContains(t, res.stderr, announcement)
	})
}

// --- a selection of two backends: one read per key -------------------------------------------------------

const (
	keyringAnthropic  = "keyring-anthropic-canary-1a2b"
	keyringOpenRouter = "keyring-openrouter-canary-3c4d"
)

func bothKeys() map[string]string {
	return map[string]string{"ANTHROPIC_API_KEY": keyringAnthropic, "OPENROUTER_API_KEY": keyringOpenRouter}
}

// keyCalls returns the positions in the recorded calls of the lookups of NAME's entry: on macOS the reads of
// the value (security with -w; a presence check has no -w and makes no prompt), on Linux every secret-tool
// lookup (a presence check is one too, so only a count against another run says anything).
func keyCalls(t *testing.T, f *fixture, platform, name string) []int {
	t.Helper()
	var at []int
	for i, call := range f.calls(t) {
		switch {
		case platform == "macos" && strings.HasPrefix(call, "security\tfind-generic-password\t") &&
			strings.Contains(call, "\t-a\t"+name+"\t") && strings.Contains(call, "\t-w\t"):
			at = append(at, i)
		case platform == "linux" && strings.HasPrefix(call, "secret-tool\tlookup\t") && strings.HasSuffix(call, "\taccount\t"+name):
			at = append(at, i)
		}
	}
	return at
}

func callAt(t *testing.T, f *fixture, want string) int {
	t.Helper()
	for i, call := range f.calls(t) {
		if strings.Contains(call, want) {
			return i
		}
	}
	return -1
}

func readSecretFile(t *testing.T, f *fixture, secret string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.rec, "secret-"+secret+".stdin")) //nolint:gosec // the test's own recorder directory
	require.NoError(t, err)
	return string(data)
}

func TestKeyringCombinationReadsEachKeyOnceAndStoresItInItsOwnSecret(t *testing.T) {
	t.Parallel()
	for _, platform := range []string{"macos", "linux"} {
		for _, selection := range []string{"anthropic,openrouter", "openrouter,anthropic"} {
			t.Run(platform+": "+selection, func(t *testing.T) {
				t.Parallel()
				f := keyringProfileFor(t, selection, platform, bothKeys())
				res := f.run(t, "profile.sh", []string{selection})
				require.Equal(t, 0, res.code, res.stderr)
				assert.Equal(t, keyringAnthropic, readSecretFile(t, f, "anthropic-api-key"), "each value reaches its own Secret on stdin")
				assert.Equal(t, keyringOpenRouter, readSecretFile(t, f, "openrouter-api-key"))
				saw := f.everythingChildrenSaw(t)
				for _, value := range []string{keyringAnthropic, keyringOpenRouter} {
					assert.NotContains(t, saw, value, "in no argument and no environment of any child")
					assert.NotContains(t, res.stdout+res.stderr, value)
				}

				anthropicAt := callAt(t, f, "kubectl\t-n\tdrydock-inference\tcreate\tsecret\tgeneric\tanthropic-api-key\t--from-file=Authorization=/dev/stdin")
				openrouterAt := callAt(t, f, "kubectl\t-n\tdrydock-inference\tcreate\tsecret\tgeneric\topenrouter-api-key\t--from-file=Authorization=/dev/stdin")
				helmAt := callAt(t, f, "helm\tupgrade\t")
				require.GreaterOrEqual(t, anthropicAt, 0)
				require.GreaterOrEqual(t, openrouterAt, 0)
				assert.Less(t, anthropicAt, openrouterAt, "the Claude backend's Secret first")
				assert.Less(t, openrouterAt, helmAt, "both Secrets before Helm")

				anthropicReads := keyCalls(t, f, platform, "ANTHROPIC_API_KEY")
				openrouterReads := keyCalls(t, f, platform, "OPENROUTER_API_KEY")
				require.NotEmpty(t, anthropicReads)
				require.NotEmpty(t, openrouterReads)
				assert.Less(t, anthropicReads[0], openrouterReads[0], "Anthropic's key is read first")
				if platform == "macos" {
					assert.Len(t, anthropicReads, 1, "one keychain read, so one prompt, per key")
					assert.Len(t, openrouterReads, 1)
				}
				// No more lookups per key than a selection of that one backend makes (on Linux a presence check is a
				// lookup too, so the count is compared with a run of the single selection).
				for name, single := range map[string]string{"ANTHROPIC_API_KEY": "anthropic", "OPENROUTER_API_KEY": "openrouter"} {
					alone := keyringProfileFor(t, single, platform, bothKeys())
					require.Equal(t, 0, alone.run(t, "profile.sh", []string{single}).code)
					assert.Len(t, keyCalls(t, f, platform, name), len(keyCalls(t, alone, platform, name)), "%s is looked up as often as in the single selection", name)
				}
				assert.NotContains(t, strings.Join(f.callsTo(t, "security"), "\n")+strings.Join(f.callsTo(t, "secret-tool"), "\n"), "AWS_", "no AWS entry")
			})
		}
	}
}

func TestKeyringCombinationWithAMissingEntryExits2BeforeAnyRead(t *testing.T) {
	t.Parallel()
	for _, platform := range []string{"macos", "linux"} {
		for _, tc := range []struct {
			name    string
			secrets map[string]string
			missing []string // every key the keyring lacks, in the order the run names them
			present []string
		}{
			{"the Anthropic entry", map[string]string{"OPENROUTER_API_KEY": keyringOpenRouter}, []string{"ANTHROPIC_API_KEY"}, []string{"OPENROUTER_API_KEY"}},
			{"the OpenRouter entry", map[string]string{"ANTHROPIC_API_KEY": keyringAnthropic}, []string{"OPENROUTER_API_KEY"}, []string{"ANTHROPIC_API_KEY"}},
			{"both entries, in one run", nil, []string{"ANTHROPIC_API_KEY", "OPENROUTER_API_KEY"}, nil},
		} {
			t.Run(platform+": "+tc.name, func(t *testing.T) {
				t.Parallel()
				f := keyringProfileFor(t, "anthropic,openrouter", platform, tc.secrets)
				res := f.run(t, "profile.sh", []string{"anthropic,openrouter"})
				assert.Equal(t, 2, res.code, res.stderr)
				at := -1
				for _, missing := range tc.missing {
					line := missing + " is not in the keyring"
					assert.Equal(t, 1, strings.Count(res.stderr, line), "one line for %s: %s", missing, res.stderr)
					assert.Contains(t, res.stderr, "hack/secret.sh set "+missing)
					assert.Greater(t, strings.Index(res.stderr, line), at, "%s is named after the key before it", missing)
					at = strings.Index(res.stderr, line)
					if platform == "macos" {
						assert.Contains(t, res.stderr, `security add-generic-password -s drydock -a `+missing+` -T ""`)
					} else {
						assert.Contains(t, res.stderr, "secret-tool store --label=drydock-"+missing+" service drydock account "+missing)
					}
				}
				for _, present := range tc.present {
					assert.NotContains(t, res.stderr, present+" is not in the keyring", "a key the keyring holds is not reported")
				}
				if platform == "macos" {
					assert.NotContains(t, strings.Join(f.calls(t), "\n"), "\t-w\t", "no value was read: a presence check never makes the keychain ask")
				}
				assert.Empty(t, f.callsTo(t, "kubectl"), "no cluster call")
				assert.Empty(t, f.callsTo(t, "helm"), "no install")
				assert.NoFileExists(t, filepath.Join(f.rec, "secret.stdin"), "no value reached kubectl")
				assert.NotContains(t, res.stderr, "keychain prompt", "no prompt was announced for a run that reads nothing")
				assert.NotContains(t, res.stdout+res.stderr+f.everythingChildrenSaw(t), keyringAnthropic)
				assert.NotContains(t, res.stdout+res.stderr+f.everythingChildrenSaw(t), keyringOpenRouter)
			})
		}
	}
}

// TestKeyringNoReadWhenASelfHostedSecretIsMissing: the Secret a selfhosted provider names is looked up before the
// stores, so a run that is refused for it never makes the keychain ask.
func TestKeyringNoReadWhenASelfHostedSecretIsMissing(t *testing.T) {
	t.Parallel()
	const dryRun = `{"chart":{"values":{"providers":{"mock":{"type":"mock"}},"models":{}}},"config":{"providers":` +
		`{"local":{"type":"selfhosted","secretRef":{"name":"local-model-key"}}},"models":{"local-coder":{"provider":"local"}}}}`
	for _, platform := range []string{"macos", "linux"} {
		t.Run(platform, func(t *testing.T) {
			t.Parallel()
			f := keyringProfileFor(t, "anthropic,openrouter", platform, bothKeys())
			f.trusted(t, "helm", `case "$*" in
  "get values "*) printf '%s\n' null ;;
  "install drydock "*) printf '%s\n' '`+dryRun+`' ;;
esac
exit 0`)
			res := f.run(t, "profile.sh", []string{"anthropic,openrouter"})
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Contains(t, res.stderr, "the Secret local-model-key, which a selfhosted provider names, does not exist")
			assert.Contains(t, f.calls(t), "kubectl\t-n\tdrydock-inference\tget\tsecret\tlocal-model-key\t--ignore-not-found\t-o\tname")
			assert.NotContains(t, res.stderr, "keychain prompt")
			assert.NoFileExists(t, filepath.Join(f.rec, "secret.stdin"), "no value reached kubectl")
			assert.NoFileExists(t, filepath.Join(f.rec, "apply.stdin"), "no Namespace")
			if platform == "macos" {
				assert.NotContains(t, strings.Join(f.calls(t), "\n"), "\t-w\t", "no value was read")
			}
		})
	}
}

// denyKeychainRead makes the fixture's security fail, as a denied prompt does, when it is asked for the value
// (-w) of NAME. A presence check (no -w) still answers.
func denyKeychainRead(t *testing.T, f *fixture, name string) {
	t.Helper()
	path := filepath.Join(f.kr, "security")
	data, err := os.ReadFile(path) //nolint:gosec // the test's own recorder directory
	require.NoError(t, err)
	const anchor = "case \"$1\" in\n  find-generic-password)"
	require.Contains(t, string(data), anchor)
	deny := "case \" $* \" in *\" -a " + name + " -w \"*) exit 51 ;; esac\n"
	writeFile(t, path, strings.Replace(string(data), anchor, deny+anchor, 1), 0o700)
}

func TestKeyringCombinationADeniedPromptStopsBeforeHelm(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, denied, wantStored, wantNotStored string
	}{
		{"the second prompt", "OPENROUTER_API_KEY", "anthropic-api-key", "openrouter-api-key"},
		{"the first prompt", "ANTHROPIC_API_KEY", "", "anthropic-api-key"},
	} {
		t.Run("macos: "+tc.name+" is denied", func(t *testing.T) {
			t.Parallel()
			f := keyringProfileFor(t, "anthropic,openrouter", "macos", bothKeys())
			denyKeychainRead(t, f, tc.denied)
			res := f.run(t, "profile.sh", []string{"anthropic,openrouter"})
			assert.NotEqual(t, 0, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.denied+" was not read from the keyring (prompt denied?); nothing changed")
			assert.Contains(t, res.stderr, "storing the Secret "+tc.wantNotStored+" failed; that Secret was not changed and the Helm release was not changed",
				"the Secret whose prompt was denied is named as the one that was not changed")
			assert.False(t, slices.ContainsFunc(f.callsTo(t, "helm"), func(c string) bool { return strings.HasPrefix(c, "helm\tupgrade") }),
				"the upgrade never ran: only the read of the release and the offline dry run, which come before the keyring, did")
			assert.NotContains(t, res.stderr, " ready")
			assert.Contains(t, f.calls(t), "security\tfind-generic-password\t-s\tdrydock\t-a\t"+tc.denied+"\t-w\t"+f.loginKeychain(), "the read was attempted")
			assert.NoFileExists(t, filepath.Join(f.rec, "secret-"+tc.wantNotStored+".stdin"), "no Secret is written from a read that failed")
			if tc.wantStored != "" {
				assert.Equal(t, keyringAnthropic, readSecretFile(t, f, tc.wantStored), "the first Secret was rewritten with the keyring's value")
				assert.Contains(t, res.stderr, "; rewritten earlier in this run with the current value of its key: "+tc.wantStored,
					"the Secret stored first is the one the line says was rewritten, so the two lines do not conflict")
				assert.NotContains(t, res.stderr, "rewritten earlier in this run with the current value of its key: "+tc.wantNotStored)
			} else {
				assert.NotContains(t, res.stderr, "rewritten earlier in this run")
			}
			assert.NotContains(t, f.everythingChildrenSaw(t), keyringOpenRouter)
		})
	}
}

// refuseSecret makes the fixture's kubectl fail with status 7, as an API server that refuses the write does, when it
// is asked to apply the Secret NAME, and append a line to the file "refused" each time. Every other call answers as
// before.
func refuseSecret(t *testing.T, f *fixture, name string) {
	t.Helper()
	const create, apply = `echo "kind: Secret" ;;`, `*"apply --server-side"*) cat >> "$REC/apply.stdin" ;;`
	require.Equal(t, 1, strings.Count(kubectlStubBody, create))
	require.Equal(t, 1, strings.Count(kubectlStubBody, apply))
	f.trusted(t, "kubectl", strings.NewReplacer(
		create, `printf 'kind: Secret\nmetadata:\n  name: %s\n' "$secret" ;;`,
		apply, `*"apply --server-side"*)
    manifest="$(cat)"
    case "$manifest" in *"kind: Secret"*"name: `+name+`"*) echo "`+name+`" >> "$REC/refused"; echo "stub: refused" >&2; exit 7 ;; esac
    printf '%s\n' "$manifest" >> "$REC/apply.stdin" ;;`).Replace(kubectlStubBody))
}

// TestAFailedStoreStopsBeforeHelm: a Secret the cluster refuses ends the run before the upgrade, with the status of
// the store that failed, and the message names that Secret and the one written before it, if any. CI is the one
// place bedrock runs, so the keys come from the environment here.
func TestAFailedStoreStopsBeforeHelm(t *testing.T) {
	t.Parallel()
	keys := []string{"GITHUB_ACTIONS=true", "AWS_ACCESS_KEY_ID=canary-id-5e1", "AWS_SECRET_ACCESS_KEY=canary-key-5e1",
		"AWS_SESSION_TOKEN=canary-token-5e1", "OPENROUTER_API_KEY=canary-openrouter-5e1"}
	const rewritten = "; rewritten earlier in this run with the current value of its key: "
	for _, tc := range []struct{ selection, refused, stored, notReached string }{
		{"bedrock", "bedrock-credentials", "", ""},
		{"openrouter", "openrouter-api-key", "", ""},
		{"bedrock,openrouter", "bedrock-credentials", "", "openrouter-api-key"},
		{"bedrock,openrouter", "openrouter-api-key", "bedrock-credentials", ""},
	} {
		t.Run(tc.selection+" with "+tc.refused+" refused", func(t *testing.T) {
			t.Parallel()
			f := keyringProfileFor(t, tc.selection, "linux", nil)
			refuseSecret(t, f, tc.refused)
			res := f.run(t, "profile.sh", []string{tc.selection}, keys...)
			assert.Equal(t, 7, res.code, "the status of the store that failed: %s", res.stderr)
			line := "storing the Secret " + tc.refused + " failed; that Secret was not changed and the Helm release was not changed"
			if tc.stored != "" {
				line += rewritten + tc.stored
			}
			assert.Contains(t, res.stderr, line+"\n", "the whole line")
			assert.Equal(t, 1, strings.Count(res.stderr, "storing the Secret "), "nothing is stored after a failure: %s", res.stderr)
			refused, err := os.ReadFile(filepath.Join(f.rec, "refused"))
			require.NoError(t, err)
			assert.Equal(t, tc.refused+"\n", string(refused), "the write was tried once")
			if tc.stored != "" {
				applied, err := os.ReadFile(filepath.Join(f.rec, "apply.stdin"))
				require.NoError(t, err)
				assert.Contains(t, string(applied), "name: "+tc.stored, "the first Secret was written")
			}
			if tc.notReached != "" {
				assert.NoFileExists(t, filepath.Join(f.rec, "secret-"+tc.notReached+".stdin"), "the second key is not read")
			}
			assert.False(t, slices.ContainsFunc(f.callsTo(t, "helm"), func(c string) bool { return strings.HasPrefix(c, "helm\tupgrade") }),
				"the upgrade never ran")
			assert.NotContains(t, res.stdout+res.stderr+strings.Join(f.calls(t), "\n"), "canary-")
		})
	}
}

// TestKeyringCombinationStopsOnAnUnsafeKeychain: a combination reports every missing key (exit 2), but a check that
// fails for another reason ends the run at once with its own status, before the second key.
func TestKeyringCombinationStopsOnAnUnsafeKeychain(t *testing.T) {
	t.Parallel()
	f := keyringProfileFor(t, "anthropic,openrouter", "macos", nil)
	require.NoError(t, os.Chmod(f.loginKeychain(), 0o606)) //nolint:gosec // made unsafe on purpose
	res := f.run(t, "profile.sh", []string{"anthropic,openrouter"})
	assert.Equal(t, 1, res.code, res.stderr)
	assert.Equal(t, 1, strings.Count(res.stderr, "refusing to use it for the drydock keyring"), "said once, not once per key: %s", res.stderr)
	assert.NotContains(t, res.stderr, "is not in the keyring", "an unsafe keychain is not a missing key")
	assert.Empty(t, f.callsTo(t, "security"), "the keychain is not asked")
	assert.Empty(t, f.callsTo(t, "kubectl"), "no cluster call")
	assert.Empty(t, f.callsTo(t, "helm"), "no install")
}

// TestKeyringBedrockCombinationRefusesOnAWorkstation: bedrock,openrouter is accepted by the grammar and refuses
// exactly as bedrock does, before the keyring, the values file and the cluster.
func TestKeyringBedrockCombinationRefusesOnAWorkstation(t *testing.T) {
	t.Parallel()
	canaries := []string{"AWS_ACCESS_KEY_ID=canary-id-9f2", "AWS_SECRET_ACCESS_KEY=canary-key-9f2", "AWS_SESSION_TOKEN=canary-token-9f2"}
	for _, selection := range []string{"bedrock,openrouter", "openrouter,bedrock"} {
		for _, tc := range []struct{ label, platform, actions string }{
			{"macOS", "macos", "false"},
			{"Linux, not in CI", "linux", "false"},
			{"macOS with the CI variable set", "macos", "true"},
			{"Linux with GITHUB_ACTIONS=yes", "linux", "yes"},
		} {
			t.Run(selection+": "+tc.label, func(t *testing.T) {
				t.Parallel()
				secrets := bothKeys()
				secrets["AWS_ACCESS_KEY_ID"], secrets["AWS_SECRET_ACCESS_KEY"], secrets["AWS_SESSION_TOKEN"] = "kr-id", "kr-key", "kr-token"
				f := keyringProfileFor(t, selection, tc.platform, secrets)
				env := append(slices.Clone(canaries), "OPENROUTER_API_KEY=exported-openrouter-9f2", "DRYDOCK_VALUES="+filepath.Join(f.rec, "missing-values.yaml"),
					"KEYRING_PLATFORM="+tc.platform, "GITHUB_ACTIONS="+tc.actions)
				res := f.run(t, "profile.sh", []string{selection}, env...)
				assert.Equal(t, 2, res.code, res.stderr)
				for _, fragment := range bedrockRefusal {
					assert.Contains(t, res.stderr, fragment)
				}
				assert.Empty(t, f.calls(t), "no security, secret-tool, kubectl or helm call")
				assert.Empty(t, f.childEnvs(t, "kind"), "kind never ran")
				assert.NotContains(t, res.stderr, "missing-values.yaml", "the values file is not looked at")
				assert.NotContains(t, res.stderr, "keychain prompt", "no read was announced")
				saw := res.stdout + res.stderr + f.everythingChildrenSaw(t)
				for _, kv := range append(slices.Clone(canaries), "x=exported-openrouter-9f2") {
					_, value, _ := strings.Cut(kv, "=")
					assert.NotContains(t, saw, value)
				}
			})
		}
	}
}

// TestKeyringRefusedSelectionsTouchNothing: a selection the script refuses makes no keyring, cluster or Helm
// call, on either platform, with both keys in the keyring.
func TestKeyringRefusedSelectionsTouchNothing(t *testing.T) {
	t.Parallel()
	for _, platform := range []string{"macos", "linux"} {
		for _, tc := range []struct{ selection, want string }{
			{"anthropic,bedrock", "both serve the Claude names"},
			{"mock,anthropic", "a selection names at most one of mock, anthropic and bedrock"},
			{"mock,openrouter", "openrouter alone already serves the Claude names from the mock"},
			{"anthropic,anthropic", "usage: profile.sh mock|anthropic|bedrock|openrouter|anthropic,openrouter|bedrock,openrouter"},
			{"anthropic,", "usage: profile.sh"},
			{"anthropic, openrouter", "usage: profile.sh"},
			{"nope", "usage: profile.sh"},
		} {
			t.Run(platform+": "+tc.selection, func(t *testing.T) {
				t.Parallel()
				f := keyringProfileFor(t, "anthropic,openrouter", platform, bothKeys())
				res := f.run(t, "profile.sh", []string{tc.selection})
				assert.Equal(t, 2, res.code, res.stderr)
				assert.Contains(t, res.stderr, tc.want)
				assert.Empty(t, f.calls(t), "no security, secret-tool, kubectl or helm call")
				assert.NotContains(t, res.stderr, "keychain prompt")
				assert.NotContains(t, res.stdout+res.stderr+f.everythingChildrenSaw(t), keyringAnthropic)
			})
		}
	}
}

// TestKeyringLine: off CI the script says, before the first read, which keys it will read and how many prompts to
// expect (the prompts look alike, so a further one is one to deny). A selection that reads nothing, and CI, say
// nothing.
func TestKeyringLine(t *testing.T) {
	t.Parallel()
	keyringLineOf := func(stderr string) string {
		for _, line := range strings.Split(stderr, "\n") {
			if strings.Contains(line, "from the keyring") {
				return line
			}
		}
		return ""
	}
	for _, platform := range []string{"macos", "linux"} {
		for _, tc := range []struct {
			selection string
			want      []string
			wantNot   []string
		}{
			{"anthropic,openrouter", []string{"ANTHROPIC_API_KEY, OPENROUTER_API_KEY from the keyring", "expect 2 keychain prompts", "never Always Allow"}, nil},
			{"openrouter,anthropic", []string{"ANTHROPIC_API_KEY, OPENROUTER_API_KEY from the keyring", "expect 2 keychain prompts"}, nil},
			{"anthropic", []string{"ANTHROPIC_API_KEY from the keyring", "expect 1 keychain prompt "}, []string{"OPENROUTER_API_KEY", "keychain prompts"}},
			{"openrouter", []string{"OPENROUTER_API_KEY from the keyring", "expect 1 keychain prompt "}, []string{"ANTHROPIC_API_KEY", "keychain prompts"}},
		} {
			t.Run(platform+": "+tc.selection+" says what it will read", func(t *testing.T) {
				t.Parallel()
				f := keyringProfileFor(t, tc.selection, platform, bothKeys())
				res := f.run(t, "profile.sh", []string{tc.selection})
				require.Equal(t, 0, res.code, res.stderr)
				assert.Equal(t, 1, strings.Count(res.stderr, "from the keyring"), "one line, once: %s", res.stderr)
				line := keyringLineOf(res.stderr)
				for _, want := range tc.want {
					assert.Contains(t, line, want)
				}
				for _, not := range tc.wantNot {
					assert.NotContains(t, line, not)
				}
				assert.NotContains(t, line, keyringAnthropic)
				assert.NotContains(t, line, keyringOpenRouter)
			})
		}
		t.Run(platform+": mock reads nothing and says nothing", func(t *testing.T) {
			t.Parallel()
			f := keyringProfileFor(t, "mock", platform, bothKeys())
			res := f.run(t, "profile.sh", []string{"mock"})
			require.Equal(t, 0, res.code, res.stderr)
			assert.NotContains(t, res.stderr, "from the keyring")
			assert.NotContains(t, res.stderr, "keychain prompt")
			assert.Empty(t, f.callsTo(t, "security"))
			assert.Empty(t, f.callsTo(t, "secret-tool"))
		})
	}
	t.Run("CI reads the environment and says nothing about a keyring", func(t *testing.T) {
		t.Parallel()
		f := keyringProfileFor(t, "anthropic,openrouter", "linux", bothKeys())
		res := f.run(t, "profile.sh", []string{"anthropic,openrouter"}, "GITHUB_ACTIONS=true", "ANTHROPIC_API_KEY=from-ci-anthropic", "OPENROUTER_API_KEY=from-ci-openrouter")
		require.Equal(t, 0, res.code, res.stderr)
		assert.NotContains(t, res.stderr, "from the keyring")
		assert.NotContains(t, res.stderr, "keychain prompt")
		assert.Empty(t, f.callsTo(t, "secret-tool"), "CI never asks the keyring")
		assert.Equal(t, "from-ci-anthropic", readSecretFile(t, f, "anthropic-api-key"), "each key reaches its own Secret from the environment")
		assert.Equal(t, "from-ci-openrouter", readSecretFile(t, f, "openrouter-api-key"))
		assert.NotContains(t, f.everythingChildrenSaw(t), "from-ci-anthropic")
		assert.NotContains(t, f.everythingChildrenSaw(t), "from-ci-openrouter")
		assert.NotContains(t, res.stderr, "from-ci-")
	})
}

// TestKeyringCombinationIgnoresExportedKeysAndWarnsOfBoth: away from CI the exported keys are ignored, each
// with its own warning.
func TestKeyringCombinationIgnoresExportedKeysAndWarnsOfBoth(t *testing.T) {
	t.Parallel()
	for _, platform := range []string{"macos", "linux"} {
		t.Run(platform, func(t *testing.T) {
			t.Parallel()
			f := keyringProfileFor(t, "anthropic,openrouter", platform, bothKeys())
			res := f.run(t, "profile.sh", []string{"anthropic,openrouter"}, "ANTHROPIC_API_KEY=exported-a-5e6f", "OPENROUTER_API_KEY=exported-o-5e6f")
			require.Equal(t, 0, res.code, res.stderr)
			for _, name := range keyringSecretNames {
				assert.Contains(t, res.stderr, "warning: "+name+" is set in your environment and is ignored: unset it and store it in the keyring: hack/secret.sh set "+name)
			}
			assert.Equal(t, keyringAnthropic, readSecretFile(t, f, "anthropic-api-key"), "the keyring value is used, not the exported one")
			assert.Equal(t, keyringOpenRouter, readSecretFile(t, f, "openrouter-api-key"))
			assert.NotContains(t, res.stderr+f.everythingChildrenSaw(t), "exported-a-5e6f")
			assert.NotContains(t, res.stderr+f.everythingChildrenSaw(t), "exported-o-5e6f")
		})
	}
}
