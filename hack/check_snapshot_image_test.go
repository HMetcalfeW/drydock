package hack_test

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	csiBlob   = "1111111111111111111111111111111111111111"
	csiTree   = "2222222222222222222222222222222222222222"
	csiCommit = "3333333333333333333333333333333333333333"
)

// csiDocker stands in for docker. A build that writes a tar packs the fixture's tree of that platform, and the
// other calls answer as the real image would. CSI_* variables make one answer wrong.
const csiDocker = `platform="" dest="" prev=""
for a in "$@"; do
  [ "$prev" != --platform ] || platform="${a#linux/}"
  [ "$prev" != --output ] || dest="${a#type=tar,dest=}"
  prev="$a"
done
case "$1" in
  version) echo "${CSI_SERVER:-arm64}" ;;
  build)
    [ -z "${CSI_BUILD_FAILS:-}" ] || exit 1
    [ -z "$dest" ] || { cd "$REC/tree-$platform" && COPYFILE_DISABLE=1 tar -cf "$dest" -- *; }
    ;;
  image) [ "$2" != inspect ] || echo "${CSI_USER-65532:65532}" ;;
  run) echo container ;;
  exec)
    shift 4
    case "$*" in *"${CSI_FAIL:-no such command}"*) echo 'fatal: it broke' >&2; exit 128 ;; esac
    case "$*" in
      version) echo "git version ${CSI_GIT:-2.54.1}" ;;
      *hash-object*) cat >/dev/null; echo ` + csiBlob + ` ;;
      *mktree) cat >/dev/null; echo ` + csiTree + ` ;;
      *commit-tree*) echo ` + csiCommit + ` ;;
      *pack-objects*) cat >/dev/null; printf 'PACKbytes' ;;
      *index-pack*) cat >"$REC/index-pack.stdin" ;;
      *--http-backend-info-refs*) [ -n "${CSI_NO_REFS:-}" ] || echo '` + csiCommit + ` refs/heads/main' ;;
      upload-pack*) cat >"$REC/fetch.request"; [ -n "${CSI_NO_PACK:-}" ] || printf '0008NAK\nPACKbytes' ;;
    esac
    ;;
esac`

// csiPackages is the package record of the four packages, as Alpine writes one.
var csiPackages = map[string]string{"musl": "1.2.6-r3", "git": "2.54.1-r0", "pcre2": "10.49-r0", "zlib": "1.4-r0"}

func csiRecord(packages map[string]string) string {
	var b strings.Builder
	for _, name := range []string{"musl", "busybox", "git", "pcre2", "zlib"} {
		if version, ok := packages[name]; ok {
			b.WriteString("C:Q1abc=\nP:" + name + "\nV:" + version + "\nA:aarch64\nF:usr/lib\n\n")
		}
	}
	return b.String()
}

// csiFixture holds the two platforms' file trees as the Dockerfile makes them.
func csiFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "check-snapshot-image.sh")
	f.gitInit(t)
	f.stub(t, "docker", csiDocker)
	for arch, loader := range map[string]string{"amd64": "x86_64", "arm64": "aarch64"} {
		tree := filepath.Join(f.rec, "tree-"+arch)
		for name, content := range map[string]string{
			"etc/os-release":                  "NAME=\"Alpine Linux\"\nID=alpine\nVERSION_ID=3.24.4\n",
			"lib/apk/db/installed":            csiRecord(csiPackages),
			"lib/ld-musl-" + loader + ".so.1": "loader",
			"snapshot-store":                  "store",
			"usr/bin/git":                     "git",
			"usr/lib/libpcre2-8.so.0":         "pcre2",
			"usr/lib/libz.so.1":               "zlib",
		} {
			writeFile(t, filepath.Join(tree, name), content, 0o600)
		}
	}
	return f
}

// gitCalls are the git commands the script ran in the image, their arguments joined by spaces.
func gitCalls(t *testing.T, f *fixture) []string {
	t.Helper()
	var out []string
	for _, call := range f.callsTo(t, "docker") {
		fields := strings.Split(call, "\t")
		if fields[1] == "exec" {
			require.Equal(t, "git", fields[4], call)
			out = append(out, strings.Join(fields[5:], " "))
		}
	}
	return out
}

func TestCheckSnapshotImagePasses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, server, platform string
		env                    []string
	}{
		{name: "an arm64 server", server: "arm64", platform: "arm64"},
		{name: "an amd64 server", server: "amd64", platform: "amd64"},
		{name: "a server that says x86_64", server: "x86_64", platform: "amd64"},
		{name: "another drydock platform", server: "arm64", platform: "arm64", env: []string{"DRYDOCK_PLATFORM=existing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := csiFixture(t)
			res := f.run(t, "check-snapshot-image.sh", nil, append([]string{"CSI_SERVER=" + tc.server}, tc.env...)...)
			require.Equal(t, 0, res.code, res.stderr)
			assert.Contains(t, res.stderr, "git 2.54.1 works on linux/"+tc.platform)

			calls := strings.Join(f.callsTo(t, "docker"), "\n")
			build := "docker\tbuild\t--provenance=false\t--sbom=false\t-q\t--platform\t"
			dockerfile := "\t-f\t" + filepath.Join(f.root, "images", "snapshot-store", "Dockerfile")
			for _, arch := range []string{"amd64", "arm64"} {
				assert.Contains(t, calls, build+"linux/"+arch+dockerfile+"\t--output\ttype=tar,dest=")
			}
			assert.Regexp(t, regexp.QuoteMeta(build+"linux/"+tc.platform+dockerfile+"\t-t\t")+`drydock/snapshot-store:check-\d+\t`, calls)
			assert.Regexp(t, `docker\trun\t-d\t-i\t--name\tdrydock-snapshot-check-\d+\t--network\tnone\t--read-only\t--cap-drop\tALL\t`, calls)
			assert.Contains(t, calls, "\t-e\tGIT_CONFIG_NOSYSTEM=1\t")
			assert.Regexp(t, `docker\trm\t-f\tdrydock-snapshot-check-\d+`, calls, "the container is removed")
			assert.Regexp(t, `docker\timage\trm\tdrydock/snapshot-store:check-\d+`, calls, "the tag is removed")

			assert.Equal(t, []string{
				"version",
				"init --quiet --bare --template= --initial-branch=main /w/source.git",
				"init --quiet --bare --template= --initial-branch=main /w/store.git",
				"--git-dir=/w/source.git hash-object -w --stdin",
				"--git-dir=/w/source.git mktree",
				"--git-dir=/w/source.git commit-tree " + csiTree + " -m check",
				"--git-dir=/w/source.git pack-objects --quiet --revs --stdout",
				"--git-dir=/w/store.git index-pack --fsck-objects --stdin",
				"--git-dir=/w/store.git update-ref refs/heads/main " + csiCommit,
				"--git-dir=/w/store.git cat-file --batch-all-objects --batch-check=%(objectname) %(objecttype) %(objectsize) %(deltabase)",
				"--git-dir=/w/store.git cat-file commit " + csiCommit,
				"--git-dir=/w/store.git ls-tree -r -t -z -l --full-tree " + csiCommit,
				"--git-dir=/w/store.git cat-file blob " + csiBlob,
				"upload-pack --stateless-rpc --http-backend-info-refs /w/store.git",
				"upload-pack --stateless-rpc /w/store.git",
			}, gitCalls(t, f))
			request, err := os.ReadFile(filepath.Join(f.rec, "fetch.request"))
			require.NoError(t, err)
			assert.Equal(t, "003ewant "+csiCommit+" no-progress\n00000009done\n", string(request))
			pack, err := os.ReadFile(filepath.Join(f.rec, "index-pack.stdin"))
			require.NoError(t, err)
			assert.Equal(t, "PACKbytes", string(pack), "index-pack reads the pack that pack-objects wrote")
		})
	}
}

func TestCheckSnapshotImageRefusesAnImage(t *testing.T) {
	t.Parallel()
	record := func(change func(map[string]string)) string {
		packages := maps.Clone(csiPackages)
		change(packages)
		return csiRecord(packages)
	}
	for _, tc := range []struct {
		name    string
		arch    string // the platform whose tree change edits; empty for both
		change  func(t *testing.T, tree string)
		wantErr string
	}{
		{name: "an extra file", change: func(t *testing.T, tree string) {
			t.Helper()
			writeFile(t, filepath.Join(tree, "usr/bin/sh"), "x", 0o600)
		},
			wantErr: "linux/amd64: the image's files differ from want_files in hack/check-snapshot-image.sh (extra: usr/bin/sh ; missing: none )"},
		{name: "an extra file on one platform", arch: "arm64",
			change: func(t *testing.T, tree string) {
				t.Helper()
				writeFile(t, filepath.Join(tree, "bin/busybox"), "x", 0o600)
			},
			wantErr: "linux/arm64: the image's files differ from want_files in hack/check-snapshot-image.sh (extra: bin/busybox ; missing: none )"},
		{name: "a missing library", change: func(t *testing.T, tree string) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(tree, "usr/lib/libpcre2-8.so.0")))
		}, wantErr: "(extra: none ; missing: usr/lib/libpcre2-8.so.0 )"},
		{name: "a link under a listed name", change: func(t *testing.T, tree string) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(tree, "usr/bin/git")))
			require.NoError(t, os.Symlink("/snapshot-store", filepath.Join(tree, "usr/bin/git")))
		}, wantErr: "linux/amd64: not a plain file or directory: l"},
		{name: "a package missing from the record", change: func(t *testing.T, tree string) {
			t.Helper()
			writeFile(t, filepath.Join(tree, "lib/apk/db/installed"), record(func(p map[string]string) { delete(p, "pcre2") }), 0o600)
		}, wantErr: "the package record names 'git musl zlib', not 'git musl pcre2 zlib'"},
		{name: "a package too many in the record", change: func(t *testing.T, tree string) {
			t.Helper()
			writeFile(t, filepath.Join(tree, "lib/apk/db/installed"), record(func(p map[string]string) { p["busybox"] = "1-r0" }), 0o600)
		}, wantErr: "the package record names 'busybox git musl pcre2 zlib'"},
		{name: "another distro", change: func(t *testing.T, tree string) {
			t.Helper()
			writeFile(t, filepath.Join(tree, "etc/os-release"), "ID=debian\n", 0o600)
		}, wantErr: "etc/os-release does not say ID=alpine"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := csiFixture(t)
			for _, arch := range []string{"amd64", "arm64"} {
				if tc.arch == "" || tc.arch == arch {
					tc.change(t, filepath.Join(f.rec, "tree-"+arch))
				}
			}
			res := f.run(t, "check-snapshot-image.sh", nil)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantErr)
			assert.Empty(t, gitCalls(t, f), "nothing of a refused image runs")
		})
	}
}

func TestCheckSnapshotImageRefusesAtRunTime(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, env, wantErr string
	}{
		{"a root user", "CSI_USER=0", "the image's user is '0', not 65532:65532"},
		{"no user", "CSI_USER=", "the image's user is '', not 65532:65532"},
		{"a git command that fails", "CSI_FAIL=index-pack",
			"'git --git-dir=/w/store.git index-pack --fsck-objects --stdin' failed in the linux/arm64 image"},
		{"the last command fails", "CSI_FAIL=upload-pack --stateless-rpc /w", "'git upload-pack --stateless-rpc /w/store.git' failed"},
		{"git that does not run", "CSI_FAIL=version", "'git version' failed"},
		{"another git than the record", "CSI_GIT=2.53.0", "the image says 'git version 2.53.0' but its package record says git 2.54.1-r0"},
		{"no branch advertised", "CSI_NO_REFS=1", "advertised no refs/heads/main"},
		{"no pack sent", "CSI_NO_PACK=1", "sent no pack"},
		{"a server of another architecture", "CSI_SERVER=ppc64le", "the Docker server is 'ppc64le'"},
		{"a build that fails", "CSI_BUILD_FAILS=1", "docker build of the snapshot store for linux/amd64 failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := csiFixture(t)
			res := f.run(t, "check-snapshot-image.sh", nil, tc.env)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, tc.wantErr)
			assert.Regexp(t, `docker\timage\trm\tdrydock/snapshot-store:check-\d+`, strings.Join(f.callsTo(t, "docker"), "\n"),
				"a failed check cleans up")
		})
	}
}

func TestCheckSnapshotImageStopsBeforeDocker(t *testing.T) {
	t.Parallel()
	t.Run("an untracked file in the store's sources", func(t *testing.T) {
		t.Parallel()
		f := csiFixture(t)
		f.write(t, "internal/snapshotstore/planted.go", "package snapshotstore\n")
		res := f.run(t, "check-snapshot-image.sh", nil)
		assert.Equal(t, 1, res.code, res.stderr)
		assert.Contains(t, res.stderr, "the snapshot store's sources hold files git does not track")
		assert.Empty(t, f.callsTo(t, "docker"))
	})
	t.Run("an argument", func(t *testing.T) {
		t.Parallel()
		f := csiFixture(t)
		res := f.run(t, "check-snapshot-image.sh", []string{"drydock/snapshot-store:dev"})
		assert.Equal(t, 2, res.code, res.stderr)
		assert.Contains(t, res.stderr, "usage: check-snapshot-image.sh")
		assert.Empty(t, f.callsTo(t, "docker"))
	})
}
