package snapshot

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// entry is one name in the folder. Its path is slash-separated and relative to the folder. size and mode are
// as listed; after the commit, size, oid and link are as the tree holds them, and target after the scan. long
// marks a path too long to pack, of which nothing else is known.
type entry struct {
	path, oid, target string
	mode              fs.FileMode
	size              int64
	link, long        bool
}

type listing struct {
	files                    []entry // regular files and symbolic links that go in
	excluded                 []string
	ignored, nested, special []string
	dotGit                   []string // the names of the folder's own repository, when it has one
}

// list walks the folder level by level with lstat only: it never follows a link, never opens a special file
// and never descends into an ignored directory or a nested repository. git decides only what is ignored.
func (g *git) list(ctx context.Context, root string) (listing, error) {
	var l listing
	for level := []string{""}; len(level) > 0; {
		var found []entry
		for _, dir := range level {
			if err := ctx.Err(); err != nil {
				return l, err
			}
			entries, dotGit, err := readDir(root, dir)
			if err != nil {
				return l, err
			}
			switch {
			case dir == "":
				l.dotGit = dotGit
			case len(dotGit) > 0:
				l.nested = append(l.nested, dir)
				continue
			}
			found = append(found, entries...)
		}
		ignored, err := g.ignored(ctx, found)
		if err != nil {
			return l, err
		}
		level = nil
		for _, e := range found {
			switch {
			case ignored[e.path]:
				if e.mode.IsDir() {
					e.path += "/"
				}
				l.ignored = append(l.ignored, e.path)
			case e.mode.IsDir():
				level = append(level, e.path)
			case e.long, e.mode.IsRegular(), e.mode&fs.ModeSymlink != 0:
				l.files = append(l.files, e)
			default:
				l.special = append(l.special, e.path)
			}
		}
	}
	slices.Sort(l.ignored)
	slices.Sort(l.nested)
	slices.Sort(l.special)
	slices.SortFunc(l.files, func(a, b entry) int { return strings.Compare(a.path, b.path) })
	return l, nil
}

// exclude takes out the files the caller named, by their own path or that of a directory above them. There
// are no patterns, and a path that takes nothing out is refused.
func (l *listing) exclude(paths []string) error {
	used := make([]bool, len(paths))
	l.files = slices.DeleteFunc(l.files, func(f entry) bool {
		out := false
		for i, p := range paths {
			name := strings.TrimPrefix(p, "./")
			if f.path == name || strings.HasPrefix(f.path, strings.TrimSuffix(name, "/")+"/") {
				used[i], out = true, true
			}
		}
		if out {
			l.excluded = append(l.excluded, f.path)
		}
		return out
	})
	if i := slices.Index(used, false); i >= 0 {
		return refuse("--exclude %s names no file or directory that would go in; give its exact path below the folder", quote(paths[i]))
	}
	return nil
}

func isDotGit(name string) bool { return strings.EqualFold(name, ".git") }

// dotGits are the names in list that are .git. A filesystem that keeps case can hold more than one.
func dotGits(list []fs.DirEntry) (names []string) {
	for _, d := range list {
		if isDotGit(d.Name()) {
			names = append(names, d.Name())
		}
	}
	return names
}

// readDir lists one directory. dotGit names its .git, when it has one: below the top, that makes it another
// repository or a submodule, and nothing of it is listed.
func readDir(root, dir string) (entries []entry, dotGit []string, err error) {
	list, err := os.ReadDir(filepath.Join(root, dir))
	if err != nil {
		return nil, nil, unreadable("directory", path.Join(".", dir), err)
	}
	dotGit = dotGits(list)
	if dir != "" && len(dotGit) > 0 {
		return nil, dotGit, nil
	}
	for _, d := range list {
		if isDotGit(d.Name()) {
			continue
		}
		rel := path.Join(dir, d.Name())
		info, err := d.Info()
		// A name too long for this computer stays as a name and is not entered, so --exclude above it works.
		if tooLong(rel) || errors.Is(err, syscall.ENAMETOOLONG) {
			entries = append(entries, entry{path: rel, long: true})
			continue
		}
		if err != nil {
			return nil, nil, unreadable("file", rel, err)
		}
		if err := checkControlFile(root, rel, d.Name(), info.Mode()); err != nil {
			return nil, nil, err
		}
		entries = append(entries, entry{path: rel, mode: info.Mode(), size: info.Size()})
	}
	return entries, dotGit, nil
}

// checkControlFile refuses a .gitignore or .gitattributes that git would not read the same way everywhere:
// git opens them itself, so a FIFO would block it, an old git follows a link out of the folder, and an
// unreadable or differently capitalised one is applied on one computer and not on another.
func checkControlFile(root, rel, name string, mode fs.FileMode) error {
	for _, control := range []string{".gitignore", ".gitattributes"} {
		switch {
		case !strings.EqualFold(name, control) || mode.IsDir() && name == control:
		case name != control:
			return refuse("rename %s to %s or remove it: computers disagree about whether git reads it", quote(rel), control)
		case !mode.IsRegular():
			return refuse("%s is a link or a special file; replace it with a regular file", quote(rel))
		default:
			return readable(root, rel)
		}
	}
	return nil
}

// readable opens a file that was listed as regular. The name may have changed since, so the open follows no
// link and waits for no writer of a FIFO.
func readable(root, rel string) error {
	f, err := os.OpenFile(filepath.Join(root, rel), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // a file of the folder being packed
	if err != nil {
		return unreadable("file", rel, err)
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return refuse("%s changed while it was read; run the command again", quote(rel))
	}
	return nil
}

// unreadable refuses rather than leave something out without saying so.
func unreadable(kind, rel string, err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	return refuse("cannot read the %s %s (%v); fix its permissions, or exclude it with a .gitignore in the folder", kind, quote(rel), err)
}

// ignored asks git which of the entries the folder's .gitignore files exclude. The private index is still
// empty, so no tracked file is exempt.
func (g *git) ignored(ctx context.Context, entries []entry) (map[string]bool, error) {
	ignored := map[string]bool{}
	if len(entries) == 0 {
		return ignored, nil
	}
	var in bytes.Buffer
	for _, e := range entries {
		// "./" keeps a name that starts with ":" from being read as pathspec magic.
		if !e.long {
			in.WriteString("./" + e.path + "\x00")
		}
	}
	out, err := g.output(ctx, &in, "check-ignore", "-z", "--stdin")
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) { // 1: nothing is ignored
		return nil, err
	}
	for name := range strings.SplitSeq(string(out), "\x00") {
		ignored[strings.TrimPrefix(name, "./")] = true
	}
	return ignored, nil
}
