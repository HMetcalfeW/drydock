package hack_test

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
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

// csiDocker stands in for docker. A build that writes a tar packs the fixture's tree of that platform, or, when its
// Dockerfile comes on standard input, the fixture's tree of kagent's image, and it keeps that Dockerfile. The other
// calls answer as the real image would, git with the version of the server's platform (csiGit). CSI_* variables make
// one answer wrong.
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
    tree=tree
    case "$*" in
      *' -')
        [ -z "${CSI_KAGENT_BUILD_FAILS:-}" ] || exit 1
        cat >"$REC/kagent-$platform.Dockerfile"
        tree=kagent
        ;;
    esac
    [ -z "$dest" ] || { cd "$REC/$tree-$platform" && COPYFILE_DISABLE=1 tar -cf "$dest" -- *; }
    ;;
  image) [ "$2" != inspect ] || echo "${CSI_USER-65532:65532}" ;;
  run)
    case "$*" in *'-store --network'*) [ -z "${CSI_STORE_NO_RUN:-}" ] || exit 126 ;; esac
    echo container
    ;;
  inspect)
    if [ -n "${CSI_STORE_SLOW:-}" ] && [ ! -f "$REC/looked" ]; then : >"$REC/looked"; echo 'running 0'
    else echo "${CSI_STORE_STATE:-exited 1}"; fi
    ;;
  logs) echo "${CSI_STORE_SAYS:-ERROR snapshot store stopped error=DRYDOCK_SNAPSHOT_ROOT must be set to an absolute directory}" >&2 ;;
  exec)
    shift 4
    case "$*" in *"${CSI_FAIL:-no such command}"*) echo 'fatal: it broke' >&2; exit 128 ;; esac
    case "$*" in
      version)
        case "${CSI_SERVER:-arm64}" in amd64 | x86_64) git=` + csiGitAMD64 + ` ;; *) git=` + csiGitARM64 + ` ;; esac
        echo "git version ${CSI_GIT:-$git}"
        ;;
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

// The git version of each platform's fixture. They differ, so that a check that takes the wrong platform's fails.
const (
	csiGitAMD64 = "2.54.0"
	csiGitARM64 = "2.54.1"
)

// csiPackages is the package record of the four packages, as Alpine writes one.
var csiPackages = map[string]string{"musl": "1.2.6-r3", "git": csiGitARM64 + "-r0", "pcre2": "10.49-r0", "zlib": "1.4-r0"}

func csiRecord(packages map[string]string) string {
	var b strings.Builder
	for _, name := range []string{"musl", "busybox", "git", "pcre2", "zlib"} {
		if version, ok := packages[name]; ok {
			b.WriteString("C:Q1abc=\nP:" + name + "\nV:" + version + "\nA:aarch64\nF:usr/lib\n\n")
		}
	}
	return b.String()
}

// e_machine of the two platforms.
const (
	csiAMD64 = 0x3e
	csiARM64 = 0xb7
)

// csiELF is the start of a little-endian ELF header with that e_machine, as far as the script reads it.
func csiELF(machine byte) string {
	return "\x7fELF\x02\x01\x01" + strings.Repeat("\x00", 9) + "\x03\x00" + string([]byte{machine, 0})
}

func csiChmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	require.NoError(t, os.Chmod(path, mode))
}

// csiFixture holds the two platforms' file trees as the Dockerfile makes them.
func csiFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t, "check-snapshot-image.sh")
	f.gitInit(t)
	csiImage(t, f)
	return f
}

// csiImage gives f the docker stand-in, the repository's Dockerfile and, for both platforms, the file tree of the
// store's image (tree-ARCH) and that of kagent's image (kagent-ARCH), which holds the same files but for the store
// and one more package in its record.
func csiImage(t *testing.T, f *fixture) {
	t.Helper()
	f.stub(t, "docker", csiDocker)
	f.write(t, "images/snapshot-store/Dockerfile", readRepoFile(t, "images", "snapshot-store", "Dockerfile"))
	for arch, of := range map[string]struct {
		loader, git string
		machine     byte
	}{"amd64": {"x86_64", csiGitAMD64, csiAMD64}, "arm64": {"aarch64", csiGitARM64, csiARM64}} {
		tree := filepath.Join(f.rec, "tree-"+arch)
		kagent := filepath.Join(f.rec, "kagent-"+arch)
		loader := "lib/ld-musl-" + of.loader + ".so.1"
		packages := maps.Clone(csiPackages)
		packages["git"] = of.git + "-r0"
		for name, content := range map[string]string{
			"etc/os-release":          "NAME=\"Alpine Linux\"\nID=alpine\nVERSION_ID=3.24.4\n",
			loader:                    csiELF(of.machine) + "loader",
			"usr/bin/git":             csiELF(of.machine) + "git",
			"usr/lib/libpcre2-8.so.0": csiELF(of.machine) + "pcre2",
			"usr/lib/libz.so.1":       csiELF(of.machine) + "zlib",
		} {
			writeFile(t, filepath.Join(tree, name), content, 0o600)
			writeFile(t, filepath.Join(kagent, name), content, 0o600)
		}
		writeFile(t, filepath.Join(tree, "snapshot-store"), csiELF(of.machine), 0o600)
		writeFile(t, filepath.Join(tree, "lib/apk/db/installed"), csiRecord(packages), 0o600)
		packages["busybox"] = "1.37.0-r1"
		writeFile(t, filepath.Join(kagent, "lib/apk/db/installed"), csiRecord(packages), 0o600)
		for _, program := range []string{loader, "snapshot-store", "usr/bin/git"} {
			csiChmod(t, filepath.Join(tree, program), 0o755)
		}
	}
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
		{name: "a store that takes a second to exit", server: "arm64", platform: "arm64", env: []string{"CSI_STORE_SLOW=1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := csiFixture(t)
			res := f.run(t, "check-snapshot-image.sh", nil, append([]string{"CSI_SERVER=" + tc.server}, tc.env...)...)
			require.Equal(t, 0, res.code, res.stderr)
			git := map[string]string{"amd64": csiGitAMD64, "arm64": csiGitARM64}[tc.platform]
			assert.Contains(t, res.stderr, "git "+git+" works on linux/"+tc.platform)

			calls := strings.Join(f.callsTo(t, "docker"), "\n")
			build := "docker\tbuild\t--provenance=false\t--sbom=false\t--platform\t"
			dockerfile := "\t-f\t" + filepath.Join(f.root, "images", "snapshot-store", "Dockerfile")
			ref := regexp.MustCompile(`ghcr\.io/kagent-dev/kagent/golang-adk@sha256:[a-f0-9]{64}`).
				FindString(readRepoFile(t, "images", "snapshot-store", "Dockerfile"))
			require.NotEmpty(t, ref)
			for arch, loader := range map[string]string{"amd64": "x86_64", "arm64": "aarch64"} {
				assert.Contains(t, calls, build+"linux/"+arch+dockerfile+"\t--output\ttype=tar,dest=")
				assert.Regexp(t, "(?m)^"+regexp.QuoteMeta(build+"linux/"+arch+"\t--output\ttype=tar,dest=")+`\S+/kagent\.tar\t-$`,
					calls, "kagent's files come from a build with no context")
				assert.Equal(t, "FROM "+ref+" AS kagent\nFROM scratch\n"+
					"COPY --from=kagent /etc/os-release /etc/os-release\n"+
					"COPY --from=kagent /lib/apk/db/installed /lib/apk/db/installed\n"+
					"COPY --from=kagent /lib/ld-musl-"+loader+".so.1 /lib/\n"+
					"COPY --from=kagent /usr/lib/libpcre2-8.so.0 /usr/lib/libz.so.1 /usr/lib/\n"+
					"COPY --from=kagent /usr/bin/git /usr/bin/git\n",
					readFileString(t, filepath.Join(f.rec, "kagent-"+arch+".Dockerfile")), "nothing runs in that build")
			}
			assert.Regexp(t, regexp.QuoteMeta(build+"linux/"+tc.platform+dockerfile+"\t-t\t")+`drydock/snapshot-store:check-\d+\t`, calls)
			assert.Regexp(t, `docker\trun\t-d\t-i\t--name\tdrydock-snapshot-check-\d+\t--network\tnone\t--read-only\t--cap-drop\tALL\t`, calls)
			assert.Contains(t, calls, "\t-e\tHOME=/w\t-e\tLANG=C\t-e\tGIT_CONFIG_GLOBAL=/dev/null\t-e\tGIT_CONFIG_NOSYSTEM=1"+
				"\t-e\tGIT_TERMINAL_PROMPT=0\t-e\tGIT_ALLOC_LIMIT=64m\t--entrypoint\tgit\t", "git gets the store's variables and no identity")
			assert.Regexp(t, `(?m)^docker\trun\t-d\t--name\tdrydock-snapshot-check-\d+-store\t--network\tnone\t--read-only\t--cap-drop\tALL\tdrydock/snapshot-store:check-\d+$`,
				calls, "the store is started with its own entrypoint, as locked down as git")
			assert.Regexp(t, `docker\trm\t-f\tdrydock-snapshot-check-\d+\tdrydock-snapshot-check-\d+-store`, calls, "the containers are removed")
			assert.Regexp(t, `docker\timage\trm\tdrydock/snapshot-store:check-\d+`, calls, "the tag is removed")

			assert.Equal(t, []string{
				"version",
				"init --quiet --bare --template= --initial-branch=main /w/source.git",
				"init --quiet --bare --template= --initial-branch=main /w/store.git",
				"--git-dir=/w/source.git hash-object -w --stdin",
				"--git-dir=/w/source.git mktree",
				"-c user.name=check -c user.email=check@example.com --git-dir=/w/source.git commit-tree " + csiTree + " -m check",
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
	overwrite := func(name, content string) func(*testing.T, string) {
		return func(t *testing.T, tree string) {
			t.Helper()
			writeFile(t, filepath.Join(tree, name), content, 0o600) // the file keeps its mode
		}
	}
	replace := func(name, old, with string) func(*testing.T, string) {
		return func(t *testing.T, tree string) {
			t.Helper()
			content := readFileString(t, filepath.Join(tree, name))
			require.Contains(t, content, old)
			writeFile(t, filepath.Join(tree, name), strings.Replace(content, old, with, 1), 0o600)
		}
	}
	appendTo := func(name, more string) func(*testing.T, string) {
		return func(t *testing.T, tree string) {
			t.Helper()
			writeFile(t, filepath.Join(tree, name), readFileString(t, filepath.Join(tree, name))+more, 0o600)
		}
	}
	// differs is the message for a file that is not what kagent's image holds.
	differs := func(arch, name string) string {
		return "linux/" + arch + ": " + name + " differs from what the kagent stage's image in images/snapshot-store/Dockerfile holds"
	}
	chmod := func(name string, mode os.FileMode) func(*testing.T, string) {
		return func(t *testing.T, tree string) {
			t.Helper()
			csiChmod(t, filepath.Join(tree, name), mode)
		}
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
		{name: "a store of the wrong machine on one platform", arch: "arm64", change: overwrite("snapshot-store", csiELF(csiAMD64)),
			wantErr: "linux/arm64: snapshot-store is not an ELF file of this platform's machine"},
		{name: "a big-endian store", arch: "amd64",
			change:  overwrite("snapshot-store", "\x7fELF\x02\x02\x01"+strings.Repeat("\x00", 9)+"\x00\x02\x00\x16"),
			wantErr: "linux/amd64: snapshot-store is not an ELF file of this platform's machine"},
		{name: "a store that is a script", change: overwrite("snapshot-store", "#!/bin/sh\nexec sleep 1000000\n"),
			wantErr: "linux/amd64: snapshot-store is not an ELF file"},
		{name: "a git of the wrong machine", arch: "amd64", change: overwrite("usr/bin/git", csiELF(csiARM64)),
			wantErr: "linux/amd64: usr/bin/git is not an ELF file of this platform's machine"},
		{name: "a loader of the wrong machine", arch: "amd64", change: overwrite("lib/ld-musl-x86_64.so.1", csiELF(csiARM64)),
			wantErr: "linux/amd64: lib/ld-musl-x86_64.so.1 is not an ELF file of this platform's machine"},
		{name: "a pcre2 of the wrong machine", arch: "arm64", change: overwrite("usr/lib/libpcre2-8.so.0", csiELF(csiAMD64)),
			wantErr: "linux/arm64: usr/lib/libpcre2-8.so.0 is not an ELF file of this platform's machine"},
		{name: "a zlib of the wrong machine", arch: "arm64", change: overwrite("usr/lib/libz.so.1", csiELF(csiAMD64)),
			wantErr: "linux/arm64: usr/lib/libz.so.1 is not an ELF file of this platform's machine"},
		{name: "a store that others cannot execute", change: chmod("snapshot-store", 0o754),
			wantErr: "linux/amd64: snapshot-store is not executable by others"},
		{name: "a git that others cannot execute", change: chmod("usr/bin/git", 0o750),
			wantErr: "linux/amd64: usr/bin/git is not executable by others"},
		{name: "a loader that nobody can execute", arch: "arm64", change: chmod("lib/ld-musl-aarch64.so.1", 0o644),
			wantErr: "linux/arm64: lib/ld-musl-aarch64.so.1 is not executable by others"},
		// Each of these passes every check above: only the comparison with kagent's image tells.
		{name: "another git", arch: "amd64", change: appendTo("usr/bin/git", "x"), wantErr: differs("amd64", "usr/bin/git")},
		{name: "another git on the other platform", arch: "arm64", change: appendTo("usr/bin/git", "x"),
			wantErr: differs("arm64", "usr/bin/git")},
		{name: "another loader", arch: "arm64", change: appendTo("lib/ld-musl-aarch64.so.1", "x"),
			wantErr: differs("arm64", "lib/ld-musl-aarch64.so.1")},
		{name: "another pcre2", arch: "amd64", change: appendTo("usr/lib/libpcre2-8.so.0", "x"),
			wantErr: differs("amd64", "usr/lib/libpcre2-8.so.0")},
		{name: "another zlib", arch: "arm64", change: appendTo("usr/lib/libz.so.1", "x"),
			wantErr: differs("arm64", "usr/lib/libz.so.1")},
		{name: "another os-release", change: replace("etc/os-release", "VERSION_ID=3.24.4", "VERSION_ID=3.19.0"),
			wantErr: differs("amd64", "etc/os-release")},
		{name: "a record that gives a package another version", arch: "arm64",
			change: replace("lib/apk/db/installed", "V:1.4-r0", "V:1.5-r0"), wantErr: differs("arm64", "lib/apk/db/installed")},
		{name: "a record with one line less", arch: "amd64", change: replace("lib/apk/db/installed", "F:usr/lib\n", ""),
			wantErr: differs("amd64", "lib/apk/db/installed")},
		{name: "a record with one newline more", arch: "amd64", change: appendTo("lib/apk/db/installed", "\n"),
			wantErr: differs("amd64", "lib/apk/db/installed")},
		{name: "a file that kagent's image does not give", change: func(t *testing.T, tree string) {
			t.Helper()
			require.NoError(t, os.Remove(filepath.Join(strings.Replace(tree, "tree-", "kagent-", 1), "usr/lib/libz.so.1")))
		}, wantErr: "linux/amd64: cannot read usr/lib/libz.so.1 from kagent's image"},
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
			assert.NotContains(t, strings.Join(f.callsTo(t, "docker"), "\n"), "docker\trun\t", "nothing of a refused image runs")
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
		{"a build of kagent's files that fails", "CSI_KAGENT_BUILD_FAILS=1", "docker build of kagent's files for linux/amd64 failed"},
		{"a store that docker cannot start", "CSI_STORE_NO_RUN=1", "the store does not start in the linux/arm64 image"},
		{"a store that cannot be executed", "CSI_STORE_SAYS=exec /snapshot-store: exec format error",
			"did not fail on its missing DRYDOCK_SNAPSHOT_ROOT (exit status 1, log: exec /snapshot-store: exec format error)"},
		{"a store that fails on something else", "CSI_STORE_SAYS=panic: it broke",
			"did not fail on its missing DRYDOCK_SNAPSHOT_ROOT (exit status 1, log: panic: it broke)"},
		{"a store that exits 0", "CSI_STORE_STATE=exited 0", "did not fail on its missing DRYDOCK_SNAPSHOT_ROOT (exit status 0, "},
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

// A store that serves with no configuration never exits: the check gives up after its count of looks.
func TestCheckSnapshotImageBoundsAStoreThatServes(t *testing.T) {
	t.Parallel()
	f := csiFixture(t)
	f.stub(t, "sleep", "")
	res := f.run(t, "check-snapshot-image.sh", nil, "CSI_STORE_STATE=running 0")
	assert.Equal(t, 1, res.code, res.stderr)
	assert.Contains(t, res.stderr, "has not exited after a start with no configuration (state: running)")
	assert.Len(t, f.callsTo(t, "sleep"), 30)
	assert.Empty(t, gitCalls(t, f))
	assert.Regexp(t, `docker\trm\t-f\tdrydock-snapshot-check-\d+\tdrydock-snapshot-check-\d+-store`,
		strings.Join(f.callsTo(t, "docker"), "\n"), "the store's container is removed")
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

// The image that git is compared with is the one on the Dockerfile's single pinned line for the stage kagent.
func TestCheckSnapshotImageWantsOnePinnedKagentStage(t *testing.T) {
	t.Parallel()
	own := readRepoFile(t, "images", "snapshot-store", "Dockerfile")
	stage := regexp.MustCompile(`(?m)^FROM ghcr\.io/kagent-dev/kagent/golang-adk@sha256:[a-f0-9]{64} AS kagent$`).FindString(own)
	require.NotEmpty(t, stage)
	with := func(line string) string { return strings.Replace(own, stage, line, 1) }
	for _, tc := range []struct{ name, dockerfile string }{
		{"no such stage", with("")},
		{"a tag, not a digest", with("FROM ghcr.io/kagent-dev/kagent/golang-adk:1.1.0 AS kagent")},
		{"a short digest", with("FROM ghcr.io/kagent-dev/kagent/golang-adk@sha256:1234 AS kagent")},
		{"another image", with("FROM alpine@sha256:" + digestA + " AS kagent")},
		{"another stage name", with(strings.TrimSuffix(stage, "kagent") + "base")},
		{"two such lines", with(stage + "\nFROM " + adkRepo + digestB + " AS kagent")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := csiFixture(t)
			f.write(t, "images/snapshot-store/Dockerfile", tc.dockerfile)
			res := f.run(t, "check-snapshot-image.sh", nil)
			assert.Equal(t, 1, res.code, res.stderr)
			assert.Contains(t, res.stderr, "images/snapshot-store/Dockerfile must have exactly one "+
				"'FROM ghcr.io/kagent-dev/kagent/golang-adk@sha256:<64 hex> AS kagent' line; pin that stage by digest")
			assert.NotContains(t, strings.Join(f.callsTo(t, "docker"), "\n"), "docker\tbuild\t")
		})
	}
}

// The tars of both images go with the scratch directory, after a run that passes and after one that fails.
func TestCheckSnapshotImageLeavesNoScratch(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		env  []string
		code int
	}{
		{name: "a run that passes"},
		{name: "a run that fails", env: []string{"CSI_NO_PACK=1"}, code: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := csiFixture(t)
			tmp := shortTmp(t)
			res := f.run(t, "check-snapshot-image.sh", nil, append(tc.env, "TMPDIR="+tmp)...)
			require.Equal(t, tc.code, res.code, res.stderr)
			assert.DirExists(t, filepath.Join(tmp, "dd."+strconv.Itoa(os.Getuid())), "the script worked under TMPDIR")
			assert.Empty(t, leftovers(t, tmp))
		})
	}
}

// TestCheckSnapshotImageScriptEnvironment: nothing of the caller's environment or of .bin steers the script.
func TestCheckSnapshotImageScriptEnvironment(t *testing.T) {
	t.Parallel()
	t.Run("a planted .bin and a hostile environment have no effect", func(t *testing.T) {
		t.Parallel()
		f := csiFixture(t)
		for _, tool := range []string{"docker", "git", "tar", "od"} {
			plant(t, f, tool)
		}
		env, markers := hostileEnv(t, f)
		res := f.runRelative(t, "check-snapshot-image.sh", nil, env...)
		require.Equal(t, 0, res.code, res.stderr)
		assert.Empty(t, f.plantedRuns(t))
		for _, marker := range markers {
			assert.NoFileExists(t, marker)
		}
		assert.NotEmpty(t, f.callsTo(t, "docker"), "the system's docker, here the stub, built the image")
	})
	t.Run("docker gets the fixed socket and no default platform of the caller", func(t *testing.T) {
		t.Parallel()
		f := csiFixture(t)
		// Not f.run: its test seam would export the variable again after the script dropped it.
		cmd := exec.CommandContext(t.Context(), filepath.Join(f.root, "hack", "check-snapshot-image.sh")) //nolint:gosec // fixture script
		cmd.Env = f.env("DOCKER_DEFAULT_PLATFORM=linux/386", "DOCKER_HOST=tcp://example.test:2375")
		res := f.finish(t, "check-snapshot-image.sh", cmd)
		require.Equal(t, 0, res.code, res.stderr)
		envs := f.childEnvs(t, "docker")
		require.NotEmpty(t, envs)
		for _, env := range envs {
			assert.NotContains(t, env, "DOCKER_DEFAULT_PLATFORM")
			assert.Equal(t, "unix://"+f.sock, env["DOCKER_HOST"])
			assert.NotEqual(t, f.rec, env["HOME"], "a scratch home")
		}
	})
}
