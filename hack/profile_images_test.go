package hack_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// offKindFixture is profile.sh against stub kubectl and keyring tools, with a helm that hands the offline dry run to
// the pinned helm and the repository's chart, so the images judged are the ones the chart computes from the files the
// script passes. The release holds the values release, and the deployment file is deployment. The keyring is that of
// the host system keyringOS, macos or linux.
func offKindFixture(t *testing.T, keyringOS, release, deployment string) *fixture {
	t.Helper()
	repo := repoRoot(t)
	helm := filepath.Join(repo, ".bin", "helm")
	if _, err := os.Stat(helm); err != nil {
		failOrSkipPrereq(t, "pinned helm is missing; run make tools")
	}
	f := keyringProfile(t, keyringOS, bothKeys())
	// keyringProfile already names this file in DRYDOCK_VALUES.
	writeFile(t, filepath.Join(f.rec, "deployment.yaml"), deployment, 0o600)
	writeFile(t, filepath.Join(f.rec, "release.json"), release, 0o600)
	f.trusted(t, "kubectl", `case "$*" in
  *"get configmap drydock-e2e-disposable -o json"*) printf '%s\n' "$STUB_DISPOSABLE_CM"; exit 0 ;;
  *"get svc inference-gateway -o jsonpath="*) printf 'ClusterIP\n8080 8081\n\nEND\n'; exit 0 ;;
esac
`+kubectlStubBody)
	f.trusted(t, "helm", `case "$*" in
  "get values "*) cat "$REC/release.json" ;;
  "install drydock "*)
    n=$#
    while [ "$n" -gt 0 ]; do
      a="$1"
      shift
      case "$a" in '`+f.root+`/charts/drydock'*) a='`+repo+`/charts/drydock'"${a#'`+f.root+`/charts/drydock'}" ;; esac
      set -- "$@" "$a"
      n=$((n - 1))
    done
    KUBECONFIG=/dev/null exec '`+helm+`' "$@" ;;
esac
exit 0`)
	return f
}

// platformEnv enrolls the stub cluster for the platform and returns the variables that select it.
func platformEnv(t *testing.T, f *fixture, platform string) []string {
	t.Helper()
	switch platform {
	case "existing":
		kc, _ := setupExistingTrust(t, f, testExistingServer, testExistingCAPEM, makeYAMLKubeconfig(testExistingServer, testExistingCAPEM))
		return []string{"DRYDOCK_PLATFORM=existing", "DRYDOCK_KUBECONFIG=" + kc}
	case "disposable":
		trustFile, trustSHA := setupDisposableTrust(t, testDisposableServer, testDisposableCAPEM, makeYAMLKubeconfig(testDisposableServer, testDisposableCAPEM))
		return []string{
			"DRYDOCK_PLATFORM=disposable",
			"DRYDOCK_DISPOSABLE_TRUST_FILE=" + trustFile,
			"DRYDOCK_DISPOSABLE_TRUST_SHA256=" + trustSHA,
			"STUB_DISPOSABLE_CM=" + disposableMarkerJSON(testDisposableUID, testDisposableServer),
		}
	default:
		require.Equal(t, "kind", platform)
		return nil
	}
}

// Off kind the images are pulled from a registry, so profile.sh refuses a run whose images are not pinned by a
// sha256 digest, before the keyring is read and before anything in the cluster changes. kind is not held to it.
func TestProfileOffKindImages(t *testing.T) {
	t.Parallel()

	digest := strings.Repeat("0123456789abcdef", 4)
	pinned := func(name string) string { return "registry.test:5000/drydock/" + name + "@sha256:" + digest }
	const (
		filterTag = "drydock/orchestration-filter:dev"
		storeTag  = "drydock/snapshot-store:dev"
		// A model on the mock under a selection that reads a key, so that a refusal can be seen to come first.
		mockModel = "models:\n  local-mock:\n    provider: mock\n"
	)
	mockImage := "mock:\n  image: " + pinned("mock-llm") + "\n"
	orchestration := func(enabled bool, filter, store string) string {
		state := "false"
		if enabled {
			state = "true"
		}
		return "orchestration:\n  enabled: " + state + "\n  hostname: orchestration.test\n  tlsSecretRef: orchestration-tls\n" +
			"  filterImage: " + filter + "\n  snapshotImage: \"" + store + "\"\n" +
			"  allowedSubjects:\n    - system:serviceaccount:kagent:caller\n"
	}
	const carriedTag = `{"orchestration":{"enabled":true,"hostname":"orchestration.test","tlsSecretRef":"orchestration-tls",` +
		`"filterImage":"` + filterTag + `","allowedSubjects":["system:serviceaccount:kagent:caller"]}}`
	// The carried filter image is pinned here, so the carried snapshot image is what is refused.
	carriedStoreTag := `{"orchestration":{"enabled":true,"hostname":"orchestration.test","tlsSecretRef":"orchestration-tls",` +
		`"filterImage":"` + pinned("orchestration-filter") + `","snapshotImage":"` + storeTag + `",` +
		`"allowedSubjects":["system:serviceaccount:kagent:caller"]}}`
	// A tag beside the digest is only a label: the digest says which image runs.
	tagged := func(name string) string { return "registry.test:5000/drydock/" + name + ":v1.2.3@sha256:" + digest }

	cases := []struct {
		name, platform, selection, deployment string
		release                               string
		// refused is the values key the run is refused for, empty for a run that goes through.
		refused string
		// linuxKeyring takes the keys from the Linux keyring, not from the macOS one.
		linuxKeyring bool
	}{
		{name: "existing with the default mock image", platform: "existing", selection: "mock", deployment: "providers: {}\n", refused: "mock.image"},
		{name: "existing with a mock model under a selection that reads a key", platform: "existing", selection: "anthropic", deployment: mockModel, refused: "mock.image"},
		{name: "existing with a mock model under a selection that reads a key on Linux", platform: "existing", selection: "anthropic", deployment: mockModel, refused: "mock.image", linuxKeyring: true},
		{name: "existing with mock set to null", platform: "existing", selection: "mock", deployment: "mock: null\n", refused: "mock.image"},
		{name: "existing with the mock image set to null", platform: "existing", selection: "mock", deployment: "mock:\n  image: null\n", refused: "mock.image"},
		{name: "disposable with the default mock image", platform: "disposable", selection: "mock", deployment: "providers: {}\n", refused: "mock.image"},
		{name: "disposable with a tagged filter image", platform: "disposable", selection: "mock", deployment: mockImage + orchestration(true, filterTag, ""), refused: "orchestration.filterImage"},
		{name: "existing with a tagged filter image", platform: "existing", selection: "mock", deployment: mockImage + orchestration(true, filterTag, ""), refused: "orchestration.filterImage"},
		{name: "existing with a tagged filter image and no mock model", platform: "existing", selection: "anthropic", deployment: orchestration(true, filterTag, ""), refused: "orchestration.filterImage"},
		{name: "existing with a tagged filter image the release carries", platform: "existing", selection: "mock", deployment: mockImage, release: carriedTag, refused: "orchestration.filterImage"},
		{name: "existing with a tagged snapshot image", platform: "existing", selection: "mock", deployment: mockImage + orchestration(true, pinned("orchestration-filter"), storeTag), refused: "orchestration.snapshotImage"},
		{name: "existing with a tagged snapshot image the release carries", platform: "existing", selection: "mock", deployment: mockImage, release: carriedStoreTag, refused: "orchestration.snapshotImage"},

		{name: "disposable with a digest", platform: "disposable", selection: "mock", deployment: mockImage},
		{name: "existing with a digest", platform: "existing", selection: "mock", deployment: mockImage},
		{name: "existing with a mock model and a digest under a selection that reads a key", platform: "existing", selection: "anthropic", deployment: mockModel + mockImage},
		{name: "existing with a mock model and a digest under a selection that reads a key on Linux", platform: "existing", selection: "anthropic", deployment: mockModel + mockImage, linuxKeyring: true},
		{name: "existing with no model on the mock", platform: "existing", selection: "anthropic", deployment: "providers: {}\n"},
		{name: "existing with every image pinned", platform: "existing", selection: "mock", deployment: mockImage + orchestration(true, pinned("orchestration-filter"), pinned("snapshot-store"))},
		{name: "existing with a tag and a digest on every image", platform: "existing", selection: "mock", deployment: "mock:\n  image: " + tagged("mock-llm") + "\n" + orchestration(true, tagged("orchestration-filter"), tagged("snapshot-store"))},
		{name: "existing with no snapshot store", platform: "existing", selection: "mock", deployment: mockImage + orchestration(true, pinned("orchestration-filter"), "")},
		{name: "existing with tags that orchestration off never runs", platform: "existing", selection: "mock", deployment: mockImage + orchestration(false, filterTag, storeTag)},
		{name: "kind with the default mock image", platform: "kind", selection: "mock", deployment: "providers: {}\n"},
		{name: "kind with tagged images", platform: "kind", selection: "mock", deployment: orchestration(true, filterTag, storeTag)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			release := tc.release
			if release == "" {
				release = "null"
			}
			keyringOS := "macos"
			if tc.linuxKeyring {
				keyringOS = "linux"
			}
			f := offKindFixture(t, keyringOS, release, tc.deployment)
			res := f.run(t, "profile.sh", []string{tc.selection}, platformEnv(t, f, tc.platform)...)

			// macOS asks for a value with -w. Linux has one call for both, so the first is the check that the key
			// is there and only a second one reads it.
			keyRead := strings.Contains(strings.Join(f.callsTo(t, "security"), "\n"), "\t-w\t")
			if tc.linuxKeyring {
				require.NotEmpty(t, f.callsTo(t, "secret-tool"))
				keyRead = len(f.callsTo(t, "secret-tool")) > 1
			}
			var upgrades, applies []string
			for _, call := range f.callsTo(t, "helm") {
				if strings.HasPrefix(call, "helm\tupgrade\t") {
					upgrades = append(upgrades, call)
				}
			}
			for _, call := range f.callsTo(t, "kubectl") {
				for _, verb := range []string{"\tapply\t", "\tcreate\t", "\tdelete\t", "\tpatch\t", "\treplace\t"} {
					if strings.Contains(call, verb) {
						applies = append(applies, call)
					}
				}
			}

			if tc.refused == "" {
				require.Equal(t, 0, res.code, res.stderr)
				assert.Contains(t, res.stderr, "profile "+tc.selection+" ready")
				assert.NotContains(t, res.stderr, "is not pinned by a sha256 digest")
				assert.Len(t, upgrades, 1)
				assert.NotEmpty(t, applies)
				assert.Equal(t, tc.selection == "anthropic", keyRead)
				return
			}
			require.Equal(t, 2, res.code, res.stderr)
			assert.Contains(t, res.stderr, "error: DRYDOCK_PLATFORM="+tc.platform+" pulls images from a registry and "+tc.refused+
				" is not pinned by a sha256 digest; set "+tc.refused+" to <repository>@sha256:<digest> in a deployment file (images/README.md); nothing was changed")
			assert.False(t, keyRead, "no key was read from the keyring")
			assert.Empty(t, upgrades)
			assert.Empty(t, applies)
			assert.NoFileExists(t, filepath.Join(f.rec, "apply.stdin"))
			assert.NoFileExists(t, filepath.Join(f.rec, "secret.stdin"))
		})
	}
}
