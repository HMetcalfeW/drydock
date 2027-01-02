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

// builtScanFixture is scanFixture plus what --built needs: a git work tree, a docker that writes the file that
// `docker save` is asked for and an image check that passes. fail names the docker subcommand that fails.
func builtScanFixture(t *testing.T, fail string) *fixture {
	t.Helper()
	f := scanFixture(t)
	f.gitInit(t)
	f.stub(t, "docker", `[ "$1" != "`+fail+`" ] || exit 1
[ "$1" != save ] || : >"$3"`)
	f.stubSnapshotCheck(t, "")
	return f
}

func TestImageScanBuilt(t *testing.T) {
	t.Parallel()
	high := scanMatch{"CVE-2026-0002", "High", "git", "2.54.1-r0", "fixed"}
	medium := scanMatch{"CVE-2026-100408", "Medium", "git", "2.54.1-r0", "unknown"}
	const label = "snapshot-store as this checkout builds it"
	for _, tc := range []struct {
		name     string
		accepted string
		answers  map[string]string
		code     int
		stdout   []string
		stderr   []string
		not      []string
	}{
		{name: "findings below High pass", answers: map[string]string{"out.json": grypeReport(medium)},
			stdout: []string{"scan passed: " + label + " (1 findings below High, 0 accepted)\n"}},
		{name: "a High on one platform fails", code: 1,
			answers: map[string]string{"out-snapshot-store-amd64.json": grypeReport(), "out-snapshot-store-arm64.json": grypeReport(high)},
			stderr:  []string{"error: " + label + " (linux/arm64) has 1 Critical or High findings that are not accepted:", "CVE-2026-0002 High git"},
			not:     []string{"(linux/amd64)", "scan passed"}},
		{name: "a High accepted for snapshot-store passes", answers: map[string]string{"out.json": grypeReport(high)},
			accepted: scanAccepted(scanAcceptance(high.id, "snapshot-store", scanDay(30))),
			stdout:   []string{"(0 findings below High, 1 accepted)\n"}},
		{name: "a High accepted for another image does not count", answers: map[string]string{"out.json": grypeReport(high)},
			accepted: scanAccepted(scanAcceptance(high.id, "mock-llm", scanDay(30))), code: 1, stderr: []string{"CVE-2026-0002 High git"}},
		{name: "an entry that only a published image needs is not called unused", answers: map[string]string{"out.json": grypeReport()},
			accepted: scanAccepted(scanAcceptance(high.id, "snapshot-store", scanDay(30))), not: []string{"matches no"}},
		{name: "a scan that gives no report fails", answers: map[string]string{"out.json": "{}\n"}, code: 1,
			stderr: []string{"the scan of " + label + " (linux/amd64) did not complete"}, not: []string{"scan passed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := builtScanFixture(t, "")
			if tc.accepted != "" {
				f.write(t, "install/accepted-vulnerabilities.json", tc.accepted)
			}
			for name, content := range tc.answers {
				writeFile(t, filepath.Join(f.rec, name), content, 0o600)
			}
			res := f.run(t, "image-scan.sh", []string{"--built"})
			assert.Equal(t, tc.code, res.code, "stdout: %s\nstderr: %s", res.stdout, res.stderr)
			for _, want := range tc.stdout {
				assert.Contains(t, res.stdout, want)
			}
			for _, want := range tc.stderr {
				assert.Contains(t, res.stderr, want)
			}
			for _, unwanted := range tc.not {
				assert.NotContains(t, res.stdout+res.stderr, unwanted)
			}
		})
	}

	t.Run("it checks the image, builds and saves both platforms, scans the files and removes the tags", func(t *testing.T) {
		t.Parallel()
		f := builtScanFixture(t, "")
		writeFile(t, filepath.Join(f.rec, "out.json"), grypeReport(), 0o600)
		res := f.run(t, "image-scan.sh", []string{"--built"})
		require.Equal(t, 0, res.code, res.stderr)

		ran := strings.Join(f.calls(t), "\n")
		assert.Equal(t, []string{"check-snapshot-image.sh"}, f.callsTo(t, "check-snapshot-image.sh"), "the image is checked once")
		assert.Less(t, strings.Index(ran, "check-snapshot-image.sh"), strings.Index(ran, "docker\t"), "before anything is built")

		docker := f.callsTo(t, "docker")
		require.Len(t, docker, 5, "two builds, two saves, one removal: %v", docker)
		var tags []string
		for i, arch := range []string{"amd64", "arm64"} {
			build := strings.Split(docker[2*i], "\t")
			require.Len(t, build, 11, docker[2*i])
			assert.Equal(t, []string{"docker", "build", "--provenance=false", "--sbom=false", "--platform", "linux/" + arch,
				"-f", filepath.Join(f.root, "images", "snapshot-store", "Dockerfile"), "-t"}, build[:9])
			assert.Regexp(t, `^drydock/snapshot-store:scan-\d+-`+arch+`$`, build[9])
			assert.Equal(t, f.root, build[10])
			tags = append(tags, build[9])
			assert.Regexp(t, `^docker\tsave\t-o\t\S+/built-`+arch+`\.tar\t`+regexp.QuoteMeta(build[9])+`$`, docker[2*i+1])
		}
		assert.Equal(t, "docker\timage\trm\t"+strings.Join(tags, "\t"), docker[4])

		grype := f.callsTo(t, "grype")
		require.Len(t, grype, 2)
		for i, arch := range []string{"amd64", "arm64"} {
			assert.Regexp(t, `\tdocker-archive:\S+/built-`+arch+`\.tar\t--platform\tlinux/`+arch+`\t-o\tjson$`, grype[i])
		}
		for _, env := range f.childEnvs(t, "grype") {
			assert.Equal(t, "false", env["GRYPE_REGISTRY_INSECURE_USE_HTTP"])
		}
	})

	for _, tc := range []struct{ name, fail, want string }{
		{"a build that fails", "build", "docker build of the snapshot store for linux/amd64 failed"},
		{"a save that fails", "save", "docker save of the linux/amd64 snapshot store image failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := builtScanFixture(t, tc.fail)
			res := f.run(t, "image-scan.sh", []string{"--built"})
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assert.Empty(t, f.callsTo(t, "grype"))
			assert.Regexp(t, `docker\timage\trm\tdrydock/snapshot-store:scan-\d+-amd64`, strings.Join(f.callsTo(t, "docker"), "\n"))
		})
	}

	t.Run("an image that fails the check is not scanned", func(t *testing.T) {
		t.Parallel()
		f := builtScanFixture(t, "")
		f.stubSnapshotCheck(t, "exit 1")
		res := f.run(t, "image-scan.sh", []string{"--built"})
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "the snapshot store image failed hack/check-snapshot-image.sh")
		assert.Contains(t, res.stderr, "a scan would prove nothing about such an image")
		assert.Empty(t, f.callsTo(t, "docker"))
		assert.Empty(t, f.callsTo(t, "grype"))
	})

	t.Run("a source file that git does not track stops it before docker", func(t *testing.T) {
		t.Parallel()
		f := builtScanFixture(t, "")
		f.write(t, "cmd/snapshot-store/planted.go", "package main\n")
		res := f.run(t, "image-scan.sh", []string{"--built"})
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "the snapshot store's sources hold files git does not track")
		assert.Empty(t, f.callsTo(t, "check-snapshot-image.sh"))
		assert.Empty(t, f.callsTo(t, "docker"))
		assert.Empty(t, f.callsTo(t, "grype"))
	})

	t.Run("an expired acceptance fails before anything is built", func(t *testing.T) {
		t.Parallel()
		f := builtScanFixture(t, "")
		f.write(t, "install/accepted-vulnerabilities.json", scanAccepted(scanAcceptance(high.id, "snapshot-store", scanDay(-1))))
		res := f.run(t, "image-scan.sh", []string{"--built"})
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "expired on")
		assert.Empty(t, f.callsTo(t, "docker"))
	})

	t.Run("too little room fails before anything is built", func(t *testing.T) {
		t.Parallel()
		f := builtScanFixture(t, "")
		scanFree(t, f, 8<<20-1)
		res := f.run(t, "image-scan.sh", []string{"--built"})
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "less than 8 GB free")
		assert.Empty(t, f.callsTo(t, "docker"))
	})
}

// TestImageScanBuiltRunsTheImageCheck: the real check runs under the scan script, each with a clean environment
// of its own, and an image that it refuses never reaches Grype.
func TestImageScanBuiltRunsTheImageCheck(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, without string
		code, scans   int
		stderr        []string
	}{
		{name: "an image that passes is scanned", scans: 2, stderr: []string{"git 2.54.1 works on linux/arm64"}},
		{name: "an image with no package record is not scanned", without: "lib/apk/db/installed", code: 1,
			stderr: []string{"missing: lib/apk/db/installed", "a scan would prove nothing about such an image"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := builtScanFixture(t, "")
			copyFile(t, filepath.Join(repoRoot(t), "hack", "check-snapshot-image.sh"),
				filepath.Join(f.root, "hack", "check-snapshot-image.sh"), 0o700)
			csiImage(t, f)
			if tc.without != "" {
				require.NoError(t, os.Remove(filepath.Join(f.rec, "tree-arm64", tc.without)))
			}
			writeFile(t, filepath.Join(f.rec, "out.json"), grypeReport(), 0o600)
			res := f.run(t, "image-scan.sh", []string{"--built"})
			assert.Equal(t, tc.code, res.code, res.stderr)
			for _, want := range tc.stderr {
				assert.Contains(t, res.stderr, want)
			}
			assert.Len(t, f.callsTo(t, "grype"), tc.scans)
		})
	}
}

// TestImageScanBuiltLeavesNoScratch: the saved images and docker's configuration go with the scratch directory.
func TestImageScanBuiltLeavesNoScratch(t *testing.T) {
	t.Parallel()
	f := builtScanFixture(t, "")
	writeFile(t, filepath.Join(f.rec, "out.json"), grypeReport(), 0o600)
	tmp := shortTmp(t)
	res := scanIn(t, f, f.root, []string{"--built"}, "TMPDIR="+tmp)
	require.Equal(t, 0, res.code, res.stderr)
	assert.Empty(t, leftovers(t, tmp))
	_, err := os.Stat(filepath.Join(f.root, "built-amd64.tar"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}
