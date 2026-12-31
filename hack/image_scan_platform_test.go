package hack_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	platformHead = "| Platform image | Platform | Critical | High |\n|---|---|---|---|\n"
	digestsFile  = "install/oci-digests.txt"
	versionsFile = "install/versions.env"
)

// platformImages is what --platform scans, read from the tracked files apart from the script: the lines of
// oci-digests.txt that are no chart, then the five pins of versions.env, each by digest.
func platformImages(t *testing.T) []string {
	t.Helper()
	var out []string
	charts := 0
	for _, line := range strings.Split(strings.TrimSpace(readRepoFile(t, "install", "oci-digests.txt")), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		require.Len(t, fields, 2, line)
		if strings.Contains(fields[0], "/helm/") || strings.Contains(fields[0], "/charts/") {
			charts++
			continue
		}
		repository, _, ok := strings.Cut(fields[0], ":")
		require.True(t, ok, line)
		out = append(out, repository+"@"+fields[1])
	}
	require.NotEmpty(t, out)
	require.Positive(t, charts, "the record holds chart lines to leave out")
	versions := readRepoFile(t, "install", "versions.env")
	for _, pin := range []struct{ key, repository string }{
		{"AGENTGATEWAY_CONTROLLER_DIGEST", "cr.agentgateway.dev/controller"},
		{"AGENTGATEWAY_PROXY_DIGEST", "cr.agentgateway.dev/agentgateway"},
		{"METRICS_SERVER_IMAGE_DIGEST", "registry.k8s.io/metrics-server/metrics-server"},
		{"REGISTRY_IMAGE", "docker.io/library/registry"},
		{"POSTGRES_IMAGE", "docker.io/library/postgres"},
	} {
		m := regexp.MustCompile(`(?m)^` + pin.key + `=(?:[^@\n]*@)?(sha256:[a-f0-9]{64})$`).FindStringSubmatch(versions)
		require.Len(t, m, 2, pin.key)
		out = append(out, pin.repository+"@"+m[1])
	}
	return out
}

// platformScans is "registry:REF PLATFORM" of every call of Grype, in order.
func platformScans(t *testing.T, f *fixture) []string {
	t.Helper()
	var out []string
	for _, call := range f.callsTo(t, "grype") {
		args := strings.Split(call, "\t")
		require.Len(t, args, 8, call)
		out = append(out, args[3]+" "+args[5])
	}
	return out
}

func wantScans(images []string) []string {
	var out []string
	for _, image := range images {
		out = append(out, "registry:"+image+" linux/amd64", "registry:"+image+" linux/arm64")
	}
	return out
}

// platformTable is the table with the counts that counts gives for a row, "0 | 0" for a row it does not name.
func platformTable(images []string, counts map[string]string) string {
	var table strings.Builder
	table.WriteString(platformHead)
	for _, image := range images {
		name, _, _ := strings.Cut(image, "@")
		for _, platform := range []string{"linux/amd64", "linux/arm64"} {
			count, ok := counts[name+" "+platform]
			if !ok {
				count = "0 | 0"
			}
			table.WriteString("| " + image + " | " + platform + " | " + count + " |\n")
		}
	}
	return table.String()
}

// everyPlatformRow gives count to every row of images.
func everyPlatformRow(images []string, count string) map[string]string {
	out := map[string]string{}
	for _, image := range images {
		name, _, _ := strings.Cut(image, "@")
		out[name+" linux/amd64"], out[name+" linux/arm64"] = count, count
	}
	return out
}

func TestImageScanPlatform(t *testing.T) {
	t.Parallel()
	images := platformImages(t)
	args := []string{"--platform"}
	answer := func(t *testing.T, f *fixture, name, content string) {
		t.Helper()
		writeFile(t, filepath.Join(f.rec, name), content, 0o600)
	}
	// run has the summary file only in the caller's environment, so it reaches the script only if the script
	// keeps it.
	run := func(t *testing.T, f *fixture, extra ...string) (result, string) {
		t.Helper()
		summary := filepath.Join(t.TempDir(), "summary.md")
		res := scanIn(t, f, f.root, args, append([]string{"GITHUB_STEP_SUMMARY=" + summary}, extra...)...)
		data, err := os.ReadFile(summary) //nolint:gosec // the test's own file
		if !os.IsNotExist(err) {
			require.NoError(t, err)
		}
		return res, string(data)
	}
	// clean answers every scan with no finding.
	clean := func(t *testing.T) *fixture {
		t.Helper()
		f := scanFixture(t)
		answer(t, f, "out.json", grypeReport())
		return f
	}

	t.Run("scans exactly the tracked images, charts left out, on both platforms", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		res, summary := run(t, f)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, wantScans(images), platformScans(t, f))
		assert.Equal(t, platformTable(images, nil), res.stdout)
		assert.Equal(t, res.stdout, summary, "the job summary gets the same table")
		for _, call := range f.callsTo(t, "grype") {
			for _, unwanted := range []string{"/helm/", "/charts/", "kindest/node", "buildkit", "syft"} {
				assert.NotContains(t, call, unwanted)
			}
		}
	})

	t.Run("findings are counted for their image and platform and fail nothing", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		critical := scanMatch{"CVE-2026-0002", "Critical", "busybox", "1.37.0-r1", "not-fixed"}
		high := scanMatch{"GO-2026-7038", "High", "stdlib", "go1.27.4", "fixed"}
		answer(t, f, "out-postgres-arm64.json", grypeReport(critical, high, high,
			scanMatch{"GO-2026-7038", "High", "golang.org/x/net", "v0.1.0", "fixed"},
			scanMatch{"CVE-2026-0004", "Medium", "git", "2.54.1-r0", "fixed"}))
		answer(t, f, "out-registry.json", grypeReport(critical))
		res, summary := run(t, f)
		require.Equal(t, 0, res.code, res.stderr)
		want := platformTable(images, map[string]string{
			"docker.io/library/postgres linux/arm64": "1 | 2",
			"docker.io/library/registry linux/amd64": "1 | 0",
			"docker.io/library/registry linux/arm64": "1 | 0",
		})
		assert.Equal(t, want, res.stdout)
		assert.Equal(t, want, summary)
	})

	t.Run("the accepted file has no say", func(t *testing.T) {
		t.Parallel()
		for name, accepted := range map[string]string{
			"an expired acceptance": scanAccepted(scanAcceptance("GO-2026-7038", "mock-llm", scanDay(-1))),
			"an acceptance":         scanAccepted(scanAcceptance("GO-2026-7038", "registry", scanDay(30))),
			"a broken file":         "not JSON\n",
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				f := clean(t)
				f.write(t, "install/accepted-vulnerabilities.json", accepted)
				answer(t, f, "out-registry.json", grypeReport(scanMatch{"GO-2026-7038", "High", "stdlib", "go1.27.4", "fixed"}))
				res, _ := run(t, f)
				require.Equal(t, 0, res.code, res.stderr)
				assert.Contains(t, res.stdout, " | linux/amd64 | 0 | 1 |\n")
			})
		}
	})

	t.Run("the summary is appended to, and without one the table is only printed", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		summary := filepath.Join(t.TempDir(), "summary.md")
		writeFile(t, summary, "earlier\n", 0o600)
		res := scanIn(t, f, f.root, args, "GITHUB_STEP_SUMMARY="+summary)
		require.Equal(t, 0, res.code, res.stderr)
		data, err := os.ReadFile(summary) //nolint:gosec // the test's own file
		require.NoError(t, err)
		assert.Equal(t, "earlier\n"+res.stdout, string(data))

		for _, extra := range [][]string{nil, {"GITHUB_STEP_SUMMARY="}} {
			res = scanIn(t, f, f.root, args, extra...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Equal(t, platformTable(images, nil), res.stdout)
		}
	})

	for _, tc := range []struct{ name, file, content string }{
		{"Grype fails", "exit-postgres-amd64", "3"},
		{"the report is no report", "out-postgres-amd64.json", "{}\n"},
		{"a severity Grype does not define", "out-postgres-amd64.json", grypeReport(scanMatch{"CVE-2026-0013", "Severe", "git", "1", "fixed"})},
	} {
		t.Run("a scan that did not complete exits 1 and names the image: "+tc.name, func(t *testing.T) {
			t.Parallel()
			f := clean(t)
			answer(t, f, tc.file, tc.content)
			res, summary := run(t, f)
			assert.Equal(t, 1, res.code, res.stderr)
			postgres := images[len(images)-1]
			require.Contains(t, postgres, "postgres")
			assert.Contains(t, res.stderr, "error: the scan of "+postgres+" (linux/amd64) did not complete")
			assert.NotContains(t, res.stderr, "(linux/arm64)")
			want := platformTable(images, map[string]string{"docker.io/library/postgres linux/amd64": "not scanned | not scanned"})
			assert.Equal(t, want, res.stdout)
			assert.Equal(t, want, summary)
			assert.Equal(t, wantScans(images), platformScans(t, f), "the other scans still run")
		})
	}

	t.Run("a first image that did not complete stops no other", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		answer(t, f, "exit", "1")
		res, _ := run(t, f)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Equal(t, platformTable(images, everyPlatformRow(images, "not scanned | not scanned")), res.stdout)
		assert.Equal(t, wantScans(images), platformScans(t, f))
	})

	// A list that is malformed or empty: exit 2, and nothing is scanned.
	record := readRepoFile(t, "install", "oci-digests.txt")
	versions := readRepoFile(t, "install", "versions.env")
	digest := "sha256:" + strings.Repeat("a", 64)
	controller := "ghcr.io/kagent-dev/kagent/controller:1.1.1"
	const badLine = " is not registry/path:tag sha256:<64 lowercase hex>"
	const badImage = " is not a kagent or Substrate image on ghcr.io"
	lineNumber := strconv.Itoa(strings.Count(record, "\n") + 1)
	type listCase struct{ name, file, content, want string }
	var lists []listCase
	for _, bad := range []struct{ name, line, want string }{
		{"a tag without a digest", controller, badLine},
		{"a digest without a tag", "ghcr.io/kagent-dev/kagent/controller " + digest, badLine},
		{"a short digest", controller + " sha256:" + strings.Repeat("a", 63), badLine},
		{"an upper case digest", controller + " sha256:" + strings.Repeat("A", 64), badLine},
		{"something after the digest", controller + " " + digest + " x", badLine},
		{"another owner", "ghcr.io/someone/kagent/controller:1 " + digest, badImage},
		{"another registry", "docker.io/library/alpine:3 " + digest, badImage},
		{"a registry that starts like ghcr.io", "ghcr.io.example.com/kagent-dev/kagent/controller:1 " + digest, badImage},
	} {
		lists = append(lists, listCase{"a record with " + bad.name, digestsFile, record + bad.line + "\n", "line " + lineNumber + bad.want})
	}
	var charts []string
	for _, line := range strings.Split(record, "\n") {
		if strings.Contains(line, "/helm/") || strings.Contains(line, "/charts/") {
			charts = append(charts, line)
		}
	}
	lists = append(lists,
		listCase{"an empty record", digestsFile, "\n", digestsFile + " lists no image"},
		listCase{"a record of charts only", digestsFile, strings.Join(charts, "\n") + "\n", digestsFile + " lists no image"},
	)
	for _, pin := range []struct {
		key, value string
	}{
		{"AGENTGATEWAY_CONTROLLER_DIGEST", ""},
		{"AGENTGATEWAY_PROXY_DIGEST", "v1.8.1"},
		{"METRICS_SERVER_IMAGE_DIGEST", "sha256:abc"},
		{"REGISTRY_IMAGE", "registry:2"},
		{"REGISTRY_IMAGE", "other:2@" + digest},
		{"POSTGRES_IMAGE", "postgres:18.7-alpine"},
		{"POSTGRES_IMAGE", "postgres@" + digest},
		{"POSTGRES_IMAGE", ""},
	} {
		line := regexp.MustCompile(`(?m)^` + pin.key + `=.*$`)
		require.Regexp(t, line, versions)
		lists = append(lists, listCase{
			"the pin " + pin.key + "=" + pin.value, versionsFile,
			line.ReplaceAllLiteralString(versions, pin.key+"="+pin.value), versionsFile + ": " + pin.key + " is not ",
		})
	}
	for _, tc := range lists {
		t.Run(tc.name+" exits 2 and scans nothing", func(t *testing.T) {
			t.Parallel()
			f := clean(t)
			f.write(t, tc.file, tc.content)
			res, summary := run(t, f)
			assert.Equal(t, 2, res.code, "stdout: %s\nstderr: %s", res.stdout, res.stderr)
			assert.Contains(t, res.stderr, tc.want)
			assert.Empty(t, res.stdout)
			assert.Empty(t, summary)
			assert.Empty(t, f.callsTo(t, "grype"))
		})
	}

	t.Run("a missing record exits 2 and scans nothing", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		require.NoError(t, os.Remove(filepath.Join(f.root, digestsFile)))
		res, _ := run(t, f)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, digestsFile+" is missing")
		assert.Empty(t, f.callsTo(t, "grype"))
	})

	other := "sha256:" + strings.Repeat("e", 64)
	caller := []string{
		"AGENTGATEWAY_CONTROLLER_DIGEST=" + other, "AGENTGATEWAY_PROXY_DIGEST=" + other, "METRICS_SERVER_IMAGE_DIGEST=" + other,
		"REGISTRY_IMAGE=registry:9@" + other, "POSTGRES_IMAGE=postgres:9@" + other, "DIGESTS=/nowhere", "ROOT=/nowhere",
		"refs=" + other,
	}

	t.Run("no value of the caller's environment changes the list", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		res, _ := run(t, f, caller...)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Equal(t, wantScans(images), platformScans(t, f))
	})

	t.Run("a pin the file lacks is not taken from the caller", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		f.write(t, versionsFile, regexp.MustCompile(`(?m)^REGISTRY_IMAGE=.*\n`).ReplaceAllString(versions, ""))
		res, _ := run(t, f, caller...)
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "REGISTRY_IMAGE is not ")
		assert.Empty(t, f.callsTo(t, "grype"))
	})

	t.Run("one scratch database, an empty config and HTTPS for every scan", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		res, _ := run(t, f, "GRYPE_ONLY_FIXED=true", "GRYPE_DB_CACHE_DIR=/nowhere/db")
		require.Equal(t, 0, res.code, res.stderr)
		config, err := os.ReadFile(filepath.Join(f.rec, "config.empty"))
		require.NoError(t, err, "no call had an empty config file")
		assert.Len(t, strings.Fields(string(config)), 2*len(images))
		envs := f.childEnvs(t, "grype")
		require.Len(t, envs, 2*len(images))
		for _, env := range envs {
			assert.Equal(t, envs[0]["GRYPE_DB_CACHE_DIR"], env["GRYPE_DB_CACHE_DIR"])
			assert.Contains(t, env["GRYPE_DB_CACHE_DIR"], "drydock-home.")
			assert.Equal(t, "false", env["GRYPE_REGISTRY_INSECURE_USE_HTTP"])
			assert.NotContains(t, env, "GRYPE_ONLY_FIXED")
		}
	})

	t.Run("less than 8 GB free fails before any scan", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		scanFree(t, f, 8<<20-1)
		res, summary := run(t, f)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "less than 8 GB free")
		assert.Empty(t, summary)
		assert.Empty(t, f.callsTo(t, "grype"))
	})

	t.Run("a grype whose sha256 is not recorded is refused and not run", func(t *testing.T) {
		t.Parallel()
		f := clean(t)
		plant(t, f, "grype")
		res, _ := run(t, f)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "run make tools")
		assert.Empty(t, f.plantedRuns(t))
	})

	t.Run("make scan-platform runs this mode", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		copyFile(t, filepath.Join(repoRoot(t), "Makefile"), filepath.Join(f.root, "Makefile"), 0o600)
		res := f.make(t, "-n", "scan-platform")
		require.Equal(t, 0, res.code, res.stderr)
		assert.Contains(t, res.stdout, "hack/image-scan.sh --platform")
	})
}
