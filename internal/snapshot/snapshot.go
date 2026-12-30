package snapshot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// DefaultMaxMiB is the most the files of a snapshot may hold when the caller names no limit.
const DefaultMaxMiB = 1024

const (
	// parentPrefix and the user ID name the directory, in the temporary directory, that every run's copy is made
	// in. Nothing else of the temporary directory is listed or removed.
	parentPrefix = "drydock-snapshot."
	// tmpPrefix starts the name of the private temporary directory of each run; os.MkdirTemp ends it with digits.
	tmpPrefix = "drydock-snapshot-"
	// staleAge is how long such a directory has not changed before sweep takes it for one that a killed run
	// may have left behind. hack/lib.sh uses the same age for its own.
	staleAge = time.Hour
)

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
	lock      *os.File // tmp, open and locked until Close; nil where it could not be locked
	git       *git
	listing
}

// Take packs the folder as one parentless commit and scans what went in. It first removes the copies that
// killed runs left behind.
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
	tmp, err := makeCopyDir(root)
	if err != nil {
		return nil, err
	}
	s := &Snapshot{root: root, tmp: tmp, lock: hold(tmp), outer: enclosing(root)}
	defer func() {
		if err != nil {
			_ = s.Close()
		}
	}()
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

// Close removes the temporary repository and the pack, and then releases the lock on their directory.
func (s *Snapshot) Close() error {
	err := os.RemoveAll(s.tmp)
	if s.lock != nil {
		_ = s.lock.Close()
	}
	return err
}

// makeCopyDir makes the private directory of one run that packs root, after removing what killed runs left
// behind. Neither root nor anything above it is removed.
func makeCopyDir(root string) (string, error) {
	info, err := os.Stat(root)
	if err != nil {
		return "", err
	}
	tmp, err := filepath.Abs(os.TempDir())
	if err != nil {
		return "", err
	}
	// Before anything is made there. The files themselves are compared: a filesystem that folds case gives one
	// directory many names.
	if holds(info, tmp) {
		return "", refuse("the temporary directory is inside the folder; set TMPDIR to a directory outside it")
	}
	uid := os.Geteuid()
	parent := filepath.Join(tmp, parentPrefix+strconv.Itoa(uid))
	made, err := privateDir(parent, uid)
	if err != nil {
		return "", err
	}
	if holds(made, root) {
		return "", refuse("refusing to pack %s: it is in %s, where drydock-snapshot keeps its copies; move it elsewhere", quote(root), quote(parent))
	}
	sweep(parent, made, time.Now().Add(-staleAge), uid)
	return os.MkdirTemp(parent, tmpPrefix)
}

// privateDir makes the directory dir, or takes the one that is there, and returns what it is. It is used only
// when it is a directory, not a link, that uid owns and that nobody else can write to; anything else is left
// as it is.
func privateDir(dir string, uid int) (os.FileInfo, error) {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || int(stat.Uid) != uid || info.Mode().Perm()&0o022 != 0 {
		return nil, refuse("%s must be a directory, not a link, that you own and that only you can write to; remove it, or set TMPDIR to another directory", quote(dir))
	}
	return info, nil
}

// hold locks a run's own directory, so that no sweep takes it however long the run goes on. Where the lock
// cannot be taken it returns nil and the run goes on. A file system without flock, as some network ones are,
// gives a sweep no lock either, so nothing is removed there. Should only this one lock fail, the run still has
// the hour that a sweep waits.
func hold(tmp string) *os.File {
	dir, err := os.Open(tmp) //nolint:gosec // the run's own temporary directory
	if err != nil {
		return nil
	}
	if lock(dir) != nil {
		_ = dir.Close()
		return nil
	}
	return dir
}

// lock takes an exclusive advisory lock on an open directory, without waiting for it. The kernel releases it
// when the directory is closed and when the process ends, however it ends. The os package opens files
// close-on-exec, so no git that a run starts keeps the lock.
func lock(dir *os.File) error {
	return syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// sweep removes each direct child of dir that is named as a run names its own, is a directory and not a link,
// belongs to uid, last changed before the given time and is not locked. It does nothing unless dir is still the
// directory that was checked. Nothing of it fails or is printed.
func sweep(dir string, checked os.FileInfo, before time.Time, uid int) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	// The path may lead somewhere else by now, as through a link put in its place.
	if opened, err := root.Stat("."); err != nil || !os.SameFile(checked, opened) {
		return
	}
	for _, name := range names(root) {
		if !ownName(name) {
			continue
		}
		info, err := root.Lstat(name)
		if err != nil || !info.IsDir() || !info.ModTime().Before(before) {
			continue
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) == uid {
			removeChecked(root, name, info)
		}
	}
}

// ownName reports whether name is one that a run gives its directory: tmpPrefix and digits.
func ownName(name string) bool {
	digits, ok := strings.CutPrefix(name, tmpPrefix)
	return ok && digits != "" && strings.Trim(digits, "0123456789") == ""
}

// removeChecked removes the directory name of root if it is still the one that was checked and no run holds it.
func removeChecked(root *os.Root, name string, checked os.FileInfo) {
	dir, err := root.OpenRoot(name)
	if err != nil {
		return
	}
	defer func() { _ = dir.Close() }()
	// The name may hold something else by now. Only what was checked is emptied, through its own handle.
	if opened, err := dir.Stat("."); err != nil || !os.SameFile(checked, opened) {
		return
	}
	// Held until the directory is gone. One that cannot be locked is in use, or cannot be told from one that is.
	held, err := dir.Open(".")
	if err != nil {
		return
	}
	defer func() { _ = held.Close() }()
	if lock(held) != nil {
		return
	}
	for _, entry := range names(dir) {
		_ = dir.RemoveAll(entry)
	}
	// Remove takes a directory only when it is empty.
	_ = root.Remove(name)
}

// names lists the top of root: what could be read of it, or nothing.
func names(root *os.Root) []string {
	f, err := root.Open(".")
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	found, _ := f.Readdirnames(-1)
	return found
}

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
