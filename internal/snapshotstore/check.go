package snapshotstore

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // a pack ends in the SHA-1 of its bytes
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// The size rule is that of the orchestration filter (internal/orchestration/repo_size.go): files rounded up to
// disk blocks, multiplied where the .gitattributes files make a checkout write more.
const (
	diskBlock         = 4096
	attributesName    = ".gitattributes"
	maxAttributeFiles = 16
	maxAttributeBytes = 64 << 10
	identGrowth       = 12
	encodingGrowth    = 4
	maxGrowth         = identGrowth * encodingGrowth

	maxCommitBytes = 1 << 20
	// maxTreeBytes bounds the trees together: ls-tree holds every tree of the path it is on.
	maxTreeBytes = 32 << 20
)

// The closed list of reasons of an invalid_snapshot.
const (
	reasonNotAPack     = "not_a_pack"
	reasonBrokenObject = "broken_object"
	reasonNotOneCommit = "not_one_commit"
	reasonHasParent    = "has_parent"
	reasonHasTag       = "has_tag"
	reasonBadMode      = "bad_mode"
	reasonUnreferenced = "unreferenced_object"
	// A commit or tree, or what a delta makes, is over a fixed bound that the operator's limit does not move.
	reasonObjectTooLarge = "object_too_large"
	// A clone rebuilds an object of a long chain of deltas from its bases, so a small pack could stall it.
	reasonHasDelta = "has_delta"
)

// refusal is the answer to a request that is not served. It is also the JSON body.
type refusal struct {
	status      int
	Code        string `json:"error"`
	Reason      string `json:"reason,omitempty"`
	LimitMiB    int64  `json:"limit_mib,omitempty"`
	EstimateMiB int64  `json:"estimate_mib,omitempty"`
}

var (
	refuseInternal = &refusal{status: http.StatusInternalServerError, Code: "internal"}
	refuseFull     = &refusal{status: http.StatusInsufficientStorage, Code: "store_full"}
)

func invalid(reason string) *refusal {
	return &refusal{status: http.StatusUnprocessableEntity, Code: "invalid_snapshot", Reason: reason}
}

// tooLarge refuses a snapshot of about size bytes. With a size that is not known to be over the limit (a
// pack that was not read to its end) the estimate is the first number over it.
func (s *Store) tooLarge(size int64) *refusal {
	limit := s.limit >> 20
	return &refusal{
		status: http.StatusRequestEntityTooLarge, Code: "too_large",
		LimitMiB: limit, EstimateMiB: max(limit+1, (size+(1<<20)-1)>>20),
	}
}

// maxEntries bounds the files and directories of a checkout, empty ones included, which the sizes do not
// count: twice as many as there are blocks in the limit.
func (s *Store) maxEntries() int64 { return 2 * s.limit / diskBlock }

// failedCheck is the answer when a git command of the check failed. Only a git that ran and gave up by itself
// says something about the snapshot.
func (s *Store) failedCheck(ctx context.Context, err error) *refusal {
	var failed *gitError
	var exit *exec.ExitError
	switch {
	case overAllocLimit(err):
		return invalid(reasonObjectTooLarge)
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return s.tooLarge(0)
	case ctx.Err() != nil:
		return s.internal("check", err)
	// A line of output that is too long is a path of the snapshot.
	case !diskFull(err) && !outOfMemory(err) && errors.As(err, &failed) &&
		(errors.Is(failed.err, bufio.ErrTooLong) || errors.As(failed.err, &exit) && exit.Exited()):
		return invalid(reasonBrokenObject)
	}
	// It was not started, something else ended it, or its disk or memory is full.
	return s.internal("check", err, "reason", "git_did_not_finish")
}

func (s *Store) internal(op string, err error, attrs ...any) *refusal {
	if diskFull(err) {
		return refuseFull
	}
	// No error of git is written: it can quote the snapshot.
	var failed *gitError
	if errors.As(err, &failed) {
		err = failed.err
	}
	s.log.Error("snapshot store failed", append([]any{"func", op, "error", err}, attrs...)...)
	return refuseInternal
}

// spool writes the pack of length bytes into the repository at dir, under the name git gives a pack, once its
// header and checksum hold, and returns how many objects the header says. Nothing is inflated.
func (s *Store) spool(dir string, body io.Reader, length int64) (string, int64, *refusal) {
	packs := filepath.Join(dir, "objects", "pack")
	file, err := os.OpenFile(filepath.Join(packs, "incoming"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600) //nolint:gosec // our own directory
	if err != nil {
		return "", 0, s.internal("spool", err)
	}
	defer func() { _ = file.Close() }()
	written, err := io.Copy(file, io.LimitReader(body, length))
	switch {
	case errors.Is(err, syscall.ENOSPC):
		return "", 0, refuseFull
	case errors.Is(err, os.ErrDeadlineExceeded):
		// The server stopped waiting for the body: the pack is not at fault.
		return "", 0, s.internal("spool", err)
	case err != nil || written != length || length < 12+sha1.Size:
		return "", 0, invalid(reasonNotAPack)
	}
	var header [12]byte
	if _, err := file.ReadAt(header[:], 0); err != nil {
		return "", 0, s.internal("spool", err)
	}
	version := binary.BigEndian.Uint32(header[4:8])
	if string(header[:4]) != "PACK" || version != 2 && version != 3 {
		return "", 0, invalid(reasonNotAPack)
	}
	sum := sha1.New() //nolint:gosec // the pack's own checksum
	if _, err := io.Copy(sum, io.NewSectionReader(file, 0, length-sha1.Size)); err != nil {
		return "", 0, s.internal("spool", err)
	}
	var trailer [sha1.Size]byte
	if _, err := file.ReadAt(trailer[:], length-sha1.Size); err != nil {
		return "", 0, s.internal("spool", err)
	}
	if !bytes.Equal(sum.Sum(nil), trailer[:]) {
		return "", 0, invalid(reasonNotAPack)
	}
	// Before git allocates anything for them. git fails a pack that holds another number than it says.
	count := int64(binary.BigEndian.Uint32(header[8:]))
	if count > s.maxEntries()+2 {
		return "", 0, s.tooLarge(0)
	}
	pack := filepath.Join(packs, "pack-"+hex.EncodeToString(trailer[:])+".pack")
	if err := os.Rename(file.Name(), pack); err != nil {
		return "", 0, s.internal("spool", err)
	}
	return pack, count, nil
}

type attributes struct {
	id   string
	size int64
}

// check reads the pack of count objects into the repository at dir and judges it: one commit with no parent and
// no tag, every object of its tree present and no other, each once and stored whole, only files, links and
// directories, and a checkout within the limit. It returns the commit and what a checkout holds.
func (s *Store) check(ctx context.Context, dir, pack string, count int64) (Snapshot, *refusal) {
	gitDir := "--git-dir=" + dir
	// Without --strict, which would answer a commit whose parent is absent as a broken object. What it adds,
	// that every object is present, is checked against the tree below.
	all := func(string) bool { return true }
	if err := s.git.each(ctx, '\n', all, gitDir, "index-pack", "--fsck-objects", pack); err != nil {
		return Snapshot{}, s.failedCheck(ctx, err)
	}
	commit, types, refused := s.objects(ctx, gitDir, count)
	if refused != nil {
		return Snapshot{}, refused
	}
	var content bytes.Buffer
	if err := s.git.run(ctx, nil, &content, nil, gitDir, "cat-file", "commit", commit); err != nil {
		return Snapshot{}, s.failedCheck(ctx, err)
	}
	headers, _, _ := strings.Cut(content.String(), "\n\n")
	if strings.Contains(headers, "\nparent ") {
		return Snapshot{}, invalid(reasonHasParent)
	}
	first, _, _ := strings.Cut(headers, "\n")
	root := strings.TrimPrefix(first, "tree ")
	// git takes the empty tree for present when it is not: the pack has to hold it like any other.
	if types[root] != "tree" {
		return Snapshot{}, invalid(reasonBrokenObject)
	}
	files, size, refused := s.tree(ctx, gitDir, commit, root, types)
	if refused != nil {
		return Snapshot{}, refused
	}
	return Snapshot{Commit: commit, Files: files, Bytes: size}, nil
}

// objects lists what the pack holds and returns its one commit and the type of every object.
func (s *Store) objects(ctx context.Context, gitDir string, count int64) (string, map[string]string, *refusal) {
	types := map[string]string{}
	var commits []string
	var commitSize, treeSize int64
	tag, delta := false, false
	err := s.git.each(ctx, '\n', func(line string) bool {
		fields := strings.Fields(line)
		if len(fields) != 4 {
			return true
		}
		types[fields[0]] = fields[1]
		size, _ := strconv.ParseInt(fields[2], 10, 64)
		// The base of an object that is stored whole is all zeros.
		delta = delta || strings.Trim(fields[3], "0") != ""
		switch fields[1] {
		case "tree":
			treeSize += size
		case "tag":
			tag = true
		case "commit":
			commits = append(commits, fields[0])
			commitSize = size
		}
		return true
	}, gitDir, "cat-file", "--batch-all-objects",
		"--batch-check=%(objectname) %(objecttype) %(objectsize) %(deltabase)")
	switch {
	case err != nil:
		return "", nil, s.failedCheck(ctx, err)
	case tag:
		return "", nil, invalid(reasonHasTag)
	case len(commits) != 1:
		return "", nil, invalid(reasonNotOneCommit)
	case commitSize > maxCommitBytes:
		return "", nil, invalid(reasonBrokenObject)
	case treeSize > maxTreeBytes:
		return "", nil, invalid(reasonObjectTooLarge)
	// git lists an object once, so a second copy that is a delta would not be seen.
	case int64(len(types)) != count:
		return "", nil, invalid(reasonBrokenObject)
	case delta:
		return "", nil, invalid(reasonHasDelta)
	}
	return commits[0], types, nil
}

// tree walks the commit's tree and returns the number of files and their size in disk blocks. git is stopped
// at the first entry that refuses, so a tree that repeats its subtrees cannot run on.
func (s *Store) tree(
	ctx context.Context, gitDir, commit, root string, types map[string]string,
) (int64, int64, *refusal) {
	// What the commit reaches, all of it in types.
	reached := map[string]bool{commit: true, root: true}
	var files, sum, entries int64
	var found []attributes
	long := false
	var refused *refusal
	err := s.git.each(ctx, 0, func(record string) bool {
		meta, name, ok := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 4 || len(name) > maxPathBytes {
			refused = invalid(reasonBrokenObject)
			return false
		}
		// A copy: the ID as it is would keep the whole record, path and all, for as long as it is kept.
		mode, kind, id := fields[0], fields[1], strings.Clone(fields[2])
		file := kind == "blob" && (mode == "100644" || mode == "100755" || mode == "120000")
		if !file && (kind != "tree" || mode != "040000") {
			refused = invalid(reasonBadMode)
			return false
		}
		// The object is in the pack, and is what the entry says.
		if types[id] != kind {
			refused = invalid(reasonBrokenObject)
			return false
		}
		reached[id] = true
		if entries++; entries > s.maxEntries() {
			refused = s.tooLarge(0)
			return false
		}
		if !file {
			return true
		}
		files++
		size, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil || size < 0 {
			refused = invalid(reasonBrokenObject)
			return false
		}
		// No overflow: index-pack has inflated every byte of the object, and the sum stops at the limit.
		if sum += (size + diskBlock - 1) / diskBlock * diskBlock; sum > s.limit {
			refused = s.tooLarge(sum)
			return false
		}
		if path.Base(name) == attributesName {
			long = long || size > maxAttributeBytes
			if len(found) <= maxAttributeFiles &&
				!slices.ContainsFunc(found, func(a attributes) bool { return a.id == id }) {
				found = append(found, attributes{id: id, size: size})
			}
		}
		return true
	}, gitDir, "ls-tree", "-r", "-t", "-z", "-l", "--full-tree", commit)
	switch {
	case refused != nil:
		return 0, 0, refused
	case err != nil:
		return 0, 0, s.failedCheck(ctx, err)
	// An object that the commit does not reach takes room that the limit does not count.
	case len(reached) != len(types):
		return 0, 0, invalid(reasonUnreferenced)
	}
	if refused := s.growth(ctx, gitDir, sum, found, long); refused != nil {
		return 0, 0, refused
	}
	return files, sum, nil
}

// growth refuses a checkout that the .gitattributes files could make pass the limit. They are read only when
// it could.
func (s *Store) growth(ctx context.Context, gitDir string, sum int64, found []attributes, long bool) *refusal {
	// Divisions, so that no product overflows.
	if len(found) == 0 || sum <= s.limit/maxGrowth {
		return nil
	}
	// Too many or too long to read: they are taken to set both.
	if long || len(found) > maxAttributeFiles {
		return s.tooLarge(sum * maxGrowth)
	}
	ident, encoding := int64(1), int64(1)
	for _, file := range found {
		var content bytes.Buffer
		if err := s.git.run(ctx, nil, &content, nil, gitDir, "cat-file", "blob", file.id); err != nil {
			return s.failedCheck(ctx, err)
		}
		// Each once over all the files: a macro that one defines can be used in another.
		for line := range bytes.SplitSeq(content.Bytes(), []byte("\n")) {
			// A comment to git, whose blanks these are.
			if bytes.HasPrefix(bytes.TrimLeft(line, " \t\r"), []byte("#")) {
				continue
			}
			for _, word := range bytes.FieldsFunc(line, endsAttributeWord) {
				switch {
				case string(word) == "ident":
					ident = identGrowth
				case bytes.HasPrefix(word, []byte("working-tree-encoding=")):
					encoding = encodingGrowth
				}
			}
		}
		if sum > s.limit/(ident*encoding) {
			return s.tooLarge(sum * ident * encoding)
		}
	}
	return nil
}

// endsAttributeWord ends a word of a line of a .gitattributes file wherever git can: at a blank, at a NUL,
// which ends what git reads, and at a quote, since git reads an attribute that follows a quoted pattern with no
// blank.
func endsAttributeWord(r rune) bool { return strings.ContainsRune(" \t\r\"\x00", r) }
