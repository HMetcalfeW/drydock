package hack_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	harnessRepo = "ghcr.io/kagent-dev/kagent/claude-harness@sha256:"
	adkRepo     = "ghcr.io/kagent-dev/kagent/golang-adk@sha256:"
	digestA     = "1111111111111111111111111111111111111111111111111111111111111111"
	digestB     = "2222222222222222222222222222222222222222222222222222222222222222"
)

// configMapWith is a controller ConfigMap that ships claude as the Claude harness and adkRepo+digestA as the
// kagent harness.
func configMapWith(claude string) string {
	return configMapOf(claude, adkRepo+digestA)
}

func configMapOf(claude, kagent string) string {
	return "data:\n  harnessImages:\n    claude: " + claude + "\n    codex: ghcr.io/kagent-dev/kagent/codex-harness@sha256:" + digestB +
		"\n    kagent: " + kagent + "\n"
}

// storeDockerfile is a Dockerfile of the store's shape: it copies from kagent's golang-adk image, its stage named
// kagent, and ships an image built from scratch.
func storeDockerfile() string {
	return "FROM --platform=$BUILDPLATFORM golang:1.27.4@sha256:" + digestB + " AS build\nFROM " + adkRepo + digestA + " AS kagent\n" +
		"FROM scratch\nCOPY --from=kagent /usr/bin/git /usr/bin/git\nUSER 65532\n"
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
			f.write(t, "images/snapshot-store/Dockerfile", storeDockerfile())
			f.write(t, "images/build-agent/Dockerfile", "FROM "+harnessRepo+digestA+"\n")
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
				digest := ociRecord(t, f.recordPath())["ghcr.io/kagent-dev/kagent/helm/kagent:"+kagentVersion]
				require.NotEmpty(t, digest)
				assert.Equal(t, []string{"helm\ttemplate\tkagent\toci://ghcr.io/kagent-dev/kagent/helm/kagent@" + digest +
					"\t--show-only\ttemplates/controller-configmap.yaml"}, f.callsTo(t, "helm"),
					"the chart is read by the digest recorded for KAGENT_VERSION, with no --version")
			}
		})
	}
}

// helmFindsFolders starts a fake helm that does as Helm 4.3.3 does: a folder of its working directory at the path
// of a chart argument is that chart, and the registry is not asked. It records the working directory of each call.
const helmFindsFolders = `pwd -P >>"$REC/helm-cwd"
for a in "$@"; do
  case "$a" in oci://*) [ ! -d "$a" ] || { echo "helm took the folder $a for the chart" >&2; exit 1; } ;; esac
done
`

// plantChart makes a folder under dir at the path that helm looks up there for the chart argument ref.
func plantChart(t *testing.T, dir, ref string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ref), 0o700))
}

// assertHelmRanFromRoot says that helm was called calls times, each time with / as its working directory.
func (f *fixture) assertHelmRanFromRoot(t *testing.T, calls int) {
	t.Helper()
	assert.Equal(t, strings.Repeat("/\n", calls), readFileString(t, filepath.Join(f.rec, "helm-cwd")))
}

func TestCheckImagesIgnoresAChartFolderInTheWorkingDirectory(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "check-images.sh")
	f.write(t, "images/snapshot-store/Dockerfile", storeDockerfile())
	f.write(t, "images/claude-subscription/Dockerfile", "FROM "+harnessRepo+digestA+"\n")
	f.write(t, "images/build-agent/Dockerfile", "FROM "+harnessRepo+digestA+"\n")
	writeFile(t, filepath.Join(f.rec, "configmap.yaml"), configMapWith(harnessRepo+digestA), 0o600)
	f.stub(t, "helm", helmFindsFolders+`cat "$REC/configmap.yaml"`)
	version := parseEnvFile(t, filepath.Join(f.root, "install", "versions.env"))["KAGENT_VERSION"]
	dir := t.TempDir()
	plantChart(t, dir, "oci://ghcr.io/kagent-dev/kagent/helm/kagent@"+
		ociRecord(t, f.recordPath())["ghcr.io/kagent-dev/kagent/helm/kagent:"+version])

	res := f.runIn(t, dir, "check-images.sh")
	require.Equal(t, 0, res.code, res.stderr)
	f.assertHelmRanFromRoot(t, 1)
}

// TestCheckImagesSnapshotStore: the store copies git from the image of kagent's kagent harness and ships an
// image built from scratch.
func TestCheckImagesSnapshotStore(t *testing.T) {
	t.Parallel()
	good := configMapWith(harnessRepo + digestA)
	matching := storeDockerfile()
	const notScratch = "images/snapshot-store/Dockerfile does not end in a 'FROM scratch' stage"
	const noStage = "images/snapshot-store/Dockerfile has no single 'FROM <kagent golang-adk>@sha256:<digest> AS kagent' stage"
	own := readRepoFile(t, "images", "snapshot-store", "Dockerfile")
	const otherSource = ", which is not one of its stages kagent, tree and build"
	allStages := strings.Replace(matching, "FROM scratch\n", "FROM golang@sha256:"+digestB+" AS tree\n"+
		"RUN --mount=type=bind,from=kagent,target=/k true\nFROM scratch\nCOPY --from=tree /a /a\nCOPY --from=build /b /b\n"+
		"# COPY --from=alpine would bring another git\n", 1)
	ownDigest := regexp.MustCompile(regexp.QuoteMeta(adkRepo) + `[a-f0-9]{64}`).FindString(own)
	require.NotEmpty(t, ownDigest)
	for _, tc := range []struct {
		name       string
		dockerfile string
		configMap  string
		wantCode   int
		wantStderr string
	}{
		{name: "base matches", dockerfile: matching, configMap: good, wantStderr: "snapshot-store base image matches kagent"},
		{name: "the repository's own Dockerfile", dockerfile: own, configMap: configMapOf(harnessRepo+digestA, ownDigest),
			wantStderr: "snapshot-store base image matches kagent"},
		{name: "every source is a stage of its own", dockerfile: allStages, configMap: good, wantStderr: "snapshot-store base image matches kagent"},
		{name: "a copy from another image", dockerfile: matching + "COPY --from=docker.io/library/alpine:3.24 /usr/bin/git /usr/bin/git\n",
			configMap: good, wantCode: 1, wantStderr: "copies from 'docker.io/library/alpine:3.24'" + otherSource},
		{name: "a copy from a stage by number", dockerfile: matching + "COPY --from=0 /usr/bin/git /usr/bin/git\n",
			configMap: good, wantCode: 1, wantStderr: "copies from '0'" + otherSource},
		{name: "a copy from another image in upper case", dockerfile: matching + "copy --FROM=alpine /usr/bin/git /usr/bin/git\n",
			configMap: good, wantCode: 1, wantStderr: "copies from 'alpine'" + otherSource},
		{name: "a mount from another image", dockerfile: matching + "RUN --mount=type=bind,From=alpine,target=/a cp /a/usr/bin/git /usr/bin/git\n",
			configMap: good, wantCode: 1, wantStderr: "copies from 'alpine'" + otherSource},
		{name: "a copy from a stage that the file does not declare", dockerfile: matching + "COPY --from=tree /a /a\n",
			configMap: good, wantCode: 1, wantStderr: "copies from 'tree'" + otherSource},
		{name: "base is stale", dockerfile: matching, configMap: configMapOf(harnessRepo+digestA, adkRepo+digestB),
			wantCode: 1, wantStderr: "images/snapshot-store/Dockerfile takes git from " + adkRepo + digestA},
		{name: "base is a tag", dockerfile: strings.Replace(matching, adkRepo+digestA, "ghcr.io/kagent-dev/kagent/golang-adk:1.1.0", 1), configMap: good,
			wantCode: 1, wantStderr: noStage},
		{name: "the stage has another name", dockerfile: strings.Replace(matching, "AS kagent", "AS base", 1), configMap: good,
			wantCode: 1, wantStderr: noStage},
		{name: "a second stage of that name", dockerfile: "FROM alpine as KAGENT\n" + matching, configMap: good,
			wantCode: 1, wantStderr: noStage},
		{name: "two kagent stages", dockerfile: "FROM " + adkRepo + digestB + " AS kagent\n" + matching, configMap: good,
			wantCode: 1, wantStderr: noStage},
		{name: "the final stage is the kagent image", dockerfile: "FROM " + adkRepo + digestA + " AS kagent\nFROM " + adkRepo + digestA + "\n",
			configMap: good, wantCode: 1, wantStderr: notScratch},
		{name: "a later stage ships something else", dockerfile: matching + "FROM alpine\n", configMap: good,
			wantCode: 1, wantStderr: notScratch},
		{name: "a later stage in lower case", dockerfile: matching + "  from alpine\n", configMap: good,
			wantCode: 1, wantStderr: notScratch},
		{name: "chart has no kagent harness image", dockerfile: matching, configMap: configMapOf(harnessRepo+digestA, ""),
			wantCode: 1, wantStderr: "has no harnessImages.kagent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, "check-images.sh")
			f.write(t, "images/claude-subscription/Dockerfile", "FROM "+harnessRepo+digestA+"\n")
			f.write(t, "images/build-agent/Dockerfile", "FROM "+harnessRepo+digestA+"\n")
			f.write(t, "images/snapshot-store/Dockerfile", tc.dockerfile)
			writeFile(t, filepath.Join(f.rec, "configmap.yaml"), tc.configMap, 0o600)
			f.stub(t, "helm", `cat "$REC/configmap.yaml"`)
			res := f.run(t, "check-images.sh", nil)
			assert.Equal(t, tc.wantCode, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantStderr)
		})
	}
}
