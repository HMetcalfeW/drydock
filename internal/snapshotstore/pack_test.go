package snapshotstore

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1" //nolint:gosec // git's object names and pack checksum
	"encoding/binary"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Object types of the pack format.
const (
	packCommit   = 1
	packTree     = 2
	packBlob     = 3
	packTag      = 4
	packOfsDelta = 6
	packRefDelta = 7
)

type object struct {
	kind int
	data []byte
	// base is the base of a delta; declared, when set, is the size the header claims instead of len(data).
	base     string
	declared int
}

func (o object) id() string {
	name := map[int]string{packCommit: "commit", packTree: "tree", packBlob: "blob", packTag: "tag"}[o.kind]
	sum := sha1.Sum(append([]byte(name+" "+strconv.Itoa(len(o.data))+"\x00"), o.data...)) //nolint:gosec // git's object name
	return hex.EncodeToString(sum[:])
}

func blob(content string) object { return object{kind: packBlob, data: []byte(content)} }

type entry struct{ mode, name, id string }

func tree(entries ...entry) object {
	var data []byte
	for _, e := range entries {
		raw, _ := hex.DecodeString(e.id)
		data = append(data, e.mode+" "+e.name+"\x00"...)
		data = append(data, raw...)
	}
	return object{kind: packTree, data: data}
}

const ident = "drydock snapshot <snapshot@drydock.invalid> 946684800 +0000"

func commit(tree object, parents ...string) object {
	var text strings.Builder
	text.WriteString("tree " + tree.id() + "\n")
	for _, p := range parents {
		text.WriteString("parent " + p + "\n")
	}
	return object{kind: packCommit, data: []byte(text.String() + "author " + ident + "\ncommitter " + ident + "\n\nsnapshot\n")}
}

// pack writes the objects in the pack format.
func pack(t *testing.T, objects ...object) []byte {
	t.Helper()
	out := binary.BigEndian.AppendUint32([]byte("PACK"), 2)
	out = binary.BigEndian.AppendUint32(out, uint32(len(objects))) //nolint:gosec // a few test objects
	offsets := map[string]int{}
	// One compressor for every object: a new one for each takes most of the time of a pack of many objects.
	var packed bytes.Buffer
	w := zlib.NewWriter(&packed)
	for _, o := range objects {
		start := len(out)
		if o.kind != packOfsDelta && o.kind != packRefDelta {
			offsets[o.id()] = start
		}
		size := len(o.data)
		if o.declared > 0 {
			size = o.declared
		}
		c := byte(o.kind<<4 | size&15) //nolint:gosec // masked
		for size >>= 4; size > 0; size >>= 7 {
			out = append(out, c|0x80)
			c = byte(size & 0x7f)
		}
		out = append(out, c)
		if o.kind == packOfsDelta {
			base, ok := offsets[o.base]
			require.True(t, ok, "the base of an offset delta comes before it")
			out = append(out, offset(start-base)...)
		}
		if o.kind == packRefDelta {
			base, err := hex.DecodeString(o.base)
			require.NoError(t, err)
			out = append(out, base...)
		}
		packed.Reset()
		w.Reset(&packed)
		_, err := w.Write(o.data)
		require.NoError(t, err)
		require.NoError(t, w.Close())
		out = append(out, packed.Bytes()...)
	}
	return sealed(out)
}

// offset writes how far before an offset delta its base starts.
func offset(back int) []byte {
	out := []byte{byte(back & 0x7f)}
	for back >>= 7; back > 0; back >>= 7 {
		back--
		out = append([]byte{byte(0x80 | back&0x7f)}, out...) //nolint:gosec // masked
	}
	return out
}

// sealed appends the checksum of a pack.
func sealed(body []byte) []byte {
	sum := sha1.Sum(body) //nolint:gosec // the pack's checksum
	return append(body, sum[:]...)
}

// simple is a pack of one commit whose tree holds these files.
func simple(t *testing.T, files map[string]string) ([]byte, string) {
	t.Helper()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	var objects []object
	var entries []entry
	for _, name := range names {
		b := blob(files[name])
		objects = append(objects, b)
		entries = append(entries, entry{"100644", name, b.id()})
	}
	root := tree(entries...)
	c := commit(root)
	return pack(t, append(distinct(objects), root, c)...), c.id()
}

func distinct(objects []object) []object {
	seen := map[string]bool{}
	var out []object
	for _, o := range objects {
		if !seen[o.id()] {
			seen[o.id()] = true
			out = append(out, o)
		}
	}
	return out
}

// deltaBomb is a delta on base that makes copies of its first 64 KiB.
func deltaBomb(base object, copies int) object {
	varint := func(n int) []byte { return binary.AppendUvarint(nil, uint64(n)) } //nolint:gosec // positive
	data := append(varint(len(base.data)), varint(copies*0x10000)...)
	for range copies {
		data = append(data, 0x80) // copy 0x10000 bytes from offset 0
	}
	return object{kind: packRefDelta, base: base.id(), data: data}
}

// deltaTo is the delta that makes result out of base, with all of it inserted.
func deltaTo(base, result object) object {
	data := binary.AppendUvarint(nil, uint64(len(base.data)))
	data = binary.AppendUvarint(data, uint64(len(result.data)))
	for rest := result.data; len(rest) > 0; {
		n := min(len(rest), 127)
		data = append(append(data, byte(n)), rest[:n]...)
		rest = rest[n:]
	}
	return object{kind: packRefDelta, base: base.id(), data: data}
}

// runGit runs this computer's git with nothing of the user's configuration.
func runGit(t *testing.T, dir string, env []string, stdin string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...) //nolint:gosec // test
	cmd.Dir = dir
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"), "LANG=C", "HOME=" + dir, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=drydock", "GIT_AUTHOR_EMAIL=snapshot@drydock.invalid",
		"GIT_COMMITTER_NAME=drydock", "GIT_COMMITTER_EMAIL=snapshot@drydock.invalid",
	}, env...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	err := cmd.Run()
	if err != nil {
		return errs.String(), err
	}
	return out.String(), nil
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runGit(t, dir, nil, "", args...)
	require.NoError(t, err, out)
	return strings.TrimSpace(out)
}

// source is a repository of this computer's git with these files staged.
func source(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	mustGit(t, dir, "init", "--quiet", "--initial-branch=main")
	stage(t, dir, files)
	return dir
}

func stage(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		full := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o700))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
	}
	mustGit(t, dir, "add", "-A", "-f")
}

func commitTree(t *testing.T, dir string, parents ...string) string {
	t.Helper()
	args := []string{"commit-tree", "-m", "snapshot", mustGit(t, dir, "write-tree")}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	return mustGit(t, dir, args...)
}

// packObjects is the pack git makes for these revisions, every object whole as the client asks for it unless args
// say otherwise.
func packObjects(t *testing.T, dir string, args []string, revisions ...string) []byte {
	t.Helper()
	out, err := runGit(t, dir, nil, strings.Join(revisions, "\n")+"\n",
		append([]string{"pack-objects", "--stdout", "--revs", "--quiet", "--window=0", "--no-reuse-delta"}, args...)...)
	require.NoError(t, err, out)
	return []byte(out)
}
