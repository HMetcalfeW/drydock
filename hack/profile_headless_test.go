package hack_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Off CI, profile.sh keeps a provider key Secret that already exists and does not touch the OS keyring for it;
// --rotate-keys reads and stores every key of the selection. These tests run the real scripts against a stub
// kubectl that answers the lookup by name and a stub keyring.

const (
	headlessAnthropic  = "headless-canary-a-7d2"
	headlessOpenRouter = "headless-canary-o-7d2"

	anthropicSecret  = "anthropic-api-key"  //nolint:gosec // a Secret's name, not a credential
	openrouterSecret = "openrouter-api-key" //nolint:gosec // a Secret's name, not a credential
)

// headlessLookupStub answers the lookup of a Secret by name from files in the recorder directory: exists-NAME
// (the Secret is there), forbidden-NAME (the lookup fails) and answer-NAME (what kubectl prints instead).
const headlessLookupStub = `case "$*" in
  *"get secret "*)
    [ ! -f "$REC/forbidden-$5" ] || { echo "Error from server (Forbidden): secrets is forbidden" >&2; exit 1; }
    [ ! -f "$REC/exists-$5" ] || printf 'secret/%s\n' "$5"
    [ ! -f "$REC/answer-$5" ] || /bin/cat "$REC/answer-$5"
    exit 0 ;;
esac
`

func headlessKeys() map[string]string {
	return map[string]string{"ANTHROPIC_API_KEY": headlessAnthropic, "OPENROUTER_API_KEY": headlessOpenRouter}
}

// headlessProfile is profile.sh off CI with the keyring of platform holding secrets, on a cluster that already
// holds the Secrets named in existing.
func headlessProfile(t *testing.T, platform string, secrets map[string]string, existing ...string) *fixture {
	t.Helper()
	f := keyringProfile(t, platform, secrets)
	f.trusted(t, "kubectl", headlessLookupStub+kubectlStubBody)
	f.secretsExist(t, existing...)
	return f
}

func (f *fixture) secretsExist(t *testing.T, names ...string) {
	t.Helper()
	for _, name := range names {
		writeFile(t, filepath.Join(f.rec, "exists-"+name), "", 0o600)
	}
}

func secretLookupCall(name string) string {
	return "kubectl\t-n\tdrydock-inference\tget\tsecret\t" + name + "\t--ignore-not-found\t-o\tname"
}

// lookupCalls are the kubectl calls that read a Secret, in order.
func (f *fixture) lookupCalls(t *testing.T) []string {
	t.Helper()
	return slices.DeleteFunc(f.callsTo(t, "kubectl"), func(c string) bool { return !strings.Contains(c, "\tget\tsecret\t") })
}

// storedSecrets are the names of the Secrets the run made with create secret generic, in order.
func (f *fixture) storedSecrets(t *testing.T) []string {
	t.Helper()
	var names []string
	for _, call := range f.callsTo(t, "kubectl") {
		if _, rest, ok := strings.Cut(call, "\tcreate\tsecret\tgeneric\t"); ok {
			name, _, _ := strings.Cut(rest, "\t")
			names = append(names, name)
		}
	}
	return names
}

func (f *fixture) keyringCalls(t *testing.T) []string {
	t.Helper()
	return append(f.callsTo(t, "security"), f.callsTo(t, "secret-tool")...)
}

func keptLine(secret, key, selection string) string {
	return "profile.sh: keeping the existing Secret " + secret + " in drydock-inference: " + key +
		" is not read from the keyring. To replace the key, store the new one with hack/secret.sh set " + key +
		", then run hack/profile.sh --rotate-keys " + selection +
		" with the same DRYDOCK_* settings as this run (on a server that nobody sits at, see docs/deployment.md)\n"
}

func promptNotice(keys, count string) string {
	return "reading " + keys + " from the keyring, one read each in that order: expect " + count + " ("
}

// assertNoKeyShown: neither key value is in an output, an argument or a child's environment.
func (f *fixture) assertNoKeyShown(t *testing.T, res result) {
	t.Helper()
	saw := res.stdout + res.stderr + f.everythingChildrenSaw(t)
	assert.NotContains(t, saw, headlessAnthropic)
	assert.NotContains(t, saw, headlessOpenRouter)
}

// assertNoChange: no Namespace, no Secret and no upgrade.
func (f *fixture) assertNoChange(t *testing.T) {
	t.Helper()
	assert.NoFileExists(t, filepath.Join(f.rec, "apply.stdin"), "no Namespace")
	assert.Empty(t, f.storedSecrets(t), "no store")
	assert.Empty(t, f.helmUpgrades(t), "no upgrade")
}

func TestProfileHeadlessKeepsAnExistingSecret(t *testing.T) {
	t.Parallel()
	for _, platform := range []string{"macos", "linux"} {
		for _, tc := range []struct{ selection, secret, key string }{
			{"openrouter", openrouterSecret, "OPENROUTER_API_KEY"},
			{"anthropic", anthropicSecret, "ANTHROPIC_API_KEY"},
		} {
			// The keyring holds the key or not: either way it is not asked.
			for name, keyring := range map[string]map[string]string{"with the key": headlessKeys(), "with an empty keyring": nil} {
				t.Run(platform+": "+tc.selection+" "+name, func(t *testing.T) {
					t.Parallel()
					f := headlessProfile(t, platform, keyring, tc.secret)
					res := f.run(t, "profile.sh", []string{tc.selection})
					require.Equal(t, 0, res.code, res.stderr)
					assert.Empty(t, f.keyringCalls(t), "no presence check and no read")
					assert.Empty(t, f.storedSecrets(t), "put-secret.sh did not run")
					assert.Equal(t, []string{secretLookupCall(tc.secret)}, f.lookupCalls(t), "one lookup, which prints the name only")
					assert.Len(t, f.helmUpgrades(t), 1)
					assert.Equal(t, 1, strings.Count(res.stderr, keptLine(tc.secret, tc.key, tc.selection)), res.stderr)
					assert.NotContains(t, res.stderr, "keychain prompt")
					f.assertNoKeyShown(t, res)
				})
			}
		}
	}
	t.Run("a selection with no provider key looks nothing up", func(t *testing.T) {
		t.Parallel()
		f := headlessProfile(t, "macos", nil, anthropicSecret, openrouterSecret)
		res := f.run(t, "profile.sh", []string{"mock"})
		require.Equal(t, 0, res.code, res.stderr)
		assert.Empty(t, f.lookupCalls(t))
		assert.NotContains(t, res.stderr, "keeping the existing Secret")
	})
}

func TestProfileHeadlessStoresAnAbsentSecret(t *testing.T) {
	t.Parallel()
	t.Run("the key in the keyring: one presence check, one read, one store", func(t *testing.T) {
		t.Parallel()
		f := headlessProfile(t, "macos", headlessKeys())
		res := f.run(t, "profile.sh", []string{"openrouter"})
		require.Equal(t, 0, res.code, res.stderr)
		// The presence check of profile.sh, then put-secret.sh's own and its read.
		reads := keyCalls(t, f, "macos", "OPENROUTER_API_KEY")
		assert.Len(t, reads, 1, "one read")
		assert.Len(t, f.keyringCalls(t), 3, "two presence checks and one read: %q", f.keyringCalls(t))
		assert.Equal(t, []string{openrouterSecret}, f.storedSecrets(t))
		assert.Equal(t, headlessOpenRouter, readSecretFile(t, f, openrouterSecret))
		assert.Contains(t, res.stderr, promptNotice("OPENROUTER_API_KEY", "1 keychain prompt"))
		assert.NotContains(t, res.stderr, "keeping the existing Secret")
		f.assertNoKeyShown(t, res)
	})
	t.Run("an answer that is not this Secret's name is not a kept Secret", func(t *testing.T) {
		t.Parallel()
		f := headlessProfile(t, "macos", headlessKeys())
		writeFile(t, filepath.Join(f.rec, "answer-"+openrouterSecret), "No resources found\n", 0o600)
		res := f.run(t, "profile.sh", []string{"openrouter"})
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, []string{openrouterSecret}, f.storedSecrets(t))
		assert.NotContains(t, res.stderr, "keeping the existing Secret")
	})
	for _, platform := range []string{"macos", "linux"} {
		t.Run(platform+": the key absent from the keyring exits 2 with the store command", func(t *testing.T) {
			t.Parallel()
			f := headlessProfile(t, platform, nil)
			res := f.run(t, "profile.sh", []string{"openrouter"})
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Contains(t, res.stderr, "OPENROUTER_API_KEY is not in the keyring")
			assert.Contains(t, res.stderr, "hack/secret.sh set OPENROUTER_API_KEY")
			assert.Equal(t, []string{secretLookupCall(openrouterSecret)}, f.callsTo(t, "kubectl"), "the lookup is the only cluster call")
			f.assertNoChange(t)
		})
	}
}

func TestProfileHeadlessCombination(t *testing.T) {
	t.Parallel()
	for _, selection := range []string{"anthropic,openrouter", "openrouter,anthropic"} {
		for _, tc := range []struct{ kept, keptKey, stored, readKey, value string }{
			{anthropicSecret, "ANTHROPIC_API_KEY", openrouterSecret, "OPENROUTER_API_KEY", headlessOpenRouter},
			{openrouterSecret, "OPENROUTER_API_KEY", anthropicSecret, "ANTHROPIC_API_KEY", headlessAnthropic},
		} {
			t.Run(selection+": "+tc.kept+" exists", func(t *testing.T) {
				t.Parallel()
				f := headlessProfile(t, "macos", headlessKeys(), tc.kept)
				res := f.run(t, "profile.sh", []string{selection})
				require.Equal(t, 0, res.code, res.stderr)
				assert.Len(t, keyCalls(t, f, "macos", tc.readKey), 1, "one read")
				for _, call := range f.keyringCalls(t) {
					assert.NotContains(t, call, tc.keptKey, "the kept key is not asked for at all")
				}
				assert.Equal(t, []string{tc.stored}, f.storedSecrets(t))
				assert.Equal(t, tc.value, readSecretFile(t, f, tc.stored))
				assert.Contains(t, res.stderr, promptNotice(tc.readKey, "1 keychain prompt"))
				assert.Equal(t, 1, strings.Count(res.stderr, "keeping the existing Secret"), res.stderr)
				assert.Contains(t, res.stderr, keptLine(tc.kept, tc.keptKey, "anthropic,openrouter"))
				assert.Equal(t, []string{secretLookupCall(anthropicSecret), secretLookupCall(openrouterSecret)}, f.lookupCalls(t))
				f.assertNoKeyShown(t, res)
			})
		}
	}
	t.Run("both exist: no keyring call and a kept line for each", func(t *testing.T) {
		t.Parallel()
		f := headlessProfile(t, "macos", nil, anthropicSecret, openrouterSecret)
		res := f.run(t, "profile.sh", []string{"anthropic,openrouter"})
		require.Equal(t, 0, res.code, res.stderr)
		assert.Empty(t, f.keyringCalls(t))
		assert.Empty(t, f.storedSecrets(t))
		assert.Len(t, f.helmUpgrades(t), 1)
		assert.Contains(t, res.stderr, keptLine(anthropicSecret, "ANTHROPIC_API_KEY", "anthropic,openrouter"))
		assert.Contains(t, res.stderr, keptLine(openrouterSecret, "OPENROUTER_API_KEY", "anthropic,openrouter"))
		assert.NotContains(t, res.stderr, "keychain prompt")
	})
	t.Run("one exists and the other key is missing: exit 2 naming only the missing one", func(t *testing.T) {
		t.Parallel()
		f := headlessProfile(t, "macos", nil, anthropicSecret)
		res := f.run(t, "profile.sh", []string{"anthropic,openrouter"})
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "OPENROUTER_API_KEY is not in the keyring")
		assert.NotContains(t, res.stderr, "ANTHROPIC_API_KEY is not in the keyring")
		f.assertNoChange(t)
	})
}

func TestProfileHeadlessRotateKeys(t *testing.T) {
	t.Parallel()
	for _, selection := range []string{"anthropic,openrouter", "openrouter,anthropic"} {
		t.Run(selection+": both exist, both are read and stored, the Claude backend first", func(t *testing.T) {
			t.Parallel()
			f := headlessProfile(t, "macos", headlessKeys(), anthropicSecret, openrouterSecret)
			res := f.run(t, "profile.sh", []string{"--rotate-keys", selection})
			require.Equal(t, 0, res.code, res.stderr)
			assert.Empty(t, f.lookupCalls(t), "nothing to look up: every key is stored")
			anthropicReads := keyCalls(t, f, "macos", "ANTHROPIC_API_KEY")
			openrouterReads := keyCalls(t, f, "macos", "OPENROUTER_API_KEY")
			require.Len(t, anthropicReads, 1)
			require.Len(t, openrouterReads, 1)
			assert.Less(t, anthropicReads[0], openrouterReads[0])
			assert.Equal(t, []string{anthropicSecret, openrouterSecret}, f.storedSecrets(t))
			assert.Equal(t, headlessAnthropic, readSecretFile(t, f, anthropicSecret))
			assert.Equal(t, headlessOpenRouter, readSecretFile(t, f, openrouterSecret))
			assert.Contains(t, res.stderr, promptNotice("ANTHROPIC_API_KEY, OPENROUTER_API_KEY", "2 keychain prompts"))
			assert.NotContains(t, res.stderr, "keeping the existing Secret")
			f.assertNoKeyShown(t, res)
		})
	}
	t.Run("a key missing from the keyring still exits 2", func(t *testing.T) {
		t.Parallel()
		f := headlessProfile(t, "macos", nil, openrouterSecret)
		res := f.run(t, "profile.sh", []string{"--rotate-keys", "openrouter"})
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "OPENROUTER_API_KEY is not in the keyring")
		assert.Empty(t, f.callsTo(t, "kubectl"))
		f.assertNoChange(t)
	})
}

func TestProfileHeadlessLookupFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, selection, forbidden string
		existing                   []string
	}{
		{"the only lookup", "openrouter", openrouterSecret, nil},
		{"the first of two", "anthropic,openrouter", anthropicSecret, nil},
		{"the second, after a Secret that exists", "anthropic,openrouter", openrouterSecret, []string{anthropicSecret}},
		{"the second, after an absent Secret", "anthropic,openrouter", openrouterSecret, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := headlessProfile(t, "macos", headlessKeys(), tc.existing...)
			writeFile(t, filepath.Join(f.rec, "forbidden-"+tc.forbidden), "", 0o600)
			res := f.run(t, "profile.sh", []string{tc.selection})
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, "could not look up the Secret "+tc.forbidden+" in drydock-inference; nothing was changed")
			assert.Empty(t, f.keyringCalls(t), "no keyring call")
			f.assertNoChange(t)
			f.assertNoKeyShown(t, res)
		})
	}
}

// Under DRYDOCK_PLATFORM=existing the lookup is made with the kubeconfig projected from the operator's trusted one,
// never one of a kind cluster, and a Secret that is there keeps the keyring out of the run.
func TestProfileHeadlessExistingCluster(t *testing.T) {
	t.Parallel()
	f := headlessProfile(t, "macos", headlessKeys(), openrouterSecret)
	f.trusted(t, "kubectl", `case "$*" in
  *"get secret "*) /bin/cat "$KUBECONFIG" > "$REC/lookup-kubeconfig" ;;
esac
`+headlessLookupStub+kubectlStubBody)
	kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig(testExistingServer, testExistingCAPEM))
	res := f.run(t, "profile.sh", []string{"openrouter"}, "DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG="+kc)
	require.Equal(t, 0, res.code, res.stderr)
	assert.Equal(t, []string{secretLookupCall(openrouterSecret)}, f.lookupCalls(t))
	used, err := os.ReadFile(filepath.Join(f.rec, "lookup-kubeconfig"))
	require.NoError(t, err)
	assert.Equal(t, wantKubeconfig(testExistingServer, b64String(testExistingCAPEM), b64String(testClientCertPEM), b64String(testClientKeyPEM)), string(used))
	assert.Empty(t, f.callsTo(t, "kind"), "no kind cluster is asked")
	assert.Empty(t, f.keyringCalls(t), "no presence check and no read")
	assert.Empty(t, f.storedSecrets(t))
	assert.Contains(t, res.stderr, keptLine(openrouterSecret, "OPENROUTER_API_KEY", "openrouter"))
	f.assertNoKeyShown(t, res)
}

func TestProfileHeadlessCIStoresEveryRun(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"anthropic,openrouter"}, {"--rotate-keys", "anthropic,openrouter"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Parallel()
			f := headlessProfile(t, "linux", nil, anthropicSecret, openrouterSecret)
			res := f.run(t, "profile.sh", args, "GITHUB_ACTIONS=true",
				"ANTHROPIC_API_KEY="+headlessAnthropic, "OPENROUTER_API_KEY="+headlessOpenRouter)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Empty(t, f.lookupCalls(t), "no lookup in CI")
			assert.Empty(t, f.keyringCalls(t))
			assert.Equal(t, []string{anthropicSecret, openrouterSecret}, f.storedSecrets(t))
			assert.Equal(t, headlessAnthropic, readSecretFile(t, f, anthropicSecret))
			assert.Equal(t, headlessOpenRouter, readSecretFile(t, f, openrouterSecret))
			assert.NotContains(t, res.stderr, "keeping the existing Secret")
			assert.NotContains(t, res.stderr, "keychain prompt")
			f.assertNoKeyShown(t, res)
		})
	}
}

func TestProfileHeadlessBedrock(t *testing.T) {
	t.Parallel()
	t.Run("bedrock-credentials exists: the role is still assumed and the Secret rewritten", func(t *testing.T) {
		t.Parallel()
		f := bedrockWorkstation(t, true)
		f.trusted(t, "kubectl", headlessLookupStub+scratchSeenStub)
		f.secretsExist(t, "bedrock-credentials")
		res := f.profileBedrock(t)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Empty(t, f.lookupCalls(t), "bedrock's credentials expire, so nothing is looked up")
		assert.Len(t, f.awsCalls(t), 1)
		assert.Equal(t, wsNamespace+wsManifest(true), f.manifestApplied(t))
		assert.NotContains(t, res.stderr, "keeping the existing Secret")
		f.assertNoCredentialLeaked(t, res)
	})
	t.Run("bedrock,openrouter with openrouter-api-key present: assumed, and no keyring call", func(t *testing.T) {
		t.Parallel()
		f := bedrockCombination(t, "macos", nil)
		f.trusted(t, "kubectl", headlessLookupStub+kubectlStubBody)
		f.secretsExist(t, openrouterSecret, "bedrock-credentials")
		res := f.run(t, "profile.sh", []string{"bedrock,openrouter"})
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, []string{secretLookupCall(openrouterSecret)}, f.lookupCalls(t))
		assert.Len(t, f.awsCalls(t), 1)
		assert.Equal(t, wsNamespace+wsManifest(true), f.manifestApplied(t))
		assert.Empty(t, f.keyringCalls(t))
		assert.Contains(t, res.stderr, keptLine(openrouterSecret, "OPENROUTER_API_KEY", "bedrock,openrouter"))
		f.assertNoCredentialLeaked(t, res)
	})
}

func TestProfileHeadlessDisposable(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"anthropic"}, {"openrouter"}, {"--rotate-keys", "openrouter"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Parallel()
			f := headlessProfile(t, "macos", headlessKeys(), anthropicSecret, openrouterSecret)
			res := f.run(t, "profile.sh", args, "DRYDOCK_PLATFORM=disposable")
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Contains(t, res.stderr, "DRYDOCK_PLATFORM=disposable supports only INFERENCE_PROFILE=mock")
			assert.Empty(t, f.calls(t), "no lookup, no keyring call")
		})
	}
}

func TestProfileHeadlessUsage(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{
		"an unknown flag":                {"--rotate", "openrouter"},
		"an unknown flag alone":          {"--help"},
		"the flag with a value":          {"--rotate-keys=1", "openrouter"},
		"the flag twice":                 {"--rotate-keys", "--rotate-keys", "openrouter"},
		"the flag twice, no selection":   {"--rotate-keys", "--rotate-keys"},
		"the flag after the selection":   {"openrouter", "--rotate-keys"},
		"the flag and no selection":      {"--rotate-keys"},
		"the flag and two selections":    {"--rotate-keys", "openrouter", "anthropic"},
		"the flag and an empty argument": {"--rotate-keys", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := headlessProfile(t, "macos", headlessKeys())
			res := f.run(t, "profile.sh", args)
			assert.Equal(t, 2, res.code, res.stderr)
			assert.Contains(t, res.stderr, "usage: profile.sh mock|anthropic|bedrock|openrouter|anthropic,openrouter|bedrock,openrouter\n")
			assert.Contains(t, res.stderr, "--rotate-keys before the selection")
			assert.Empty(t, f.calls(t), "no tool ran")
		})
	}
	t.Run("the flag is accepted on a selection with no provider key", func(t *testing.T) {
		t.Parallel()
		f := headlessProfile(t, "macos", nil)
		res := f.run(t, "profile.sh", []string{"--rotate-keys", "mock"})
		require.Equal(t, 0, res.code, res.stderr)
		assert.Empty(t, f.keyringCalls(t))
		_, err := os.Stat(filepath.Join(f.rec, "secret.stdin"))
		assert.ErrorIs(t, err, os.ErrNotExist)
	})
}
