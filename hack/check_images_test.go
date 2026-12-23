package hack_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	harnessRepo = "ghcr.io/kagent-dev/kagent/claude-harness@sha256:"
	digestA     = "1111111111111111111111111111111111111111111111111111111111111111"
	digestB     = "2222222222222222222222222222222222222222222222222222222222222222"
)

func configMapWith(claude string) string {
	return "data:\n  harnessImages:\n    claude: " + claude + "\n    codex: ghcr.io/kagent-dev/kagent/codex-harness@sha256:" + digestB + "\n"
}

func TestCheckImages(t *testing.T) {
	t.Parallel()
	// The fixture copies the real install/versions.env, so the script's KAGENT_VERSION is this one.
	kagentVersion := parseEnvFile(t, filepath.Join(repoRoot(t), "install", "versions.env"))["KAGENT_VERSION"]
	require.NotEmpty(t, kagentVersion)
	tests := []struct {
		name       string
		dockerfile string
		configMap  string
		helmFails  bool
		noHelm     bool
		noRecord   bool
		wantCode   int
		wantStderr string
	}{
		{name: "base matches", dockerfile: "FROM " + harnessRepo + digestA + "\nUSER root\n", configMap: configMapWith(harnessRepo + digestA),
			wantStderr: "matches kagent " + kagentVersion},
		{name: "base is stale", dockerfile: "FROM " + harnessRepo + digestA + "\n", configMap: configMapWith(harnessRepo + digestB),
			wantCode: 1, wantStderr: "ships " + harnessRepo + digestB},
		{name: "base is a tag", dockerfile: "FROM ghcr.io/kagent-dev/kagent/claude-harness:1.0.1\n", configMap: configMapWith(harnessRepo + digestA),
			wantCode: 1, wantStderr: "has no 'FROM"},
		{name: "digest only in a comment", dockerfile: "# FROM " + harnessRepo + digestA + "\nFROM alpine\n", configMap: configMapWith(harnessRepo + digestA),
			wantCode: 1, wantStderr: "has no 'FROM"},
		{name: "chart has no claude image", dockerfile: "FROM " + harnessRepo + digestA + "\n", configMap: "data: {}\n",
			wantCode: 1, wantStderr: "has no harnessImages.claude"},
		{name: "helm fails", dockerfile: "FROM " + harnessRepo + digestA + "\n", helmFails: true,
			wantCode: 1, wantStderr: "helm template of kagent " + kagentVersion + " failed"},
		{name: "no helm", dockerfile: "FROM " + harnessRepo + digestA + "\n", noHelm: true,
			wantCode: 1, wantStderr: "helm not found"},
		{name: "no Dockerfile", wantCode: 1, wantStderr: "Dockerfile is missing"},
		{name: "chart not in the record", dockerfile: "FROM " + harnessRepo + digestA + "\n", configMap: configMapWith(harnessRepo + digestA),
			noRecord: true, wantCode: 1, wantStderr: "has 0 lines for ghcr.io/kagent-dev/kagent/helm/kagent:"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "check-images.sh")
			if tc.dockerfile != "" {
				f.write(t, "images/claude-subscription/Dockerfile", tc.dockerfile)
			}
			body := `cat "$REC/configmap.yaml"`
			if tc.helmFails {
				body = "exit 1"
			}
			writeFile(t, filepath.Join(f.rec, "configmap.yaml"), tc.configMap, 0o600)
			if tc.noRecord {
				writeFile(t, f.recordPath(), "", 0o600)
			}
			if !tc.noHelm {
				f.stub(t, "helm", body)
			}
			res := f.run(t, "check-images.sh", nil)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
			if tc.wantCode == 0 {
				calls := strings.Join(f.callsTo(t, "helm"), "\n")
				assert.Contains(t, calls, "--version\t"+kagentVersion, "the pinned KAGENT_VERSION selects the chart")
				digest := ociRecord(t, f.recordPath())["ghcr.io/kagent-dev/kagent/helm/kagent:"+kagentVersion]
				require.NotEmpty(t, digest)
				assert.Contains(t, calls, "/helm/kagent@"+digest+"\t", "the chart is read by its recorded digest")
				assert.Contains(t, calls, "templates/controller-configmap.yaml")
			}
		})
	}
}
