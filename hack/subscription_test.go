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

const pushedDigest = "sha256:" + "18ed5e9b40f32216b9c1c15f64b53ec4819e826282cbfd9a95ac14118f670603"

// subscriptionDockerStub answers the few docker calls subscription-image.sh makes. The registry's
// state comes from REG_STATE: running, stopped, or anything else for "no such container".
const subscriptionDockerStub = `
case "$1" in
  inspect)
    case "$*" in
      *State.Running*)
        case "$REG_STATE" in
          running) echo true ;;
          stopped) echo false ;;
          *) exit 1 ;;
        esac ;;
      *) [ -z "$REG_IP_FAIL" ] || exit 1; echo "${REG_IP-172.19.0.7}" ;;
    esac ;;
  build) [ -z "$BUILD_FAIL" ] || exit 1 ;;
  push) [ -z "$PUSH_FAIL" ] || exit 1; echo "${PUSH_OUTPUT-dev: digest: ` + pushedDigest + ` size: 1483}" ;;
esac
`

func subscriptionFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "subscription-image.sh")
	f.stub(t, "docker", subscriptionDockerStub)
	f.stub(t, "kubectl", `cat > "$REC/applied.yaml"; [ -z "$KUBECTL_FAIL" ] || exit 1`)
	copyFile(t, filepath.Join(repoRoot(t), "profiles", "subscription", "harness.yaml"),
		filepath.Join(f.root, "profiles", "subscription", "harness.yaml"), 0o600)
	return f
}

func TestSubscriptionImage(t *testing.T) {
	tests := []struct {
		name       string
		regState   string
		wantRun    bool
		wantStart  bool
		wantRunArg []string
	}{
		{name: "creates the registry on the kind network", regState: "absent", wantRun: true,
			wantRunArg: []string{"--network\tkind", "127.0.0.1:5001:5000"}},
		{name: "starts a stopped registry", regState: "stopped", wantStart: true},
		{name: "reuses a running registry", regState: "running"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := subscriptionFixture(t)
			res := f.run(t, "subscription-image.sh", nil, "REG_STATE="+tc.regState)
			require.Equal(t, 0, res.code, res.stderr)

			var verbs []string
			for _, c := range f.callsTo(t, "docker") {
				verbs = append(verbs, strings.Split(c, "\t")[1])
			}
			assert.Equal(t, tc.wantRun, slices.Contains(verbs, "run"))
			assert.Equal(t, tc.wantStart, slices.Contains(verbs, "start"))
			for _, arg := range tc.wantRunArg {
				assert.Contains(t, strings.Join(f.callsTo(t, "docker"), "\n"), arg)
			}
			pins := parseEnvFile(t, filepath.Join(f.root, "install", "versions.env"))
			if tc.wantRun {
				assert.Contains(t, strings.Join(f.callsTo(t, "docker"), "\n"), pins["REGISTRY_IMAGE"],
					"the registry image is the digest-pinned one from versions.env")
				assert.Contains(t, pins["REGISTRY_IMAGE"], "@sha256:")
			}
			assert.Contains(t, strings.Join(f.callsTo(t, "docker"), "\n"), "--provenance=false",
				"an attestation would turn the image into an index and change its digest")

			applied, err := os.ReadFile(filepath.Join(f.rec, "applied.yaml")) //nolint:gosec // temp dir
			require.NoError(t, err)
			assert.Contains(t, string(applied), "image: 172.19.0.7:5000/drydock/claude-subscription@"+pushedDigest)
			assert.NotContains(t, string(applied), "SUBSCRIPTION_IMAGE_REF")
			assert.Equal(t, []string{"kubectl\tapply\t--server-side\t--force-conflicts\t-f\t-"}, f.callsTo(t, "kubectl"))
		})
	}
}

func TestSubscriptionImageFailures(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		env        []string
		setup      func(t *testing.T, f *fixture)
		wantCode   int
		wantStderr string
	}{
		{name: "extra argument", args: []string{"x"}, wantCode: 2, wantStderr: "usage"},
		{name: "push prints no digest", env: []string{"REG_STATE=running", "PUSH_OUTPUT=pushed"}, wantCode: 1, wantStderr: "could not read the pushed image digest"},
		{name: "registry is not on the kind network", env: []string{"REG_STATE=running", "REG_IP_FAIL=1"}, wantCode: 1, wantStderr: "has no address on the kind network"},
		{name: "docker build fails", env: []string{"REG_STATE=running", "BUILD_FAIL=1"}, wantCode: 1, wantStderr: "docker build failed"},
		{name: "docker push fails", env: []string{"REG_STATE=running", "PUSH_FAIL=1"}, wantCode: 1, wantStderr: "docker push failed"},
		{name: "registry has no address", env: []string{"REG_STATE=running", "REG_IP="}, wantCode: 1, wantStderr: "has no address"},
		{
			name: "no docker", env: []string{"REG_STATE=running"}, wantCode: 1, wantStderr: "docker not found",
			setup: func(t *testing.T, f *fixture) { require.NoError(t, os.Remove(filepath.Join(f.stubs, "docker"))) },
		},
		{
			name: "no kubectl", env: []string{"REG_STATE=running"}, wantCode: 1, wantStderr: "kubectl not found",
			setup: func(t *testing.T, f *fixture) { require.NoError(t, os.Remove(filepath.Join(f.stubs, "kubectl"))) },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := subscriptionFixture(t)
			if tc.setup != nil {
				tc.setup(t, f)
			}
			res := f.run(t, "subscription-image.sh", tc.args, tc.env...)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
			assert.Empty(t, f.callsTo(t, "kubectl"), "nothing is applied after a failure")
		})
	}
}

func TestSubscriptionImageApplyFails(t *testing.T) {
	f := subscriptionFixture(t)
	res := f.run(t, "subscription-image.sh", nil, "REG_STATE=running", "KUBECTL_FAIL=1")
	assert.Equal(t, 1, res.code, res.stderr)
	assert.Contains(t, res.stderr, "kubectl apply failed")
}
