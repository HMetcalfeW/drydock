package snapshot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// DefaultMaxMiB is the most the files of a snapshot may hold when the caller names no limit.
const DefaultMaxMiB = 1024

// takeTimeout bounds the time Take spends on a folder.
var takeTimeout = 10 * time.Minute

// Refusal is an error that stops the command before anything has left the computer.
type Refusal struct{ reason string }

func (r *Refusal) Error() string { return r.reason }

func refuse(format string, a ...any) error { return &Refusal{reason: fmt.Sprintf(format, a...)} }

// Options is what the caller chooses about a snapshot.
type Options struct {
	Exclude []string // files and directories to leave out, each by its exact path below the folder
	MaxMiB  int      // the most the files that go in may hold
}

// Snapshot is a folder packed into a private temporary repository. Close removes it.
type Snapshot struct {
	Commit string
	// Hits are the first of the secrets found, as many as are printed; HitCount counts all of them.
	Hits     []Hit
	HitCount int
	outer    string // the nearest directory above the folder that holds a .git, or ""

	root, tmp string
	git       *git
	listing
}

// Take packs the folder as one parentless commit and scans what went in.
func Take(ctx context.Context, folder string, o Options) (*Snapshot, error) {
	bounded, cancel := context.WithTimeout(ctx, takeTimeout)
	defer cancel()
	s, err := build(bounded, folder, o)
	if err != nil {
		return nil, tooSlow(ctx, bounded, err)
	}
	return s, nil
}

// tooSlow turns running out of takeTimeout, which is not the caller's cancel, into a refusal.
func tooSlow(caller, bounded context.Context, err error) error {
	if caller.Err() == nil && errors.Is(bounded.Err(), context.DeadlineExceeded) {
		return refuse("packing the folder took longer than %s; leave files out with --exclude or a .gitignore in the folder", takeTimeout)
	}
	return err
}

func build(ctx context.Context, folder string, o Options) (_ *Snapshot, err error) {
	root, err := resolveFolder(folder)
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp("", "drydock-snapshot-")
	if err != nil {
		return nil, err
	}
	s := &Snapshot{root: root, tmp: tmp, outer: enclosing(root)}
	defer func() {
		if err != nil {
			_ = s.Close()
		}
	}()
	info, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	// The files themselves are compared: a filesystem that folds case gives one directory many names.
	if holds(info, tmp) {
		return nil, refuse("the temporary directory is inside the folder; set TMPDIR to a directory outside it")
	}
	if s.git, err = findGit(ctx, tmp, root); err != nil {
		return nil, err
	}
	if err = s.git.open(ctx, tmp, root); err != nil {
		return nil, err
	}
	if s.listing, err = s.git.list(ctx, root); err != nil {
		return nil, err
	}
	if err = s.exclude(o.Exclude); err != nil {
		return nil, err
	}
	if len(s.files) == 0 {
		return nil, refuse("nothing to pack: the folder holds no file that would go in")
	}
	if err = checkPaths(s.files); err != nil {
		return nil, err
	}
	if err = check(root, s.files, o.MaxMiB); err != nil {
		return nil, err
	}
	if s.Commit, err = s.git.commit(ctx, s.files); err != nil {
		return nil, err
	}
	// Once more with what the tree holds: a file may have grown since it was listed.
	if err = fits(s.files, func(f entry) bool { return !f.link }, o.MaxMiB); err != nil {
		return nil, err
	}
	if err = s.git.fsck(ctx, s.Commit, s.files); err != nil {
		return nil, err
	}
	found, err := s.git.scan(ctx, s.files)
	if err != nil {
		return nil, err
	}
	s.Hits, s.HitCount = found.first, found.total
	return s, nil
}

// maxPathBytes is the longest path below the folder that the store takes: Linux cannot open a longer one.
const maxPathBytes = 4095

func tooLong(p string) bool { return len(p) > maxPathBytes }

// checkPaths refuses a path that is over the store's limit, or that this computer cannot open. It comes after
// --exclude, so that leaving out a directory above is a way out.
func checkPaths(files []entry) error {
	for _, f := range files {
		if !f.long && !tooLong(f.path) {
			continue
		}
		why := "more than this computer can open"
		if tooLong(f.path) {
			why = fmt.Sprintf("over the limit of %d", maxPathBytes)
		}
		return refuse("the path %s is %d bytes, %s; rename it, or leave it or a directory above it out with --exclude", quote(shortened(f.path)), len(f.path), why)
	}
	return nil
}

// shortened is the start and the end of a long path, with no character cut in two.
func shortened(p string) string {
	const part = 60
	if len(p) <= 2*part {
		return p
	}
	return strings.ToValidUTF8(p[:part], "") + "..." + strings.ToValidUTF8(p[len(p)-part:], "")
}

// check refuses, before anything is copied, a file that cannot be read and files that are too large together.
func check(root string, files []entry, maxMiB int) error {
	for _, f := range files {
		if !f.mode.IsRegular() {
			continue
		}
		if err := readable(root, f.path); err != nil {
			return err
		}
	}
	return fits(files, func(f entry) bool { return f.mode.IsRegular() }, maxMiB)
}

// fits refuses when the files that count hold more than maxMiB together. It stops at the one that passes the
// limit, so that no sum overflows.
func fits(files []entry, counts func(entry) bool, maxMiB int) error {
	limit, size := int64(maxMiB)<<20, int64(0)
	for _, f := range files {
		if !counts(f) {
			continue
		}
		if f.size > limit-size {
			passed := size + min(f.size, math.MaxInt64-size)
			return refuse("the files that would go in hold at least %s, over the limit of %d MiB; leave some out with --exclude or a .gitignore in the folder, or raise the limit with --max-mib", bytesText(passed), maxMiB)
		}
		size += f.size
	}
	return nil
}

// Close removes the temporary repository and the pack.
func (s *Snapshot) Close() error { return os.RemoveAll(s.tmp) }

// resolveFolder returns the physical path of a folder that may be packed.
func resolveFolder(folder string) (string, error) {
	notAFolder := refuse("%s is not a folder", quote(folder))
	if folder == "" {
		return "", notAFolder // EvalSymlinks would read it as the current directory
	}
	// Links are resolved before the path is cleaned, so "link/.." means what it does to the system.
	physical, err := filepath.EvalSymlinks(folder)
	if err == nil {
		physical, err = filepath.Abs(physical)
	}
	if err == nil {
		physical, err = filepath.EvalSymlinks(physical)
	}
	if err != nil {
		return "", notAFolder
	}
	info, err := os.Stat(physical)
	if err != nil || !info.IsDir() {
		return "", notAFolder
	}
	if filepath.Dir(physical) == physical {
		return "", refuse("refusing to pack the root of the filesystem")
	}
	// HOME and the password database can disagree; neither one's directory is packed.
	homes := []string{os.Getenv("HOME")}
	if u, err := user.Current(); err == nil {
		homes = append(homes, u.HomeDir)
	}
	for _, home := range homes {
		if holds(info, home) {
			return "", refuse("refusing to pack %s: it is your home directory or holds it", quote(physical))
		}
	}
	for part := range strings.SplitSeq(physical, string(filepath.Separator)) {
		if isDotGit(part) {
			return "", refuse("%s is inside a .git directory", quote(physical))
		}
	}
	return physical, nil
}

// enclosing is the nearest directory above root that holds a .git, or "". Nothing of it is opened.
func enclosing(root string) string {
	for dir := filepath.Dir(root); ; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		if dir == filepath.Dir(dir) {
			return ""
		}
	}
}

// holds reports whether the directory dir is below or a directory above it.
func holds(dir os.FileInfo, below string) bool {
	p, err := filepath.EvalSymlinks(below)
	if err != nil || !filepath.IsAbs(p) {
		return false
	}
	for {
		if info, err := os.Stat(p); err == nil && os.SameFile(dir, info) { //nolint:gosec // only compared, never read
			return true
		}
		if p == filepath.Dir(p) {
			return false
		}
		p = filepath.Dir(p)
	}
}

// commit writes the files into the index and commits them, and fills in what the tree holds for each.
func (g *git) commit(ctx context.Context, files []entry) (string, error) {
	var in bytes.Buffer
	for _, f := range files {
		in.WriteString(f.path + "\x00")
	}
	args := []string{"update-index", "--add", "-z", "--stdin"}
	if g.batches {
		// One pack is written several times faster than a file for each object.
		args = append([]string{"-c", "core.bigFileThreshold=1"}, args...)
	}
	if _, err := g.output(ctx, &in, args...); err != nil {
		return "", err
	}
	tree, err := g.output(ctx, nil, "write-tree")
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(tree))
	out, err := g.output(ctx, nil, "ls-tree", "-r", "-z", "-l", "--full-tree", id)
	if err != nil {
		return "", err
	}
	held := map[string]entry{}
	for record := range strings.SplitSeq(string(out), "\x00") {
		meta, name, _ := strings.Cut(record, "\t")
		if fields := strings.Fields(meta); len(fields) == 4 {
			size, err := strconv.ParseInt(fields[3], 10, 64)
			if err != nil {
				return "", fmt.Errorf("git ls-tree gave no size: %w", err)
			}
			held[name] = entry{oid: fields[2], size: size, link: fields[0] == "120000"}
		}
	}
	// update-index only warns about a name it will not hold, so the tree is compared with what was asked.
	for i := range files {
		h, ok := held[files[i].path]
		if !ok {
			return "", refuse("git cannot hold the name %s; rename it, or leave it out with --exclude", quote(files[i].path))
		}
		files[i].oid, files[i].size, files[i].link = h.oid, h.size, h.link
	}
	commit, err := g.output(ctx, nil, "commit-tree", id, "-m", "drydock snapshot")
	return strings.TrimSpace(string(commit)), err
}

// pack writes the commit and everything it holds as one self-contained pack and returns its path.
func (s *Snapshot) pack(ctx context.Context) (string, error) {
	name := filepath.Join(s.tmp, "pack")
	f, err := os.Create(name) //nolint:gosec // in the private temporary directory
	if err != nil {
		return "", err
	}
	args := append([]string{"pack-objects", "-q", "--revs", "--stdout"}, packSettings...)
	err = s.git.run(ctx, strings.NewReader(s.Commit+"\n"), f, args...)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return name, err
}
