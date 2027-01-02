package hack_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// grypeStubBody is Grype for these tests: it answers each call from files in the recorder directory, chosen by
// image and architecture (out-IMAGE-ARCH.json, out-IMAGE.json or out.json, and likewise exit-*). Like the real one,
// with no -c it reads .grype.yaml of the current directory, whose ignore rules hide findings, and it refuses a
// config file that is not .yaml. It records in config.empty each call whose config file is empty.
const grypeStubBody = `config= ref= platform= prev=
for a in "$@"; do
  case "$prev" in
    -c) config="$a" ;;
    --platform) platform="$a" ;;
  esac
  case "$a" in
    registry:*) ref="${a#registry:}" ;;
    docker-archive:*) file="${a##*/}"; ref=snapshot-store@built; platform="linux/${file#built-}"; platform="${platform%.tar}" ;;
  esac
  prev="$a"
done
name="${ref%@*}"
name="${name##*/}"
arch="${platform##*/}"
if [ -z "$config" ]; then
  if [ -f .grype.yaml ]; then
    printf '{"matches":[]}\n'
    exit 0
  fi
else
  case "$config" in *.yaml) ;; *) echo "unsupported config type" >&2; exit 1 ;; esac
  if [ -f "$config" ] && [ ! -s "$config" ]; then printf '%s\n' "$config" >> "$REC/config.empty"; fi
fi
status=0
for f in "$REC/exit-$name-$arch" "$REC/exit"; do
  if [ -f "$f" ]; then status="$(cat "$f")"; break; fi
done
for f in "$REC/out-$name-$arch.json" "$REC/out-$name.json" "$REC/out.json"; do
  if [ -f "$f" ]; then cat "$f"; break; fi
done
exit "$status"`

type scanMatch struct{ id, severity, pkg, version, fix string }

// grypeReport is the part of Grype's JSON report that the script reads.
func grypeReport(matches ...scanMatch) string {
	list := []map[string]any{}
	for _, m := range matches {
		list = append(list, map[string]any{
			"vulnerability": map[string]any{"id": m.id, "severity": m.severity, "fix": map[string]any{"state": m.fix}},
			"artifact":      map[string]any{"name": m.pkg, "version": m.version},
		})
	}
	b, err := json.Marshal(map[string]any{"matches": list})
	if err != nil {
		panic(err)
	}
	return string(b) + "\n"
}

// scanDay is the UTC date n days from today, as the accepted file writes it. The script takes the date from the
// clock and has no setting that fakes it.
func scanDay(n int) string { return time.Now().UTC().AddDate(0, 0, n).Format("2006-01-02") }

func scanAcceptance(id, image, expires string) map[string]any {
	return map[string]any{"id": id, "image": image, "expires": expires, "reason": "not reachable from any input we take"}
}

// scanAccepted is an accepted file holding entries.
func scanAccepted(entries ...any) string {
	if entries == nil {
		entries = []any{}
	}
	b, err := json.Marshal(map[string]any{"accepted": entries})
	if err != nil {
		panic(err)
	}
	return string(b) + "\n"
}

// scanFixture holds the script, an empty accepted file, a published list with no image, the verified Grype and jq
// stubs, and a df that reports plenty of room.
func scanFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "image-scan.sh")
	f.write(t, "install/accepted-vulnerabilities.json", scanAccepted())
	f.write(t, "install/published-images.txt", "# no image yet\n")
	f.trusted(t, "grype", grypeStubBody)
	f.trusted(t, "jq", `exec "`+realJQ(t)+`" "$@"`)
	scanFree(t, f, 100<<20)
	return f
}

// scanFree makes df report kib KiB available.
func scanFree(t *testing.T, f *fixture, kib int) {
	t.Helper()
	f.stub(t, "df", `printf 'Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/disk1 999999999 1 `+
		strconv.Itoa(kib)+` 1%% /\n'`)
}

// scanIn runs the script with dir as its current directory. extra is the caller's environment only: unlike
// fixture.run, it is not handed back to the stubs past env -i.
func scanIn(t *testing.T, f *fixture, dir string, args []string, extra ...string) result {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), filepath.Join(f.root, "hack", "image-scan.sh"), args...) //nolint:gosec // fixture script
	cmd.Dir = dir
	cmd.Env = f.env(extra...)
	f.writeTestEnv(t, f.env())
	return f.finish(t, "image-scan.sh", cmd)
}

func TestImageScan(t *testing.T) {
	t.Parallel()
	digest := "@sha256:" + strings.Repeat("a", 64)
	ref := "ghcr.io/hmetcalfew/drydock/snapshot-store" + digest
	mockRef := "ghcr.io/hmetcalfew/drydock/mock-llm@sha256:" + strings.Repeat("b", 64)
	one := []string{"snapshot-store", ref}

	high := scanMatch{"GO-2026-7038", "High", "stdlib", "go1.27.4", "fixed"}
	critical := scanMatch{"CVE-2026-0002", "Critical", "busybox", "1.37.0-r1", "not-fixed"}
	medium := scanMatch{"CVE-2026-100408", "Medium", "git", "2.54.1-r0", "unknown"}
	ghsa := scanMatch{"GHSA-abcd-2345-wxyz", "High", "golang.org/x/net", "v0.1.0", "fixed"}
	clean := map[string]string{"out.json": grypeReport()}
	found := func(m ...scanMatch) map[string]string { return map[string]string{"out.json": grypeReport(m...)} }
	good := scanAcceptance(high.id, "snapshot-store", scanDay(30))
	with := func(key string, value any) map[string]any {
		entry := scanAcceptance(high.id, "snapshot-store", scanDay(30))
		if value == nil {
			delete(entry, key)
		} else {
			entry[key] = value
		}
		return entry
	}
	longest := scanAcceptance(ghsa.id, "snapshot-store", scanDay(30))
	longest["reason"] = strings.Repeat("r", 200)
	const file = "install/accepted-vulnerabilities.json"
	const noImage = "error: install/published-images.txt lists no image\n"
	highLine := "GO-2026-7038 High stdlib go1.27.4 fix:fixed\n"
	listed := func(platform string) string {
		return "error: " + ref + " (" + platform + ") has 1 Critical or High findings that are not accepted:"
	}
	incomplete := "error: the scan of " + ref + " (linux/amd64) did not complete"
	passed := func(below, accepted int) string {
		return "scan passed: " + ref + " (" + strconv.Itoa(below) + " findings below High, " + strconv.Itoa(accepted) + " accepted)\n"
	}
	unused := "note: " + file + ": " + high.id + " for snapshot-store matches no Critical or High finding"

	type scanCase struct {
		name      string
		args      []string
		accepted  string
		published string
		answers   map[string]string // the Grype stub's files, by name
		code      int
		stdout    []string
		stderr    []string
		not       []string // in neither stream
		scans     int      // calls of Grype
	}
	tests := []scanCase{
		// the rule
		{name: "no findings pass", answers: clean, stdout: []string{passed(0, 0)}, scans: 2},
		{
			name: "findings below High pass", answers: found(medium, scanMatch{"CVE-2026-0004", "Low", "git", "2.54.1-r0", "fixed"},
				scanMatch{"CVE-2026-0005", "Negligible", "git", "2.54.1-r0", "fixed"}, scanMatch{"CVE-2026-0006", "Unknown", "git", "2.54.1-r0", "fixed"}),
			stdout: []string{passed(4, 0)}, scans: 2,
		},
		{
			name: "one High fails and is listed", answers: found(high, medium), code: 1,
			stderr: []string{listed("linux/amd64"), listed("linux/arm64"), highLine}, not: []string{"scan passed", "CVE-2026-100408"}, scans: 2,
		},
		{
			name: "a Critical with no fix fails", answers: found(critical), code: 1,
			stderr: []string{"CVE-2026-0002 Critical busybox 1.37.0-r1 fix:not-fixed\n"}, scans: 2,
		},
		{
			name: "a High on the second platform only fails", code: 1,
			answers: map[string]string{"out-snapshot-store-amd64.json": grypeReport(), "out-snapshot-store-arm64.json": grypeReport(high)},
			stderr:  []string{listed("linux/arm64"), highLine}, not: []string{"(linux/amd64)", "scan passed"}, scans: 2,
		},
		{
			name: "the same finding twice is listed once", answers: found(high, high), code: 1,
			stderr: []string{listed("linux/amd64")}, scans: 2,
		},
		{
			name: "a finding cannot start a line of its own", answers: found(scanMatch{high.id, "High", "pkg\n::error::x", "1", "fixed"}), code: 1,
			stderr: []string{"GO-2026-7038 High pkg?::error::x 1 fix:fixed\n"}, not: []string{"\n::error"}, scans: 2,
		},

		// accepted findings
		{name: "a High accepted for this image passes", accepted: scanAccepted(good), answers: found(high), stdout: []string{passed(0, 1)}, not: []string{"matches no"}, scans: 2},
		{
			name: "an acceptance for another image does not count", accepted: scanAccepted(scanAcceptance(high.id, "mock-llm", scanDay(30))),
			answers: found(high), code: 1, stderr: []string{highLine}, scans: 2,
		},
		{
			name: "an acceptance of another id does not count", accepted: scanAccepted(scanAcceptance("CVE-2026-0009", "snapshot-store", scanDay(30))),
			answers: found(high), code: 1, stderr: []string{highLine, "CVE-2026-0009 for snapshot-store matches no"}, scans: 2,
		},
		{
			name: "reasons of 10 and of 200 characters are allowed", accepted: scanAccepted(with("reason", strings.Repeat("r", 10)), longest),
			answers: found(high, ghsa), stdout: []string{passed(0, 2)}, scans: 2,
		},
		{name: "an entry that matches nothing is reported and does not fail", accepted: scanAccepted(good), answers: clean, stdout: []string{passed(0, 0)}, stderr: []string{unused}, scans: 2},
		{
			name: "an entry for another image is not reported by a single scan", accepted: scanAccepted(scanAcceptance(high.id, "mock-llm", scanDay(30))),
			answers: clean, not: []string{"matches no"}, scans: 2,
		},

		// entries of platform images, which are named by a repository
		{
			name:     "an entry of a platform image accepts nothing of drydock's and is not reported by a single scan",
			accepted: scanAccepted(scanAcceptance(high.id, "ghcr.io/hmetcalfew/drydock/snapshot-store", scanDay(30))),
			answers:  found(high), code: 1, stderr: []string{highLine}, not: []string{"matches no"}, scans: 2,
		},
		{
			name: "the published run does not report an entry of a platform image", args: []string{"--published"}, published: ref + "\n",
			accepted: scanAccepted(scanAcceptance(high.id, "docker.io/library/postgres", scanDay(30))), answers: clean, not: []string{"matches no"}, scans: 2,
		},

		// expiry
		{
			name: "an expired acceptance fails", accepted: scanAccepted(scanAcceptance(high.id, "snapshot-store", scanDay(-1))), answers: found(high), code: 1,
			stderr: []string{"error: " + file + ": the acceptance of GO-2026-7038 for snapshot-store expired on " + scanDay(-1) + "; remove it or renew it in a pull request\n"},
			not:    []string{"scan passed"},
		},
		{
			name: "an expired acceptance of another image fails this scan too", accepted: scanAccepted(scanAcceptance(high.id, "mock-llm", scanDay(-40))), answers: clean, code: 1,
			stderr: []string{"the acceptance of GO-2026-7038 for mock-llm expired on " + scanDay(-40)}, not: []string{"scan passed"},
		},
		{name: "an acceptance holds through its date", accepted: scanAccepted(scanAcceptance(high.id, "snapshot-store", scanDay(0))), answers: found(high), scans: 2},
		{name: "an expiry 90 days ahead is allowed", accepted: scanAccepted(scanAcceptance(high.id, "snapshot-store", scanDay(90))), answers: found(high), scans: 2},
		{
			name: "an expiry 91 days ahead is refused", accepted: scanAccepted(scanAcceptance(high.id, "snapshot-store", scanDay(91))), answers: found(high), code: 2,
			stderr: []string{"error: " + file + ": GO-2026-7038 for snapshot-store: expires is more than 90 days ahead\n"},
		},

		// the scan itself
		{
			name: "a Grype that exits 3 did not complete", answers: map[string]string{"out.json": grypeReport(), "exit": "3"}, code: 1,
			stderr: []string{incomplete, "(linux/arm64) did not complete"}, not: []string{"scan passed"}, scans: 2,
		},
		{
			name: "one platform that did not complete fails", code: 1,
			answers: map[string]string{"out.json": grypeReport(), "exit-snapshot-store-amd64": "1"},
			stderr:  []string{incomplete}, not: []string{"scan passed", "(linux/arm64)"}, scans: 2,
		},
		{name: "a Grype that prints {} did not complete", answers: map[string]string{"out.json": "{}\n"}, code: 1, stderr: []string{incomplete}, not: []string{"scan passed"}, scans: 2},
		{name: "a Grype that prints nothing did not complete", code: 1, stderr: []string{incomplete}, not: []string{"scan passed"}, scans: 2},
		{name: "a Grype that prints text did not complete", answers: map[string]string{"out.json": "no database\n"}, code: 1, stderr: []string{incomplete}, not: []string{"scan passed"}, scans: 2},
		{name: "matches that is not a list did not complete", answers: map[string]string{"out.json": `{"matches":{}}`}, code: 1, stderr: []string{incomplete}, scans: 2},
		{
			name: "a match with no severity did not complete", answers: map[string]string{"out.json": `{"matches":[{"vulnerability":{"id":"CVE-2026-0007"},"artifact":{}}]}`},
			code: 1, stderr: []string{incomplete}, not: []string{"scan passed"}, scans: 2,
		},
		{
			name: "a scan that did not complete reports no unused entry", accepted: scanAccepted(good), answers: map[string]string{"out.json": "{}\n"}, code: 1,
			not: []string{"matches no"}, scans: 2,
		},

		// the published list
		{name: "a published list with no image fails", args: []string{"--published"}, code: 1, stderr: []string{noImage}},
		{name: "comments and blank lines are no images", args: []string{"--published"}, published: "# a\n\n   \n  # b\n", code: 1, stderr: []string{noImage}},
		{
			name: "every published image is scanned, past a failing one", args: []string{"--published"}, published: "# list\n" + ref + "\n\n" + mockRef + "\n",
			accepted: scanAccepted(scanAcceptance(high.id, "mock-llm", scanDay(30))), answers: found(high), code: 1,
			stderr: []string{listed("linux/amd64"), listed("linux/arm64")}, stdout: []string{"scan passed: " + mockRef + " (0 findings below High, 1 accepted)\n"},
			not: []string{"matches no", "scan passed: " + ref}, scans: 4,
		},
		{name: "a last line with no newline is scanned", args: []string{"--published"}, published: ref, answers: clean, stdout: []string{passed(0, 0)}, scans: 2},
		{
			name: "the published run reports an entry of an image it does not hold", args: []string{"--published"}, published: ref + "\n",
			accepted: scanAccepted(scanAcceptance(high.id, "mock-llm", scanDay(30))), answers: clean, stderr: []string{"GO-2026-7038 for mock-llm matches no"}, scans: 2,
		},
		{
			name: "an expired acceptance fails with nothing published", args: []string{"--published"},
			accepted: scanAccepted(scanAcceptance(high.id, "mock-llm", scanDay(-1))), code: 1, stderr: []string{"expired on"}, not: []string{"lists no image"},
		},
	}

	// Files that break the rules: exit 2, and nothing is scanned.
	for _, bad := range []struct{ name, accepted, want string }{
		{"an unknown key", scanAccepted(with("ticket", "x")), high.id + " for snapshot-store: the keys are not exactly expires, id, image and reason"},
		{"a missing key", scanAccepted(with("reason", nil)), "the keys are not exactly"},
		{"an entry that is not an object", scanAccepted("CVE-2026-0001"), "entry 1: the keys are not exactly"},
		{"two entries for one id and image", scanAccepted(good, scanAcceptance(high.id, "snapshot-store", scanDay(10))), high.id + " for snapshot-store: listed more than once"},
		{"an id of another kind", scanAccepted(with("id", "CVE-2026-1")), "CVE-2026-1 for snapshot-store: the id is not a CVE, GO or GHSA id"},
		{"an id with a newline", scanAccepted(with("id", "CVE-2026-0001\n")), "CVE-2026-0001? for snapshot-store: the id is not"},
		{"an image that is no name", scanAccepted(with("image", "Snapshot Store")), "for Snapshot Store: the image is not an image name"},
		{"a platform image with no registry", scanAccepted(with("image", "library/postgres")), "for library/postgres: the image is not an image name"},
		{"a platform image with a tag", scanAccepted(with("image", "docker.io/library/postgres:18")), "without tag or digest"},
		{"a platform image with a digest", scanAccepted(with("image", "docker.io/library/postgres"+digest)), "without tag or digest"},
		{"a platform image with an upper case path", scanAccepted(with("image", "docker.io/library/Postgres")), "the image is not an image name"},
		{"a platform image with a newline", scanAccepted(with("image", "docker.io/library/postgres\n")), "the image is not an image name"},
		{"a reason of 9 characters", scanAccepted(with("reason", "too short")), "the reason is not 10 to 200 characters"},
		{"a reason of 201 characters", scanAccepted(with("reason", strings.Repeat("r", 201))), "the reason is not 10 to 200 characters"},
		{"an expiry that is a word", scanAccepted(with("expires", "soon")), "expires is not a date"},
		{"an expiry that is no day of the calendar", scanAccepted(with("expires", "2026-02-30")), "expires is not a date"},
		{"an expiry with a time", scanAccepted(with("expires", scanDay(1)+"T00:00:00Z")), "expires is not a date"},
		{"an expiry that is a number", scanAccepted(with("expires", 20270101)), "expires is not a date"},
		{"a list at the top", "[]\n", "not one object whose only key is the list accepted"},
		{"another key at the top", `{"accepted": [], "ignore": []}`, "not one object whose only key is the list accepted"},
		{"accepted that is not a list", `{"accepted": {}}`, "not one object whose only key is the list accepted"},
		{"two documents", `{"accepted": []} {"accepted": []}`, "not one object whose only key is the list accepted"},
		{"nothing in it", "\n", "not one object whose only key is the list accepted"},
		{"a file that is not JSON", "accepted: []\n", "cannot be read as JSON"},
	} {
		tests = append(tests, scanCase{
			name: "the accepted file with " + bad.name + " is refused", accepted: bad.accepted, answers: found(high), code: 2,
			stderr: []string{"error: " + file + ": ", bad.want}, not: []string{"scan passed"},
		})
	}

	// References and names that are refused: exit 2, and Grype is not called.
	for _, bad := range []struct{ name, ref string }{
		{"a tag", "ghcr.io/hmetcalfew/drydock/snapshot-store:v1"},
		{"a tag beside the digest", "ghcr.io/hmetcalfew/drydock/snapshot-store:v1" + digest},
		{"another registry", "docker.io/library/alpine" + digest},
		{"a registry that starts like ghcr.io", "ghcr.io.example.com/a/b" + digest},
		{"another local port", "localhost:5001/snapshot-store" + digest},
		{"a short digest", "ghcr.io/a/b@sha256:" + strings.Repeat("a", 63)},
		{"something after the digest", ref + " --add-cpes-if-none"},
		{"a source scheme", "docker:" + ref},
	} {
		tests = append(tests, scanCase{
			name: "a reference with " + bad.name + " is refused", args: []string{"snapshot-store", bad.ref}, code: 2,
			stderr: []string{"error: " + bad.ref + " is not an image pinned by digest on localhost:5000 or ghcr.io\n"},
		})
	}
	// A severity that Grype does not print is not one below High: the report cannot be read, so nothing passed.
	for _, severity := range []string{"", "HIGH", "critical", "High ", "Severe"} {
		tests = append(tests, scanCase{
			name:    "the severity " + strconv.Quote(severity) + " did not complete",
			answers: found(medium, scanMatch{"CVE-2026-0013", severity, "git", "2.54.1-r0", "fixed"}), code: 1,
			stderr: []string{incomplete}, not: []string{"scan passed"}, scans: 2,
		})
	}
	for _, bad := range []string{"Snapshot-Store", "x", "-store", "a/b", strings.Repeat("a", 42), ""} {
		tests = append(tests, scanCase{name: "the image name " + strconv.Quote(bad) + " is refused", args: []string{bad, ref}, code: 2, stderr: []string{"is not an image name"}})
	}
	for _, args := range [][]string{{}, {"snapshot-store"}, {"snapshot-store", ref, "extra"}, {"--published", "extra"}, {"--platform", "extra"},
		{"--built", "extra"}, {"--all"}} {
		tests = append(tests, scanCase{name: "usage for " + strconv.Quote(strings.Join(args, " ")), args: append([]string{}, args...), code: 2, stderr: []string{"usage: image-scan.sh IMAGE REF | image-scan.sh --published | image-scan.sh --built | image-scan.sh --platform"}})
	}
	// Lines of the published list that are not a drydock image pinned by digest: exit 2, and nothing is scanned,
	// not even the good line before.
	for _, bad := range []struct{ name, line string }{
		{"a tag", "ghcr.io/hmetcalfew/drydock/mock-llm:v1"},
		{"another owner", "ghcr.io/someone/drydock/mock-llm" + digest},
		{"a path with one more segment", "ghcr.io/hmetcalfew/drydock/x/mock-llm" + digest},
		{"a local registry", "localhost:5000/mock-llm" + digest},
		{"a comment after the reference", mockRef + " # v1"},
	} {
		tests = append(tests, scanCase{
			name: "a published list with " + bad.name + " is refused", args: []string{"--published"}, published: ref + "\n" + bad.line + "\n", answers: clean, code: 2,
			stderr: []string{"error: install/published-images.txt: line 2 is not a ghcr.io/hmetcalfew/drydock image pinned by digest\n"},
		})
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := scanFixture(t)
			if tc.accepted != "" {
				f.write(t, "install/accepted-vulnerabilities.json", tc.accepted)
			}
			if tc.published != "" {
				f.write(t, "install/published-images.txt", tc.published)
			}
			for name, content := range tc.answers {
				writeFile(t, filepath.Join(f.rec, name), content, 0o600)
			}
			args := tc.args
			if args == nil {
				args = one
			}
			res := f.run(t, "image-scan.sh", args)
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
			assert.Len(t, f.callsTo(t, "grype"), tc.scans, "calls of Grype: %v", f.callsTo(t, "grype"))
		})
	}

	t.Run("Grype gets an empty config, its own settings and none of the caller's", func(t *testing.T) {
		t.Parallel()
		f := scanFixture(t)
		writeFile(t, filepath.Join(f.rec, "out.json"), grypeReport(), 0o600)
		tmp := shortTmp(t)
		res := scanIn(t, f, f.root, one, "TMPDIR="+tmp, "GRYPE_ONLY_FIXED=true", "GRYPE_CONFIG=/nowhere/grype.yaml",
			"GRYPE_DB_CACHE_DIR=/nowhere/db", "GRYPE_DB_AUTO_UPDATE=false", "DOCKER_CONFIG=/nowhere/docker")
		require.Equal(t, 0, res.code, res.stderr)

		calls := f.callsTo(t, "grype")
		require.Len(t, calls, 2)
		config, err := os.ReadFile(filepath.Join(f.rec, "config.empty"))
		require.NoError(t, err, "no call had an empty config file")
		configs := strings.Fields(string(config))
		require.Len(t, configs, 2, "every call has an empty config file")
		for i, platform := range []string{"linux/amd64", "linux/arm64"} {
			assert.Equal(t, "grype\t-c\t"+configs[i]+"\tregistry:"+ref+"\t--platform\t"+platform+"\t-o\tjson", calls[i])
		}

		scratch := filepath.Join(tmp, "dd."+strconv.Itoa(os.Getuid()), "drydock-home.")
		envs := f.childEnvs(t, "grype")
		require.Len(t, envs, 2)
		for _, env := range envs {
			assert.True(t, strings.HasPrefix(env["GRYPE_DB_CACHE_DIR"], scratch), "the database is in the scratch directory: %s", env["GRYPE_DB_CACHE_DIR"])
			assert.Equal(t, envs[0]["GRYPE_DB_CACHE_DIR"], env["GRYPE_DB_CACHE_DIR"], "one database a run")
			assert.True(t, strings.HasPrefix(env["HOME"], scratch), "no Docker login: %s", env["HOME"])
			assert.True(t, strings.HasPrefix(env["TMPDIR"], scratch), "pulled layers are removed with the run: %s", env["TMPDIR"])
			assert.Equal(t, "false", env["GRYPE_CHECK_FOR_APP_UPDATE"])
			assert.Equal(t, "false", env["GRYPE_REGISTRY_INSECURE_USE_HTTP"])
			for _, name := range []string{"GRYPE_ONLY_FIXED", "GRYPE_CONFIG", "GRYPE_DB_AUTO_UPDATE", "DOCKER_CONFIG"} {
				assert.NotContains(t, env, name)
			}
		}
		assert.Empty(t, leftovers(t, tmp), "the database is removed on exit")
	})

	t.Run("one database for every image of a published run", func(t *testing.T) {
		t.Parallel()
		f := scanFixture(t)
		writeFile(t, filepath.Join(f.rec, "out.json"), grypeReport(), 0o600)
		f.write(t, "install/published-images.txt", ref+"\n"+mockRef+"\n")
		res := f.run(t, "image-scan.sh", []string{"--published"})
		require.Equal(t, 0, res.code, res.stderr)
		envs := f.childEnvs(t, "grype")
		require.Len(t, envs, 4)
		for _, env := range envs {
			assert.Equal(t, envs[0]["GRYPE_DB_CACHE_DIR"], env["GRYPE_DB_CACHE_DIR"])
		}
	})

	t.Run("only localhost:5000 is read over HTTP", func(t *testing.T) {
		t.Parallel()
		f := scanFixture(t)
		writeFile(t, filepath.Join(f.rec, "out.json"), grypeReport(), 0o600)
		res := f.run(t, "image-scan.sh", []string{"snapshot-store", "localhost:5000/snapshot-store" + digest})
		require.Equal(t, 0, res.code, res.stderr)
		envs := f.childEnvs(t, "grype")
		require.Len(t, envs, 2)
		for _, env := range envs {
			assert.Equal(t, "true", env["GRYPE_REGISTRY_INSECURE_USE_HTTP"])
		}
	})

	for _, where := range []string{"the repository root", "another current directory"} {
		t.Run("a .grype.yaml planted in "+where+" changes nothing", func(t *testing.T) {
			t.Parallel()
			f := scanFixture(t)
			writeFile(t, filepath.Join(f.rec, "out.json"), grypeReport(high), 0o600)
			dir := f.root
			if where != "the repository root" {
				dir = t.TempDir()
			}
			writeFile(t, filepath.Join(dir, ".grype.yaml"), "ignore:\n  - vulnerability: "+high.id+"\n", 0o600)
			res := scanIn(t, f, dir, one)
			assert.Equal(t, 1, res.code, "stdout: %s\nstderr: %s", res.stdout, res.stderr)
			assert.Contains(t, res.stderr, highLine)
			config, err := os.ReadFile(filepath.Join(f.rec, "config.empty"))
			require.NoError(t, err, "no call had -c with an empty .yaml file")
			assert.Len(t, strings.Fields(string(config)), 2)
		})
	}

	t.Run("a grype whose sha256 is not recorded is refused and not run", func(t *testing.T) {
		t.Parallel()
		f := scanFixture(t)
		plant(t, f, "grype")
		res := f.run(t, "image-scan.sh", one)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "run make tools")
		assert.NotContains(t, res.stdout, "scan passed")
		assert.Empty(t, f.plantedRuns(t))
	})

	for _, tc := range []struct {
		name        string
		kib, code   int
		scans       int
		wantMessage string
	}{
		{name: "8 GB free is enough", kib: 8 << 20, scans: 2},
		{name: "less than 8 GB free fails before any scan", kib: 8<<20 - 1, code: 1, wantMessage: "less than 8 GB free"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := scanFixture(t)
			writeFile(t, filepath.Join(f.rec, "out.json"), grypeReport(), 0o600)
			scanFree(t, f, tc.kib)
			res := f.run(t, "image-scan.sh", one)
			assert.Equal(t, tc.code, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantMessage)
			assert.Len(t, f.callsTo(t, "grype"), tc.scans)
		})
	}

	t.Run("the script accepts the tracked files and scans every listed image on both platforms", func(t *testing.T) {
		t.Parallel()
		f := scanFixture(t)
		writeFile(t, filepath.Join(f.rec, "out.json"), grypeReport(), 0o600)
		for _, name := range []string{"accepted-vulnerabilities.json", "published-images.txt"} {
			f.write(t, "install/"+name, readRepoFile(t, "install", name))
		}
		listed := regexp.MustCompile(`(?m)^ghcr\.io/.*$`).FindAllString(readRepoFile(t, "install", "published-images.txt"), -1)
		require.NotEmpty(t, listed)
		var want []string
		for _, image := range listed {
			want = append(want, "registry:"+image+" linux/amd64", "registry:"+image+" linux/arm64")
		}
		res := f.run(t, "image-scan.sh", []string{"--published"})
		require.Equal(t, 0, res.code, res.stderr)
		var got []string
		for _, call := range f.callsTo(t, "grype") {
			args := strings.Split(call, "\t")
			require.Len(t, args, 8)
			got = append(got, args[3]+" "+args[5])
		}
		assert.Equal(t, want, got)
	})
}
