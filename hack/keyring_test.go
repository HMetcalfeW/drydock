package hack_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const keyringSecret = "keyring-canary-4c1f"

// keyringProfile is profile.sh with the keyring tools of platform holding secrets.
func keyringProfile(t *testing.T, platform string, secrets map[string]string) *fixture {
	t.Helper()
	f := newFixture(t, "profile.sh")
	f.gitInit(t)
	withSecretScripts(t, f)
	f.trusted(t, "kubectl", kubectlStubBody)
	f.trusted(t, "helm", "exit 0")
	f.spy(t, "mktemp", "ls", "cat", "tr", "head", "grep", "dirname", "uname", "sed", "date", "basename")
	f.keyring(t, platform, secrets)
	return f
}

// everythingChildrenSaw is the text of every recorded argv line and every environment a child dumped.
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
	for _, platform := range []string{"macos", "linux"} {
		t.Run(platform, func(t *testing.T) {
			f := keyringProfile(t, platform, map[string]string{"ANTHROPIC_API_KEY": keyringSecret})
			res := f.run(t, "profile.sh", []string{"anthropic"})
			require.Equal(t, 0, res.code, res.stderr)
			stdin, err := os.ReadFile(filepath.Join(f.rec, "secret.stdin"))
			require.NoError(t, err)
			assert.Equal(t, keyringSecret, string(stdin), "the value reaches kubectl on its standard input")
			assert.NotContains(t, f.everythingChildrenSaw(t), keyringSecret, "in no argument and no environment")
			want := "security\tfind-generic-password\t-s\tdrydock\t-a\tANTHROPIC_API_KEY\t-w\t" + f.loginKeychain()
			tool := "security"
			if platform == "linux" {
				want = "secret-tool\tlookup\tservice\tdrydock\taccount\tANTHROPIC_API_KEY"
				tool = "secret-tool"
			}
			assert.Contains(t, f.calls(t), want)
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

func TestKeyringMissingEntryExits2WithTheStoreCommand(t *testing.T) {
	for platform, want := range map[string]string{
		"macos": `security add-generic-password -s drydock -a ANTHROPIC_API_KEY -T ""`,
		"linux": "secret-tool store --label=drydock-ANTHROPIC_API_KEY service drydock account ANTHROPIC_API_KEY",
	} {
		t.Run(platform, func(t *testing.T) {
			f := keyringProfile(t, platform, nil)
			res := f.run(t, "profile.sh", []string{"anthropic"})
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Contains(t, res.stderr, "ANTHROPIC_API_KEY is not in the keyring")
			assert.Contains(t, res.stderr, "hack/secret.sh set ANTHROPIC_API_KEY")
			assert.Contains(t, res.stderr, want)
			assert.Empty(t, f.callsTo(t, "kubectl"), "no cluster call")
		})
	}
	t.Run("linux without the session bus", func(t *testing.T) {
		f := keyringProfile(t, "linux", map[string]string{"ANTHROPIC_API_KEY": keyringSecret})
		require.NoError(t, os.Remove(filepath.Join(f.runDir, strconv.Itoa(os.Getuid()), "bus")))
		res := f.run(t, "profile.sh", []string{"anthropic"})
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Empty(t, f.callsTo(t, "secret-tool"), "the bus path is fixed and must be a socket: no lookup without it")
	})
}

func TestKeyringIgnoresAnExportedSecretAndWarns(t *testing.T) {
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
		t.Run(tc.name, func(t *testing.T) {
			f := keyringProfile(t, tc.platform, map[string]string{"ANTHROPIC_API_KEY": keyringSecret})
			res := f.run(t, "profile.sh", []string{"anthropic"}, append(tc.env, "ANTHROPIC_API_KEY="+exported)...)
			require.Equal(t, 0, res.code, res.stderr)
			stdin, err := os.ReadFile(filepath.Join(f.rec, "secret.stdin"))
			require.NoError(t, err)
			assert.Equal(t, keyringSecret, string(stdin), "the keyring value is used, not the exported one")
			assert.Contains(t, res.stderr, "ANTHROPIC_API_KEY is set in your environment and is ignored")
			assert.Contains(t, res.stderr, "hack/secret.sh set ANTHROPIC_API_KEY")
			assert.NotContains(t, res.stderr+res.stdout, exported, "the warning names the variable, never the value")
			assert.NotContains(t, f.everythingChildrenSaw(t), exported, "the exported secret reaches no child")
			assert.NotContains(t, f.everythingChildrenSaw(t), keyringSecret)
		})
	}
	t.Run("an exported secret with an empty keyring still exits 2", func(t *testing.T) {
		f := keyringProfile(t, "macos", nil)
		res := f.run(t, "profile.sh", []string{"anthropic"}, "GITHUB_ACTIONS=false", "ANTHROPIC_API_KEY="+exported)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Empty(t, f.callsTo(t, "kubectl"))
	})
}

func TestKeyringCIReadsTheEnvironmentOnLinuxOnly(t *testing.T) {
	f := keyringProfile(t, "linux", map[string]string{"ANTHROPIC_API_KEY": "from-the-keyring"})
	res := f.run(t, "profile.sh", []string{"anthropic"}, "GITHUB_ACTIONS=true", "ANTHROPIC_API_KEY=from-ci-env")
	require.Equal(t, 0, res.code, res.stderr)
	stdin, err := os.ReadFile(filepath.Join(f.rec, "secret.stdin"))
	require.NoError(t, err)
	assert.Equal(t, "from-ci-env", string(stdin))
	assert.Empty(t, f.callsTo(t, "secret-tool"), "CI never asks the keyring")
	assert.NotContains(t, f.everythingChildrenSaw(t), "from-ci-env", "not even in CI does a child get it in its environment, except put-secret.sh, which is not a recorded tool")
}

func TestKeyringBedrockReadsThreeEntries(t *testing.T) {
	f := keyringProfile(t, "macos", map[string]string{"AWS_ACCESS_KEY_ID": "AKIAKEYRING", "AWS_SECRET_ACCESS_KEY": "keyring-secret-key", "AWS_SESSION_TOKEN": "keyring-token"})
	writeFile(t, filepath.Join(f.rec, "values.yaml"), "providers: {}\n", 0o600)
	res := f.run(t, "profile.sh", []string{"bedrock"}, "DRYDOCK_VALUES="+filepath.Join(f.rec, "values.yaml"))
	require.Equal(t, 0, res.code, res.stderr)
	manifest, err := os.ReadFile(filepath.Join(f.rec, "apply.stdin"))
	require.NoError(t, err)
	assert.Contains(t, string(manifest), "kind: Secret")
	assert.NotContains(t, f.everythingChildrenSaw(t), "keyring-secret-key")
	assert.NotContains(t, f.everythingChildrenSaw(t), "keyring-token")

	t.Run("without the session token it says why and exits 2", func(t *testing.T) {
		f := keyringProfile(t, "macos", map[string]string{"AWS_ACCESS_KEY_ID": "AKIAKEYRING", "AWS_SECRET_ACCESS_KEY": "keyring-secret-key"})
		writeFile(t, filepath.Join(f.rec, "values.yaml"), "providers: {}\n", 0o600)
		res := f.run(t, "profile.sh", []string{"bedrock"}, "DRYDOCK_VALUES="+filepath.Join(f.rec, "values.yaml"))
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "temporary credentials")
		assert.Contains(t, res.stderr, "hack/secret.sh set AWS_SESSION_TOKEN")
	})
}

func TestSecretHelper(t *testing.T) {
	newHelper := func(t *testing.T, platform string, secrets map[string]string) *fixture {
		t.Helper()
		f := newFixture(t, "secret.sh")
		f.keyring(t, platform, secrets)
		return f
	}
	t.Run("check prints present or absent and never the value", func(t *testing.T) {
		for _, platform := range []string{"macos", "linux"} {
			f := newHelper(t, platform, map[string]string{"ANTHROPIC_API_KEY": keyringSecret})
			res := f.run(t, "secret.sh", []string{"check", "ANTHROPIC_API_KEY"})
			assert.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, "present\n", res.stdout)
			assert.NotContains(t, res.stdout+res.stderr, keyringSecret)
			res = f.run(t, "secret.sh", []string{"check", "AWS_SESSION_TOKEN"})
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Equal(t, "absent\n", res.stdout)
		}
	})
	t.Run("set on macOS stores it with an empty trusted-application list", func(t *testing.T) {
		f := newHelper(t, "macos", nil)
		writeFile(t, filepath.Join(f.rec, "tty"), keyringSecret+"\n", 0o600)
		res := f.run(t, "secret.sh", []string{"set", "ANTHROPIC_API_KEY"})
		require.Equal(t, 0, res.code, res.stderr)
		// The command goes to security -i on its standard input (security's own prompt cannot be combined
		// with a keychain operand), so the argument list is -i and the command is what security read.
		assert.Contains(t, f.calls(t), "security\t-i")
		stdin, err := os.ReadFile(filepath.Join(f.kr, "security.stdin"))
		require.NoError(t, err)
		assert.Contains(t, string(stdin), `add-generic-password -s drydock -a ANTHROPIC_API_KEY -T "" -X `, "-T followed by an empty string")
		assert.NotContains(t, string(stdin), " -U ", "an existing item is deleted first: -U would keep its old trust list")
		assert.True(t, strings.HasSuffix(strings.TrimSpace(string(stdin)), `"`+f.loginKeychain()+`"`), "the login keychain file is named: %s", stdin)
		assert.NotContains(t, string(stdin), keyringSecret, "the value is hex on the standard input, never plain")
		assert.NotContains(t, f.everythingChildrenSaw(t), keyringSecret, "in no argument and no environment")
		stored, err := os.ReadFile(filepath.Join(f.kr, "store", "ANTHROPIC_API_KEY"))
		require.NoError(t, err)
		assert.Equal(t, keyringSecret, string(stored), "the hex decodes to what was typed")
		assert.Contains(t, f.calls(t), "security\tdelete-generic-password\t-s\tdrydock\t-a\tANTHROPIC_API_KEY\t"+f.loginKeychain())
	})
	t.Run("set without a terminal or with an empty value stores nothing", func(t *testing.T) {
		f := newHelper(t, "macos", nil)
		res := f.run(t, "secret.sh", []string{"set", "ANTHROPIC_API_KEY"})
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "needs a terminal")
		writeFile(t, filepath.Join(f.rec, "tty"), "\n", 0o600)
		res = f.run(t, "secret.sh", []string{"set", "ANTHROPIC_API_KEY"})
		assert.Equal(t, 1, res.code, res.stderr)
		assert.NoFileExists(t, filepath.Join(f.kr, "store", "ANTHROPIC_API_KEY"))
		assert.NoFileExists(t, filepath.Join(f.kr, "security.stdin"))
	})
	t.Run("a presence check never asks the keychain for the value", func(t *testing.T) {
		f := newHelper(t, "macos", map[string]string{"ANTHROPIC_API_KEY": keyringSecret})
		res := f.run(t, "secret.sh", []string{"check", "ANTHROPIC_API_KEY"})
		require.Equal(t, 0, res.code, res.stderr)
		assert.NotContains(t, strings.Join(f.calls(t), "\n"), "\t-w", "check is a presence test: no -w, so no keychain prompt")
	})
	t.Run("delete removes the entry", func(t *testing.T) {
		for _, platform := range []string{"macos", "linux"} {
			f := newHelper(t, platform, map[string]string{"ANTHROPIC_API_KEY": keyringSecret})
			want := "secret-tool\tclear\tservice\tdrydock\taccount\tANTHROPIC_API_KEY"
			if platform == "macos" {
				want = "security\tdelete-generic-password\t-s\tdrydock\t-a\tANTHROPIC_API_KEY\t" + f.loginKeychain()
			}
			res := f.run(t, "secret.sh", []string{"delete", "ANTHROPIC_API_KEY"})
			require.Equal(t, 0, res.code, res.stderr)
			assert.Contains(t, f.calls(t), want)
			assert.NoFileExists(t, filepath.Join(f.kr, "store", "ANTHROPIC_API_KEY"))
		}
	})
	t.Run("usage errors exit 2 before any tool", func(t *testing.T) {
		f := newHelper(t, "macos", nil)
		for _, args := range [][]string{nil, {"set"}, {"get", "ANTHROPIC_API_KEY"}, {"set", "PATH"}, {"set", "ANTHROPIC_API_KEY", "x"}, {"check", "../x"}} {
			res := f.run(t, "secret.sh", args)
			assert.Equal(t, 2, res.code, "%v: %s", args, res.stderr)
		}
		assert.Empty(t, f.calls(t))
	})
}

// The login keychain file is named on every security call, and it must be the user's own regular file:
// a link, a missing file or one others can write is refused before any security call.
func TestKeychainFileIsNamedAndChecked(t *testing.T) {
	t.Run("the path is in every argument list", func(t *testing.T) {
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
		f := keyringProfile(t, "linux", map[string]string{"ANTHROPIC_API_KEY": keyringSecret})
		require.NoFileExists(t, f.loginKeychain())
		res := f.run(t, "profile.sh", []string{"anthropic"})
		assert.Equal(t, 0, res.code, res.stderr)
	})
}
